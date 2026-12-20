// Package found makes YouTube channels that discovery came across into
// candidates for the candidate check: from another collector's hand-off, a
// link on another channel's About panel or in a commenter's profile, or a
// mention in a video's title or description (the owner, 20 December:
// discovery made more complete, and "All types of discovery should always be
// on"). It sits below the writer and discovery so both can use it.
package found

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/outbox"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/privacy"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/queue"
)

// Sources of candidates found this way (candidates.sources).
const (
	SourceHandIn  = "handoff" // another collector's discovery.candidate aimed at yt
	SourceLink    = "link"    // linked from a channel's About panel or description, or a commenter's profile
	SourceMention = "mention" // an @handle or channel link in a video's title or description
)

// Own is the found_by of inputs yts found itself.
const Own = "yts"

// HandOff is who handed a candidate in, and how they found it.
type HandOff struct {
	By     string // the collector: fbs, igs, tks
	From   string // its platform code: fb, ig, tt
	Source string // the contract's Source name, such as SOURCE_PROFILE_LINK
}

// Channel makes channelID a candidate found through source (h: the
// hand-off, nil for yts's own finds), unless it is listed or erased, and
// queues its check (P3). A candidate already waiting counts it as another
// sighting and gains the source. It reports whether the candidate is new.
// There is no daily limit (D-008: no caps in production).
func Channel(ctx context.Context, pool *pgxpool.Pool, sup *privacy.Suppressor, channelID, source string, h *HandOff, now time.Time) (bool, error) {
	if !IsChannelID(channelID) || sup != nil && sup.Suppressed(privacy.Channel, channelID) {
		return false, nil
	}
	var status string
	err := pool.QueryRow(ctx, `SELECT status FROM channels WHERE id = $1`, channelID).Scan(&status)
	if err == nil && status == "listed" {
		return false, nil
	}
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return false, err
	}
	var by, from, how *string
	if h != nil {
		by, from, how = nz(h.By), nz(h.From), nz(h.Source)
	}
	ev := outbox.New(ctx, now)
	var isNew bool
	err = pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE candidates SET hits = hits + 1, last_found = $2,
				sources = CASE WHEN $3 = ANY(sources) THEN sources ELSE array_append(sources, $3::text) END,
				handoff_by = COALESCE(handoff_by, $4), handoff_from = COALESCE(handoff_from, $5),
				handoff_source = COALESCE(handoff_source, $6)
			WHERE channel_id = $1`, channelID, now, source, by, from, how)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			if _, err := tx.Exec(ctx, `INSERT INTO candidates (channel_id, first_found, last_found, sources, handoff_by, handoff_from, handoff_source)
				VALUES ($1, $2, $2, ARRAY[$3::text], $4, $5, $6) ON CONFLICT (channel_id) DO NOTHING`,
				channelID, now, source, by, from, how); err != nil {
				return err
			}
			isNew = true
		}
		_, err = ev.Content(ctx, tx, outbox.Candidates, channelID)
		return err
	})
	if err != nil || !isNew {
		return false, err
	}
	_, err = queue.Ensure(ctx, pool, queue.KindCandidate, channelID, channelID, queue.P3, now)
	return true, err
}

// Input keeps a handle or youtube.com address that names a channel without
// its ID, and queues its resolution (job handin, P3), once per input. by is
// the collector that found it (Own for yts); source is the contract's
// Source name for another collector's, or SourceLink / SourceMention for
// yts's own.
func Input(ctx context.Context, pool *pgxpool.Pool, input, by, from, source string, now time.Time) error {
	tag, err := pool.Exec(ctx, `INSERT INTO candidate_inputs (input, found_by, from_platform, source, first_seen)
		VALUES ($1, $2, $3, $4, $5) ON CONFLICT (input) DO NOTHING`, input, by, nz(from), nz(source), now)
	if err != nil || tag.RowsAffected() == 0 {
		return err
	}
	_, err = queue.Ensure(ctx, pool, queue.KindHandIn, input, "", queue.P3, now)
	return err
}

// IsChannelID reports whether s is a channel ID ("UC" and 22 more).
func IsChannelID(s string) bool {
	return len(s) == 24 && s[0] == 'U' && s[1] == 'C'
}

func nz(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}
