package worker_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/db/dbtest"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/provenance"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/proxypool"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/queue"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/usage"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/worker"
)

func TestWorkerRunsRetriesAndHonoursKillSwitches(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	past := time.Now().Add(-time.Minute)
	for _, id := range []string{"fakeA", "fakeB", "fakeC"} {
		_ = queue.Put(ctx, pool, "video", id, "", queue.P2, past)
	}
	_ = queue.Put(ctx, pool, "comments", "fakeA", "", queue.P1, past)
	_ = queue.Put(ctx, pool, "boom", "fakeX", "", queue.P2, past)
	if err := worker.SetSwitch(ctx, pool, "comments", true); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	ran := map[string]int{}
	var running, maxRunning atomic.Int32
	w := &worker.Worker{
		Pool: pool, Owner: "test", Concurrency: 2, Idle: 20 * time.Millisecond, Lease: time.Minute,
		Handlers: map[string]worker.Handler{
			"video": func(ctx context.Context, j queue.Job) (time.Time, error) {
				n := running.Add(1)
				defer running.Add(-1)
				for {
					m := maxRunning.Load()
					if n <= m || maxRunning.CompareAndSwap(m, n) {
						break
					}
				}
				time.Sleep(30 * time.Millisecond)
				mu.Lock()
				ran[j.EntityID]++
				mu.Unlock()
				if j.EntityID == "fakeC" && j.Attempts == 1 {
					return time.Time{}, errors.New("HTTP 503")
				}
				return time.Now().Add(time.Hour), nil
			},
			"comments": func(context.Context, queue.Job) (time.Time, error) {
				t.Error("a switched-off kind must not run")
				return time.Time{}, nil
			},
			"boom": func(context.Context, queue.Job) (time.Time, error) { panic("bad page") },
		},
	}
	wctx, cancel := context.WithTimeout(ctx, 600*time.Millisecond)
	defer cancel()
	if err := w.Run(wctx); err != nil {
		t.Fatal(err)
	}
	if ran["fakeA"] != 1 || ran["fakeB"] != 1 || ran["fakeC"] != 1 {
		t.Errorf("ran %v; each video once (fakeC's retry waits for its backoff)", ran)
	}
	if maxRunning.Load() > 2 {
		t.Errorf("%d jobs ran at once; the limit is 2", maxRunning.Load())
	}
	st, _ := queue.Stats(ctx, pool)
	failing := map[string]int64{}
	for _, d := range st {
		failing[d.Kind] += d.Failing
	}
	if failing["video"] != 1 || failing["boom"] != 1 {
		t.Errorf("failing %v; want fakeC's 503 and the panicking job recorded", failing)
	}
	// "all" stops everything.
	_ = worker.SetSwitch(ctx, pool, "comments", false)
	_ = worker.SetSwitch(ctx, pool, "all", true)
	sw, _ := worker.LoadSwitches(ctx, pool)
	if !sw["all"] || sw["comments"] {
		t.Errorf("switches %v", sw)
	}
}

// A shutdown lets running jobs finish within the drain time (standard B4).
func TestWorkerDrainLetsRunningJobsFinish(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	_ = queue.Put(ctx, pool, "video", "fakeSlow", "", queue.P2, time.Now().Add(-time.Minute))
	started := make(chan struct{})
	w := &worker.Worker{
		Pool: pool, Owner: "test-drain", Concurrency: 1, Idle: 20 * time.Millisecond, Lease: time.Minute, Drain: 5 * time.Second,
		Handlers: map[string]worker.Handler{
			"video": func(ctx context.Context, j queue.Job) (time.Time, error) {
				close(started)
				select {
				case <-time.After(300 * time.Millisecond): // finishes inside the drain time
					return time.Now().Add(time.Hour), nil
				case <-ctx.Done():
					return time.Time{}, ctx.Err()
				}
			},
		},
	}
	wctx, cancel := context.WithCancel(ctx)
	errc := make(chan error, 1)
	go func() { errc <- w.Run(wctx) }()
	<-started
	cancel() // the shutdown signal, while the job runs
	if err := <-errc; err != nil {
		t.Fatal(err)
	}
	var due time.Time
	var leased, ok bool
	var attempts int
	if err := pool.QueryRow(ctx, `SELECT due_at, lease_until IS NOT NULL, last_ok IS NOT NULL, attempts FROM schedule
		WHERE kind = 'video' AND entity_id = 'fakeSlow'`).Scan(&due, &leased, &ok, &attempts); err != nil {
		t.Fatal(err)
	}
	if !ok || leased || attempts != 0 || time.Until(due) < 30*time.Minute {
		t.Errorf("finished=%v leased=%v attempts=%d due in %v; the job should have finished and been rescheduled",
			ok, leased, attempts, time.Until(due).Round(time.Minute))
	}
}

