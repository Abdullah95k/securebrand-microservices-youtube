package comments

import (
	"time"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/ytparse"
)

// The section's first answer. YouTube sends the header, with the number of
// comments and the sort menu, and a first page of comments in its own order.
// yts then asks for the same section newest first. When that first page
// already holds every comment, the second answer brings the same ones again,
// so it isn't asked for (1 January: 88% of the videos in tiers A and C have
// 20 comments or fewer; runbook §34).

// What the first answer held, as counted in yt_comment_first_page_total.
const (
	firstAll     = "all"     // every comment: newest first wasn't asked for
	firstChecked = "checked" // every comment, and newest first, read all the same, held no other
	firstMissed  = "missed"  // the same, but it did: not believed for a day
	firstMore    = "more"    // there are further pages
	firstCount   = "count"   // its comments and their replies aren't as many as YouTube shows
)

// firstHolds says whether the first answer holds every comment: no further
// page, and as many comments as YouTube shows, replies counted as their
// threads show them. Without any number shown there must be none.
func firstHolds(head ytparse.CommentsPage, onPage ytparse.Count) string {
	if head.NextToken != "" {
		return firstMore
	}
	shown := head.Total
	if !shown.OK {
		shown = onPage
	}
	var n int64
	ids := map[string]bool{}
	for _, c := range head.Comments {
		if c.IsReply || c.ID != "" && ids[c.ID] {
			continue // a thread can show a reply or two of those it counts
		}
		ids[c.ID] = true
		n += 1 + c.ReplyCount
	}
	if ids[""] || shown.OK && (!shown.Exact || shown.Min != n) || !shown.OK && n > 0 {
		return firstCount
	}
	return firstAll
}

// firstNew is how old a comment may be that newest first shows and the first
// answer didn't: it was written between the two.
const firstNew = 10 * time.Minute

// missedByFirst says whether newest first shows a comment that the first
// answer should have held.
func (e *Engine) missedByFirst(head, newest ytparse.CommentsPage) bool {
	held := map[string]bool{}
	for _, c := range head.Comments {
		held[c.ID] = true
	}
	for _, c := range newest.Comments {
		if !c.IsReply && !held[c.ID] && !(c.Published.OK && e.now().Sub(c.Published.At) < firstNew) {
			return true
		}
	}
	return false
}

// checkFirst takes what newest first showed where the first answer seemed to
// hold everything. One comment missing there ends the shortcut for a day.
func (e *Engine) checkFirst(v video, head, newest ytparse.CommentsPage) {
	if !e.missedByFirst(head, newest) {
		e.countFirst(v, firstChecked)
		return
	}
	e.countFirst(v, firstMissed)
	if e.first.doubt(e.now()) && e.Log != nil {
		e.Log.Warn("a comment section's first page lacked a comment although it seemed to hold them all: every section is read newest first again", "for", trustOff.String())
	}
}

func (e *Engine) countFirst(v video, result string) {
	if e.Metrics == nil {
		return
	}
	e.Metrics.Add("yt_comment_first_page_total",
		"Comment sections read, by whether the first answer held every comment: all (newest first wasn't asked for), checked and missed (1 in 20 is asked for all the same: nothing or something was missing), or why it was needed: more pages, or another count than YouTube shows",
		map[string]string{"type": v.kind, "result": result}, 1)
}
