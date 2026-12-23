// Package erasure carries out erasure requests and keeps them in force.
//
// Since the owner's D-098 (20 December) a request comes from the client
// service on lifecycle.erasure.v1 and names a YouTube account and its
// replacement: the account's personal data is deleted and its content is
// kept under the replacement (personal.go, consumer.go), in the database
// and in the raw files kept for good (rawscrub). Each request runs twice:
// again SecondPass after the first, once every replica's suppression list
// has refreshed, for what a replica stored meanwhile. Each step is logged
// in erasure_audit with row counts only (no personal data), and the
// request's raw target is cleared after the second pass (only its keyed
// hash stays). Once it is finished everywhere, it is answered on
// lifecycle.erasure_outcomes.v1 (outcome.go).
//
// A daily audit (which production may pause) checks that nothing on the
// suppression list is in the database, and erases again whatever came back
// (for example after a backup was restored): personal data for an account
// erased under D-098, everything for an entry made before it (the older
// delete-everything erasure, kept only for those entries).
//
// Optional time-based retention and redaction of deleted comments run only
// if switched on (they are off: everything is kept, D18, D26).
package erasure

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/media"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/privacy"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/queue"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/rawscrub"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/webhook"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/worker"
)

// KindErasure is the job that carries out a request (entity: request ID).
const KindErasure = "erasure"

// SecondPass is how long after its first pass a request runs again (the
// master, 20 December: "Run each request a second time about 10 minutes
// after the first, after every replica's suppression list has refreshed").
// Every process that stores data refreshes its list at least every minute.
const SecondPass = 10 * time.Minute

// Service runs erasures.
type Service struct {
	Pool  *pgxpool.Pool
	Keyer *privacy.Keyer
	Sup   *privacy.Suppressor
	Log   *slog.Logger
	Media media.Store // stored images; nil: no storage configured
	// Raw is the raw bucket: the files kept for good that name the
	// account are rewritten. nil: no raw bucket configured.
	Raw rawscrub.Store
	// Now stamps the events of records published again; nil: time.Now.
	Now func() time.Time
	// Webhooks: tell the receiving systems about each erasure (an
	// "erasure" event; its ID is removed once delivered).
	Webhooks bool
}

// Handlers maps the erasure job kind to its handler.
func (s *Service) Handlers() map[string]worker.Handler {
	return map[string]worker.Handler{KindErasure: s.run}
}

func (s *Service) run(ctx context.Context, j queue.Job) (time.Time, error) {
	var kind, status string
	var target, replacement *string
	var since *float64 // seconds since the first pass, by the database's clock
	err := s.Pool.QueryRow(ctx, `SELECT kind, target, status, replacement, EXTRACT(EPOCH FROM now() - first_pass_at)::float8
		FROM erasure_requests WHERE id = $1`, j.EntityID).
		Scan(&kind, &target, &status, &replacement, &since)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && (status == "done" || status == "recorded") {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, err
	}
	var reqID int64
	fmt.Sscan(j.EntityID, &reqID)
	if kind != KindAccount {
		// A request made before D-098 (by an admin, deleting everything)
		// is not carried out any more.
		_, err := s.Pool.Exec(ctx, `UPDATE erasure_requests SET status = 'failed', error = $2 WHERE id = $1`, j.EntityID,
			"replaced by D-098: requests come from lifecycle.erasure.v1, and only personal data is erased")
		return time.Time{}, err
	}
	if target == nil || replacement == nil {
		return time.Time{}, errors.New("erasure: the request has no account or no replacement")
	}
	if since != nil {
		if wait := SecondPass - time.Duration(*since*float64(time.Second)); wait > 0 {
			return time.Now().Add(wait), nil // the second pass is not due yet
		}
	}
	rep, err := s.runAccount(ctx, reqID, *target, *replacement)
	if err != nil {
		return time.Time{}, err
	}
	if since == nil {
		// The first pass: again in SecondPass, for what a replica whose
		// suppression list was not refreshed yet stored meanwhile.
		if _, err := s.Pool.Exec(ctx, `UPDATE erasure_requests SET first_pass_at = now(), error = NULL WHERE id = $1`, j.EntityID); err != nil {
			return time.Time{}, err
		}
		s.audit(ctx, reqID, "first pass done; second pass due", 1)
		return time.Now().Add(SecondPass), nil
	}
	if s.Webhooks {
		if err := webhook.Emit(ctx, s.Pool, webhook.Erasure, "erasure:"+j.EntityID, "",
			map[string]any{"kind": KindAccount, "id": *target, "replacement": rep, "request_id": reqID}); err != nil {
			return time.Time{}, err
		}
	}
	if _, err := s.Pool.Exec(ctx, `UPDATE erasure_requests SET status = 'done', done_at = now(), target = NULL, error = NULL,
		replacement = $2, held = COALESCE(held, false), outbox_mark = (SELECT COALESCE(max(id), 0) FROM event_outbox) WHERE id = $1`, j.EntityID, rep); err != nil {
		return time.Time{}, err
	}
	s.audit(ctx, reqID, "second pass done; account ID cleared", 1)
	s.Log.Info("erasure done", "request", reqID)
	return time.Time{}, nil
}