// A job still running when the drain time is over is interrupted and handed
// back unrun: due at once, the attempt not counted, no error recorded.
func TestWorkerDrainInterruptsAndHandsBack(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	_ = queue.Put(ctx, pool, "video", "fakeStuck", "", queue.P2, time.Now().Add(-time.Minute))
	started := make(chan struct{})
	w := &worker.Worker{
		Pool: pool, Owner: "test-interrupt", Concurrency: 1, Idle: 20 * time.Millisecond, Lease: time.Minute,
		Drain: 200 * time.Millisecond,
		Handlers: map[string]worker.Handler{
			"video": func(ctx context.Context, j queue.Job) (time.Time, error) {
				close(started)
				<-ctx.Done()
				// Handlers often wrap the cancellation in their own error.
				return time.Time{}, errors.New("browse: request aborted")
			},
		},
	}
	wctx, cancel := context.WithCancel(ctx)
	errc := make(chan error, 1)
	go func() { errc <- w.Run(wctx) }()
	<-started
	stopAt := time.Now()
	cancel()
	if err := <-errc; err != nil {
		t.Fatal(err)
	}
	if took := time.Since(stopAt); took < 200*time.Millisecond || took > 3*time.Second {
		t.Errorf("Run returned %v after the signal; want just after the 200ms drain", took)
	}
	var due time.Time
	var leased bool
	var attempts int
	var lastErr *string
	if err := pool.QueryRow(ctx, `SELECT due_at, lease_until IS NOT NULL, attempts, last_error FROM schedule
		WHERE kind = 'video' AND entity_id = 'fakeStuck'`).Scan(&due, &leased, &attempts, &lastErr); err != nil {
		t.Fatal(err)
	}
	if leased || attempts != 0 || lastErr != nil || time.Until(due) > time.Second {
		t.Errorf("leased=%v attempts=%d last_error=%v due in %v; want handed back, due now, no failure", leased, attempts,
			lastErr, time.Until(due))
	}
}

// ReleaseOwner hands back only the stopping worker's own leases.
func TestReleaseOwner(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	past := time.Now().Add(-time.Minute)
	_ = queue.Put(ctx, pool, "video", "fakeMine", "", queue.P2, past)
	_ = queue.Put(ctx, pool, "comments", "fakeTheirs", "", queue.P2, past)
	if _, err := queue.Lease(ctx, pool, "w-mine", []string{"video"}, 5, time.Hour); err != nil {
		t.Fatal(err)
	}
	if _, err := queue.Lease(ctx, pool, "w-theirs", []string{"comments"}, 5, time.Hour); err != nil {
		t.Fatal(err)
	}
	n, err := queue.ReleaseOwner(ctx, pool, "w-mine")
	if err != nil || n != 1 {
		t.Fatalf("released %d, %v; want 1", n, err)
	}
	var mine, theirs bool
	_ = pool.QueryRow(ctx, `SELECT lease_until IS NOT NULL FROM schedule WHERE entity_id = 'fakeMine'`).Scan(&mine)
	_ = pool.QueryRow(ctx, `SELECT lease_until IS NOT NULL FROM schedule WHERE entity_id = 'fakeTheirs'`).Scan(&theirs)
	if mine || !theirs {
		t.Errorf("mine leased=%v, theirs leased=%v; want only mine handed back", mine, theirs)
	}
}

