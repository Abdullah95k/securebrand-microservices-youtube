package comments

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/queue"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/ytapi"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/ytparse"
)

// The official API gives the views, likes and comment counts of 50 videos
// for one unit, where a comment check takes about 4 requests of the website.
// This reads them shortly before each check and counts whether they would
// have told what the check then found (runbook §36). It only compares: every
// check still runs, and nothing the API gave is stored as a reading.

// CountsEntity is the entity of the one job "counts".
const CountsEntity = "comments"

const (
	countsEvery = 2 * time.Minute
	countsLead  = 4 * time.Minute  // read for the checks due within this
	countsFresh = 15 * time.Minute // older numbers say nothing about a check
	countsAhead = 1000             // at most this many checks ahead: with a backlog, those the queue takes first
)

// apiCount is what the API gave for a video before a check.
type apiCount struct {
	count, views, likes *int64
	at                  time.Time
	base                *int64 // the count at the last check
	late                string // what that check found under an unchanged count
}

// counts reads the numbers of the videos whose comment checks come next.
// Without units, or while Google refuses, the checks simply go on.
func (e *Engine) counts(ctx context.Context, _ queue.Job) (time.Time, error) {
	if !e.APICounts || e.API == nil {
		return time.Time{}, nil // switched off: the job goes
	}
	now := e.now()
	next, err := e.nextChecks(ctx, now)
	if err != nil {
		return time.Time{}, err
	}
	for ids := range slices.Chunk(next, ytapi.MaxIDs) {
		ok, err := e.Units.Take(ctx, now, ytapi.CostVideosList)
		if err != nil || !ok {
			return now.Add(10 * time.Minute), err
		}
		got, err := e.API.VideoCounts(ctx, ids)
		if err != nil {
			refused, uerr := e.Units.Refused(ctx, now, err)
			e.Log.Warn("comment counts over the API failed; the checks go on without", "refused", refused, "err", err)
			return now.Add(10 * time.Minute), uerr
		}
		if err := e.keepAPICounts(ctx, ids, got); err != nil {
			return time.Time{}, err
		}
	}
	return now.Add(countsEvery), nil
}

