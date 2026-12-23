package comments_test

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/abdullah95k/securebrand-contracts/conformance"
	contentv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/content/v1"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/comments"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/contract"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/fakeyt"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/outbox"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/queue"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/ytevents"
)

// posts returns every content.post.v1 event of a video that carries
// coverage, newest last: by version, as the store orders them.
func (r *rig) posts(t *testing.T, videoID string) []*contentv1.Post {
	t.Helper()
	rows, err := outbox.Unsent(context.Background(), r.pool, 0, 10000)
	if err != nil {
		t.Fatal(err)
	}
	m := &contract.Mapper{Options: conformance.Options{Production: true}}
	var out []*contentv1.Post
	for _, row := range rows {
		if row.EntityID != videoID || row.Kind != outbox.KindVideo && row.Kind != outbox.KindCommentCoverage {
			continue
		}
		msgs, err := m.Map(row)
		if err != nil {
			t.Fatalf("%s: %v", row.Kind, err)
		}
		for _, msg := range msgs {
			if p, ok := msg.Msg.(*contentv1.Post); ok && p.GetCoverage() != nil {
				out = append(out, p)
			}
		}
		if row.Kind == outbox.KindCommentCoverage {
			if y, err := (ytevents.Mapper{Strict: true}).Map(row); y != nil || err != nil {
				t.Errorf("coverage has no yt.* event: %v, %v", y, err)
			}
		}
	}
	slices.SortStableFunc(out, func(a, b *contentv1.Post) int {
		return int(a.GetEnvelope().GetVersion() - b.GetEnvelope().GetVersion())
	})
	return out
}

func (r *rig) newest(t *testing.T, videoID string) *contentv1.Post {
	t.Helper()
	ps := r.posts(t, videoID)
	if len(ps) == 0 {
		t.Fatal("no event carries coverage")
	}
	return ps[len(ps)-1]
}

// video adds the video's own event, as the writer does after a page read.
func (r *rig) video(t *testing.T, at time.Time, ids ...string) {
	t.Helper()
	if _, err := outbox.New(context.Background(), at).Content(context.Background(), r.pool, outbox.Videos, ids...); err != nil {
		t.Fatal(err)
	}
}

func wantCoverage(t *testing.T, what string, p *contentv1.Post, state contentv1.CommentsState, collected, reported int64, at time.Time) {
	t.Helper()
	c := p.GetCoverage()
	if c.GetCommentsState() != state || c.CommentsCollected == nil || c.GetCommentsCollected() != collected ||
		c.CommentsReported == nil || c.GetCommentsReported() != reported || c.Completeness == nil {
		t.Errorf("%s: coverage %v; want %v, %d of %d", what, c, state, collected, reported)
	}
	if s := c.GetSyncedAt(); s.GetAt() == nil || !s.GetAt().AsTime().Equal(at) || s.GetPrecision() != contentv1.TimePrecision_TIME_PRECISION_EXACT {
		t.Errorf("%s: synced at %v, want %v", what, s, at)
	}
}

