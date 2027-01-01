package comments

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/archive"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/db"
)

// A comment's first text is in comments alone until the comment changes
// (since January 2027): comment_versions then gets that first text and the
// new one. Before, every comment's first text was stored twice, and nearly
// all of comment_versions was such copies.

// keepFirstText puts comment $1's first text into comment_versions, before
// the comment changes at $2. One there already stays as it is, and is
// locked (the update changes nothing), so that RemoveFirstTexts can't take
// it away while the comment changes. A month that the archive has taken has
// no partition any more: a comment first seen so long ago gets the time of
// the change.
var keepFirstText = fmt.Sprintf(`INSERT INTO comment_versions (comment_id, version, seen_at, text, edited)
	SELECT id, 1, CASE WHEN first_seen > $2::timestamptz - interval '%d months' THEN first_seen ELSE $2 END, text, edited
	FROM comments WHERE id = $1 AND version = 1
	ON CONFLICT (comment_id, version, seen_at) DO UPDATE SET version = EXCLUDED.version`, archive.AfterMonths)

// firstTextsKey is the settings key of RemoveFirstTexts' progress.
const firstTextsKey = "comment_first_texts"

type firstTexts struct {
	// Where this pass is: a partition of comment_versions, and its next page.
	Partition string `json:"partition,omitempty"`
	Page      int64  `json:"page,omitempty"`
	Found     bool   `json:"found,omitempty"` // this pass removed some
	Removed   int64  `json:"removed,omitempty"`
	Done      bool   `json:"done,omitempty"`
}

const (
	// FirstTextsPerRun is how many pages (8 KB, about 50 rows) the scheduler
	// has RemoveFirstTexts look at every minute: 10 million rows take about
	// 4 hours.
	FirstTextsPerRun = 1000
	// firstTextsBatch is how many pages one transaction looks at.
	firstTextsBatch = 50
)

// RemoveFirstTexts removes the copies of first texts that comment_versions
// holds from before: only of comments that never changed, and only rows that
// say nothing comments doesn't (the same text, mark and time). It goes
// through the table in the order it lies on the disk, up to limit pages a
// call, so each page is written once (by comment ID the same pages would be
// written again and again), until a whole pass removes none; then it does
// nothing more. It only reads comments. It returns how many rows it
// removed, and whether it is done.
func RemoveFirstTexts(ctx context.Context, pool *pgxpool.Pool, limit int64) (int64, bool, error) {
	var st firstTexts
	if _, err := db.GetSetting(ctx, pool, firstTextsKey, &st); err != nil || st.Done {
		return 0, st.Done, err
	}
	before := st.Removed
	for left := limit; left > 0 && !st.Done; {
		next, pages, err := removeFirstTexts(ctx, pool, st, min(firstTextsBatch, left))
		if err != nil {
			return st.Removed - before, false, fmt.Errorf("comments: removing copies of first texts: %w", err)
		}
		st = next
		left -= pages // none for an empty partition, and at the end of a pass
	}
	return st.Removed - before, st.Done, nil
}

// removeFirstTexts looks at up to size pages from where st is, and returns
// where it is then and how many it looked at.
func removeFirstTexts(ctx context.Context, pool *pgxpool.Pool, st firstTexts, size int64) (firstTexts, int64, error) {
	next := st
	var pages int64
	err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		// The partition this pass is at, or the first after it.
		var name string
		var all int64
		err := tx.QueryRow(ctx, `SELECT c.relname, pg_relation_size(c.oid) / current_setting('block_size')::bigint
			FROM pg_inherits i JOIN pg_class c ON c.oid = i.inhrelid
			WHERE i.inhparent = 'comment_versions'::regclass AND (c.relname > $1 OR c.relname = $1
				AND pg_relation_size(c.oid) / current_setting('block_size')::bigint > $2)
			ORDER BY c.relname COLLATE "C" LIMIT 1`, st.Partition, st.Page).Scan(&name, &all)
		if errors.Is(err, pgx.ErrNoRows) {
			// The end. A pass that removed some is followed by another: it
			// may have left rows that were being changed.
			next = firstTexts{Removed: st.Removed, Done: !st.Found}
			return db.SetSetting(ctx, tx, firstTextsKey, next)
		}
		if err != nil {
			return err
		}
		from := st.Page
		if name != st.Partition {
			from = 0
		}
		to := min(from+size, all)
		pages = to - from
		next.Partition, next.Page = name, to
		if pages > 0 {
			table := pgx.Identifier{name}.Sanitize()
			// First lock the rows. One that a job holds is skipped: its
			// comment is changing right now.
			rows, err := tx.Query(ctx, fmt.Sprintf(`SELECT comment_id FROM %s WHERE ctid >= '(%d,0)'::tid AND ctid < '(%d,0)'::tid AND version = 1
				FOR UPDATE SKIP LOCKED`, table, from, to))
			if err != nil {
				return err
			}
			ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
			if err != nil {
				return err
			}
			// Then, in a statement of its own, compare them with comments as
			// they are now that no job can change a comment of these
			// without waiting.
			tag, err := tx.Exec(ctx, fmt.Sprintf(`DELETE FROM %s v USING comments c
				WHERE v.ctid >= '(%d,0)'::tid AND v.ctid < '(%d,0)'::tid AND v.version = 1 AND v.comment_id = ANY($1)
					AND c.id = v.comment_id AND c.version = 1 AND c.text = v.text AND c.edited = v.edited AND c.first_seen = v.seen_at`,
				table, from, to), ids)
			if err != nil {
				return err
			}
			next.Removed += tag.RowsAffected()
			next.Found = st.Found || tag.RowsAffected() > 0
		}
		return db.SetSetting(ctx, tx, firstTextsKey, next)
	})
	return next, pages, err
}
