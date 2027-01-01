package comments

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/outbox"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/policy"
)

// What the checks of videos' comments find, beside the comment count that
// the watch page shows before anything else is read (runbook §34). It counts
// the full checks; those that stop at that page are counted apart (light.go).

// lastCount is what the page showed at the video's last full scan. One that
// stopped at the page leaves it as it is.
type lastCount struct {
	count int64 // 0: no count shown
	at    time.Time
	late  string // new things found then, although the count was the one before: foundComments, foundReplies or ""
}

const (
	foundNothing  = "no"
	foundComments = "comments" // at least one new top-level comment
	foundReplies  = "replies"  // new replies only
)

func (e *Engine) lastCount(ctx context.Context, videoID string) (*lastCount, error) {
	var l lastCount
	err := e.Pool.QueryRow(ctx, `SELECT count, read_at, COALESCE(late, '') FROM comment_counts WHERE video_id = $1`, videoID).
		Scan(&l.count, &l.at, &l.late)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return &l, err
}

// pageCount is the count on the page a scan opened: 0 when it shows none, as
// on a video without comments. Not ok: the count is rounded ("1.2K"), or the
// page has no comment section, so it says nothing.
func (r readResult) pageCount() (n int64, ok bool) {
	switch {
	case r.noSection:
		return 0, false
	case !r.onPage.OK:
		return 0, true
	}
	return r.onPage.Min, r.onPage.Exact
}

// found is what a scan found that yts didn't hold.
func (r readResult) found() string {
	switch {
	case r.newOnes == 0:
		return foundNothing
	case r.newOnes == r.newReplies:
		return foundReplies
	}
	return foundComments
}

// countLabel says what the page's count told about a scan before the rest
// was read.
func (r readResult) countLabel(first bool, last *lastCount) string {
	n, ok := r.pageCount()
	switch {
	case r.noSection:
		return "off"
	case first && ok && n == 0:
		return "first_none"
	case first:
		return "first"
	case !ok:
		return "rounded"
	case n == 0 && r.held == 0:
		return "none"
	case n == 0:
		return "gone" // yts holds comments of it
	case last == nil:
		return "unknown"
	case n == last.count:
		return "same"
	}
	return "changed"
}

// ageLabel is the video's age, by the steps of policy.CommentScan.
func (e *Engine) ageLabel(v video) string {
	const day = 24 * time.Hour
	switch age := e.age(v); {
	case !v.hasPublished:
		return "no_date"
	case age < 2*day:
		return "0-2d"
	case age < 7*day:
		return "2-7d"
	case age < 30*day:
		return "7-30d"
	}
	return "30d+"
}

// keepCount keeps the count the page of a full scan showed, for the next one
// to compare, and counts what the scan found beside it.
func (e *Engine) keepCount(ctx context.Context, v video, first bool, last *lastCount, res readResult) error {
	label, found := res.countLabel(first, last), res.found()
	e.countCheck(v, label, found, last, res)
	n, ok := res.pageCount()
	if !ok {
		_, err := e.Pool.Exec(ctx, `DELETE FROM comment_counts WHERE video_id = $1`, v.id)
		return err
	}
	var late *string
	if (label == "same" || label == "none") && found != foundNothing {
		late = &found
	}
	// From videos: nothing for one erased while its comments were read.
	_, err := e.Pool.Exec(ctx, `INSERT INTO comment_counts (video_id, count, read_at, late)
		SELECT id, $2, $3, $4 FROM videos WHERE id = $1
		ON CONFLICT (video_id) DO UPDATE SET count = EXCLUDED.count, read_at = EXCLUDED.read_at, late = EXCLUDED.late`,
		v.id, n, e.now(), late)
	return err
}

const checkRequestsHelp = "Requests of the checks of videos' comments: the page read first, and the rest"

// countCheck counts one full scan. The labels name no channel or video.
func (e *Engine) countCheck(v video, label, found string, last *lastCount, res readResult) {
	if e.Metrics == nil {
		return
	}
	tier, age := string(v.tier), e.ageLabel(v)
	add := func(name, help, key, value string, n int64) {
		if n > 0 {
			e.Metrics.Add(name, help, map[string]string{"tier": tier, "age": age, "count": label, key: value}, float64(n))
		}
	}
	add("yt_comment_checks_total",
		"Checks of videos' comments: the comment count on the page read first against the one at the last check, and what the check found that was new",
		"new", found, 1)
	const newHelp = "New comments and replies that the checks of videos' comments found"
	add("yt_comment_check_new_total", newHelp, "kind", "comment", int64(res.newOnes-res.newReplies))
	add("yt_comment_check_new_total", newHelp, "kind", "reply", int64(res.newReplies))
	add("yt_comment_check_requests_total", checkRequestsHelp, "part", "page", res.pageRequests)
	add("yt_comment_check_requests_total", checkRequestsHelp, "part", "rest", res.restRequests)

	n, ok := res.pageCount()
	if last != nil && last.late != "" {
		next := "other"
		switch {
		case ok && n == last.count:
			next = "same"
		case ok:
			next = "changed"
		}
		e.Metrics.Add("yt_comment_count_late_total",
			"Checks that found something new although the comment count was unchanged: whether the count had changed at the next check",
			map[string]string{"tier": tier, "age": age, "new": last.late, "next": next}, 1)
	}
	// The older counter, for worker.commentCountSkip: tier A's new videos.
	if e.counted(v) && last != nil && last.count > 0 && res.onPage.Exact {
		count, some := "same", "no"
		if n != last.count {
			count = "changed"
		}
		if res.newOnes > 0 {
			some = "yes"
		}
		e.Metrics.Add("yt_comment_count_checks_total",
			"Full comment scans of tier A videos under 3 days old: whether YouTube's comment count changed since the last one, and whether new comments were found",
			map[string]string{"count": count, "new": some}, 1)
	}
}

// countEvents counts why comments' likes and replies went out as events of
// their own (content.metrics).
func (e *Engine) countEvents(c outbox.Counts) {
	if e.Metrics == nil {
		return
	}
	for why, n := range map[string]int64{"first": c.First, "changed": c.Changed, "repeated": c.Repeated, "left_out": c.LeftOut} {
		if n > 0 {
			e.Metrics.Add("yt_outbox_comment_counts_total",
				"Events with a comment's likes and replies: its first ones (content.comment carries the same), a change, or the daily repeat of unchanged ones; left_out: first ones not sent again (worker -leave-out-first-comment-counts)",
				map[string]string{"why": why}, float64(n))
		}
	}
}

// counted: the videos whose scans SkipByCount can skip and
// yt_comment_count_checks_total counts.
func (e *Engine) counted(v video) bool {
	return v.tier == policy.A && e.age(v) < policy.HotCommentsFor
}
