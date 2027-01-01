package comments_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/fakeyt"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/innertube"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/metrics"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/queue"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/usage"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/ytparse"
)

// checks runs comment checks and reads what they counted.
type checks struct {
	*rig
	t   *testing.T
	reg *metrics.Registry
	was map[string]string
	of  string // the metrics that check looks at, by their first letters
}

func newChecks(t *testing.T, tier string, age time.Duration) *checks {
	t.Helper()
	c := &checks{rig: newRig(t), t: t, reg: metrics.New(), was: map[string]string{}, of: "yt_comment_"}
	c.eng.Metrics = c.reg
	ctx := context.Background()
	// The client's first request also reads the site's configuration.
	c.show(nil, "")
	if _, err := c.eng.Client.Call(ctx, innertube.Next, map[string]any{"videoId": vid}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.pool.Exec(ctx, `UPDATE channels SET tier = $2 WHERE id = $1`, ch, tier); err != nil {
		t.Fatal(err)
	}
	if _, err := c.pool.Exec(ctx, `UPDATE videos SET published_at = $2 WHERE id = $1`, vid, time.Now().Add(-age)); err != nil {
		t.Fatal(err)
	}
	return c
}

// show serves the comments under a count that needn't be theirs.
func (c *checks) show(cs []fakeyt.FakeComment, count string) {
	c.ch.Videos[0].Comments, c.ch.Videos[0].CommentsTxt = cs, count
	c.yt.ServeChannels([]fakeyt.FakeChannel{c.ch}, 2, 2)
}

// check runs one comment check and wants exactly these counters to have
// moved, each by the value given. It returns the requests it sent.
func (c *checks) check(want ...string) int {
	c.t.Helper()
	before := len(c.yt.Requests())
	ctx, _ := usage.With(context.Background())
	if _, err := c.eng.Handlers()[queue.KindComments](ctx, queue.Job{Kind: queue.KindComments, EntityID: vid, ChannelID: ch}); err != nil {
		c.t.Fatal(err)
	}
	sent := len(c.yt.Requests()) - before
	moved := c.reset()
	for _, w := range want {
		i := strings.LastIndex(w, " ")
		if moved[w[:i]] != w[i+1:] {
			c.t.Errorf("%s moved by %q, want %s", w[:i], moved[w[:i]], w[i+1:])
		}
		delete(moved, w[:i])
	}
	for k, v := range moved {
		c.t.Errorf("%s moved by %s, not expected", k, v)
	}
	return sent
}

// reset returns by how much the counters moved since it was last called.
func (c *checks) reset() map[string]string {
	c.t.Helper()
	var b strings.Builder
	if _, err := c.reg.WriteTo(&b); err != nil {
		c.t.Fatal(err)
	}
	if strings.Contains(b.String(), ch) || strings.Contains(b.String(), vid) {
		c.t.Error("the metrics must not name a channel or a video")
	}
	moved := map[string]string{}
	for _, l := range strings.Split(b.String(), "\n") {
		i := strings.LastIndex(l, " ")
		if strings.HasPrefix(l, "#") || i < 0 || !strings.HasPrefix(l, c.of) ||
			c.of == "yt_comment_" && (strings.HasPrefix(l, "yt_comment_first_page_") || strings.HasPrefix(l, "yt_comment_newest_link_")) { // firstpage_test.go
			continue
		}
		var now, was float64
		_, _ = fmt.Sscan(l[i+1:], &now)
		_, _ = fmt.Sscan(c.was[l[:i]], &was)
		if now != was {
			moved[l[:i]] = fmt.Sprint(now - was)
		}
		c.was[l[:i]] = l[i+1:]
	}
	return moved
}

// row is the count kept for the next check: "count late", or "none".
func (c *checks) row() string {
	c.t.Helper()
	var s string
	if err := c.pool.QueryRow(context.Background(), `SELECT COALESCE((SELECT count || ' ' || COALESCE(late, '-') FROM comment_counts
		WHERE video_id = $1), 'none')`, vid).Scan(&s); err != nil {
		c.t.Fatal(err)
	}
	return s
}

func (c *checks) wantRow(want string) {
	c.t.Helper()
	if got := c.row(); got != want {
		c.t.Errorf("kept %q, want %q", got, want)
	}
}

// Every check of a video's comments is counted by what the page read first
// said and what the check then found (runbook §34).
func TestCommentChecksAreCounted(t *testing.T) {
	const l = `tier="B"}`
	c := newChecks(t, "B", 3*24*time.Hour)
	cs := fakeComments(5)
	c.show(cs, "5")
	c.check(`yt_comment_checks_total{age="2-7d",count="first",new="comments",`+l+` 1`,
		`yt_comment_check_new_total{age="2-7d",count="first",kind="comment",`+l+` 5`,
		`yt_comment_check_requests_total{age="2-7d",count="first",part="page",`+l+` 1`,
		`yt_comment_check_requests_total{age="2-7d",count="first",part="rest",`+l+` 4`)
	c.wantRow("5 -")

	// Nothing new under the same count: all but one request found nothing.
	n := c.check(`yt_comment_checks_total{age="2-7d",count="same",new="no",`+l+` 1`,
		`yt_comment_check_requests_total{age="2-7d",count="same",part="page",`+l+` 1`,
		`yt_comment_check_requests_total{age="2-7d",count="same",part="rest",`+l+` 3`)
	if n != 4 {
		t.Errorf("%d requests, but 1 and 3 were counted", n)
	}

	// Only a reply is new, and YouTube's count doesn't show it yet.
	cs[0].Replies = []fakeyt.FakeComment{{ID: "fakeC00.r1", Text: "reply", Author: author(70), Ago: "1 minute ago"}}
	c.show(cs, "5")
	c.check(`yt_comment_checks_total{age="2-7d",count="same",new="replies",`+l+` 1`,
		`yt_comment_check_new_total{age="2-7d",count="same",kind="reply",`+l+` 1`,
		`yt_comment_check_requests_total{age="2-7d",count="same",part="page",`+l+` 1`,
		`yt_comment_check_requests_total{age="2-7d",count="same",part="rest",`+l+` 5`)
	c.wantRow("5 replies")

	// At the next check it does: stopping would have found it now.
	c.show(cs, "6")
	c.check(`yt_comment_checks_total{age="2-7d",count="changed",new="no",`+l+` 1`,
		`yt_comment_count_late_total{age="2-7d",new="replies",next="changed",`+l+` 1`,
		`yt_comment_check_requests_total{age="2-7d",count="changed",part="page",`+l+` 1`,
		`yt_comment_check_requests_total{age="2-7d",count="changed",part="rest",`+l+` 3`)
	c.wantRow("6 -")

	// A new comment that the count doesn't show at the next check either.
	cs = append([]fakeyt.FakeComment{{ID: "fakeCnew1", Text: "new", Author: author(90), Ago: "1 minute ago",
		Replies: []fakeyt.FakeComment{{ID: "fakeCnew1.r1", Text: "reply", Author: author(71), Ago: "1 minute ago"}}}}, cs...)
	c.show(cs, "6")
	c.check(`yt_comment_checks_total{age="2-7d",count="same",new="comments",`+l+` 1`,
		`yt_comment_check_new_total{age="2-7d",count="same",kind="comment",`+l+` 1`,
		`yt_comment_check_new_total{age="2-7d",count="same",kind="reply",`+l+` 1`,
		`yt_comment_check_requests_total{age="2-7d",count="same",part="page",`+l+` 1`,
		`yt_comment_check_requests_total{age="2-7d",count="same",part="rest",`+l+` 5`)
	c.wantRow("6 comments")
	c.check(`yt_comment_checks_total{age="2-7d",count="same",new="no",`+l+` 1`,
		`yt_comment_count_late_total{age="2-7d",new="comments",next="same",`+l+` 1`,
		`yt_comment_check_requests_total{age="2-7d",count="same",part="page",`+l+` 1`,
		`yt_comment_check_requests_total{age="2-7d",count="same",part="rest",`+l+` 3`)
	c.wantRow("6 -")
}

// What a page can say other than the same or another exact count.
func TestCommentChecksWithoutAnExactCount(t *testing.T) {
	c := newChecks(t, "B", 10*24*time.Hour)
	line := func(count, found string) string {
		return fmt.Sprintf(`yt_comment_checks_total{age="7-30d",count=%q,new=%q,tier="B"} 1`, count, found)
	}
	reqs := func(count string, rest int) []string {
		s := func(part string, n int) string {
			return fmt.Sprintf(`yt_comment_check_requests_total{age="7-30d",count=%q,part=%q,tier="B"} %d`, count, part, n)
		}
		if rest == 0 {
			return []string{s("page", 1)}
		}
		return []string{s("page", 1), s("rest", rest)}
	}
	cs := fakeComments(1)
	run := func(count, found string, rest int, more ...string) {
		t.Helper()
		c.check(append(append(reqs(count, rest), line(count, found)), more...)...)
	}

	c.show(nil, "")            // no comments, so no count
	run("first_none", "no", 2) // 1 from here on where the first answer holds every comment (firstHolds)
	c.wantRow("0 -")
	run("none", "no", 1)
	c.show(cs, "") // the first comment, before any count
	run("none", "comments", 2, `yt_comment_check_new_total{age="7-30d",count="none",kind="comment",tier="B"} 1`)
	c.wantRow("0 comments")
	c.show(cs, "1")
	run("changed", "no", 1, `yt_comment_count_late_total{age="7-30d",new="comments",next="changed",tier="B"} 1`)
	c.wantRow("1 -")
	c.show(cs, "") // the count is gone, the comment isn't
	run("gone", "no", 2)
	c.wantRow("0 -")
	c.show(cs, "1.2K")
	run("rounded", "no", 2)
	c.wantRow("none")
	c.show(cs, "1")
	run("unknown", "no", 1)
	c.wantRow("1 -")

	// Once its only comment is deleted, a video without a count has none.
	if _, err := c.pool.Exec(context.Background(), `UPDATE comments SET deleted_at = now()`); err != nil {
		t.Fatal(err)
	}
	c.show(nil, "")
	run("none", "no", 1)

	// Comments switched off: the check ends at the page by itself.
	c.ch.Videos[0].CommentsOff = true
	c.show(nil, "")
	run("off", "no", 0)
	c.wantRow("none")
}

// The first reading of a video that shows a rounded count, and a late reply
// whose count is rounded by the next check.
func TestCommentCountTurnsRoundedAfterALateReply(t *testing.T) {
	c := newChecks(t, "A", 40*24*time.Hour)
	cs := fakeComments(1)
	c.show(cs, "999")
	c.check(`yt_comment_checks_total{age="30d+",count="first",new="comments",tier="A"} 1`,
		`yt_comment_check_new_total{age="30d+",count="first",kind="comment",tier="A"} 1`,
		`yt_comment_check_requests_total{age="30d+",count="first",part="page",tier="A"} 1`,
		`yt_comment_check_requests_total{age="30d+",count="first",part="rest",tier="A"} 2`)
	cs[0].Replies = []fakeyt.FakeComment{{ID: "fakeC00.r1", Text: "reply", Author: author(70), Ago: "1 minute ago"}}
	c.show(cs, "999")
	c.check(`yt_comment_checks_total{age="30d+",count="same",new="replies",tier="A"} 1`,
		`yt_comment_check_new_total{age="30d+",count="same",kind="reply",tier="A"} 1`,
		`yt_comment_check_requests_total{age="30d+",count="same",part="page",tier="A"} 1`,
		`yt_comment_check_requests_total{age="30d+",count="same",part="rest",tier="A"} 3`)
	c.show(cs, "1K")
	c.check(`yt_comment_checks_total{age="30d+",count="rounded",new="no",tier="A"} 1`,
		`yt_comment_count_late_total{age="30d+",new="replies",next="other",tier="A"} 1`,
		`yt_comment_check_requests_total{age="30d+",count="rounded",part="page",tier="A"} 1`,
		`yt_comment_check_requests_total{age="30d+",count="rounded",part="rest",tier="A"} 2`)
}

// yt_comment_count_checks_total stays what it was: tier A's videos under 3
// days old, and only where an exact count can be compared with another. A
// new age label starts at 2 days, and a video without a date has its own.
func TestTheOlderCheckCounterIsUnchanged(t *testing.T) {
	c := newChecks(t, "A", time.Hour)
	reqs := func(age, count string, rest int) []string {
		return []string{fmt.Sprintf(`yt_comment_check_requests_total{age=%q,count=%q,part="page",tier="A"} 1`, age, count),
			fmt.Sprintf(`yt_comment_check_requests_total{age=%q,count=%q,part="rest",tier="A"} %d`, age, count, rest)}
	}
	one := `yt_comment_check_new_total{age="0-2d",count="changed",kind="comment",tier="A"} 1`
	c.show(nil, "")
	c.check(append(reqs("0-2d", "first_none", 2), `yt_comment_checks_total{age="0-2d",count="first_none",new="no",tier="A"} 1`)...)
	cs := fakeComments(1)
	c.show(cs, "1")
	c.check(append(reqs("0-2d", "changed", 1), one, `yt_comment_checks_total{age="0-2d",count="changed",new="comments",tier="A"} 1`)...)
	c.check(append(reqs("0-2d", "same", 1), `yt_comment_checks_total{age="0-2d",count="same",new="no",tier="A"} 1`,
		`yt_comment_count_checks_total{count="same",new="no"} 1`)...)
	if _, err := c.pool.Exec(context.Background(), `UPDATE videos SET published_at = NULL, published_precision_s = NULL`); err != nil {
		t.Fatal(err)
	}
	c.check(append(reqs("no_date", "same", 1), `yt_comment_checks_total{age="no_date",count="same",new="no",tier="A"} 1`,
		`yt_comment_count_checks_total{count="same",new="no"} 1`)...)
	if _, err := c.pool.Exec(context.Background(), `UPDATE videos SET published_at = now() - interval '4 days', published_precision_s = 0`); err != nil {
		t.Fatal(err)
	}
	c.check(append(reqs("2-7d", "same", 1), `yt_comment_checks_total{age="2-7d",count="same",new="no",tier="A"} 1`)...)
}

// eraser erases the video as soon as its page is read.
type eraser struct {
	t *testing.T
	r *rig
}

func (e eraser) Opened(ctx context.Context, id string, _ ytparse.WatchInfo) {
	if _, err := e.r.pool.Exec(ctx, `DELETE FROM videos WHERE id = $1`, id); err != nil {
		e.t.Error(err)
	}
}
func (eraser) ScanDue(context.Context, string, time.Time) {}
func (eraser) Gone(context.Context, string)               {}

// A video erased during a check of its comments doesn't fail the check, in
// any tier.
func TestVideoErasedDuringItsCommentCheck(t *testing.T) {
	c := newChecks(t, "B", 10*24*time.Hour)
	c.show(nil, "")
	c.eng.Videos = eraser{t, c.rig}
	c.run(t, queue.KindComments)
	c.wantRow("none")
}
