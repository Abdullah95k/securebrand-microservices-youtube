package comments_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/fakeyt"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/innertube"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/queue"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/ytparse"
)

// firsts runs a video's first check again and again, on a clock.
type firsts struct {
	*checks
	clock time.Time
}

func newFirsts(t *testing.T, age time.Duration) *firsts {
	t.Helper()
	f := &firsts{checks: newChecks(t, "C", age), clock: time.Now()}
	f.eng.Now = func() time.Time { return f.clock }
	return f
}

// first makes the video one whose comments were never read, runs the job and
// returns its requests.
func (f *firsts) first(kind string) int {
	f.t.Helper()
	f.unread()
	return f.again(kind)
}

func (f *firsts) unread() {
	f.t.Helper()
	ctx := context.Background()
	for _, q := range []string{`DELETE FROM comment_versions`, `DELETE FROM comments`, `DELETE FROM comment_reads`, `DELETE FROM comment_counts`,
		`UPDATE videos SET comments_complete_pct = NULL`} {
		if _, err := f.pool.Exec(ctx, q); err != nil {
			f.t.Fatal(err)
		}
	}
}

func (f *firsts) again(kind string) int {
	f.t.Helper()
	before := len(f.yt.Requests())
	if _, err := f.eng.Handlers()[kind](context.Background(), queue.Job{Kind: kind, EntityID: vid, ChannelID: ch}); err != nil {
		f.t.Fatal(err)
	}
	return len(f.yt.Requests()) - before
}

func (f *firsts) want(what string, got, want int) {
	f.t.Helper()
	if got != want {
		f.t.Errorf("%s: %d requests; want %d", what, got, want)
	}
}

// An older video whose page shows no comment count is done at that page. One
// in 20 is read all the same, and a comment found there ends that for a day.
func TestOlderVideosWithoutCommentsAreDoneAtThePage(t *testing.T) {
	f := newFirsts(t, 40*24*time.Hour)
	f.show(nil, "")
	sum := 0
	for i := range 40 {
		n := f.first(queue.KindComments)
		if want := 1; i%20 != 0 {
			f.want(fmt.Sprint("first check ", i), n, want)
		}
		sum += n
	}
	f.want("40 first checks", sum, 38*1+3+2) // the list is asked for twice the first time only (firstHolds)
	if n := f.count(t, `SELECT count(*) FROM comment_reads r JOIN videos v ON v.id = r.video_id
		WHERE r.collected = 0 AND r.reported IS NULL AND v.comments_complete_pct = 100 AND NOT v.comments_partial`); n != 1 {
		t.Error("the comments don't count as read")
	}
	f.wantRow("0 -")

	// The page shows its count in a way yts can't read: the next one that is
	// read all the same finds it out.
	f.show(fakeComments(1), "")
	f.want("read to see that it is so", f.first(queue.KindComments), 3)
	if n := f.count(t, `SELECT count(*) FROM comments`); n != 1 {
		t.Fatalf("%d comments", n)
	}
	for range 3 {
		f.want("not believed any more", f.first(queue.KindComments), 3)
	}
	f.clock = f.clock.Add(23 * time.Hour)
	f.want("nor 23 hours later, and one is found again", f.first(queue.KindComments), 3)
	f.show(nil, "")
	f.clock = f.clock.Add(23 * time.Hour)
	for range 2 {
		f.want("a day from the last one found", f.first(queue.KindComments), 2)
	}
	f.clock = f.clock.Add(2 * time.Hour)
	f.want("then one is read first", f.first(queue.KindComments), 2)
	f.want("and then believed again", f.first(queue.KindComments), 1)
}

