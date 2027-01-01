package comments_test

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/comments"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/db/dbtest"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/fakeyt"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/innertube"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/metrics"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/policy"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/privacy"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/provenance"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/proxypool"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/queue"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/registry"
)

const (
	ch     = "UCfakeCOMMENTS0000000001"
	vid    = "fakeCMv1"
	erased = "UCfakeERASEDAUTHOR000001"
)

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

func author(i int) string { return fmt.Sprintf("UCfakeAUTHOR%012d", i) }

func fakeComments(n int) []fakeyt.FakeComment {
	var cs []fakeyt.FakeComment
	for i := 0; i < n; i++ {
		cs = append(cs, fakeyt.FakeComment{ID: fmt.Sprintf("fakeC%02d", i), Text: fmt.Sprintf("comment %d", i),
			Author: author(i), Ago: fmt.Sprintf("%d minutes ago", 10+i), Likes: "3"})
	}
	return cs
}

type rig struct {
	yt   *fakeyt.Server
	pool *pgxpool.Pool
	eng  *comments.Engine
	ch   fakeyt.FakeChannel
}

func (r *rig) serve(cs []fakeyt.FakeComment) {
	r.ch.Videos[0].Comments = cs
	r.ch.Videos[0].CommentsTxt = fmt.Sprint(len(cs) + replies(cs))
	r.yt.ServeChannels([]fakeyt.FakeChannel{r.ch}, 2, 2)
}

func replies(cs []fakeyt.FakeComment) int {
	n := 0
	for _, c := range cs {
		n += len(c.Replies)
	}
	return n
}