// What each job used is recorded, failed jobs included (REQ-010 fix 5).
func TestWorkerRecordsUsage(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	past := time.Now().Add(-time.Minute)
	ch := "UCfakeUSAGEAAAAAAAAAAAAA"
	_ = queue.Put(ctx, pool, queue.KindVideo, "fakevid0001", ch, queue.P2, past)
	_ = queue.Put(ctx, pool, queue.KindVideo, "fakevid0002", ch, queue.P2, past)
	var mu sync.Mutex
	jobIDs := map[string]string{}
	w := &worker.Worker{
		Pool: pool, Owner: "test", Concurrency: 2, Idle: 20 * time.Millisecond, Lease: time.Minute,
		Handlers: map[string]worker.Handler{
			queue.KindVideo: func(ctx context.Context, j queue.Job) (time.Time, error) {
				mu.Lock()
				jobIDs[j.EntityID] = provenance.From(ctx).Take().JobID // the outbox's provenance (fix 12)
				mu.Unlock()
				usage.From(ctx).Request(1000)
				usage.From(ctx).Request(500)
				if j.EntityID == "fakevid0002" {
					usage.From(ctx).Block()
					return time.Time{}, errors.New("HTTP 500")
				}
				return time.Now().Add(time.Hour), nil
			},
		},
	}
	wctx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
	defer cancel()
	if err := w.Run(wctx); err != nil {
		t.Fatal(err)
	}
	var jobs, fails, reqs, bytes, blocks int64
	if err := pool.QueryRow(ctx, `SELECT sum(jobs), sum(failures), sum(requests), sum(bytes), sum(blocks)
		FROM usage_hourly WHERE kind = 'video'`).Scan(&jobs, &fails, &reqs, &bytes, &blocks); err != nil {
		t.Fatal(err)
	}
	if jobs != 2 || fails != 1 || reqs != 4 || bytes != 3000 || blocks != 1 {
		t.Errorf("hourly = %d jobs, %d failed, %d requests, %d bytes, %d blocks", jobs, fails, reqs, bytes, blocks)
	}
	if err := pool.QueryRow(ctx, `SELECT sum(requests) FROM usage_channel_daily WHERE channel_id = $1`, ch).Scan(&reqs); err != nil || reqs != 4 {
		t.Errorf("channel requests = %d (%v); want 4", reqs, err)
	}
	mu.Lock()
	defer mu.Unlock()
	for _, v := range []string{"fakevid0001", "fakevid0002"} {
		if !strings.HasPrefix(jobIDs[v], "video/"+v+"/") {
			t.Errorf("job %s ran with provenance job ID %q", v, jobIDs[v])
		}
	}
}

// While Paused gives a reason (no usable proxy IP), no job is leased: it
// keeps its place and its attempt count, and runs once the pause ends.
func TestWorkerPausedTakesNoJobs(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	_ = queue.Put(ctx, pool, "video", "fakeP", "", queue.P0, time.Now().Add(-time.Minute))
	var paused atomic.Bool
	paused.Store(true)
	var ran atomic.Int32
	w := &worker.Worker{Pool: pool, Owner: "test", Concurrency: 1, Idle: 10 * time.Millisecond, Lease: time.Minute,
		Paused: func() string {
			if paused.Load() {
				return "every proxy IP is quarantined"
			}
			return ""
		},
		Handlers: map[string]worker.Handler{"video": func(context.Context, queue.Job) (time.Time, error) {
			ran.Add(1)
			return time.Now().Add(time.Hour), nil
		}}}
	wctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { _ = w.Run(wctx); close(done) }()
	time.Sleep(150 * time.Millisecond)
	var attempts int
	_ = pool.QueryRow(ctx, `SELECT attempts FROM schedule WHERE entity_id = 'fakeP'`).Scan(&attempts)
	if ran.Load() != 0 || attempts != 0 {
		t.Errorf("paused: ran %d times, %d attempts; want none", ran.Load(), attempts)
	}
	paused.Store(false)
	deadline := time.Now().Add(3 * time.Second)
	for ran.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done
	if ran.Load() != 1 {
		t.Errorf("after the pause the job ran %d times; want 1", ran.Load())
	}
}