// The fault of 22 December: a video's comments are read and nothing else
// about it changes, so its own event isn't sent again, and the store kept
// "not read". The newest coverage must say what the last reading did.
func TestCoverageGoesOutAfterAReading(t *testing.T) {
	r := newRig(t)
	clock := time.Now().Truncate(time.Microsecond).UTC()
	r.eng.Now = func() time.Time { return clock }
	r.video(t, clock.Add(-time.Minute), vid)
	if c := r.newest(t, vid).GetCoverage(); c.GetCommentsState() != contentv1.CommentsState_COMMENTS_STATE_NOT_READ || c.SyncedAt != nil || c.CommentsCollected != nil {
		t.Fatalf("before any reading: %v", c)
	}
	coverage := func() int { return r.events(t)[outbox.KindCommentCoverage] }

	cs := fakeComments(10)
	r.serve(cs)
	r.run(t, queue.KindComments)
	p := r.newest(t, vid)
	wantCoverage(t, "first reading", p, contentv1.CommentsState_COMMENTS_STATE_COMPLETE, 10, 10, clock)
	if n := r.events(t)[outbox.KindVideo]; n != 1 || coverage() != 1 {
		t.Errorf("%d video events and %d coverage events, want 1 and 1", n, coverage())
	}
	// It carries the coverage and nothing else.
	only := &contentv1.Post{Envelope: p.GetEnvelope(), AccountId: "yt:account:" + ch, Coverage: p.GetCoverage()}
	if !p.GetEnvelope().GetPartial() || p.GetEnvelope().GetId() != "yt:post:"+vid || p.String() != only.String() {
		t.Errorf("want a partial event with the coverage alone: %v", p)
	}

	// Only the time moved: kept, sent once an hour has passed.
	first := clock
	clock = first.Add(59 * time.Minute)
	r.run(t, queue.KindComments)
	if n := coverage(); n != 1 {
		t.Errorf("%d coverage events 59 minutes later with nothing new, want 1", n)
	}
	if n := r.count(t, `SELECT count(*) FROM comment_reads WHERE video_id = $1 AND read_at = $2`, vid, clock); n != 1 {
		t.Error("the reading's time must be kept")
	}
	// An event of the video's own carries that reading, not the older one.
	r.video(t, clock, vid)
	if _, err := r.pool.Exec(context.Background(), `UPDATE videos SET title = 'بغداد اليوم' WHERE id = $1`, vid); err != nil {
		t.Fatal(err)
	}
	clock = clock.Add(time.Second)
	r.video(t, clock, vid)
	if p := r.newest(t, vid); p.GetEnvelope().GetPartial() {
		t.Error("the new title's event must be the newest")
	} else {
		wantCoverage(t, "the video's own event", p, contentv1.CommentsState_COMMENTS_STATE_COMPLETE, 10, 10, first.Add(59*time.Minute))
	}
	clock = first.Add(time.Hour)
	r.run(t, queue.KindComments)
	if n := coverage(); n != 2 {
		t.Errorf("%d coverage events an hour later, want 2", n)
	}
	wantCoverage(t, "an hour later", r.newest(t, vid), contentv1.CommentsState_COMMENTS_STATE_COMPLETE, 10, 10, clock)

	// A count changed: at once.
	clock = clock.Add(time.Minute)
	r.serve(append([]fakeyt.FakeComment{{ID: "fakeCnew", Text: "fresh", Author: author(99), Ago: "1 minute ago"}}, cs...))
	r.run(t, queue.KindComments)
	wantCoverage(t, "a new comment", r.newest(t, vid), contentv1.CommentsState_COMMENTS_STATE_COMPLETE, 11, 11, clock)
	// The state changed: at once.
	clock = clock.Add(time.Minute)
	r.eng.Cap = 4
	r.run(t, queue.KindSweep)
	p = r.newest(t, vid)
	wantCoverage(t, "stopped at the cap", p, contentv1.CommentsState_COMMENTS_STATE_PARTIAL, 11, 11, clock)
	if p.GetCoverage().GetReason() != "cap" {
		t.Errorf("reason %q, want cap", p.GetCoverage().GetReason())
	}
	if n := coverage(); n != 4 {
		t.Errorf("%d coverage events, want 4", n)
	}
}

// A video's own event and a reading of its comments at the same time: the
// reading waits for the video's row, and takes its time after. So the event
// that carries the older coverage always has the earlier time.
func TestCoverageIsNeverOlderThanTheVideosEvent(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	r.serve(fakeComments(3))
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `UPDATE videos SET title = 'جديد' WHERE id = $1`, vid); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := r.eng.Handlers()[queue.KindComments](ctx, queue.Job{Kind: queue.KindComments, EntityID: vid, ChannelID: ch})
		done <- err
	}()
	for i := 0; r.count(t, `SELECT count(*) FROM pg_locks l JOIN pg_stat_activity a USING (pid) WHERE NOT l.granted AND a.datname = current_database()`) == 0; i++ {
		if i > 200 {
			t.Fatal("the reading never waited for the video's row")
		}
		select {
		case err := <-done:
			t.Fatalf("the reading didn't wait for the video's row (%v)", err)
		case <-time.After(25 * time.Millisecond):
		}
	}
	if _, err := outbox.New(ctx, time.Now()).Content(ctx, tx, outbox.Videos, vid); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	ps := r.posts(t, vid)
	if len(ps) != 2 || ps[0].GetEnvelope().GetPartial() || !ps[1].GetEnvelope().GetPartial() ||
		ps[0].GetCoverage().GetCommentsState() != contentv1.CommentsState_COMMENTS_STATE_NOT_READ ||
		ps[1].GetCoverage().GetCommentsState() != contentv1.CommentsState_COMMENTS_STATE_COMPLETE {
		t.Errorf("want the video's event, then the reading's: %v", ps)
	}
}

