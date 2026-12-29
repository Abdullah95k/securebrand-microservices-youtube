package comments_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/fakeyt"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/metrics"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/queue"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/ytparse"
)

// goneCalls counts how often a check asked for the video's own check.
type goneCalls struct{ n int }

func (g *goneCalls) Opened(context.Context, string, ytparse.WatchInfo) {}
func (g *goneCalls) ScanDue(context.Context, string, time.Time)        {}
func (g *goneCalls) Gone(context.Context, string)                      { g.n++ }

// held is what yts keeps of the video's comments and of their last reading.
func (r *rig) held(t *testing.T) string {
	t.Helper()
	var s string
	if err := r.pool.QueryRow(context.Background(), `SELECT format('%s held, %s deleted, %s missed, read %s, %s%%',
			count(*), count(m.deleted_at), COALESCE(sum(m.missed_sweeps), 0), max(c.read_at), max(v.comments_complete_pct))
		FROM videos v JOIN comments m ON m.parent_id = v.id JOIN comment_reads c ON c.video_id = v.id WHERE v.id = $1`, vid).Scan(&s); err != nil {
		t.Fatal(err)
	}
	return s
}

// A page without a video says nothing about its comments: they are neither
// missed nor read, however often it comes, and the video's own check looks.
func TestAGoneVideosCommentsStayAsTheyAre(t *testing.T) {
	for name, gone := range map[string][]fakeyt.FakeVideo{
		"not found":  nil,
		"empty page": {{ID: vid, CommentsOff: true}},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			calls := &goneCalls{}
			r.eng.Videos, r.eng.Metrics = calls, metrics.New()
			r.serve(fakeComments(5))
			r.run(t, queue.KindComments)
			if calls.n != 0 {
				t.Fatal("the video is there")
			}
			held, events, video := r.held(t), r.events(t), r.ch.Videos
			r.ch.Videos = gone
			r.yt.ServeChannels([]fakeyt.FakeChannel{r.ch}, 2, 2)
			for i := 1; i <= 3; i++ {
				if d := time.Until(r.run(t, queue.KindComments)); d < 55*time.Minute || d > 61*time.Minute {
					t.Errorf("next check in %v; it keeps its hour until the video's own check has decided", d)
				}
				if d := time.Until(r.run(t, queue.KindSweep)); d < 23*time.Hour || d > 25*time.Hour {
					t.Errorf("the full re-read is tried again in %v; want a day", d)
				}
				if calls.n != 2*i {
					t.Errorf("asked for the video's own check %d times; want %d", calls.n, 2*i)
				}
			}
			if now := r.held(t); now != held {
				t.Errorf("held %s; before: %s", now, held)
			}
			sameCounts(t, "gone", r.events(t), events)
			var b strings.Builder
			_, _ = r.eng.Metrics.WriteTo(&b)
			for _, k := range []string{"comments", "sweep"} {
				if want := fmt.Sprintf("yt_comment_checks_gone_total{kind=%q} 3\n", k); !strings.Contains(b.String(), want) {
					t.Errorf("no %s in the metrics:\n%s", want, b.String())
				}
			}

			// It was only a bad answer: everything goes on, and a comment that
			// is really missing is still found.
			r.ch.Videos = video
			r.serve(fakeComments(4))
			r.run(t, queue.KindSweep)
			r.run(t, queue.KindSweep)
			if n := r.count(t, `SELECT count(*) FROM comments WHERE deleted_at IS NOT NULL`); n != 1 {
				t.Errorf("%d comments marked deleted; want the 1 that is missing", n)
			}
		})
	}
}

// Once a video is removed, its comment checks end without a request. The
// full re-read of the 30th day stays, should the video come back by then.
func TestARemovedVideosCommentsAreNotChecked(t *testing.T) {
	r := newRig(t)
	r.serve(fakeComments(5))
	r.run(t, queue.KindComments)
	held, asked := r.held(t), len(r.yt.Requests())
	exec := func(sql string) {
		t.Helper()
		if _, err := r.pool.Exec(context.Background(), sql); err != nil {
			t.Fatal(err)
		}
	}
	exec(`UPDATE videos SET removed_at = now(), missed_checks = 2, published_at = now() - interval '8 days'`)
	if next := r.run(t, queue.KindComments); !next.IsZero() {
		t.Errorf("next check %v; want none", next)
	}
	if d := time.Until(r.run(t, queue.KindSweep)); d < 21*24*time.Hour || d > 23*24*time.Hour {
		t.Errorf("next full re-read in %v; want the one at 30 days", d)
	}
	exec(`UPDATE videos SET published_at = now() - interval '31 days'`)
	if next := r.run(t, queue.KindSweep); !next.IsZero() {
		t.Errorf("next full re-read %v; want none", next)
	}
	if n := len(r.yt.Requests()); n != asked {
		t.Errorf("%d requests for a removed video", n-asked)
	}
	if now := r.held(t); now != held {
		t.Errorf("held %s; before: %s", now, held)
	}

	exec(`UPDATE videos SET removed_at = NULL, missed_checks = 0, published_at = now() - interval '2 hours'`)
	if next := r.run(t, queue.KindComments); next.IsZero() || len(r.yt.Requests()) == asked {
		t.Error("a video that is back is checked again")
	}
}

// A channel that switches a video's comments off deletes none of them. When
// they are on again, one that is missing is found as ever.
func TestSwitchedOffCommentsAreNotDeleted(t *testing.T) {
	r := newRig(t)
	calls := &goneCalls{}
	r.eng.Videos = calls
	r.serve(fakeComments(5))
	r.run(t, queue.KindComments)
	marks := func() string {
		t.Helper()
		return fmt.Sprint(r.count(t, `SELECT count(*) FROM comments WHERE deleted_at IS NOT NULL`), " deleted, ",
			r.count(t, `SELECT sum(missed_sweeps)::int FROM comments`), " missed")
	}
	r.ch.Videos[0].CommentsOff = true
	r.serve(nil)
	for range 2 {
		r.run(t, queue.KindSweep)
	}
	if got := marks(); got != "0 deleted, 0 missed" {
		t.Errorf("comments off: %s", got)
	}
	if calls.n != 0 {
		t.Error("the video itself is there")
	}
	r.ch.Videos[0].CommentsOff = false
	r.serve(fakeComments(4))
	r.run(t, queue.KindSweep)
	if got := marks(); got != "0 deleted, 1 missed" {
		t.Errorf("on again, one missing: %s", got)
	}
	// Every comment deleted one by one leaves an open, empty section: those
	// are deletions.
	r.serve(nil)
	for range 2 {
		r.run(t, queue.KindSweep)
	}
	if n := r.count(t, `SELECT count(*) FROM comments WHERE deleted_at IS NOT NULL`); n != 5 {
		t.Errorf("%d of 5 comments of an empty section marked deleted", n)
	}
}

// A page whose title can't be read but that has comments is a video.
func TestAPageWithoutATitleIsReadForItsComments(t *testing.T) {
	r := newRig(t)
	calls := &goneCalls{}
	r.eng.Videos = calls
	r.ch.Videos[0].Title = ""
	r.serve(fakeComments(3))
	r.run(t, queue.KindComments)
	if n := r.count(t, `SELECT count(*) FROM comments`); n != 3 || calls.n != 0 {
		t.Errorf("%d comments stored of 3, asked for the video's own check %d times", n, calls.n)
	}
}
