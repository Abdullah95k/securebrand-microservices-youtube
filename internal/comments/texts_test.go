package comments_test

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/comments"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/db"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/fakeyt"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/metrics"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/queue"
)

// versions are comment id's rows in comment_versions: "1 text", with "*"
// when YouTube marked it edited.
func (r *rig) versions(t *testing.T, id string) []string {
	t.Helper()
	rows, err := r.pool.Query(context.Background(), `SELECT version || CASE WHEN edited THEN '* ' ELSE ' ' END || text
		FROM comment_versions WHERE comment_id = $1 ORDER BY version, seen_at`, id)
	if err != nil {
		t.Fatal(err)
	}
	out, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func (r *rig) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := r.pool.Exec(context.Background(), sql, args...); err != nil {
		t.Fatal(err)
	}
}

// A comment's first text is stored once, in comments, until the comment
// changes: then the first and every later text are in comment_versions.
func TestFirstTextIsStoredOnce(t *testing.T) {
	r := newRig(t)
	reg := metrics.New()
	r.eng.Metrics = reg
	cs := fakeComments(5)
	r.serve(cs)
	r.run(t, queue.KindComments)
	r.run(t, queue.KindComments)
	if n := r.count(t, `SELECT count(*) FROM comment_versions`); n != 0 {
		t.Errorf("%d rows for comments that never changed, want none", n)
	}

	cs[1].Text, cs[1].Ago = "a second text", "20 minutes ago (edited)"
	cs[2].Ago = "20 minutes ago (edited)" // the mark alone
	r.serve(cs)
	r.run(t, queue.KindComments)
	cs[1].Text = "a third text"
	r.serve(cs)
	r.run(t, queue.KindComments)
	for id, want := range map[string][]string{
		"fakeC00": nil,
		"fakeC01": {"1 comment 1", "2* a second text", "3* a third text"},
		"fakeC02": {"1 comment 2"}, // that it wasn't marked at first
	} {
		if got := r.versions(t, id); !slices.Equal(got, want) {
			t.Errorf("%s: %q, want %q", id, got, want)
		}
	}
	if n := r.count(t, `SELECT count(*) FROM comment_versions v JOIN comments c ON c.id = v.comment_id WHERE v.version = 1 AND v.seen_at = c.first_seen`); n != 2 {
		t.Errorf("%d first texts carry the time they were first seen, want 2", n)
	}

	// Only what changed, or the first numbers, went out as counts.
	r.exec(t, `UPDATE outbox_state SET metrics_at = now() - interval '25 hours' WHERE kind = 'comment' AND entity_id IN ('fakeC03', 'fakeC04')`)
	cs[3].Likes = "9"
	r.serve(cs)
	r.run(t, queue.KindSweep)
	var b strings.Builder
	if _, err := reg.WriteTo(&b); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`{why="first"} 5`, `{why="changed"} 1`, `{why="repeated"} 1`} {
		if !strings.Contains(b.String(), "yt_outbox_comment_counts_total"+want+"\n") {
			t.Errorf("want yt_outbox_comment_counts_total%s in\n%s", want, b.String())
		}
	}
}

// A comment first seen in a month that the archive has taken since: its
// first text is kept with the time of the change.
func TestFirstTextOfAnArchivedMonth(t *testing.T) {
	r := newRig(t)
	cs := fakeComments(2)
	r.serve(cs)
	r.run(t, queue.KindComments)
	r.exec(t, `UPDATE comments SET first_seen = now() - interval '13 months' WHERE id = 'fakeC01'`)
	cs[1].Text = "changed"
	r.serve(cs)
	r.run(t, queue.KindComments)
	if got := r.versions(t, "fakeC01"); !slices.Equal(got, []string{"1 comment 1", "2 changed"}) {
		t.Errorf("versions %q", got)
	}
	if n := r.count(t, `SELECT count(*) FROM comment_versions WHERE seen_at > now() - interval '1 hour'`); n != 2 {
		t.Errorf("%d of 2 texts carry the time of the change", n)
	}
}

// oldCopies stores first texts twice, as yts did until January 2027.
func (r *rig) oldCopies(t *testing.T) {
	t.Helper()
	r.exec(t, `INSERT INTO comment_versions (comment_id, version, seen_at, text, edited)
		SELECT id, 1, first_seen, text, edited FROM comments WHERE version = 1 ON CONFLICT DO NOTHING`)
}

