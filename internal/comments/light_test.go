package comments_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/fakeyt"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/policy"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/queue"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/ytparse"
)

// light is a rig whose tier's checks may stop at the page, on a clock.
type light struct {
	*checks
	clock  time.Time
	opened int
}

func newLight(t *testing.T, tier string, age time.Duration, on ...policy.Tier) *light {
	t.Helper()
	l := &light{checks: newChecks(t, tier, age), clock: time.Now()}
	l.eng.Now = func() time.Time { return l.clock }
	l.eng.Videos = l
	l.eng.Light = map[policy.Tier]bool{}
	for _, o := range on {
		l.eng.Light[o] = true
	}
	return l
}

func (l *light) Opened(context.Context, string, ytparse.WatchInfo) { l.opened++ }
func (l *light) ScanDue(context.Context, string, time.Time)        {}
func (l *light) Gone(context.Context, string)                      {}

// next runs a check, says whether it was a full one, and moves the clock to
// when the next one runs: late minutes after it is due.
func (l *light) next(late time.Duration) (full bool) {
	l.t.Helper()
	before, opened := len(l.yt.Requests()), l.opened
	due, err := l.eng.Handlers()[queue.KindComments](context.Background(), queue.Job{Kind: queue.KindComments, EntityID: vid, ChannelID: ch})
	if err != nil {
		l.t.Fatal(err)
	}
	if due.IsZero() {
		l.t.Fatal("no next check")
	}
	if l.opened != opened+1 {
		l.t.Error("the video's numbers on the page were not used")
	}
	l.clock = due.Add(late)
	return len(l.yt.Requests())-before > 1
}

// While nothing changes, checks stop at the page, but a full one comes every
// day (week), a check's own delay on top. Tiers whose checks are that far
// apart, and videos over 30 days old, are always checked in full.
func TestLightChecksStillReadInFullEveryDay(t *testing.T) {
	const day = 24 * time.Hour
	for _, c := range []struct {
		tier    policy.Tier
		age     time.Duration
		stopped int // checks that stop between two full ones
		within  time.Duration
	}{
		{policy.A, 2 * time.Hour, 23, day}, {policy.B, 2 * time.Hour, 7, day}, {policy.C, 2 * time.Hour, 3, day}, {policy.M, 2 * time.Hour, 7, day},
		{policy.A, 50 * time.Hour, 3, day}, {policy.B, 50 * time.Hour, 1, day}, {policy.C, 50 * time.Hour, 0, day},
		{policy.A, 8 * day, 6, 7 * day}, {policy.B, 8 * day, 2, 7 * day}, {policy.C, 8 * day, 0, 7 * day},
		{policy.A, 31 * day, 0, 30 * day},
	} {
		t.Run(fmt.Sprintf("%s %v", c.tier, c.age), func(t *testing.T) {
			t.Parallel()
			l := newLight(t, string(c.tier), c.age, c.tier)
			l.show(fakeComments(5), "5")
			const late = time.Minute
			if !l.next(late) {
				t.Fatal("the first reading must be full")
			}
			last, stopped := l.clock, 0
			for !l.next(late) {
				if stopped++; stopped > c.stopped {
					t.Fatalf("%d checks in a row stopped at the page, want %d", stopped, c.stopped)
				}
			}
			if stopped != c.stopped {
				t.Errorf("%d checks stopped at the page before the next full one, want %d", stopped, c.stopped)
			}
			if gap := l.clock.Sub(last); gap > c.within+time.Hour {
				t.Errorf("%v between two full checks", gap)
			}
		})
	}
}

