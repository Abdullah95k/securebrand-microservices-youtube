package discovery

import (
	"context"
	"math"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/iraq"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/privacy"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/queue"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/ytapi"
)

// LookEntity is the entity of the one job "look".
const LookEntity = "candidates"

const (
	lookCalls = 10 // calls a run, of 50 channels each
	// lookUnknown is the place of a channel without a first look: behind
	// those that name Iraq as their country (0.5 and more), before most that
	// only mention it, so that the checks go on when the API doesn't answer.
	lookUnknown = `0.25`
	recentShown = 30 // about the uploads on a Videos tab's first page, which the check reads
)

// look has a first look at the channels that wait for their check: 50 for
// one unit of the official API, so that all of them are looked at within
// hours, where the website takes about 3 requests each. Only the order of
// the checks comes from it (PaceChecks); the check itself reads the website
// and decides, as without the API. Without units, or while Google refuses,
// the order stays as it is.
func (r *Runner) look(ctx context.Context, _ queue.Job) (time.Time, error) {
	if !r.Look || r.API == nil {
		return time.Time{}, nil // switched off: the job goes
	}
	now := r.now()
	for range lookCalls {
		ids, err := r.unlooked(ctx)
		if err != nil {
			return time.Time{}, err
		}
		if len(ids) == 0 {
			return now.Add(10 * time.Minute), nil
		}
		ok, err := r.Units.Take(ctx, now, ytapi.CostChannelsList)
		if err != nil || !ok {
			return now.Add(time.Hour), err
		}
		ask := make([]string, 0, len(ids))
		for _, id := range ids {
			if isChannelID(id) && (r.Sup == nil || !r.Sup.Suppressed(privacy.Channel, id)) {
				ask = append(ask, id)
			}
		}
		chs, err := r.API.ChannelsList(ctx, ask)
		if err != nil {
			refused, uerr := r.Units.Refused(ctx, now, err)
			r.Log.Warn("first look over the API failed; the checks keep their order", "refused", refused, "err", err)
			if refused {
				return now.Add(time.Hour), uerr
			}
			return now.Add(10 * time.Minute), nil
		}
		if err := r.looked(ctx, ids, chs, now); err != nil {
			return time.Time{}, err
		}
		if len(ids) < ytapi.MaxIDs {
			return now.Add(10 * time.Minute), nil
		}
	}
	return now.Add(time.Minute), nil
}

// unlooked are the next channels to look at, those found most often first.
func (r *Runner) unlooked(ctx context.Context) ([]string, error) {
	rows, err := r.Pool.Query(ctx, `SELECT channel_id FROM candidates WHERE status = 'new' AND looked_at IS NULL
		ORDER BY hits DESC, first_found LIMIT $1`, ytapi.MaxIDs)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// looked stores the scores of ids. One the API didn't return (it is gone,
// or wasn't asked for) gets 0 and is checked last.
func (r *Runner) looked(ctx context.Context, ids []string, chs []ytapi.Channel, now time.Time) error {
	// What the website's searches found of them (the API's own hits stay out).
	rows, err := r.Pool.Query(ctx, `SELECT c.id, h.title FROM unnest($1::text[]) AS c(id) CROSS JOIN LATERAL (
			SELECT DISTINCT title FROM search_hits WHERE channel_id = c.id AND engine <> 'api' AND title <> '' LIMIT 50) h`, ids)
	if err != nil {
		return err
	}
	found := map[string][]string{}
	var id, title string
	if _, err := pgx.ForEachRow(rows, []any{&id, &title}, func() error {
		found[id] = append(found[id], title)
		return nil
	}); err != nil {
		return err
	}
	byID := map[string]float64{}
	for _, c := range chs {
		byID[c.ID] = r.lookScore(c, found[c.ID], now)
	}
	scores := make([]float64, len(ids))
	for i, id := range ids {
		scores[i] = byID[id]
	}
	_, err = r.Pool.Exec(ctx, `UPDATE candidates c SET looked_at = $3, look_score = x.score
		FROM unnest($1::text[], $2::float8[]) AS x(id, score) WHERE c.channel_id = x.id`, ids, scores, now)
	return err
}

// lookScore estimates the follow score a check would give, from the
// channel's page and the titles the website's searches found.
func (r *Runner) lookScore(c ytapi.Channel, titles []string, now time.Time) float64 {
	if c.Videos == 0 {
		return 0
	}
	country := c.Country
	if country == "IQ" {
		country = "Iraq" // as the website shows it
	}
	own := c.Title + "\n" + c.Description + "\n" + c.Keywords
	all, matching := own, 0
	for _, t := range titles {
		all += "\n" + t
		if ok, _ := r.Write.Match(t); ok {
			matching++
		}
	}
	_, matched := r.Write.Match(all)
	shown := float64(recentShown)
	if c.Videos > 0 {
		shown = math.Min(shown, float64(c.Videos))
	}
	relevance := iraq.Score(iraq.Signals(country, own), len(r.Write.ContractIDs(all, matched)), math.Min(1, float64(matching)/shown))
	return ScoreChannel(Signals{Subscribers: c.Subscribers, Relevance: &relevance}, now).FollowScore()
}
