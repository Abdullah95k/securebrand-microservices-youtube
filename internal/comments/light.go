package comments

import (
	"context"
	"time"
)

// Light checks (the owner, 29 December): a check of a video's comments stops
// at the page that is read first when its comment count says that nothing is
// new, 1 request instead of 3 or 4 (runbook §34). A full check still comes
// at least once a day while the video is under 7 days old, and once a week
// after that: a comment deleted and one added leave the count as it was, the
// count can lag, and likes and edits don't show in it.

const (
	lightDay  = 24 * time.Hour
	lightWeek = 7 * lightDay
	// lightSlack is how much later than that a full check may come when it
	// doesn't fall on a check: each runs a little after its time, and without
	// it the last one within the day would have to be the full one.
	lightSlack = time.Hour
)

// lightNow says whether this check may stop at the page: the channel's tier
// is on and no client watches it, the last full check's count can be trusted,
// and the next check still comes in time to be a full one.
func (e *Engine) lightNow(v video, last *lastCount) bool {
	// A count under which the last full check found something new lags: not
	// trusted before a full check finds nothing more.
	if !e.Light[v.tier] || v.hot || last == nil || last.late != "" {
		return false
	}
	age := e.age(v)
	full := lightDay
	if age >= lightWeek {
		full = lightWeek // from 30 days on the checks are a month apart, so all are full
	}
	next := e.now().Add(e.interval(v, age))
	return !next.After(last.at.Add(full + lightSlack))
}

// stopsAtPage says whether the page a check opened shows what it showed at
// the last full check, so that the rest needn't be read.
func (e *Engine) stopsAtPage(ctx context.Context, v video, res readResult, sectionToken string) (bool, error) {
	if !v.light {
		return res.onPage.Exact && res.onPage.Min == *v.skipAt, nil
	}
	n, ok := res.pageCount()
	if !ok || n != *v.skipAt || sectionToken == "" {
		return false, nil // without a section comments are off: the check ends by itself, and is counted as such
	}
	if n > 0 {
		return true, nil
	}
	// No count means no comments, unless yts holds some.
	var held bool
	err := e.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM comments WHERE parent_kind = $1 AND parent_id = $2 AND deleted_at IS NULL)`,
		v.kind, v.id).Scan(&held)
	return !held, err
}

// countStopped counts a check that stopped at the page. The labels name no
// channel or video.
func (e *Engine) countStopped(v video, last *lastCount, res readResult) {
	if e.Metrics == nil {
		return
	}
	labels := func() map[string]string {
		return map[string]string{"tier": string(v.tier), "age": e.ageLabel(v), "count": res.countLabel(false, last)}
	}
	e.Metrics.Add("yt_comment_checks_stopped_total",
		"Checks of videos' comments that stopped at the page read first, as its comment count was that of the last full check (worker -light-comment-checks); not in yt_comment_checks_total",
		labels(), 1)
	page := labels()
	page["part"] = "page"
	e.Metrics.Add("yt_comment_check_requests_total", checkRequestsHelp, page, float64(res.pageRequests))
}