// removeAll runs RemoveFirstTexts as the scheduler does, until it is done.
func (r *rig) removeAll(t *testing.T, limit int64) (removed int64) {
	t.Helper()
	for range 200 {
		n, done, err := comments.RemoveFirstTexts(context.Background(), r.pool, limit)
		if err != nil {
			t.Fatal(err)
		}
		removed += n
		if done {
			return removed
		}
	}
	t.Fatal("no end after 200 runs")
	return 0
}

// The old copies go, and only those: a row stays when comments doesn't say
// the same. A comment that changes later still has its first text.
func TestRemoveFirstTexts(t *testing.T) {
	r := newRig(t)
	cs := fakeComments(20)
	r.serve(cs)
	r.run(t, queue.KindComments)
	r.oldCopies(t)
	cs[3].Text = "changed"
	r.serve(cs)
	r.run(t, queue.KindComments) // as before: version 1 there already, and version 2
	r.exec(t, `UPDATE comment_versions SET text = 'another' WHERE comment_id = 'fakeC05'`)
	r.exec(t, `UPDATE comment_versions SET edited = true WHERE comment_id = 'fakeC06'`)
	r.exec(t, `UPDATE comment_versions SET seen_at = seen_at + interval '1 second' WHERE comment_id = 'fakeC07'`)
	r.exec(t, `INSERT INTO comment_versions (comment_id, version, seen_at, text) VALUES ('fakeCgone', 1, now(), 'its comment is not there')`)

	if n := r.removeAll(t, 100); n != 16 {
		t.Errorf("%d removed, want 16 of the 20 (one changed, three differ)", n)
	}
	rows, err := r.pool.Query(context.Background(), `SELECT comment_id || ' ' || version FROM comment_versions ORDER BY 1`)
	if err != nil {
		t.Fatal(err)
	}
	left, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"fakeC03 1", "fakeC03 2", "fakeC05 1", "fakeC06 1", "fakeC07 1", "fakeCgone 1"}; !slices.Equal(left, want) {
		t.Errorf("left: %q, want %q", left, want)
	}

	cs[9].Text = "changed after its copy went"
	r.serve(cs)
	r.run(t, queue.KindSweep)
	if got := r.versions(t, "fakeC09"); !slices.Equal(got, []string{"1 comment 9", "2 changed after its copy went"}) {
		t.Errorf("a later change: %q", got)
	}
	// Done: never again.
	r.oldCopies(t)
	if n := r.removeAll(t, 100); n != 0 {
		t.Errorf("%d removed after the end", n)
	}
}

// A table of many pages in several months: every run looks at no more pages
// than it may, and goes on where the last one stopped.
func TestRemoveFirstTextsGoesPageByPage(t *testing.T) {
	r := newRig(t)
	const all = 3000
	r.exec(t, `INSERT INTO comments (id, parent_kind, parent_id, channel_id, text, text_hash, first_seen, last_seen)
		SELECT 'fakeP' || i, 'video', $1, $2, repeat('word ', 40) || i, '\x00', now() - (i % 3) * interval '40 days', now() FROM generate_series(1, $3::int) i`, vid, ch, all)
	now := time.Now()
	for m := -4; m < 0; m++ {
		if err := db.EnsureMonth(context.Background(), r.pool, "comment_versions", time.Date(now.Year(), now.Month()+time.Month(m), 1, 0, 0, 0, 0, time.UTC)); err != nil {
			t.Fatal(err)
		}
	}
	r.oldCopies(t)
	r.exec(t, `UPDATE comment_versions SET text = 'another' WHERE comment_id LIKE 'fakeP%7'`)
	const other = all / 10
	pages := r.count(t, `SELECT sum(pg_relation_size(inhrelid) / 8192) FROM pg_inherits WHERE inhparent = 'comment_versions'::regclass`)
	parts := r.count(t, `SELECT count(DISTINCT tableoid) FROM comment_versions`)
	if pages < 60 || parts < 3 {
		t.Fatalf("%d pages in %d partitions are too few for this test", pages, parts)
	}
	n, done, err := comments.RemoveFirstTexts(context.Background(), r.pool, 2)
	if err != nil || done || n == 0 || n > 2*45 {
		t.Fatalf("a run of 2 pages: removed %d, done %v, %v", n, done, err)
	}
	// Two passes, the second removes none.
	runs := 1
	for ; !done && runs < 1000; runs++ {
		var more int64
		if more, done, err = comments.RemoveFirstTexts(context.Background(), r.pool, 7); err != nil {
			t.Fatal(err)
		}
		n += more
	}
	if n != all-other {
		t.Errorf("%d removed, want %d", n, all-other)
	}
	if left := r.count(t, `SELECT count(*) FROM comment_versions WHERE text = 'another'`); left != other {
		t.Errorf("%d that differ are left, want %d", left, other)
	}
	if want := 2 * pages / 7; runs < want || runs > want+2 {
		t.Errorf("%d runs of 7 pages for %d pages twice, want about %d", runs, pages, want)
	}
}

