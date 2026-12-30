package comments_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/fakeyt"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/queue"
)

const day = 24 * time.Hour

// oldComments are n comments, the first with two replies.
func oldComments(n int) []fakeyt.FakeComment {
	cs := fakeComments(n)
	cs[0].Replies = []fakeyt.FakeComment{
		{ID: "fakeC00.r1", Text: "reply one", Author: author(1), Ago: "5 minutes ago"},
		{ID: "fakeC00.r2", Text: "reply two", Author: author(2), Ago: "4 minutes ago"}}
	return cs
}

// state is how much of the video's comments yts holds, whether it is marked
// partial, and which full re-read waits: priority and days from the upload.
func (f *firsts) state() string {
	f.t.Helper()
	var s string
	if err := f.pool.QueryRow(context.Background(), `SELECT (SELECT count(*) FILTER (WHERE thread_id IS NULL) || ' comments ' || count(*) FILTER (WHERE thread_id IS NOT NULL)
			|| ' replies' FROM comments) || CASE WHEN v.comments_partial THEN ', partial' ELSE '' END
			|| COALESCE((SELECT ', P' || s.priority || ' at ' || round(EXTRACT(EPOCH FROM s.due_at - v.published_at) / 86400) || ' days' FROM schedule s WHERE s.kind = 'sweep'), '')
		FROM videos v WHERE v.id = $1`, vid).Scan(&s); err != nil {
		f.t.Fatal(err)
	}
	return s
}

func (f *firsts) wantState(what, want string) {
	f.t.Helper()
	if got := f.state(); got != want {
		f.t.Errorf("%s: %q; want %q", what, got, want)
	}
}

// The first read of an older video takes the newest comments and no replies.
// A full re-read brings the rest later, in spare time, and until then the
// video is marked partial.
func TestAnOlderVideosFirstReadLeavesTheRestForLater(t *testing.T) {
	f := newFirsts(t, 40*day)
	f.eng.FirstComments = 3
	f.show(oldComments(7), "9")
	// The page, the section, and two pages of two comments.
	f.want("first check", f.first(queue.KindComments), 4)
	f.wantState("first check", "4 comments 0 replies, partial, P4 at 30 days")
	if n := f.count(t, `SELECT comments_complete_pct::int FROM videos`); n != 44 {
		t.Errorf("%d%% complete; want 44", n)
	}

	// A later check reads what is new, and leaves the rest alone.
	f.again(queue.KindComments)
	f.wantState("later check", "4 comments 0 replies, partial, P4 at 30 days")

	// The page, the section, four pages and the replies.
	f.want("full re-read", f.again(queue.KindSweep), 7)
	if _, err := f.pool.Exec(context.Background(), `DELETE FROM schedule`); err != nil {
		t.Fatal(err)
	}
	f.wantState("full re-read", "7 comments 2 replies")
	if n := f.count(t, `SELECT comments_complete_pct::int FROM videos`); n != 100 {
		t.Errorf("%d%% complete; want 100", n)
	}
}

// What a first read left, by the video's age and size and by who sees it.
func TestWhichFirstReadsLeaveTheRest(t *testing.T) {
	for _, c := range []struct {
		name  string
		age   time.Duration
		sql   string
		limit int
		cs    []fakeyt.FakeComment
		want  string
	}{
		{"its full re-read at 30 days is still to come", 8 * day, "", 3, oldComments(7), "4 comments 0 replies, partial, P2 at 30 days"},
		{"under a week old", 6 * day, "", 3, oldComments(7), "7 comments 2 replies, P2 at 30 days"},
		{"switched off", 40 * day, "", 0, oldComments(7), "7 comments 2 replies"},
		{"tier A", 40 * day, `UPDATE channels SET tier = 'A'`, 3, oldComments(7), "7 comments 2 replies"},
		{"tier B", 40 * day, `UPDATE channels SET tier = 'B'`, 3, oldComments(7), "7 comments 2 replies"},
		{"tier M", 40 * day, `UPDATE channels SET tier = 'M'`, 3, oldComments(7), "4 comments 0 replies, partial, P4 at 30 days"},
		{"a client watches it", 40 * day, "hot", 3, oldComments(7), "7 comments 2 replies"},
		{"few comments, but replies", 40 * day, "", 3, oldComments(2), "2 comments 0 replies, partial, P4 at 30 days"},
		{"few comments, no replies", 40 * day, "", 3, fakeComments(2), "2 comments 0 replies"},
		{"as many as are read", 40 * day, "", 4, fakeComments(4), "4 comments 0 replies"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFirsts(t, c.age)
			f.eng.FirstComments = c.limit
			if c.sql == "hot" { // it is in tier A as a rule, and told apart here
				f.hot(t)
				c.sql = `UPDATE channels SET tier = 'C'`
			}
			if c.sql != "" {
				if _, err := f.pool.Exec(context.Background(), c.sql); err != nil {
					t.Fatal(err)
				}
			}
			n := len(c.cs) + replies(c.cs)
			f.show(c.cs, fmt.Sprint(n))
			f.first(queue.KindComments)
			f.wantState("first check", c.want)
		})
	}
}

// Replies left out don't look like comments that yts missed: those bring a
// full re-read within the hour, before most other work.
func TestRepliesLeftForLaterDontHurry(t *testing.T) {
	f := newFirsts(t, 40*day)
	f.eng.FirstComments = 3
	f.show(oldComments(2), "25")
	f.first(queue.KindComments)
	f.wantState("first check", "2 comments 0 replies, partial, P4 at 30 days")
}

// Only the first read is limited: a later check reads a new comment with its
// replies. It stops after two pages that yts knows, so before the rest.
func TestALaterCheckReadsNewReplies(t *testing.T) {
	f := newFirsts(t, 40*day)
	f.eng.FirstComments = 6
	old := oldComments(9)
	f.show(old, "11")
	f.first(queue.KindComments)
	latest := fakeyt.FakeComment{ID: "fakeCnew", Text: "new", Author: author(3), Ago: "1 minute ago",
		Replies: []fakeyt.FakeComment{{ID: "fakeCnew.r1", Text: "its reply", Author: author(1), Ago: "1 minute ago"}}}
	f.show(append([]fakeyt.FakeComment{latest}, old...), "13")
	f.again(queue.KindComments)
	f.wantState("later check", "7 comments 1 replies, partial, P4 at 30 days")
}