func newRig(t *testing.T) *rig {
	t.Helper()
	yt := fakeyt.New()
	t.Cleanup(yt.Close)
	px := fakeyt.NewForwardProxy("a")
	t.Cleanup(px.Close)
	ps, _ := proxypool.ParseList([]string{px.ProxyLine() + " country=IQ"})
	pp := proxypool.New(ps, proxypool.Config{MinInterval: time.Millisecond, Jitter: 1e-12, DisableBrake: true}, 1)
	pool := dbtest.New(t)
	ctx := context.Background()
	if err := registry.List(ctx, pool, nil, ch, registry.Input{Input: ch, Tier: policy.A}); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO videos (id, channel_id, kind, title, published_at, published_precision_s, relevant)
		VALUES ($1, $2, 'video', 'بغداد', now() - interval '2 hours', 0, true)`, vid, ch); err != nil {
		t.Fatal(err)
	}
	_, _ = pool.Exec(ctx, `DELETE FROM schedule`)
	k, _ := privacy.NewKeyer([]byte("test-secret-0123456789abcdef-0123456789"))
	sup := privacy.NewSuppressor(k)
	if err := sup.Add(ctx, pool, privacy.Author, erased, "erasure request", nil); err != nil {
		t.Fatal(err)
	}
	r := &rig{yt: yt, pool: pool, ch: fakeyt.FakeChannel{ID: ch, Handle: "@fakecomments", Title: "c",
		Videos: []fakeyt.FakeVideo{{ID: vid, Title: "بغداد", Views: 1, Ago: "2 hours ago", LengthSec: 60}}},
		eng: &comments.Engine{Pool: pool, Client: innertube.New(innertube.Options{Pool: pp, BaseURL: yt.URL}), Sup: sup, Log: quiet}}
	return r
}

func (r *rig) run(t *testing.T, kind string) time.Time {
	t.Helper()
	ctx, _ := provenance.With(context.Background(), provenance.Job{ID: kind + "/" + vid + "/1", Kind: kind})
	next, err := r.eng.Handlers()[kind](ctx, queue.Job{Kind: kind, EntityID: vid, ChannelID: ch})
	if err != nil {
		t.Fatal(err)
	}
	return next
}

func (r *rig) count(t *testing.T, sql string, args ...any) int {
	t.Helper()
	var n int
	if err := r.pool.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// events counts the outbox events by kind.
func (r *rig) events(t *testing.T) map[string]int {
	t.Helper()
	rows, err := r.pool.Query(context.Background(), `SELECT kind, count(*) FROM event_outbox GROUP BY 1`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var k string
		var n int
		if err := rows.Scan(&k, &n); err != nil {
			t.Fatal(err)
		}
		out[k] = n
	}
	return out
}

func sameCounts(t *testing.T, what string, got map[string]int, want map[string]int) {
	t.Helper()
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("%s: outbox events %v, want %v", what, got, want)
	}
}

func (r *rig) pagesRead(prefix string) int {
	n := 0
	for _, q := range r.yt.Requests() {
		if tok, _ := q.Body["continuation"].(string); strings.HasPrefix(tok, prefix) {
			n++
		}
	}
	return n
}

// A comment scan's next run is P1 while the video is new, P2 (a refresh)
// once it is two days old, and a backfilled video's P3 scan is P2 after
// its first run (D-052).
func TestScanPriorityFollowsTheVideosAge(t *testing.T) {
	r := newRig(t)
	r.serve(fakeComments(3))
	ctx := context.Background()
	at := func(prio int) int {
		t.Helper()
		if _, err := r.pool.Exec(ctx, `INSERT INTO schedule (kind, entity_id, channel_id, priority, due_at)
			VALUES ('comments', $1, $2, $3, now()) ON CONFLICT (kind, entity_id) DO UPDATE SET priority = $3`, vid, ch, prio); err != nil {
			t.Fatal(err)
		}
		pctx, _ := provenance.With(ctx, provenance.Job{ID: "comments/" + vid + "/1", Kind: queue.KindComments})
		if _, err := r.eng.Handlers()[queue.KindComments](pctx, queue.Job{Kind: queue.KindComments, EntityID: vid, ChannelID: ch, Priority: prio}); err != nil {
			t.Fatal(err)
		}
		return r.count(t, `SELECT priority FROM schedule WHERE kind = 'comments' AND entity_id = $1`, vid)
	}
	if p := at(queue.P1); p != queue.P1 {
		t.Errorf("a 2-hour-old video's next scan at P%d; want P1", p)
	}
	if _, err := r.pool.Exec(ctx, `UPDATE videos SET published_at = now() - interval '3 days' WHERE id = $1`, vid); err != nil {
		t.Fatal(err)
	}
	if p := at(queue.P1); p != queue.P2 {
		t.Errorf("a 3-day-old video's next scan at P%d; want P2", p)
	}
	if p := at(queue.P3); p != queue.P2 {
		t.Errorf("after a backfilled video's first scan: P%d; want P2", p)
	}
}

// Every commenter's profile picture is queued in spare time (the owner,
// D-097), once: the next read of the same comments asks for nothing.
func TestCommentersPicturesAreQueued(t *testing.T) {
	r := newRig(t)
	r.eng.Media = true
	cs := fakeComments(3)
	cs[1].Replies = []fakeyt.FakeComment{{ID: "fakeR1", Text: "reply one", Author: author(50), Ago: "5 minutes ago", Likes: "1"}}
	r.serve(cs)
	r.run(t, queue.KindComments)
	if n := r.count(t, `SELECT count(*) FROM schedule WHERE kind = 'media' AND entity_id LIKE 'author_avatar:%' AND priority = 4`); n != 4 {
		t.Fatalf("%d pictures queued; want the 3 commenters' and the reply author's, at P4", n)
	}
	if n := r.count(t, `SELECT count(*) FROM schedule WHERE kind = 'media' AND entity_id = 'author_avatar:' || $1`, author(50)); n != 1 {
		t.Error("a reply author's picture is queued too")
	}
	if _, err := r.pool.Exec(context.Background(), `INSERT INTO author_avatar_checks (author_id, avatar_key, found, checked_at)
		SELECT id, '/fakeavatar-' || id, true, now() FROM authors`); err != nil {
		t.Fatal(err)
	}
	if _, err := r.pool.Exec(context.Background(), `DELETE FROM schedule WHERE kind = 'media'`); err != nil {
		t.Fatal(err)
	}
	r.run(t, queue.KindComments)
	if n := r.count(t, `SELECT count(*) FROM schedule WHERE kind = 'media'`); n != 0 {
		t.Errorf("%d pictures queued again for the same pictures", n)
	}
}

func TestFirstReadScansEditsRepliesAndDeletions(t *testing.T) {
	r := newRig(t)
	cs := fakeComments(10)
	cs[0].Pinned, cs[0].Hearted = true, true
	cs[1].Replies = []fakeyt.FakeComment{{ID: "fakeR1", Text: "reply one", Author: ch, Ago: "5 minutes ago", Likes: "1"}}
	cs[2].Author = erased
	r.serve(cs)

	// First read: everything, except the erased author's comment.
	next := r.run(t, queue.KindComments)
	if n := r.count(t, `SELECT count(*) FROM comments WHERE parent_id = $1`, vid); n != 10 {
		t.Fatalf("stored %d comments; want 9 top-level + 1 reply", n)
	}
	if n := r.count(t, `SELECT count(*) FROM comments WHERE author_id = $1`, erased); n != 0 {
		t.Error("an erased author's comment must not be stored")
	}
	if n := r.count(t, `SELECT count(*) FROM comments WHERE id = 'fakeR1' AND thread_id = 'fakeC01' AND author_is_creator`); n != 1 {
		t.Error("the reply must name its thread, and the creator's reply is marked")
	}
	if n := r.count(t, `SELECT count(*) FROM comments WHERE id = 'fakeC00' AND pinned AND hearted`); n != 1 {
		t.Error("pinned and hearted must be kept")
	}
	if n := r.count(t, `SELECT count(*) FROM comments WHERE version = 1`); n != 10 {
		t.Error("every comment starts with version 1")
	}
	if n := r.count(t, `SELECT count(*) FROM comment_versions`); n != 0 {
		t.Error("a first text is stored once, in comments")
	}
	if n := r.count(t, `SELECT count(*) FROM authors`); n != 10 {
		t.Errorf("authors: %d", n)
	}
	if n := r.count(t, `SELECT count(*) FROM schedule WHERE kind = 'enrich' AND priority = 4`); n != 10 {
		t.Error("new commenters are queued for enrichment at P4")
	}
	if n := r.count(t, `SELECT count(*) FROM schedule WHERE kind = 'sweep'`); n != 1 {
		t.Error("the first full sweep must be scheduled")
	}
	if n := r.count(t, `SELECT count(*) FROM videos WHERE id = $1 AND comments_complete_pct > 90 AND NOT comments_partial`, vid); n != 1 {
		t.Error("completeness must be recorded")
	}
	if d := time.Until(next); d < 55*time.Minute || d > 61*time.Minute {
		t.Errorf("next scan in %v; tier A, new video: 1 hour", d)
	}
	// Every stored comment, its counts, every commenter and the video's
	// coverage go out, keyed by the video, with where they came from.
	sameCounts(t, "first read", r.events(t), map[string]int{"author": 10, "comment": 10, "comment_metrics": 10, "comment_coverage": 1})
	if n := r.count(t, `SELECT count(*) FROM event_outbox WHERE kind LIKE 'comment%' AND partition_key <> $1`, vid); n != 0 {
		t.Errorf("%d comment events not keyed by their video", n)
	}
	if n := r.count(t, `SELECT count(*) FROM event_outbox WHERE provenance->>'job_id' = 'comments/' || $1 || '/1'
		AND provenance->'operations' ? 'next' AND provenance->'exit_countries' ? 'IQ'`, vid); n != 31 {
		t.Errorf("%d of 31 events carry the job, the operation and the exit country", n)
	}

	// New comment on top, an edit on page 2, a new reply: the scan stops early.
	cs = append([]fakeyt.FakeComment{{ID: "fakeCnew", Text: "fresh", Author: author(99), Ago: "1 minute ago", Likes: "0"}}, cs...)
	cs[3].Text = "comment 2 (edited) — not stored, erased author"
	cs[4].Text = "comment 3, edited"
	cs[2].Replies = append(cs[2].Replies, fakeyt.FakeComment{ID: "fakeR2", Text: "reply two", Author: author(50), Ago: "1 minute ago"})
	before := r.pagesRead("NEWEST_" + vid + "_4")
	r.serve(cs)
	r.run(t, queue.KindComments)
	if n := r.count(t, `SELECT count(*) FROM comments WHERE id IN ('fakeCnew', 'fakeR2')`); n != 2 {
		t.Error("the new comment and the new reply must be stored")
	}
	if n := r.count(t, `SELECT count(*) FROM comments WHERE id = 'fakeC03' AND version = 2 AND text = 'comment 3, edited'`); n != 1 {
		t.Error("an edit must become version 2")
	}
	if n := r.count(t, `SELECT count(*) FROM comment_versions WHERE comment_id = 'fakeC03'`); n != 2 {
		t.Error("both versions must be kept")
	}
	if r.pagesRead("NEWEST_"+vid+"_4") != before || r.pagesRead("NEWEST_"+vid+"_5") != 0 {
		t.Error("the scan must stop after the first all-known page plus one, not read to the end")
	}
	// The new comment and reply (with their counts and commenters), the
	// edit, and the thread's grown reply count; comments seen again
	// unchanged add nothing. The counts of the coverage changed.
	sameCounts(t, "scan", r.events(t), map[string]int{"author": 12, "comment": 13, "comment_metrics": 13, "comment_coverage": 2})
	if n := r.count(t, `SELECT count(*) FROM event_outbox WHERE kind = 'comment_metrics' AND entity_id = 'fakeC01'
		AND payload->'counts'->>'reply_count' = '2'`); n != 1 {
		t.Error("the thread's new reply count must go out")
	}

	// One comment disappears: the first sweep marks it missed, the second deleted.
	gone := cs[6].ID
	r.serve(append(append([]fakeyt.FakeComment{}, cs[:6]...), cs[7:]...))
	r.run(t, queue.KindSweep)
	if n := r.count(t, `SELECT count(*) FROM comments WHERE id = $1 AND missed_sweeps = 1 AND deleted_at IS NULL`, gone); n != 1 {
		t.Error("one miss marks it missing, not deleted")
	}
	r.run(t, queue.KindSweep)
	if n := r.count(t, `SELECT count(*) FROM comments WHERE id = $1 AND deleted_at IS NOT NULL AND text <> ''`, gone); n != 1 {
		t.Error("the second miss marks it deleted, and its text is kept")
	}
	if n := r.count(t, `SELECT count(*) FROM comments WHERE deleted_at IS NOT NULL`); n != 1 {
		t.Error("only the missing comment may be marked deleted")
	}
	// The deletion goes out; the first miss and the comments read again
	// do not. Both sweeps changed the coverage: one comment fewer shown,
	// then one fewer held.
	sameCounts(t, "sweeps", r.events(t), map[string]int{"author": 12, "comment": 14, "comment_metrics": 13, "comment_coverage": 4})
	if n := r.count(t, `SELECT count(*) FROM event_outbox WHERE kind = 'comment' AND entity_id = $1 AND payload->>'deleted_at' IS NOT NULL`, gone); n != 1 {
		t.Error("the deletion event must carry deleted_at")
	}
}

// Several jobs of one channel may run at once (the owner, 25 December), and
// the same people comment on its videos: two jobs that store them at the
// same time must wait for each other, never block each other.
func TestTwoVideosWithTheSameCommentersAtOnce(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	const vid2 = "fakeCMv2"
	if _, err := r.pool.Exec(ctx, `INSERT INTO videos (id, channel_id, kind, title, published_at, published_precision_s, relevant)
		VALUES ($1, $2, 'video', 'بغداد', now() - interval '2 hours', 0, true)`, vid2, ch); err != nil {
		t.Fatal(err)
	}
	cs := fakeComments(9)
	back := slices.Clone(cs) // the same people, in the opposite order
	slices.Reverse(back)
	for i := range back {
		back[i].ID = fmt.Sprintf("fakeD%02d", i)
	}
	second := r.ch.Videos[0]
	second.ID, second.Comments, second.CommentsTxt = vid2, back, "9"
	r.ch.Videos[0].Comments, r.ch.Videos[0].CommentsTxt = cs, "9"
	r.ch.Videos = append(r.ch.Videos, second)
	r.yt.ServeChannels([]fakeyt.FakeChannel{r.ch}, 20, 20)

	// A transaction holds the commenter in the middle until both jobs wait.
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `INSERT INTO authors (id, last_seen) VALUES ($1, now())`, author(4)); err != nil {
		t.Fatal(err)
	}
	errs := make(chan error, 2)
	for _, id := range []string{vid, vid2} {
		go func() {
			jctx, _ := provenance.With(ctx, provenance.Job{ID: "comments/" + id + "/1", Kind: queue.KindComments})
			_, err := r.eng.Handlers()[queue.KindComments](jctx, queue.Job{Kind: queue.KindComments, EntityID: id, ChannelID: ch})
			errs <- err
		}()
	}
	for deadline := time.Now().Add(10 * time.Second); r.count(t, `SELECT count(*) FROM pg_stat_activity
		WHERE datname = current_database() AND wait_event_type = 'Lock'`) < 2; {
		if time.Now().After(deadline) {
			t.Fatal("the two jobs never met")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := <-errs; err != nil {
			t.Errorf("a job failed: %v", err)
		}
	}
	if n := r.count(t, `SELECT count(*) FROM authors WHERE comments_seen = 2 OR id = $1 AND comments_seen >= 2`, author(4)); n != 9 {
		t.Errorf("%d of 9 commenters counted twice", n)
	}
}

func TestCapFlagsPartial(t *testing.T) {
	r := newRig(t)
	r.eng.Cap = 4
	r.serve(fakeComments(9))
	r.run(t, queue.KindComments)
	if n := r.count(t, `SELECT count(*) FROM comments`); n > 5 || n < 4 {
		t.Errorf("stored %d; the cap is 4 (a page may finish)", n)
	}
	if n := r.count(t, `SELECT count(*) FROM videos WHERE comments_partial`); n != 1 {
		t.Error("a capped video is flagged partial")
	}
}

// An account erased under D-098 that comments again: the comment is kept,
// as written, under the account's replacement, without its name, picture
// or badges, and nothing about the account is stored or queued.
func TestErasedAccountsCommentIsKeptUnderItsReplacement(t *testing.T) {
	r := newRig(t)
	r.eng.Media = true
	const gone, rep = "UCfakeERASEDACCOUNT00001", "erased:fakeC0mm3nt5"
	if _, err := r.eng.Sup.AddAccount(context.Background(), r.pool, gone, rep, nil); err != nil {
		t.Fatal(err)
	}
	cs := fakeComments(2)
	cs[1].Author = gone
	cs[1].Replies = []fakeyt.FakeComment{{ID: "fakeR9", Text: "a reply to the erased account", Author: author(7), Ago: "1 minute ago", Likes: "0"}}
	r.serve(cs)
	r.run(t, queue.KindComments)
	if n := r.count(t, `SELECT count(*) FROM comments WHERE id = 'fakeC01' AND author_id = $1 AND text = 'comment 1'
		AND author_handle IS NULL AND author_name IS NULL AND author_avatar_url IS NULL AND author_badges IS NULL`, rep); n != 1 {
		t.Fatal("the erased account's comment must be stored under its replacement, without its name or picture")
	}
	if n := r.count(t, `SELECT count(*) FROM comments WHERE id = 'fakeR9' AND thread_id = 'fakeC01'`); n != 1 {
		t.Error("the replies to it are kept")
	}
	if n := r.count(t, `SELECT count(*) FROM event_outbox WHERE kind = 'comment' AND entity_id = 'fakeC01' AND payload->>'author_id' = $1`, rep); n != 1 {
		t.Error("its event carries the replacement")
	}
	for _, sql := range []string{
		`SELECT count(*) FROM comments WHERE author_id = $1`,
		`SELECT count(*) FROM authors WHERE id IN ($1, $2)`,
		`SELECT count(*) FROM author_badges WHERE author_id IN ($1, $2)`,
		`SELECT count(*) FROM schedule WHERE entity_id IN ($1, $2, 'author_avatar:' || $1, 'author_avatar:' || $2)`,
		`SELECT count(*) FROM event_outbox WHERE strpos(payload::text, $1) > 0 OR entity_id IN ($1, $2)`,
	} {
		if n := r.count(t, sql+` AND $2 <> ''`, gone, rep); n != 0 {
			t.Errorf("%s: %d, want nothing stored about the erased account", sql, n)
		}
	}
	if n := r.count(t, `SELECT count(*) FROM comments WHERE author_id = $1`, author(0)); n != 1 {
		t.Error("other commenters are stored as before")
	}
}

func (r *rig) hot(t *testing.T) {
	t.Helper()
	if res, err := registry.Hot(context.Background(), r.pool, ch, 1); err != nil || res != registry.HotSet {
		t.Fatalf("%q (%v)", res, err)
	}
}

// Comments on a client's channel's videos: every 45 minutes under 2 days
// old, every 3 hours until day 3 (both at P1), then as in tier A.
func TestHotChannelsCommentsAreReadMoreOften(t *testing.T) {
	r := newRig(t)
	r.hot(t)
	r.serve(fakeComments(3))
	for _, c := range []struct {
		age  string
		next time.Duration
		prio int
	}{{"2 hours", 45 * time.Minute, queue.P1}, {"50 hours", 3 * time.Hour, queue.P1}, {"4 days", 6 * time.Hour, queue.P2}} {
		if _, err := r.pool.Exec(context.Background(), `UPDATE videos SET published_at = now() - $2::text::interval WHERE id = $1`, vid, c.age); err != nil {
			t.Fatal(err)
		}
		if _, err := r.pool.Exec(context.Background(), `INSERT INTO schedule (kind, entity_id, channel_id, priority, due_at) VALUES ('comments', $1, $2, 0, now())
			ON CONFLICT (kind, entity_id) DO UPDATE SET priority = 0`, vid, ch); err != nil {
			t.Fatal(err)
		}
		d := time.Until(r.run(t, queue.KindComments))
		if d < c.next-time.Minute || d > c.next {
			t.Errorf("a video %s old: next scan in %v, want %v", c.age, d, c.next)
		}
		if p := r.count(t, `SELECT priority FROM schedule WHERE kind = 'comments' AND entity_id = $1`, vid); p != c.prio {
			t.Errorf("a video %s old: P%d, want P%d", c.age, p, c.prio)
		}
	}
}

// With SkipByCount, a scan of a client's channel's video stops after one
// page while YouTube's count is unchanged, for at most 4 hours, and never on
// a rounded count. How far the count can be trusted is measured either way.
func TestUnchangedCommentCountSkipsTheScan(t *testing.T) {
	r := newRig(t)
	reg := metrics.New()
	clock := time.Now()
	r.eng.Metrics, r.eng.SkipByCount, r.eng.Now = reg, true, func() time.Time { return clock }
	scan := func() int {
		t.Helper()
		before := len(r.yt.Requests())
		r.run(t, queue.KindComments)
		return len(r.yt.Requests()) - before
	}
	metric := func(line string) {
		t.Helper()
		var b strings.Builder
		if _, err := reg.WriteTo(&b); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(b.String(), line+"\n") {
			t.Errorf("no %q in the metrics:\n%s", line, b.String())
		}
		if strings.Contains(b.String(), ch) || strings.Contains(b.String(), vid) {
			t.Error("the metrics must not name a channel or a video")
		}
	}
	cs := fakeComments(5)
	r.serve(cs)
	scan() // the first full read
	if n := scan(); n < 2 {
		t.Errorf("%d request: only a client's channel's scans are skipped", n)
	}
	metric(`yt_comment_count_checks_total{count="same",new="no"} 1`)
	r.hot(t)
	if n := scan(); n != 1 {
		t.Errorf("%d requests while the count is unchanged; want 1", n)
	}
	metric(`yt_comment_scans_skipped_total 1`)

	// The count grew: read, and the new comment stored.
	cs = append([]fakeyt.FakeComment{{ID: "fakeCnew1", Text: "new", Author: author(90), Ago: "1 minute ago"}}, cs...)
	r.serve(cs)
	if n := scan(); n < 2 || r.count(t, `SELECT count(*) FROM comments WHERE id = 'fakeCnew1'`) != 1 {
		t.Errorf("%d requests; a changed count means a full scan and the new comment", n)
	}
	metric(`yt_comment_count_checks_total{count="changed",new="yes"} 1`)

	// YouTube's count lags behind a new comment: found by the full scan that
	// comes after 4 hours, and measured.
	cs = append([]fakeyt.FakeComment{{ID: "fakeCnew2", Text: "newer", Author: author(91), Ago: "1 minute ago"}}, cs...)
	r.ch.Videos[0].Comments = cs
	r.yt.ServeChannels([]fakeyt.FakeChannel{r.ch}, 2, 2)
	clock = clock.Add(3 * time.Hour)
	if n := scan(); n != 1 {
		t.Errorf("%d requests 3 hours later; want 1", n)
	}
	clock = clock.Add(2 * time.Hour)
	if n := scan(); n < 2 || r.count(t, `SELECT count(*) FROM comments WHERE id = 'fakeCnew2'`) != 1 {
		t.Errorf("%d requests 5 hours later; want a full scan and the comment", n)
	}
	metric(`yt_comment_count_checks_total{count="same",new="yes"} 1`)

	// A rounded count says nothing.
	r.ch.Videos[0].CommentsTxt = "1.2K"
	r.yt.ServeChannels([]fakeyt.FakeChannel{r.ch}, 2, 2)
	scan()
	if n := scan(); n < 2 || r.count(t, `SELECT count(*) FROM comment_counts`) != 0 {
		t.Errorf("%d requests on a rounded count; want a full scan each time", n)
	}

	// From its third day on a video is never skipped, though its count is
	// kept like any other's.
	r.serve(cs)
	scan()
	if _, err := r.pool.Exec(context.Background(), `UPDATE videos SET published_at = $2 WHERE id = $1`, vid, clock.Add(-73*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if n := scan(); n < 2 || r.count(t, `SELECT count(*) FROM comment_counts`) != 1 {
		t.Errorf("%d request for a video over 3 days old; want a full scan", n)
	}
	if _, err := r.pool.Exec(context.Background(), `UPDATE videos SET published_at = $2 WHERE id = $1`, vid, clock.Add(-2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if n := scan(); n != 1 {
		t.Errorf("%d requests for the same video when it is new; want 1", n)
	}

	// Off (the default): never skipped.
	r.eng.SkipByCount = false
	if n := scan(); n < 2 {
		t.Errorf("%d request with skipping off", n)
	}
}

// Comments on a client's channel's community posts follow the videos'
// intervals; on any other channel's they keep their tier's.
func TestHotChannelsPostCommentsAreReadMoreOften(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	const post = "UgkxFAKEHOTPOST"
	next := func(age string) time.Duration {
		t.Helper()
		if _, err := r.pool.Exec(ctx, `INSERT INTO posts (id, channel_id, published_at) VALUES ($1, $2, now() - $3::text::interval)
			ON CONFLICT (id) DO UPDATE SET published_at = EXCLUDED.published_at`, post, ch, age); err != nil {
			t.Fatal(err)
		}
		at, err := r.eng.Handlers()[queue.KindPostComments](ctx, queue.Job{Kind: queue.KindPostComments, EntityID: post, ChannelID: ch})
		if err != nil {
			t.Fatal(err)
		}
		return time.Until(at).Round(time.Minute)
	}
	if d := next("2 hours"); d != time.Hour {
		t.Errorf("tier A, a new post: next scan in %v, want 1 hour", d)
	}
	r.hot(t)
	for age, want := range map[string]time.Duration{"2 hours": 45 * time.Minute, "50 hours": 3 * time.Hour, "4 days": 6 * time.Hour} {
		if d := next(age); d != want {
			t.Errorf("a post %s old: next scan in %v, want %v", age, d, want)
		}
	}
}