func (s *Service) audit(ctx context.Context, reqID int64, step string, rows int64) {
	_, _ = s.Pool.Exec(ctx, `INSERT INTO erasure_audit (request_id, step, rows) VALUES ($1, $2, $3)`, reqID, step, rows)
}

type step struct {
	name string
	sql  string
}

// Erase deletes everything stored about one target, in one transaction,
// logging each step's row count under reqID (0 for audit re-erasures). It
// is the erasure made before D-098, now used only by the audit, for
// suppression entries without a replacement.
func (s *Service) Erase(ctx context.Context, reqID int64, kind, id string) error {
	var steps []step
	switch kind {
	case privacy.Author:
		steps = []step{
			{"outbox events", `DELETE FROM event_outbox WHERE kind = 'author' AND entity_id = $1
				OR kind IN ('comment', 'comment_metrics') AND entity_id IN (SELECT id FROM comments WHERE author_id = $1)
				OR kind = 'xcandidate' AND partition_key = $1`},
			{"outbox state", `DELETE FROM outbox_state WHERE kind = 'author' AND entity_id = $1
				OR kind = 'comment' AND entity_id IN (SELECT id FROM comments WHERE author_id = $1)
				OR kind = 'xcandidate' AND entity_id IN (SELECT ref FROM platform_links WHERE channel_id = $1)`},
			{"platform links", `DELETE FROM platform_links WHERE channel_id = $1`},
			{"comment versions", `DELETE FROM comment_versions WHERE comment_id IN (SELECT id FROM comments WHERE author_id = $1)`},
			{"comments", `DELETE FROM comments WHERE author_id = $1`},
			{"author profiles", `DELETE FROM author_profiles WHERE author_id = $1`},
			{"author badges", `DELETE FROM author_badges WHERE author_id = $1`},
			{"graph", `DELETE FROM channel_links_graph WHERE from_channel = $1 AND relation = 'commenter'`},
			{"media outbox events", `DELETE FROM event_outbox WHERE kind IN ('media', 'media_ready', 'media_deleted') AND entity_id IN (
				SELECT kind || ':' || entity_id || ':' || left(sha256, 16) FROM media WHERE kind = 'author_avatar' AND entity_id = $1)`},
			{"media acknowledgements", `DELETE FROM media_acks WHERE (kind, entity_id, sha256) IN (
				SELECT kind, entity_id, sha256 FROM media WHERE kind = 'author_avatar' AND entity_id = $1)`},
			{"media", `DELETE FROM media WHERE kind = 'author_avatar' AND entity_id = $1`},
			{"profile picture checks", `DELETE FROM author_avatar_checks WHERE author_id = $1`},
			{"jobs", `DELETE FROM schedule WHERE kind = 'enrich' AND entity_id = $1
				OR kind = 'media' AND entity_id = 'author_avatar:' || $1`},
			{"author", `DELETE FROM authors WHERE id = $1`},
		}
	case privacy.Channel:
		steps = []step{
			// The channel's events, and its videos', posts', playlists' and
			// their comments' (keyed by their post).
			{"outbox events", `DELETE FROM event_outbox WHERE partition_key = $1 OR partition_key IN (
				SELECT id FROM videos WHERE channel_id = $1 UNION ALL SELECT id FROM posts WHERE channel_id = $1
				UNION ALL SELECT id FROM playlists WHERE channel_id = $1)`},
			{"outbox state", `DELETE FROM outbox_state WHERE kind IN ('channel', 'candidate') AND entity_id = $1
				OR kind = 'xcandidate' AND entity_id IN (SELECT ref FROM platform_links WHERE channel_id = $1)
				OR kind IN ('video', 'comment_coverage') AND entity_id IN (SELECT id FROM videos WHERE channel_id = $1)
				OR kind = 'post' AND entity_id IN (SELECT id FROM posts WHERE channel_id = $1)
				OR kind = 'playlist' AND entity_id IN (SELECT id FROM playlists WHERE channel_id = $1)
				OR kind = 'comment' AND entity_id IN (SELECT id FROM comments WHERE channel_id = $1)`},
			{"comment versions", `DELETE FROM comment_versions WHERE comment_id IN (SELECT id FROM comments WHERE channel_id = $1)`},
			{"comments", `DELETE FROM comments WHERE channel_id = $1`},
			{"video snapshots", `DELETE FROM video_snapshots WHERE video_id IN (SELECT id FROM videos WHERE channel_id = $1)`},
			{"video changes", `DELETE FROM video_changes WHERE video_id IN (SELECT id FROM videos WHERE channel_id = $1)
				OR video_id IN (SELECT id FROM posts WHERE channel_id = $1)`},
			{"playlist items", `DELETE FROM playlist_items WHERE playlist_id IN (SELECT id FROM playlists WHERE channel_id = $1)
				OR video_id IN (SELECT id FROM videos WHERE channel_id = $1)`},
			{"playlists", `DELETE FROM playlists WHERE channel_id = $1`},
			{"search hits", `DELETE FROM search_hits WHERE channel_id = $1`},
			{"media outbox events", `DELETE FROM event_outbox WHERE kind IN ('media', 'media_ready', 'media_deleted') AND entity_id IN (
				SELECT kind || ':' || entity_id || ':' || left(sha256, 16) FROM media WHERE kind IN ('avatar', 'banner', 'thumb', 'post_image') AND (entity_id = $1 OR channel_id = $1))`},
			{"media acknowledgements", `DELETE FROM media_acks WHERE (kind, entity_id, sha256) IN (
				SELECT kind, entity_id, sha256 FROM media WHERE kind IN ('avatar', 'banner', 'thumb', 'post_image') AND (entity_id = $1 OR channel_id = $1))`},
			{"media", `DELETE FROM media WHERE kind IN ('avatar', 'banner', 'thumb', 'post_image') AND (entity_id = $1 OR channel_id = $1)`},
			{"webhook events", `DELETE FROM webhook_events WHERE type <> 'erasure' AND (channel_id = $1 OR entity_id = $1)`},
			{"media jobs", `DELETE FROM schedule WHERE kind = 'media' AND (entity_id IN ('avatar:' || $1, 'banner:' || $1)
				OR entity_id IN (SELECT 'thumb:' || id FROM videos WHERE channel_id = $1)
				OR entity_id IN (SELECT 'post_image:' || id FROM posts WHERE channel_id = $1))`},
			{"videos", `DELETE FROM videos WHERE channel_id = $1`},
			{"post snapshots", `DELETE FROM post_snapshots WHERE post_id IN (SELECT id FROM posts WHERE channel_id = $1)`},
			{"posts", `DELETE FROM posts WHERE channel_id = $1`},
			{"channel snapshots", `DELETE FROM channel_snapshots WHERE channel_id = $1`},
			{"channel changes", `DELETE FROM channel_changes WHERE channel_id = $1`},
			{"graph", `DELETE FROM channel_links_graph WHERE from_channel = $1 OR to_channel = $1`},
			{"candidate", `DELETE FROM candidates WHERE channel_id = $1`},
			{"analysis's candidate score", `DELETE FROM candidate_scores WHERE channel_id = $1`},
			{"facebook links", `DELETE FROM fb_candidates WHERE channel_id = $1`},
			{"platform links", `DELETE FROM platform_links WHERE channel_id = $1`},
			{"channel inputs", `DELETE FROM channel_inputs WHERE channel_id = $1`},
			{"handed-in inputs", `DELETE FROM candidate_inputs WHERE channel_id = $1`},
			{"jobs", `DELETE FROM schedule WHERE channel_id = $1 OR entity_id = $1`},
			{"channel", `DELETE FROM channels WHERE id = $1`},
		}
	case privacy.Video:
		steps = []step{
			{"outbox events", `DELETE FROM event_outbox WHERE partition_key = $1`}, // the video, its counts, its comments
			{"outbox state", `DELETE FROM outbox_state WHERE kind IN ('video', 'comment_coverage') AND entity_id = $1
				OR kind = 'comment' AND entity_id IN (SELECT id FROM comments WHERE parent_kind = 'video' AND parent_id = $1)`},
			{"comment versions", `DELETE FROM comment_versions WHERE comment_id IN (SELECT id FROM comments WHERE parent_kind = 'video' AND parent_id = $1)`},
			{"comments", `DELETE FROM comments WHERE parent_kind = 'video' AND parent_id = $1`},
			{"video snapshots", `DELETE FROM video_snapshots WHERE video_id = $1`},
			{"video changes", `DELETE FROM video_changes WHERE video_id = $1`},
			{"playlist items", `DELETE FROM playlist_items WHERE video_id = $1`},
			{"search hits", `DELETE FROM search_hits WHERE video_id = $1`},
			{"media outbox events", `DELETE FROM event_outbox WHERE kind IN ('media', 'media_ready', 'media_deleted') AND entity_id IN (
				SELECT kind || ':' || entity_id || ':' || left(sha256, 16) FROM media WHERE kind = 'thumb' AND entity_id = $1)`},
			{"media acknowledgements", `DELETE FROM media_acks WHERE (kind, entity_id, sha256) IN (
				SELECT kind, entity_id, sha256 FROM media WHERE kind = 'thumb' AND entity_id = $1)`},
			{"media", `DELETE FROM media WHERE kind = 'thumb' AND entity_id = $1`},
			{"webhook events", `DELETE FROM webhook_events WHERE type <> 'erasure' AND entity_id = $1`},
			{"jobs", `DELETE FROM schedule WHERE entity_id = $1 OR kind = 'media' AND entity_id = 'thumb:' || $1`},
			{"video", `DELETE FROM videos WHERE id = $1`},
		}
	case privacy.Comment:
		steps = []step{
			{"outbox events", `DELETE FROM event_outbox WHERE kind IN ('comment', 'comment_metrics') AND entity_id = $1`},
			{"outbox state", `DELETE FROM outbox_state WHERE kind = 'comment' AND entity_id = $1`},
			{"comment versions", `DELETE FROM comment_versions WHERE comment_id = $1`},
			{"comment", `DELETE FROM comments WHERE id = $1`},
		}
	case privacy.Post:
		steps = []step{
			{"outbox events", `DELETE FROM event_outbox WHERE partition_key = $1`}, // the post, its counts, its comments
			{"outbox state", `DELETE FROM outbox_state WHERE kind = 'post' AND entity_id = $1
				OR kind = 'comment' AND entity_id IN (SELECT id FROM comments WHERE parent_kind = 'post' AND parent_id = $1)`},
			{"comment versions", `DELETE FROM comment_versions WHERE comment_id IN (SELECT id FROM comments WHERE parent_kind = 'post' AND parent_id = $1)`},
			{"comments", `DELETE FROM comments WHERE parent_kind = 'post' AND parent_id = $1`},
			{"post snapshots", `DELETE FROM post_snapshots WHERE post_id = $1`},
			{"post changes", `DELETE FROM video_changes WHERE video_id = $1`},
			{"media outbox events", `DELETE FROM event_outbox WHERE kind IN ('media', 'media_ready', 'media_deleted') AND entity_id IN (
				SELECT kind || ':' || entity_id || ':' || left(sha256, 16) FROM media WHERE kind = 'post_image' AND entity_id = $1)`},
			{"media acknowledgements", `DELETE FROM media_acks WHERE (kind, entity_id, sha256) IN (
				SELECT kind, entity_id, sha256 FROM media WHERE kind = 'post_image' AND entity_id = $1)`},
			{"media", `DELETE FROM media WHERE kind = 'post_image' AND entity_id = $1`},
			{"webhook events", `DELETE FROM webhook_events WHERE type <> 'erasure' AND entity_id = $1`},
			{"jobs", `DELETE FROM schedule WHERE entity_id = $1 OR kind = 'media' AND entity_id = 'post_image:' || $1`},
			{"post", `DELETE FROM posts WHERE id = $1`},
		}
	default:
		return fmt.Errorf("erasure: kind %q", kind)
	}
	// Stored images go first: their rows are deleted with the rest, so a
	// file that could not be deleted keeps its row and the erasure retries.
	keys, err := media.Keys(ctx, s.Pool, kind, id)
	if err != nil {
		return fmt.Errorf("erasure: media: %w", err)
	}
	if len(keys) > 0 && s.Media == nil {
		return fmt.Errorf("erasure: %d stored images, but no storage is configured to delete them from", len(keys))
	}
	for _, k := range keys {
		if err := s.Media.Delete(ctx, k); err != nil {
			return fmt.Errorf("erasure: deleting an image: %w", err)
		}
	}
	counts := map[string]int64{"media files": int64(len(keys))}
	err = pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		for _, st := range steps {
			tag, err := tx.Exec(ctx, st.sql, id)
			if err != nil {
				return fmt.Errorf("erasure step %q: %w", st.name, err)
			}
			counts[st.name] += tag.RowsAffected()
		}
		return nil
	})
	if err != nil {
		return err
	}
	if len(keys) > 0 {
		s.audit(ctx, reqID, "media files", counts["media files"])
	}
	for _, st := range steps {
		s.audit(ctx, reqID, st.name, counts[st.name])
	}
	return nil
}