// Videos read before readings were kept: their coverage goes out once,
// spread over several runs, and then never again.
func TestCatchUpSendsEarlierReadingsOnce(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := r.pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	seen := time.Date(2026, 11, 14, 18, 30, 0, 0, time.UTC)
	add := func(id string, pct any) {
		exec(`INSERT INTO videos (id, channel_id, kind, title, published_at, published_precision_s, relevant, comments_min, comments_complete_pct)
			VALUES ($1, $2, 'video', 't', '2026-11-01', 0, true, 4, $3)`, id, ch, pct)
	}
	for i := range 5 {
		id := fmt.Sprintf("fakeOld%d", i)
		add(id, 50)
		r.video(t, seen.Add(time.Hour), id)
		for n := range 3 { // the last one deleted
			exec(`INSERT INTO comments (id, parent_kind, parent_id, channel_id, text, text_hash, first_seen, last_seen, deleted_at)
				VALUES ($1, 'video', $2, $3, 'x', '\x00', '2026-11-02', $4, CASE WHEN $5 THEN $4::timestamptz END)`,
				fmt.Sprintf("%s.c%d", id, n), id, ch, seen.Add(-time.Duration(n)*time.Hour), n == 2)
		}
	}
	add("fakeOldEmpty", 100) // read; no comments
	add("fakeOldUnread", nil)
	add("fakeOldNew", 100) // read since
	exec(`INSERT INTO comment_reads (video_id, read_at, collected, reported) VALUES ('fakeOldNew', now(), 4, 4)`)

	total, runs := 0, 0
	for ; runs < 10; runs++ {
		n, err := comments.CatchUp(ctx, r.pool, 2)
		if err != nil {
			t.Fatal(err)
		}
		if n > 2 {
			t.Fatalf("%d in one run, want at most 2", n)
		}
		total += n
		if r.count(t, `SELECT count(*) FROM settings WHERE key = 'comment_coverage_catchup' AND value->>'done' = 'true'`) == 1 {
			break
		}
	}
	if total != 6 || runs == 10 || r.events(t)[outbox.KindCommentCoverage] != 6 {
		t.Errorf("%d videos in %d runs, %d events; want 6 of each and an end", total, runs, r.events(t)[outbox.KindCommentCoverage])
	}
	for i := range 5 {
		wantCoverage(t, "read before", r.newest(t, fmt.Sprintf("fakeOld%d", i)), contentv1.CommentsState_COMMENTS_STATE_COMPLETE, 2, 4, seen)
	}
	if c := r.newest(t, "fakeOldEmpty").GetCoverage(); c.GetCommentsState() != contentv1.CommentsState_COMMENTS_STATE_COMPLETE || c.SyncedAt != nil || c.GetCommentsCollected() != 0 {
		t.Errorf("read, nothing found, time unknown: %v", c)
	}
	// Finished: looked for never again.
	add("fakeOldLate", 100)
	if n, err := comments.CatchUp(ctx, r.pool, 100); n != 0 || err != nil {
		t.Errorf("after the end: %d, %v", n, err)
	}
	// The next reading goes out as any other.
	r.serve(fakeComments(2))
	r.run(t, queue.KindComments)
	if n := r.events(t)[outbox.KindCommentCoverage]; n != 7 {
		t.Errorf("%d coverage events, want 7", n)
	}
}
