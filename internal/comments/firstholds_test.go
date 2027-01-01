package comments

import (
	"testing"
	"time"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/ytparse"
)

func TestFirstHolds(t *testing.T) {
	n := func(v int64) ytparse.Count { return ytparse.Count{Min: v, Exact: true, OK: true} }
	rounded := ytparse.Count{Min: 2, OK: true}
	c := func(id string, replies int64) ytparse.Comment { return ytparse.Comment{ID: id, ReplyCount: replies} }
	page := func(total ytparse.Count, next string, cs ...ytparse.Comment) ytparse.CommentsPage {
		return ytparse.CommentsPage{Total: total, NextToken: next, Comments: cs}
	}
	none := ytparse.Count{}
	for _, x := range []struct {
		what   string
		page   ytparse.CommentsPage
		onPage ytparse.Count
		want   string
	}{
		{"all", page(n(2), "", c("a", 0), c("b", 0)), n(2), firstAll},
		{"the header's number counts, not the page's", page(n(2), "", c("a", 0), c("b", 0)), n(3), firstAll},
		{"and not the other way round", page(n(3), "", c("a", 0), c("b", 0)), n(2), firstCount},
		{"the page's, without one in the header", page(none, "", c("a", 0), c("b", 0)), n(2), firstAll},
		{"with replies", page(n(5), "", c("a", 3), c("b", 0)), n(5), firstAll},
		{"replies not counted", page(n(2), "", c("a", 3), c("b", 0)), n(2), firstCount},
		{"a reply shown in its thread", page(n(2), "", c("a", 1), ytparse.Comment{ID: "a.1", IsReply: true}), n(2), firstAll},
		{"a pinned comment shown twice", page(n(2), "", c("a", 0), c("a", 0), c("b", 0)), n(2), firstAll},
		{"one without an ID", page(n(1), "", c("", 0)), n(1), firstCount},
		{"two without an ID", page(n(2), "", c("", 0), c("", 0)), n(2), firstCount},
		{"rounded in the header", page(rounded, "", c("a", 0), c("b", 0)), n(2), firstCount},
		{"rounded on the page", page(none, "", c("a", 0), c("b", 0)), rounded, firstCount},
		{"more pages", page(n(2), "next", c("a", 0), c("b", 0)), n(2), firstMore},
		{"none and no number", page(none, ""), none, firstAll},
		{"none and 0", page(n(0), ""), n(0), firstAll},
		{"one and no number", page(none, "", c("a", 0)), none, firstCount},
	} {
		if got := firstHolds(x.page, x.onPage); got != x.want {
			t.Errorf("%s: %q; want %q", x.what, got, x.want)
		}
	}
}

func TestMissedByFirst(t *testing.T) {
	now := time.Date(2027, 1, 2, 9, 0, 0, 0, time.UTC)
	e := &Engine{Now: func() time.Time { return now }}
	at := func(ago time.Duration) ytparse.TimeEstimate { return ytparse.TimeEstimate{At: now.Add(-ago), OK: true} }
	head := ytparse.CommentsPage{Comments: []ytparse.Comment{{ID: "a"}}}
	for _, x := range []struct {
		what string
		c    ytparse.Comment
		want bool
	}{
		{"held", ytparse.Comment{ID: "a", Published: at(time.Hour)}, false},
		{"missing", ytparse.Comment{ID: "b", Published: at(10 * time.Minute)}, true},
		{"just written", ytparse.Comment{ID: "b", Published: at(9 * time.Minute)}, false},
		{"without a date", ytparse.Comment{ID: "b"}, true},
		{"a reply", ytparse.Comment{ID: "a.1", IsReply: true, Published: at(time.Hour)}, false},
	} {
		if got := e.missedByFirst(head, ytparse.CommentsPage{Comments: []ytparse.Comment{x.c}}); got != x.want {
			t.Errorf("%s: %v", x.what, got)
		}
	}
}
