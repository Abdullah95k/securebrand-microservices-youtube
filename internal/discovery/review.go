package discovery

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/privacy"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/queue"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/ytapi"
)

// ReviewEntity is the entity of the one job "review".
const ReviewEntity = "candidates"

const (
	reviewSample = 3000               // channels compared, all in all
	reviewRecent = 7 * 24 * time.Hour // how long ago the check may have been: a channel changes
	reviewPause  = 10 * time.Minute
)

// review reviews channels over the official API (the owner, 29 December,
// D-171: the API is for finding and reviewing channels): the channel's page,
// 50 for one unit, and its latest 50 uploads' titles and dates, one unit a
// channel. It judges by the rules of the website's check (judge). For now
// only channels that the check has just decided are reviewed, to compare the
// two, and nothing follows from it (table api_reviews: the outcome, never a
// title or description; deleted after 30 days). The owner's lists stay out,
// as the check follows them whatever it finds.
func (r *Runner) review(ctx context.Context, _ queue.Job) (time.Time, error) {
	if !r.CompareReviews || r.API == nil {
		return time.Time{}, nil // switched off: the job goes
	}
	now := r.now()
	ids, err := r.unreviewed(ctx, now)
	if err != nil {
		return time.Time{}, err
	}
	if len(ids) == 0 {
		return now.Add(reviewPause), nil
	}
	ask := make([]string, 0, len(ids))
	for _, id := range ids {
		if r.Sup == nil || !r.Sup.Suppressed(privacy.Channel, id) {
			ask = append(ask, id)
		}
	}
	if len(ask) == 0 {
		return now.Add(reviewPause), nil
	}
	if ok, err := r.Units.Take(ctx, now, ytapi.CostChannelsList); err != nil || !ok {
		return now.Add(time.Hour), err
	}
	chs, err := r.API.ChannelsList(ctx, ask)
	if err != nil {
		return r.reviewFailed(ctx, now, err)
	}
	byID := map[string]ytapi.Channel{}
	for _, c := range chs {
		byID[c.ID] = c
	}
	for _, id := range ask {
		c, ok := byID[id]
		if !ok {
			if _, err := r.Pool.Exec(ctx, storeReview, id, now, nil, nil, "channel not found", nil, nil, nil, nil); err != nil {
				return time.Time{}, err
			}
			continue
		}
		var ups []ytapi.Upload
		read := true
		if c.Videos != 0 {
			if ok, err := r.Units.Take(ctx, now, ytapi.CostPlaylistItems); err != nil || !ok {
				return now.Add(time.Hour), err
			}
			if ups, read, err = r.API.LatestUploads(ctx, c.Uploads); err != nil {
				return r.reviewFailed(ctx, now, err)
			}
		}
		if err := r.reviewed(ctx, c, ups, read, now); err != nil {
			return time.Time{}, err
		}
	}
	return now.Add(time.Minute), nil
}

// reviewFailed stops the run: until Google allows calls again when it
// refused this one, else for a few minutes.
func (r *Runner) reviewFailed(ctx context.Context, now time.Time, callErr error) (time.Time, error) {
	refused, err := r.Units.Refused(ctx, now, callErr)
	r.Log.Warn("a review over the API failed", "refused", refused, "err", callErr)
	if refused {
		return now.Add(time.Hour), err
	}
	return now.Add(reviewPause), nil
}

// unreviewed are the next channels to compare: those whose check was last.
func (r *Runner) unreviewed(ctx context.Context, now time.Time) ([]string, error) {
	rows, err := r.Pool.Query(ctx, `SELECT channel_id FROM candidates c
		WHERE status IN ('checked', 'no_match') AND checked_at > $1 AND list_kind IS NULL
		  AND NOT EXISTS (SELECT 1 FROM api_reviews a WHERE a.channel_id = c.channel_id)
		ORDER BY checked_at DESC, channel_id
		LIMIT LEAST($2, GREATEST(0, $3 - (SELECT count(*) FROM api_reviews)))`, now.Add(-reviewRecent), ytapi.MaxIDs, reviewSample)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

const storeReview = `INSERT INTO api_reviews (channel_id, reviewed_at, kind, tier, decision, channel_score, follow_score, relevance_score, uploads)
	VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9) ON CONFLICT (channel_id) DO NOTHING`

// reviewed judges a channel by the API's answers and stores the outcome.
func (r *Runner) reviewed(ctx context.Context, c ytapi.Channel, ups []ytapi.Upload, read bool, now time.Time) error {
	rows, err := r.Pool.Query(ctx, foundTitles, c.ID)
	if err != nil {
		return err
	}
	f := facts{Country: siteCountry(c.Country), Own: c.Title + "\n" + c.Description + "\n" + c.Keywords, Subscribers: c.Subscribers}
	if f.Found, err = pgx.CollectRows(rows, pgx.RowTo[string]); err != nil {
		return err
	}
	for _, u := range ups {
		f.Recent = append(f.Recent, u.Title)
		if u.PublishedAt.After(f.Newest) {
			f.Newest = u.PublishedAt
		}
		if now.Sub(u.PublishedAt) <= 90*24*time.Hour {
			f.Uploads90++
		}
	}
	v := r.judge(f)
	var kind, tier *string
	if v.List {
		kind, tier = &v.Kind, nz(string(atMostC(v.Tier)))
	}
	var uploads *int
	if n := len(ups); read {
		uploads = &n
	}
	_, err = r.Pool.Exec(ctx, storeReview, c.ID, now, kind, tier, v.Why, v.Score.Total, v.Score.FollowScore(), v.Relevance, uploads)
	return err
}

// siteCountry is the API's country as the website shows it.
func siteCountry(code string) string {
	if code == "IQ" {
		return "Iraq"
	}
	return code
}