// A check that stops is counted apart, and leaves what the last full check
// recorded: the count and its time, and the coverage others are told.
func TestLightCheckIsCountedApart(t *testing.T) {
	const l1 = `age="2-7d",count="same"`
	l := newLight(t, "A", 50*time.Hour, policy.A)
	cs := fakeComments(5)
	l.show(cs, "5")
	l.next(0)
	recorded := func() string {
		t.Helper()
		var s string
		if err := l.pool.QueryRow(context.Background(), `SELECT c.count || ' ' || c.read_at || ' ' || r.read_at || ' ' || r.collected
			FROM comment_counts c JOIN comment_reads r USING (video_id)`).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	was := recorded()
	l.of = "yt_comment_check"
	l.reset()
	if n := l.check(`yt_comment_checks_stopped_total{`+l1+`,tier="A"} 1`,
		`yt_comment_check_requests_total{`+l1+`,part="page",tier="A"} 1`); n != 1 {
		t.Errorf("%d requests, want the page alone", n)
	}
	if recorded() != was {
		t.Error("a check that stopped changed what the last full one recorded")
	}

	// Another count: read in full, and the new comment stored.
	cs = append([]fakeyt.FakeComment{{ID: "fakeCnew1", Text: "new", Author: author(90), Ago: "1 minute ago"}}, cs...)
	l.show(cs, "6")
	if !l.next(0) || l.count(t, `SELECT count(*) FROM comments WHERE id = 'fakeCnew1'`) != 1 {
		t.Error("a changed count means a full check and the new comment")
	}
	if l.next(0) {
		t.Error("the new count is the one to compare with now")
	}

	// A comment that the count doesn't show is found by the day's full
	// check. The count lags then, so the next check is full too.
	cs = append([]fakeyt.FakeComment{{ID: "fakeCnew2", Text: "newer", Author: author(91), Ago: "1 minute ago"}}, cs...)
	l.show(cs, "6")
	for i := 0; i < 3 && !l.next(0); i++ {
	}
	if l.count(t, `SELECT count(*) FROM comments WHERE id = 'fakeCnew2'`) != 1 {
		t.Error("the day's full check must find what the count didn't show")
	}
	l.wantRow("6 comments")
	if !l.next(0) {
		t.Error("the count lagged: the next check must be full")
	}
	if l.next(0) {
		t.Error("nothing more was found: checks may stop again")
	}
}

// No count on the page is as good as an unchanged one, unless comments are
// held; a rounded count or comments switched off never stop a check.
func TestLightCheckWithoutAnExactCount(t *testing.T) {
	l := newLight(t, "B", time.Hour, policy.A, policy.B)
	full := func(want bool, what string) {
		t.Helper()
		if got := l.next(0); got != want {
			t.Errorf("%s: full check %v, want %v", what, got, want)
		}
	}
	l.show(nil, "")
	full(true, "the first reading")
	l.of = "yt_comment_check"
	l.reset()
	l.check(`yt_comment_checks_stopped_total{age="0-2d",count="none",tier="B"} 1`,
		`yt_comment_check_requests_total{age="0-2d",count="none",part="page",tier="B"} 1`)
	l.ch.Videos[0].CommentsOff = true
	l.show(nil, "")
	l.check(`yt_comment_checks_total{age="0-2d",count="off",new="no",tier="B"} 1`,
		`yt_comment_check_requests_total{age="0-2d",count="off",part="page",tier="B"} 1`)
	l.ch.Videos[0].CommentsOff = false
	cs := fakeComments(1)
	l.show(cs, "1")
	full(true, "the first comment")
	full(false, "the same count")
	l.show(cs, "")
	full(true, "the count is gone")
	full(true, "still gone, with a comment held")
	if _, err := l.pool.Exec(context.Background(), `UPDATE comments SET deleted_at = now()`); err != nil {
		t.Fatal(err)
	}
	l.show(nil, "")
	full(false, "no count, and the only comment is deleted")
	l.show(cs, "1,200")
	full(true, "another count")
	full(false, "the same large count")
	l.show(cs, "1.2K")
	full(true, "a rounded count, though its first digits are the same")
	full(true, "the same rounded count")
	l.show(cs, "1")
	full(true, "the first exact count again")
	full(false, "and then the same")

	l.ch.Videos[0].CommentsOff = true
	l.show(nil, "")
	l.reset()
	l.check(`yt_comment_checks_total{age="0-2d",count="off",new="no",tier="B"} 1`,
		`yt_comment_check_requests_total{age="0-2d",count="off",part="page",tier="B"} 1`)
	l.wantRow("none")
}

// Only the tiers switched on, and never a channel that a client watches,
// which has a setting of its own.
func TestLightChecksByTierNeverOnClientsChannels(t *testing.T) {
	l := newLight(t, "B", time.Hour, policy.A)
	l.show(fakeComments(5), "5")
	l.next(0)
	if !l.next(0) {
		t.Error("tier B's checks are full while only tier A is on")
	}
	l.eng.Light[policy.B] = true
	if l.next(0) {
		t.Error("tier B is on now")
	}
	l.hot(t)
	if !l.next(0) {
		t.Error("a client's channel is always checked in full")
	}
	l.eng.SkipByCount = true
	l.of = "yt_comment_"
	l.reset()
	l.check(`yt_comment_scans_skipped_total 1`)

	// That setting never took a missing count for an unchanged one.
	l = newLight(t, "A", time.Hour, policy.A)
	l.eng.SkipByCount = true
	l.hot(t)
	l.show(nil, "")
	l.next(0)
	if !l.next(0) {
		t.Error("a client's channel's video without a count is checked in full")
	}
}