// AuditResult is what the daily audit found.
type AuditResult struct {
	Violations map[string]int // kind → items on the suppression list found in the database
}

// Total is the number of violations.
func (a AuditResult) Total() int {
	n := 0
	for _, v := range a.Violations {
		n += v
	}
	return n
}

// Audit checks every stored ID against the suppression list (plan §8.9:
// "a daily job checks that suppressed items in the database = 0") and
// erases again what it finds.
func (s *Service) Audit(ctx context.Context) (AuditResult, error) {
	res := AuditResult{Violations: map[string]int{}}
	if err := s.Sup.Refresh(ctx, s.Pool); err != nil {
		return res, err
	}
	checks := []struct{ kind, sql string }{
		{privacy.Channel, `SELECT id FROM channels`},
		{privacy.Author, `SELECT id FROM authors UNION SELECT DISTINCT author_id FROM comments WHERE author_id IS NOT NULL`},
		{privacy.Video, `SELECT id FROM videos`},
		{privacy.Post, `SELECT id FROM posts`},
		{privacy.Comment, `SELECT id FROM comments`},
		{privacy.Video, `SELECT entity_id FROM media WHERE kind = 'thumb'`},
		{privacy.Channel, `SELECT entity_id FROM media WHERE kind IN ('avatar', 'banner')
			UNION SELECT channel_id FROM media WHERE channel_id IS NOT NULL`},
		{privacy.Author, `SELECT entity_id FROM media WHERE kind = 'author_avatar'`},
		{privacy.Author, `SELECT author_id FROM author_avatar_checks`},
		{privacy.Post, `SELECT entity_id FROM media WHERE kind = 'post_image'`},
		{privacy.Channel, `SELECT channel_id FROM fb_candidates`},
		{privacy.Channel, `SELECT channel_id FROM candidate_scores`},
		{privacy.Channel, `SELECT channel_id FROM platform_links`},
		{privacy.Channel, `SELECT channel_id FROM candidate_inputs WHERE channel_id IS NOT NULL`},
		{privacy.Author, `SELECT channel_id FROM platform_links WHERE found_in = 'profile'`},
		{privacy.Video, `SELECT entity_id FROM webhook_events WHERE type = 'video.relevant'`},
		{privacy.Post, `SELECT entity_id FROM webhook_events WHERE type = 'post.relevant'`},
		{privacy.Channel, `SELECT channel_id FROM webhook_events WHERE channel_id IS NOT NULL`},
	}
	for _, c := range checks {
		rows, err := s.Pool.Query(ctx, c.sql)
		if err != nil {
			return res, err
		}
		var bad []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return res, err
			}
			if s.Sup.Suppressed(c.kind, id) {
				bad = append(bad, id)
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return res, err
		}
		for _, id := range bad {
			if err := s.again(ctx, c.kind, id); err != nil {
				return res, err
			}
		}
		res.Violations[c.kind] += len(bad)
	}
	if n := res.Total(); n > 0 {
		s.Log.Error("suppressed items were found in the database and erased again", "items", n)
	}
	return res, nil
}