// The worker keeps to ChannelJobs jobs of one channel at once.
func TestWorkerChannelJobs(t *testing.T) {
	for limit, want := range map[int]int32{0: 1, 3: 3} {
		pool := dbtest.New(t)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		for i := range 12 {
			if err := queue.Put(ctx, pool, "video", fmt.Sprintf("fakeV%02d", i), "UCfakeA", queue.P2, time.Now().Add(-time.Minute)); err != nil {
				t.Fatal(err)
			}
		}
		var running, most, ran atomic.Int32
		w := &worker.Worker{Pool: pool, Owner: "test", Concurrency: 8, ChannelJobs: limit, Idle: 5 * time.Millisecond, Lease: time.Minute,
			Handlers: map[string]worker.Handler{"video": func(context.Context, queue.Job) (time.Time, error) {
				n := running.Add(1)
				for m := most.Load(); n > m && !most.CompareAndSwap(m, n); m = most.Load() {
				}
				time.Sleep(30 * time.Millisecond)
				running.Add(-1)
				if ran.Add(1) == 12 {
					cancel()
				}
				return time.Time{}, nil
			}}}
		if err := w.Run(ctx); err != nil {
			t.Fatal(err)
		}
		cancel()
		if ran.Load() != 12 || most.Load() != want {
			t.Errorf("limit %d: %d of 12 jobs ran, up to %d at once; want %d", limit, ran.Load(), most.Load(), want)
		}
	}
}

// A kind that rests (images after several refusals) keeps its place, also in
// the share for commenters' pictures; the other kinds go on.
func TestWorkerRestingKindWaits(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	past := time.Now().Add(-time.Minute)
	for kind, id := range map[string]string{"video": "fakeV", queue.KindMedia: "author_avatar:UCfake01"} {
		if err := queue.Put(ctx, pool, kind, id, "", queue.P2, past); err != nil {
			t.Fatal(err)
		}
	}
	var videos, pictures atomic.Int32
	h := func(n *atomic.Int32) worker.Handler {
		return func(context.Context, queue.Job) (time.Time, error) { n.Add(1); return time.Time{}, nil }
	}
	var resting atomic.Bool
	resting.Store(true)
	w := &worker.Worker{Pool: pool, Owner: "test", Concurrency: 2, AvatarShare: 1, Idle: 10 * time.Millisecond, Lease: time.Minute,
		Resting:  func(kind string) bool { return kind == queue.KindMedia && resting.Load() },
		Handlers: map[string]worker.Handler{"video": h(&videos), queue.KindMedia: h(&pictures)}}
	wctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { _ = w.Run(wctx); close(done) }()
	time.Sleep(200 * time.Millisecond)
	if videos.Load() != 1 || pictures.Load() != 0 {
		t.Errorf("while images rest: %d videos, %d pictures; want 1 and 0", videos.Load(), pictures.Load())
	}
	resting.Store(false)
	for deadline := time.Now().Add(3 * time.Second); pictures.Load() == 0 && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done
	if pictures.Load() != 1 {
		t.Errorf("after the rest: %d pictures, want 1", pictures.Load())
	}
}

