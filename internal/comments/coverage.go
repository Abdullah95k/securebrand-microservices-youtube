package comments

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/db"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/outbox"
)

// finish records that a reading of a video's comments ended: when, how many
// comments are held of how many YouTube shows, and the partial flag. The
// video's coverage goes out in the same transaction, when it is due
// (outbox.CommentCoverage). It returns the completeness in percent.
//
// A scan that stopped at an unchanged comment count (SkipByCount, Light) read
// no comments and doesn't come here.
func (e *Engine) finish(ctx context.Context, v video, res readResult, full bool) (float64, error) {
	pct := 100.0
	err := pgx.BeginFunc(ctx, e.Pool, func(tx pgx.Tx) error {
		// The lock first, then the count and the time (CommentCoverage).
		var id string
		err := tx.QueryRow(ctx, `SELECT id FROM videos WHERE id = $1 FOR NO KEY UPDATE`, v.id).Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil // erased while its comments were read
		}
		if err != nil {
			return err
		}
		var collected int64
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM comments WHERE parent_kind = 'video' AND parent_id = $1 AND deleted_at IS NULL`,
			v.id).Scan(&collected); err != nil {
			return err
		}
		now := e.now()
		reported, _ := countOf(res.displayed)
		if reported != nil && *reported > 0 {
			pct = min(100, 100*float64(collected)/float64(*reported))
		}
		if _, err := tx.Exec(ctx, `UPDATE videos SET comments_complete_pct = $2,
			comments_partial = CASE WHEN $3 THEN true WHEN $4 THEN false ELSE comments_partial END WHERE id = $1`,
			v.id, pct, res.capped || res.left, full && res.complete); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO comment_reads (video_id, read_at, collected, reported) VALUES ($1, $2, $3, $4)
			ON CONFLICT (video_id) DO UPDATE SET read_at = EXCLUDED.read_at, collected = EXCLUDED.collected, reported = EXCLUDED.reported`,
			v.id, now, collected, reported); err != nil {
			return err
		}
		_, err = outbox.New(ctx, now).CommentCoverage(ctx, tx, v.id)
		return err
	})
	if err != nil {
		return 0, fmt.Errorf("comments: recording a reading: %w", err)
	}
	return pct, nil
}

// catchUpKey is the settings key of CatchUp's progress.
const catchUpKey = "comment_coverage_catchup"

type catchUp struct {
	After string `json:"after,omitempty"` // the last video looked at in this pass
	Found bool   `json:"found,omitempty"` // this pass found some
	Done  bool   `json:"done,omitempty"`
}

// CatchUpPerRun is how many videos the scheduler has CatchUp add every 5
// minutes (144,000 a day): the store gets them spread out.
const CatchUpPerRun = 500

// catchUpBatch is how many videos one transaction of CatchUp locks.
const catchUpBatch = 100

// CatchUp sends the coverage of videos whose comments were read before yts
// kept the reading (migration 0038), at most limit a call, once each: their
// last event may still say "not read". The time is that of the last comment
// seen, never later than the real one. It goes through the videos in ID
// order until a whole pass finds none, then does nothing more. It returns
// how many videos it added.
func CatchUp(ctx context.Context, pool *pgxpool.Pool, limit int) (int, error) {
	var st catchUp
	if _, err := db.GetSetting(ctx, pool, catchUpKey, &st); err != nil || st.Done {
		return 0, err
	}
	total := 0
	for total < limit {
		size := min(catchUpBatch, limit-total)
		n := 0
		next := st
		err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
			rows, err := tx.Query(ctx, `SELECT id FROM videos v WHERE id > $1 AND comments_complete_pct IS NOT NULL
					AND NOT EXISTS (SELECT 1 FROM comment_reads r WHERE r.video_id = v.id)
				ORDER BY id LIMIT $2 FOR NO KEY UPDATE`, st.After, size)
			if err != nil {
				return err
			}
			ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
			if err != nil {
				return err
			}
			n = len(ids)
			switch {
			case n == size:
				next.After, next.Found = ids[n-1], true
			case n > 0 || st.Found:
				next = catchUp{} // the end, and this pass found some: look once more
			default:
				next = catchUp{Done: true}
			}
			if _, err := tx.Exec(ctx, `INSERT INTO comment_reads (video_id, read_at, collected, reported)
				SELECT v.id, c.seen, c.held, v.comments_min
				FROM videos v CROSS JOIN LATERAL (SELECT max(last_seen) AS seen, count(*) FILTER (WHERE deleted_at IS NULL) AS held
					FROM comments WHERE parent_kind = 'video' AND parent_id = v.id) c
				WHERE v.id = ANY($1) ON CONFLICT (video_id) DO NOTHING`, ids); err != nil {
				return err
			}
			if _, err := outbox.New(ctx, time.Now()).CommentCoverage(ctx, tx, ids...); err != nil {
				return err
			}
			return db.SetSetting(ctx, tx, catchUpKey, next)
		})
		if err != nil {
			return total, fmt.Errorf("comments: coverage catch-up: %w", err)
		}
		st = next
		total += n
		if n < size {
			break
		}
	}
	return total, nil
}