// again erases a suppressed item found in the database: an account erased
// under D-098 loses its personal data again (its content stays under its
// replacement); an entry made before D-098 has everything deleted.
func (s *Service) again(ctx context.Context, kind, id string) error {
	if kind == privacy.Author || kind == privacy.Channel {
		if r := s.Sup.ReplacementOf(kind, id); r != "" {
			_, err := s.Personal(ctx, 0, id, r, false)
			return err
		}
	}
	return s.Erase(ctx, 0, kind, id)
}

// ApplyRetention runs the optional retention settings and returns the rows
// each step changed. With the defaults (keep forever, no redaction) it
// changes nothing.
func ApplyRetention(ctx context.Context, pool *pgxpool.Pool, r privacy.Retention, now time.Time) (map[string]int64, error) {
	out := map[string]int64{}
	run := func(name, sql string, args ...any) error {
		tag, err := pool.Exec(ctx, sql, args...)
		if err != nil {
			return fmt.Errorf("retention %s: %w", name, err)
		}
		out[name] += tag.RowsAffected()
		return nil
	}
	if r.CommentsDays > 0 {
		cut := now.AddDate(0, 0, -r.CommentsDays)
		if err := run("comment versions", `DELETE FROM comment_versions WHERE comment_id IN (SELECT id FROM comments WHERE first_seen < $1)`, cut); err != nil {
			return out, err
		}
		if err := run("comments", `DELETE FROM comments WHERE first_seen < $1`, cut); err != nil {
			return out, err
		}
	}
	if r.SnapshotsDays > 0 {
		cut := now.AddDate(0, 0, -r.SnapshotsDays)
		for _, t := range []string{"channel_snapshots", "video_snapshots", "post_snapshots"} {
			if err := run(t, `DELETE FROM `+t+` WHERE taken_at < $1`, cut); err != nil {
				return out, err
			}
		}
	}
	if r.ProfilesDays > 0 {
		if err := run("author profiles", `DELETE FROM author_profiles WHERE fetched_at < $1`, now.AddDate(0, 0, -r.ProfilesDays)); err != nil {
			return out, err
		}
	}
	if r.RedactDeletedComments {
		if err := run("redacted comments", `UPDATE comments SET text = '', author_handle = NULL, author_name = NULL,
			author_avatar_url = NULL, author_badges = NULL WHERE deleted_at IS NOT NULL AND text <> ''`); err != nil {
			return out, err
		}
		if err := run("redacted versions", `UPDATE comment_versions SET text = '' WHERE text <> ''
			AND comment_id IN (SELECT id FROM comments WHERE deleted_at IS NOT NULL)`); err != nil {
			return out, err
		}
	}
	return out, nil
}
