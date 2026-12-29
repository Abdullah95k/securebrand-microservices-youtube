package collect

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/db"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/queue"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/registry"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/ytapi"
)

// A video's own check notices that it is gone, but an old video's comes once
// a week to once in three months. So a channel that removes many older
// videos at once looked as if it did so over weeks (D-168). The official API
// tells for 50 videos in one call which ones it still has: once a day for
// every held video. It never decides: a video it leaves out gets its own
// check on the website at once, and that one is right.

// Presence says what the API's daily look at every held video is used for.
type Presence string

const (
	PresenceOff     Presence = "off"     // no look
	PresenceCompare Presence = "compare" // counted and kept beside what the videos' own checks find in their time
	PresenceOn      Presence = "on"      // where the API differs, the video's own check comes at once
)

// ParsePresence reads the setting.
func ParsePresence(s string) (Presence, error) {
	switch p := Presence(s); p {
	case PresenceOff, PresenceCompare, PresenceOn:
		return p, nil
	}
	return "", fmt.Errorf("%q is not off, compare or on", s)
}

// PresenceEntity is the entity of the one job "presence".
const PresenceEntity = "videos"

const (
	presenceEvery  = 24 * time.Hour   // from the start of one pass over all videos to the next
	presencePace   = 2 * time.Minute  // between two runs of a pass
	presenceCalls  = 25               // of 50 videos, a run: 200,000 videos take under 6 hours
	presenceWait   = 10 * time.Minute // between passes, without units, and after a failed call
	presenceChecks = 2000             // own checks brought forward in 24 hours, at most
	presenceAgain  = 7 * 24 * time.Hour
)

// presenceKey is the settings key of the pass under way.
const presenceKey = "api_presence"

type presencePass struct {
	Started time.Time `json:"started"`
	After   string    `json:"after,omitempty"` // the last video looked at
	Looked  int       `json:"looked"`
	Absent  int       `json:"absent"` // held as there, not in the API
	Back    int       `json:"back"`   // held as gone, but in the API
	Ended   time.Time `json:"ended,omitzero"`
}

// presence looks at the next videos of the pass. Without units, or while
// Google refuses, it waits, and the videos' own checks go on as ever.
func (s *Service) presence(ctx context.Context, _ queue.Job) (time.Time, error) {
	if s.Presence != PresenceCompare && s.Presence != PresenceOn || s.API == nil {
		return time.Time{}, nil // switched off: the job goes
	}
	now := s.now()
	if err := s.presenceDecided(ctx, now); err != nil {
		return time.Time{}, err
	}
	if s.Presence == PresenceOn {
		if err := s.presenceAsk(ctx, now); err != nil {
			return time.Time{}, err
		}
	}
	var p presencePass
	if _, err := db.GetSetting(ctx, s.Pool, presenceKey, &p); err != nil {
		return time.Time{}, err
	}
	if !p.Ended.IsZero() {
		if p.Started.Add(presenceEvery).After(now) {
			return now.Add(presenceWait), nil // what differs is still asked for and decided
		}
		p = presencePass{}
	}
	if p.Started.IsZero() {
		p.Started = now
	}
	for range presenceCalls {
		held, err := s.presenceNext(ctx, p.After)
		if err != nil {
			return time.Time{}, err
		}
		if len(held) == 0 {
			p.After, p.Ended = "", now
			if s.Log != nil {
				s.Log.Info("every held video was looked at over the official API", "videos", p.Looked, "not_in_api", p.Absent,
					"back_in_api", p.Back, "took", now.Sub(p.Started).Round(time.Minute))
			}
			return now.Add(presenceWait), db.SetSetting(ctx, s.Pool, presenceKey, p)
		}
		ok, err := s.PresenceUnits.Take(ctx, now, ytapi.CostVideoStats)
		if err != nil || !ok {
			return now.Add(presenceWait), err
		}
		ids := make([]string, len(held))
		for i, v := range held {
			ids[i] = v.ID
		}
		has, err := s.API.VideosPresent(ctx, ids)
		if err != nil {
			refused, uerr := s.PresenceUnits.Refused(ctx, now, err)
			if s.Log != nil {
				s.Log.Warn("the look at the videos over the API failed; their own checks go on", "refused", refused, "err", err)
			}
			return now.Add(presenceWait), uerr
		}
		if err := s.presenceKeep(ctx, now, held, has, &p); err != nil {
			return time.Time{}, err
		}
	}
	return now.Add(presencePace), nil
}

// heldVideo is a video and whether its own checks found it gone.
type heldVideo struct {
	ID   string
	Gone bool
}