// Not for a video under two days old, whose count may lag, nor when yts holds
// a comment, nor at a later check, nor when the page shows a count.
func TestWhenAPageWithoutACountIsNotBelieved(t *testing.T) {
	f := newFirsts(t, 47*time.Hour)
	f.show(nil, "")
	for i := range 3 {
		want := 2
		if i == 0 {
			want = 3 // the list asked for twice, to see that once is enough
		}
		f.want("a new video", f.first(queue.KindComments), want)
	}

	f = newFirsts(t, 40*24*time.Hour)
	f.show(nil, "")
	f.first(queue.KindComments) // the one that is always read
	f.want("believed", f.first(queue.KindComments), 1)
	f.want("a later check", f.again(queue.KindComments), 2)
	f.want("a full re-read", f.again(queue.KindSweep), 1)

	f.show(fakeComments(1), "1")
	f.want("a count", f.first(queue.KindComments), 2)
	f.show(nil, "")
	f.want("a full re-read, yts holds one", f.again(queue.KindSweep), 2)
	if n := f.count(t, `SELECT count(*) FROM comments WHERE missed_sweeps = 1`); n != 1 {
		t.Error("the comment that is gone wasn't missed")
	}
}

// The first check takes the page that the video's own reading opened, once
// and only for some minutes.
func TestTheFirstCheckTakesTheKeptPage(t *testing.T) {
	f := newFirsts(t, 40*24*time.Hour)
	f.show(fakeComments(3), "3") // two pages of two: the page, the list, and both newest first
	r, err := f.eng.Client.Call(context.Background(), innertube.Next, map[string]any{"videoId": vid})
	if err != nil {
		t.Fatal(err)
	}
	page := ytparse.ParseWatch(r.Data)
	f.eng.KeepPage(vid, page, r.Proxy)
	f.want("with the page", f.first(queue.KindComments), 3)
	if n := f.count(t, `SELECT count(*) FROM comments`); n != 3 {
		t.Errorf("%d comments", n)
	}
	f.wantRow("3 -")
	f.want("taken once", f.first(queue.KindComments), 4)

	f.eng.KeepPage(vid, page, r.Proxy)
	f.want("a later check opens its own", f.again(queue.KindComments), 4)

	f.eng.KeepPage(vid, page, r.Proxy)
	f.clock = f.clock.Add(11 * time.Minute)
	f.want("too old", f.first(queue.KindComments), 4)

	f.eng.KeepPage(vid, ytparse.WatchInfo{Title: "no comment section"}, r.Proxy)
	f.want("a page without a comment section", f.first(queue.KindComments), 4)

	// A check that fails with the page opens it itself the next time.
	f.eng.KeepPage(vid, page, r.Proxy)
	f.yt.Handle("next", func(map[string]any) (int, any) { return 400, map[string]any{} })
	f.unread()
	if _, err := f.eng.Handlers()[queue.KindComments](context.Background(), queue.Job{Kind: queue.KindComments, EntityID: vid, ChannelID: ch}); err == nil {
		t.Fatal("the check didn't fail")
	}
	f.show(fakeComments(3), "3")
	f.want("after a failure", f.first(queue.KindComments), 4)
}

// Kept pages are bounded, and the old ones make room.
func TestKeptPagesAreBounded(t *testing.T) {
	f := newFirsts(t, 40*24*time.Hour)
	f.show([]fakeyt.FakeComment{}, "1")
	r, err := f.eng.Client.Call(context.Background(), innertube.Next, map[string]any{"videoId": vid})
	if err != nil {
		t.Fatal(err)
	}
	page := ytparse.ParseWatch(r.Data)
	if !strings.Contains(page.CommentsToken, vid) {
		t.Fatalf("token %q", page.CommentsToken)
	}
	for i := range 2000 {
		f.eng.KeepPage(fmt.Sprint("fake", i), page, r.Proxy)
	}
	f.eng.KeepPage(vid, page, r.Proxy)
	f.want("no room", f.first(queue.KindComments), 3)
	f.clock = f.clock.Add(11 * time.Minute)
	f.eng.KeepPage(vid, page, r.Proxy)
	f.want("room again", f.first(queue.KindComments), 2)
}
