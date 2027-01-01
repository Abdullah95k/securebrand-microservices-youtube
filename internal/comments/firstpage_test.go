package comments_test

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/fakeyt"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/queue"
)

// lists gives the counters of firstpage.go that moved since the last call.
func (f *firsts) lists() string {
	f.t.Helper()
	of := f.of
	f.of = "yt_comment_first_page_total"
	defer func() { f.of = of }()
	var out []string
	for k, v := range f.reset() {
		_, r, _ := strings.Cut(k, `result="`)
		out = append(out, strings.TrimSuffix(r, `",type="video"}`)+" "+v)
	}
	return strings.Join(out, ", ")
}

// A list that fits on its first page is asked for once, and everything is
// stored as when it was asked for twice.
func TestAShortListIsAskedForOnce(t *testing.T) {
	f := newFirsts(t, 10*24*time.Hour)
	cs := fakeComments(2)
	cs[1].Replies = []fakeyt.FakeComment{{ID: "fakeC01.r1", Text: "reply", Author: author(70), Ago: "2 days ago"}}
	f.show(cs, "3")
	stored := func() string {
		t.Helper()
		var s string
		if err := f.pool.QueryRow(context.Background(), `SELECT string_agg(concat_ws(' ', id, thread_id, text, reply_count, author_id), ', ' ORDER BY id)
			|| ' | ' || (SELECT concat_ws(' ', comments_complete_pct, comments_partial) FROM videos WHERE id = $1)
			|| ' | ' || (SELECT concat_ws(' ', collected, reported) FROM comment_reads WHERE video_id = $1) FROM comments`, vid).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	f.want("twice, to see that once is enough", f.first(queue.KindComments), 4) // the page, the list, newest first, the replies
	twice := stored()
	if got := f.lists(); got != "checked 1" {
		t.Errorf("counted %q", got)
	}
	f.want("once", f.first(queue.KindComments), 3)
	if got := f.lists(); got != "all 1" {
		t.Errorf("counted %q", got)
	}
	if once := stored(); once != twice || !strings.Contains(once, "fakeC01.r1 fakeC01 reply") {
		t.Errorf("stored %q; twice: %q", once, twice)
	}

	f.want("a later check, no new reply", f.again(queue.KindComments), 2)
	f.want("a full re-read, with the replies", f.again(queue.KindSweep), 3)
	if n := f.count(t, `SELECT count(*) FROM comments WHERE missed_sweeps = 0 AND deleted_at IS NULL`); n != 3 {
		t.Errorf("%d comments; want 3, none missed", n)
	}

	// A new comment and one that is gone are found as before.
	f.show(append(fakeComments(1), fakeyt.FakeComment{ID: "fakeCnew1", Text: "new", Author: author(90), Ago: "1 minute ago"}), "2")
	f.want("a new one", f.again(queue.KindSweep), 2)
	if n := f.count(t, `SELECT count(*) FROM comments WHERE missed_sweeps = 1`); n != 2 {
		t.Errorf("%d missed; want the comment that is gone and its reply", n)
	}
	if n := f.count(t, `SELECT count(*) FROM comments WHERE id = 'fakeCnew1'`); n != 1 {
		t.Error("the new comment isn't stored")
	}
}

// Newest first is asked for as before where the first page can't hold them
// all, or doesn't hold as many as YouTube shows.
func TestWhenAListIsAskedForTwice(t *testing.T) {
	f := newFirsts(t, 24*time.Hour) // from two days on a page without a count is enough (none.go)
	f.show(nil, "")
	f.first(queue.KindComments)
	f.lists()
	for _, c := range []struct {
		what, count, result string
		n, requests         int
	}{
		{"none, and no number", "", "all", 0, 2},
		{"none, and 0", "0", "all", 0, 2},
		{"one, and no number", "", "count", 1, 3},
		{"none, but YouTube shows one", "1", "count", 0, 3},
		{"two of three", "3", "count", 2, 3},
		{"two, but YouTube shows one", "1", "count", 2, 3},
		{"a rounded number", "2K", "count", 2, 3},
		{"two pages", "3", "more", 3, 4},
		{"two", "2", "all", 2, 2},
	} {
		f.show(fakeComments(c.n), c.count)
		f.want(c.what, f.first(queue.KindComments), c.requests)
		if got := f.lists(); got != c.result+" 1" {
			t.Errorf("%s: counted %q; want %s", c.what, got, c.result)
		}
		if n := f.count(t, `SELECT count(*) FROM comments`); n != c.n {
			t.Errorf("%s: %d comments; want %d", c.what, n, c.n)
		}
	}
}

// One in 20 is asked for twice all the same. A comment that only newest
// first shows ends the shortcut for a day, unless it was just written.
func TestAShortListIsCheckedNowAndThen(t *testing.T) {
	f := newFirsts(t, 10*24*time.Hour)
	var log bytes.Buffer
	f.eng.Log = slog.New(slog.NewTextHandler(&log, nil))
	f.show(fakeComments(1), "1")
	sum := 0
	for range 40 {
		sum += f.first(queue.KindComments)
	}
	f.want("40 checks", sum, 40*2+2)
	if got := f.lists(); !strings.Contains(got, "all 38") || !strings.Contains(got, "checked 2") {
		t.Errorf("counted %q", got)
	}

	// The list's first answer lacks a comment that newest first shows.
	lacks := func(ago string) {
		some, all := f.ch.Videos[0], f.ch.Videos[0]
		some.Comments, some.CommentsTxt = fakeComments(1), "1"
		all.Comments = append([]fakeyt.FakeComment{{ID: "fakeCmiss", Text: "missing", Author: author(91), Ago: ago}}, fakeComments(1)...)
		f.yt.Handle("next", func(body map[string]any) (int, any) {
			switch tok, _ := body["continuation"].(string); {
			case strings.HasPrefix(tok, "COMMENTS_"):
				return 200, fakeyt.CommentsHeader(some, 20)
			case strings.HasPrefix(tok, "NEWEST_"):
				return 200, fakeyt.CommentsPage(all, 0, 20)
			}
			return 200, fakeyt.Watch(f.ch, some)
		})
	}
	lacks("2 minutes ago")
	f.want("asked for twice", f.first(queue.KindComments), 3)
	f.want("one that was just written says nothing", f.first(queue.KindComments), 2)
	if log.Len() > 0 {
		t.Errorf("logged %s", &log)
	}
	f.lists()

	lacks("2 hours ago")
	for i := range 19 {
		want := 2
		if i == 18 {
			want = 3
		}
		f.want(fmt.Sprint("check ", i), f.first(queue.KindComments), want)
	}
	if got := f.lists(); !strings.Contains(got, "missed 1") {
		t.Errorf("counted %q", got)
	}
	if n := f.count(t, `SELECT count(*) FROM comments WHERE id = 'fakeCmiss'`); n != 1 {
		t.Error("the comment found isn't stored")
	}
	f.clock = f.clock.Add(23 * time.Hour)
	f.want("not believed any more", f.first(queue.KindComments), 3)
	if n := strings.Count(log.String(), "level=WARN"); n != 1 || strings.Contains(log.String(), vid) {
		t.Errorf("%d warnings; want 1, without the video: %s", n, &log)
	}

	f.show(fakeComments(1), "1")
	f.clock = f.clock.Add(23 * time.Hour)
	f.want("for a day from the last one missed", f.first(queue.KindComments), 3)
	f.clock = f.clock.Add(2 * time.Hour)
	f.want("then it is checked first", f.first(queue.KindComments), 3)
	f.want("and believed again", f.first(queue.KindComments), 2)
}

// Whether the video's page itself leads to the newest comments is counted.
func TestTheLinkToTheNewestCommentsIsCounted(t *testing.T) {
	f := newFirsts(t, 10*24*time.Hour)
	f.of = "yt_comment_newest_link_total"
	moved := func(want string) {
		t.Helper()
		f.again(queue.KindComments)
		if got := fmt.Sprint(f.reset()); got != want {
			t.Errorf("counted %s; want %s", got, want)
		}
	}
	f.show(fakeComments(1), "1")
	moved(`map[yt_comment_newest_link_total{on_page="no"}:1]`)
	f.ch.Videos[0].NewestLink = true
	f.show(fakeComments(1), "1")
	moved(`map[yt_comment_newest_link_total{on_page="yes"}:1]`)
	f.ch.Videos[0].CommentsOff = true
	f.show(nil, "")
	moved(`map[]`)
}