// presenceNext are the next videos after one, by ID: those of followed
// channels that have checks of their own, or had until they were gone. In
// that order the videos of a channel are spread over many calls.
func (s *Service) presenceNext(ctx context.Context, after string) ([]heldVideo, error) {
	rows, err := s.Pool.Query(ctx, `SELECT v.id, v.removed_at IS NOT NULL FROM videos v JOIN channels c ON c.id = v.channel_id
		WHERE v.id > $1 AND c.status = 'listed' AND (c.kind = $2 OR v.relevant) AND v.last_checked IS NOT NULL
		ORDER BY v.id LIMIT $3`, after, registry.Core, ytapi.MaxIDs)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[heldVideo])
}

// presenceKeep counts one call's answer, keeps where it differs, and moves
// the pass on. A difference that the website has decided against the API
// isn't new again for a week: some videos may never be in it.
func (s *Service) presenceKeep(ctx context.Context, now time.Time, held []heldVideo, has map[string]bool, p *presencePass) error {
	var ids []string
	var api []bool
	next := *p
	for _, v := range held {
		next.Looked++
		if has[v.ID] != v.Gone {
			continue
		}
		ids, api = append(ids, v.ID), append(api, has[v.ID])
		if v.Gone {
			next.Back++
		} else {
			next.Absent++
		}
	}
	next.After = held[len(held)-1].ID
	err := pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		// From videos: nothing for one erased meanwhile.
		if _, err := tx.Exec(ctx, `INSERT INTO api_presence AS p (video_id, api_has, since)
			SELECT v.id, x.has, $3 FROM unnest($1::text[], $2::boolean[]) AS x(id, has) JOIN videos v ON v.id = x.id
			ON CONFLICT (video_id) DO UPDATE SET api_has = EXCLUDED.api_has, since = EXCLUDED.since, asked_at = NULL, decided_at = NULL, was_right = NULL
			WHERE p.api_has <> EXCLUDED.api_has OR p.was_right OR p.decided_at < $4`,
			ids, api, now, now.Add(-presenceAgain)); err != nil {
			return err
		}
		return db.SetSetting(ctx, tx, presenceKey, next)
	})
	if err != nil {
		return err
	}
	*p = next
	if s.Metrics != nil {
		for _, v := range held {
			s.Metrics.Add("yt_api_video_looks_total",
				"Held videos looked at over the official API, once a day each: how yts holds them, and whether the API has them",
				map[string]string{"held": there(!v.Gone), "api": there(has[v.ID])}, 1)
		}
	}
	return nil
}

func there(yes bool) string {
	if yes {
		return "there"
	}
	return "gone"
}

// presenceAsk brings the own checks of the videos forward about which the
// API and yts differ, the oldest differences first. One that has not decided
// after a day is asked again, after those that weren't asked yet.
func (s *Service) presenceAsk(ctx context.Context, now time.Time) error {
	rows, err := s.Pool.Query(ctx, `SELECT video_id FROM api_presence WHERE decided_at IS NULL AND (asked_at IS NULL OR asked_at <= $1)
		ORDER BY asked_at NULLS FIRST, since, video_id LIMIT GREATEST(0, $2 - (SELECT count(*) FROM api_presence WHERE asked_at > $1))`,
		now.Add(-24*time.Hour), presenceChecks)
	if err != nil {
		return err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	for _, id := range ids {
		asked, err := s.lookNow(ctx, id)
		if err != nil {
			return err
		}
		if !asked {
			continue // its own check has just looked: that one, or its second look, may decide
		}
		if _, err := s.Pool.Exec(ctx, `UPDATE api_presence SET asked_at = $2 WHERE video_id = $1`, id, now); err != nil {
			return err
		}
	}
	return nil
}

// presenceDecided notes who was right about the videos that their own check
// has looked at since: the video is there, or was gone at two looks.
func (s *Service) presenceDecided(ctx context.Context, now time.Time) error {
	rows, err := s.Pool.Query(ctx, `UPDATE api_presence p SET decided_at = $1, was_right = p.api_has = (v.removed_at IS NULL)
		FROM videos v WHERE v.id = p.video_id AND p.decided_at IS NULL AND v.last_checked > p.since
			AND (v.removed_at IS NOT NULL OR v.missed_checks = 0)
		RETURNING p.api_has, p.was_right`, now)
	if err != nil {
		return err
	}
	var has, right bool
	_, err = pgx.ForEachRow(rows, []any{&has, &right}, func() error {
		if s.Metrics != nil {
			s.Metrics.Add("yt_api_video_looks_decided_total",
				"Videos about which the official API and yts differed, by what the API said and what their own check on the website then found",
				map[string]string{"api": there(has), "website": there(has == right)}, 1)
		}
		return nil
	})
	return err
}