// A handler's Later sets the item aside for its own wait, and counts.
func TestWorkerLaterSetsTheItemAside(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	if err := queue.Put(ctx, pool, queue.KindMedia, "thumb:fakeL", "", queue.P3, time.Now().Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE schedule SET failures = 1`); err != nil {
		t.Fatal(err)
	}
	var seen atomic.Int32
	w := &worker.Worker{Pool: pool, Owner: "test", Concurrency: 1, Idle: 10 * time.Millisecond, Lease: time.Minute,
		Handlers: map[string]worker.Handler{queue.KindMedia: func(_ context.Context, j queue.Job) (time.Time, error) {
			seen.Store(int32(j.Failures))
			return time.Time{}, &worker.Later{Wait: 24 * time.Hour, Err: proxypool.ErrPictureRefused}
		}}}
	wctx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
	defer cancel()
	if err := w.Run(wctx); err != nil {
		t.Fatal(err)
	}
	var failures int
	var hours float64
	if err := pool.QueryRow(ctx, `SELECT failures, EXTRACT(EPOCH FROM due_at - now()) / 3600 FROM schedule`).Scan(&failures, &hours); err != nil {
		t.Fatal(err)
	}
	if seen.Load() != 1 || failures != 2 || hours < 23.9 || hours > 24.1 {
		t.Errorf("the job saw %d earlier failures, has %d now, comes back in %.1f h; want 1, 2 and 24", seen.Load(), failures, hours)
	}
}

// The owner, 25 December: 3 of the 20 jobs download commenters' pictures
// while any are waiting, whatever else is due; then they work like the rest.
func TestWorkerKeepsAShareForCommentersPictures(t *testing.T) {
	for _, tc := range []struct {
		share, pictures int
		switchOff       bool
		want, after     int // pictures running at first, and after one picture and one video end
	}{
		{share: 0, pictures: 9, want: 0, after: 0},
		{share: 2, pictures: 9, want: 2, after: 2},
		{share: 2, pictures: 2, want: 2, after: 1}, // none left: the slot takes a video
		{share: 2, pictures: 0, want: 0, after: 0},
		{share: 2, pictures: 9, switchOff: true, want: 0, after: 0},
	} {
		t.Run(fmt.Sprintf("share %d of 5, %d waiting, off %v", tc.share, tc.pictures, tc.switchOff), func(t *testing.T) {
			pool := dbtest.New(t)
			ctx := context.Background()
			past := time.Now().Add(-time.Minute)
			for i := range 9 {
				_ = queue.Put(ctx, pool, "video", fmt.Sprintf("fakeV%d", i), "", queue.P0, past)
			}
			for i := range tc.pictures {
				_ = queue.Put(ctx, pool, queue.KindMedia, fmt.Sprintf("author_avatar:UCfake%d", i), "", queue.P4, past)
			}
			if tc.switchOff {
				if err := worker.SetSwitch(ctx, pool, queue.KindMedia, true); err != nil {
					t.Fatal(err)
				}
			}
			var pictures, videos, started atomic.Int32
			endPicture, endVideo := make(chan struct{}), make(chan struct{})
			job := func(running *atomic.Int32, end chan struct{}) worker.Handler {
				return func(ctx context.Context, _ queue.Job) (time.Time, error) {
					running.Add(1)
					defer running.Add(-1)
					started.Add(1)
					select {
					case <-end:
					case <-ctx.Done():
					}
					return time.Time{}, ctx.Err()
				}
			}
			w := &worker.Worker{Pool: pool, Owner: "test", Concurrency: 5, AvatarShare: tc.share, Idle: 10 * time.Millisecond, Lease: time.Minute,
				Handlers: map[string]worker.Handler{queue.KindMedia: job(&pictures, endPicture), "video": job(&videos, endVideo)}}
			wctx, cancel := context.WithCancel(ctx)
			done := make(chan struct{})
			go func() { _ = w.Run(wctx); close(done) }()
			defer func() { cancel(); <-done }()

			// jobs is how many have started by then: a job told to end still
			// counts as running for a moment, so the running ones alone may
			// look right before the next has started.
			settled := func(when string, jobs, want int) {
				t.Helper()
				ok := func() bool {
					return int(started.Load()) == jobs && int(pictures.Load()) == want && int(videos.Load()) == 5-want
				}
				for deadline := time.Now().Add(5 * time.Second); !ok() && time.Now().Before(deadline); {
					time.Sleep(5 * time.Millisecond)
				}
				time.Sleep(50 * time.Millisecond) // and it stays so
				if !ok() {
					t.Fatalf("%s: %d pictures and %d videos run, %d started; want %d, %d and %d",
						when, pictures.Load(), videos.Load(), started.Load(), want, 5-want, jobs)
				}
			}
			settled("at first", 5, tc.want)
			jobs := 6
			endVideo <- struct{}{}
			if tc.want > 0 {
				endPicture <- struct{}{}
				jobs++
			}
			settled("after one of each ended", jobs, tc.after)
		})
	}
}