// A comment that a job is changing at that moment: its copy stays, and it
// keeps its first text. Neither waits for the other.
func TestRemoveFirstTextsWhileOneChanges(t *testing.T) {
	r := newRig(t)
	r.serve(fakeComments(4))
	r.run(t, queue.KindComments)
	r.oldCopies(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	// As a job does it.
	if _, err := tx.Exec(ctx, comments.KeepFirstText, "fakeC02", time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `UPDATE comments SET text = 'changed', version = 2 WHERE id = 'fakeC02'`); err != nil {
		t.Fatal(err)
	}
	if n, _, err := comments.RemoveFirstTexts(ctx, r.pool, 1); err != nil || n != 3 {
		t.Fatalf("removed %d, %v; want the 3 others", n, err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	r.removeAll(t, 100)
	if got := r.versions(t, "fakeC02"); !slices.Equal(got, []string{"1 comment 2"}) {
		t.Errorf("its first text: %q", got)
	}
}

// The other way round: the removal holds the comment, and the job that
// changes it waits, then finds the copy gone and keeps the text itself.
func TestChangeWaitsForTheRemoval(t *testing.T) {
	r := newRig(t)
	cs := fakeComments(4)
	r.serve(cs)
	r.run(t, queue.KindComments)
	r.oldCopies(t)
	ctx := context.Background()
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `DELETE FROM comment_versions WHERE comment_id = 'fakeC01'`); err != nil {
		t.Fatal(err)
	}
	cs[1].Text = "changed"
	r.serve(cs)
	ended := make(chan error, 1)
	go func() {
		_, err := r.eng.Handlers()[queue.KindComments](ctx, queue.Job{Kind: queue.KindComments, EntityID: vid, ChannelID: ch})
		ended <- err
	}()
	select {
	case err := <-ended:
		t.Fatalf("the job didn't wait: %v", err)
	case <-time.After(700 * time.Millisecond):
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-ended:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the job still waits")
	}
	if got := r.versions(t, "fakeC01"); !slices.Equal(got, []string{"1 comment 1", "2 changed"}) {
		t.Errorf("versions: %q", fmt.Sprint(got))
	}
}

// With LeaveOutFirstCounts a new comment goes out once: its first likes and
// replies with the comment alone. A change goes out as counts.
func TestLeaveOutFirstCounts(t *testing.T) {
	r := newRig(t)
	reg := metrics.New()
	r.eng.Metrics, r.eng.LeaveOutFirstCounts = reg, true
	cs := fakeComments(5)
	cs[0].Replies = []fakeyt.FakeComment{{ID: "fakeLOreply", Text: "a reply", Author: author(40), Ago: "5 minutes ago"}}
	r.serve(cs)
	r.run(t, queue.KindComments)
	sameCounts(t, "first read", r.events(t), map[string]int{"author": 6, "comment": 6, "comment_coverage": 1})
	cs[2].Likes = "8"
	r.serve(cs)
	r.run(t, queue.KindSweep)
	if n := r.count(t, `SELECT count(*) FROM event_outbox WHERE kind = 'comment_metrics' AND entity_id = 'fakeC02' AND payload->'counts'->>'likes_min' = '8'`); n != 1 || r.events(t)["comment_metrics"] != 1 {
		t.Errorf("%d events for the change, %d counts events in all; want 1 and 1", n, r.events(t)["comment_metrics"])
	}
	var b strings.Builder
	if _, err := reg.WriteTo(&b); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`{why="left_out"} 6`, `{why="changed"} 1`} {
		if !strings.Contains(b.String(), "yt_outbox_comment_counts_total"+want+"\n") {
			t.Errorf("want yt_outbox_comment_counts_total%s in\n%s", want, b.String())
		}
	}
	if strings.Contains(b.String(), `yt_outbox_comment_counts_total{why="first"}`) {
		t.Error("no first counts were sent, so none may be counted as sent")
	}
}