// nextChecks are the videos whose comment checks the queue takes next and
// that have no fresh numbers for it. First readings are left out: everything
// is new to them. So is spare-time work (P3).
func (e *Engine) nextChecks(ctx context.Context, now time.Time) ([]string, error) {
	rows, err := e.Pool.Query(ctx, `SELECT n.entity_id FROM (
			SELECT s.entity_id, s.last_run, s.priority, s.tier_rank, s.due_at FROM schedule s JOIN videos v ON v.id = s.entity_id
			WHERE s.kind = $1 AND s.priority <= $2 AND s.due_at <= $3 AND s.dead_at IS NULL
			  AND (s.lease_until IS NULL OR s.lease_until < $4) AND v.comments_complete_pct IS NOT NULL
			ORDER BY s.priority, s.tier_rank, s.due_at LIMIT $5) n
		LEFT JOIN api_counts a ON a.video_id = n.entity_id
		WHERE a.read_at IS NULL OR a.read_at <= n.last_run OR a.read_at <= $6
		ORDER BY n.priority, n.tier_rank, n.due_at`,
		queue.KindComments, queue.P2, now.Add(countsLead), now, countsAhead, now.Add(-countsFresh))
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// keepAPICounts stores the numbers of ids. A video the API didn't return
// (private or deleted) gets a row without numbers.
func (e *Engine) keepAPICounts(ctx context.Context, ids []string, got map[string]ytapi.Counts) error {
	n := len(ids)
	comments, views, likes := make([]*int64, n), make([]*int64, n), make([]*int64, n)
	for i, id := range ids {
		c := got[id]
		comments[i], views[i], likes[i] = c.Comments, c.Views, c.Likes
	}
	// From videos: nothing for one erased meanwhile.
	_, err := e.Pool.Exec(ctx, `INSERT INTO api_counts (video_id, count, views, likes, read_at)
		SELECT v.id, x.count, x.views, x.likes, $5
		FROM unnest($1::text[], $2::bigint[], $3::bigint[], $4::bigint[]) AS x(id, count, views, likes) JOIN videos v ON v.id = x.id
		ON CONFLICT (video_id) DO UPDATE SET count = EXCLUDED.count, views = EXCLUDED.views, likes = EXCLUDED.likes, read_at = EXCLUDED.read_at`,
		ids, comments, views, likes, e.now())
	return err
}

// apiCount is what the API gave for this check; nil when it wasn't asked,
// or too long ago.
func (e *Engine) apiCount(ctx context.Context, videoID string) (*apiCount, error) {
	if !e.APICounts || e.API == nil {
		return nil, nil
	}
	var a apiCount
	err := e.Pool.QueryRow(ctx, `SELECT count, views, likes, read_at, base, COALESCE(late, '') FROM api_counts WHERE video_id = $1 AND read_at > $2`,
		videoID, e.now().Add(-countsFresh)).Scan(&a.count, &a.views, &a.likes, &a.at, &a.base, &a.late)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return &a, err
}

// label says what the API's comment count told before the check.
func (a *apiCount) label() string {
	switch {
	case a == nil:
		return "unasked"
	case a.count == nil:
		return "absent"
	case a.base == nil:
		return "unknown"
	case *a.count == *a.base:
		return "same"
	}
	return "changed"
}

// compareAPI counts how the API's numbers differ from those on the page the
// check opened minutes later.
func (e *Engine) compareAPI(a *apiCount, page ytparse.WatchInfo) {
	if a == nil || e.Metrics == nil {
		return
	}
	gap := "5-15m"
	switch d := e.now().Sub(a.at); {
	case d < 2*time.Minute:
		gap = "0-2m"
	case d < 5*time.Minute:
		gap = "2-5m"
	}
	count := func(field string, page ytparse.Count, api *int64) {
		e.Metrics.Add("yt_api_numbers_compare_total",
			"Numbers on the watch page a comment check opened, beside those the official API gave minutes before",
			map[string]string{"field": field, "gap": gap, "result": ytparse.CompareCount(page, api)}, 1)
	}
	count("views", page.Views, a.views)
	count("likes", page.Likes, a.likes)
	count("comments", page.CommentCount, a.count)
}

// checkedAPI counts what a check found beside what the API's count told, and
// keeps that count for the next check to compare.
func (e *Engine) checkedAPI(ctx context.Context, v video, a *apiCount, res readResult) error {
	if !e.APICounts || e.API == nil {
		return nil
	}
	label, found := a.label(), res.found()
	if e.Metrics != nil {
		labels := func(key, value string) map[string]string {
			m := map[string]string{"tier": string(v.tier), "age": e.ageLabel(v)}
			m[key] = value
			return m
		}
		m := labels("count", label)
		m["new"] = found
		e.Metrics.Add("yt_api_comment_checks_total",
			"Checks of videos' comments: the comment count the official API gave minutes before against the one at the last check, and what the check found that was new", m, 1)
		e.Metrics.Add("yt_api_comment_check_requests_total", "Requests of these checks to the website, all together",
			labels("count", label), float64(res.pageRequests+res.restRequests))
		if a != nil && a.late != "" {
			next := map[string]string{"same": "same", "changed": "changed"}[label]
			if next == "" {
				next = "other"
			}
			m := labels("new", a.late)
			m["next"] = next
			e.Metrics.Add("yt_api_comment_count_late_total",
				"Checks that found something new although the official API's comment count was unchanged: whether it had changed at the next check", m, 1)
		}
	}
	if a == nil {
		return nil // what the last check kept still stands
	}
	var late *string
	if label == "same" && found != foundNothing {
		late = &found
	}
	_, err := e.Pool.Exec(ctx, `UPDATE api_counts SET base = $2, late = $3 WHERE video_id = $1`, v.id, a.count, late)
	return err
}
