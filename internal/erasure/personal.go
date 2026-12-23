package erasure

// Personal-data erasure, the owner's D-098 (20 December): "Yes but not
// delete the posts and their data just delete the personal information".
//
// A request names a YouTube account and its replacement (lifecycle.erasure.v1,
// contracts v1.8.0). yts then:
//   - deletes what describes the person: the channel's and the commenter's
//     profile with its history (snapshots, changes, About-panel profiles),
//     their profile pictures and banners (files, rows, acknowledgements),
//     badges, the links and accounts found on their page, their discovery
//     candidate and analysis's score of it, the account's own jobs, and the
//     copies of their profile events in the outbox;
//   - keeps their videos, posts, playlists, comments and media, with the
//     text as written, and puts the replacement in place of the account
//     (the owner of a video, post, playlist or image; the author of a
//     comment; the owner of the post a comment is on). A comment's author
//     name, handle, picture and badges are cleared;
//   - publishes those records again, with the replacement and a newer
//     version, and a tombstone for the account on the topics keyed by
//     accounts;
//   - keeps the account's keyed hash with its replacement (the suppression
//     list), so nothing personal is stored for it again and what it
//     publishes later is stored under the replacement.
//
// The account's own channel is no longer checked (yts keeps no copy of its
// ID); its videos and posts already tracked go on being checked, under the
// replacement. Running an erasure again changes nothing more, so a replay
// of the topic, or the daily audit after a restore, gives the same result.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/media"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/outbox"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/privacy"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/queue"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/rawscrub"
)

// KindAccount is a request's kind for an account (D-098).
const KindAccount = "account"

// Subject is one account to erase, from a lifecycle.erasure.v1 record.
type Subject struct {
	ID          string // the account's channel ID ("UC…")
	Replacement string // "erased:<random>" (the request's replacement_id without "yt:account:")
	RequestRef  string // the record's request_id
	EventID     string // the record's event_id
	OrderRef    string // "D-098/<request reference>"
	RequestedAt time.Time
}

// Record keeps a request read while the mode is "record": nothing is
// erased, but what would change is counted in erasure_audit ("would …").
// A request already kept is left as it is. It returns the request's ID.
func (s *Service) Record(ctx context.Context, sub Subject) (int64, error) {
	var id int64
	err := s.Pool.QueryRow(ctx, `INSERT INTO erasure_requests (kind, target, target_key, requested_by, source, replacement,
			request_ref, event_id, order_ref, requested_at, status)
		VALUES ('account', $1, $2, 'client service', 'contract', $3, $4, $5, $6, $7, 'recorded')
		ON CONFLICT (target_key) WHERE source = 'contract' DO NOTHING RETURNING id`,
		sub.ID, s.Keyer.Key(KindAccount, sub.ID), sub.Replacement, sub.RequestRef, sub.EventID, sub.OrderRef, nullTime(sub.RequestedAt)).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		err = s.Pool.QueryRow(ctx, `SELECT id FROM erasure_requests WHERE source = 'contract' AND target_key = $1`,
			s.Keyer.Key(KindAccount, sub.ID)).Scan(&id)
		return id, err
	}
	if err != nil {
		return 0, err
	}
	_, err = s.Personal(ctx, id, sub.ID, sub.Replacement, true)
	return id, err
}

// Accept takes a request while the mode is "apply": the account is
// suppressed at once (nothing about it is stored from here on) and a worker
// erases it at P0. A request read again (a replay) is carried out again,
// which changes nothing more. It returns the request's ID.
//
// A replacement that already stands for another account is refused
// (ErrReplacementTaken): nothing is erased and the answer says so.
func (s *Service) Accept(ctx context.Context, sub Subject) (int64, error) {
	if !answerable(sub.RequestRef, sub.ID, sub.Replacement) {
		// An answer would name the account. The erasure is carried out.
		s.Log.Warn("an erasure request's reference can't be used in an answer: the request will not be answered")
		sub.RequestRef = ""
	}
	var id int64
	var taken bool
	err := pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		var err error
		if taken, err = s.Sup.ReplacementTaken(ctx, tx, sub.ID, sub.Replacement); err != nil {
			return err
		}
		if taken {
			return s.refuseTaken(ctx, tx, sub)
		}
		if err := tx.QueryRow(ctx, `INSERT INTO erasure_requests (kind, target, target_key, requested_by, source, replacement,
				request_ref, event_id, order_ref, requested_at, status)
			VALUES ('account', $1, $2, 'client service', 'contract', $3, $4, $5, $6, $7, 'pending')
			ON CONFLICT (target_key) WHERE source = 'contract' DO UPDATE SET target = EXCLUDED.target,
				replacement = COALESCE(erasure_requests.replacement, EXCLUDED.replacement), request_ref = EXCLUDED.request_ref,
				event_id = EXCLUDED.event_id, order_ref = EXCLUDED.order_ref, requested_at = EXCLUDED.requested_at,
				-- A request read again counts from now (the pending-age alert).
				received_at = CASE WHEN erasure_requests.status = 'pending' THEN erasure_requests.received_at ELSE now() END,
				status = 'pending', error = NULL, first_pass_at = NULL, outcome = NULL, outcome_at = NULL
			RETURNING id`,
			sub.ID, s.Keyer.Key(KindAccount, sub.ID), sub.Replacement, sub.RequestRef, sub.EventID, sub.OrderRef,
			nullTime(sub.RequestedAt)).Scan(&id); err != nil {
			return err
		}
		if _, err := s.Sup.AddAccount(ctx, tx, sub.ID, sub.Replacement, &id); err != nil {
			return err
		}
		return queue.Now(ctx, tx, KindErasure, fmt.Sprint(id), "", queue.P0)
	})
	if err != nil {
		// The transaction is gone: the in-memory list must not keep an
		// entry the database doesn't have.
		_ = s.Sup.Refresh(ctx, s.Pool)
		return 0, err
	}
	if taken {
		return 0, ErrReplacementTaken
	}
	return id, nil
}

// ErrReplacementTaken: the request's replacement already stands for another
// account, so carrying it out would make the two one.
var ErrReplacementTaken = errors.New("erasure: the replacement already stands for another account")

// refuseTaken keeps the refusal, without the account's ID (a corrected
// record for the account is taken as usual), and answers it.
func (s *Service) refuseTaken(ctx context.Context, tx pgx.Tx, sub Subject) error {
	now := s.now()
	if _, err := tx.Exec(ctx, `INSERT INTO erasure_requests (kind, target_key, requested_by, source, request_ref, event_id, order_ref,
			requested_at, status, error, outcome, outcome_at)
		VALUES ('account', $1, 'client service', 'contract', $2, $3, $4, $5, 'failed', $6, $7, $8)
		ON CONFLICT (target_key) WHERE source = 'contract' DO UPDATE SET target = NULL, replacement = NULL,
			request_ref = EXCLUDED.request_ref, event_id = EXCLUDED.event_id, order_ref = EXCLUDED.order_ref,
			requested_at = EXCLUDED.requested_at, status = 'failed', error = EXCLUDED.error, outcome = EXCLUDED.outcome,
			outcome_at = EXCLUDED.outcome_at`,
		s.Keyer.Key(KindAccount, sub.ID), sub.RequestRef, sub.EventID, sub.OrderRef, nullTime(sub.RequestedAt),
		"refused: the replacement already stands for another account", outbox.OutcomeReplacementTaken, now); err != nil {
		return err
	}
	if sub.RequestRef == "" {
		return nil // nothing to answer under
	}
	return outbox.New(ctx, now).ErasureOutcome(ctx, tx, sub.RequestRef, outbox.OutcomeReplacementTaken)
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// AcceptRecorded carries out the requests kept while the mode was
// "record", once it is "apply". It returns how many (those refused too).
func (s *Service) AcceptRecorded(ctx context.Context) (int, error) {
	rows, err := s.Pool.Query(ctx, `SELECT target, replacement, COALESCE(request_ref, ''), COALESCE(event_id, ''),
			COALESCE(order_ref, ''), requested_at
		FROM erasure_requests WHERE source = 'contract' AND status = 'recorded' AND target IS NOT NULL AND replacement IS NOT NULL
		ORDER BY id`)
	if err != nil {
		return 0, err
	}
	subs, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (Subject, error) {
		var sub Subject
		var at *time.Time
		err := r.Scan(&sub.ID, &sub.Replacement, &sub.RequestRef, &sub.EventID, &sub.OrderRef, &at)
		if at != nil {
			sub.RequestedAt = *at
		}
		return sub, err
	})
	if err != nil {
		return 0, err
	}
	for i, sub := range subs {
		if _, err := s.Accept(ctx, sub); err != nil && !errors.Is(err, ErrReplacementTaken) {
			return i, err
		}
	}
	return len(subs), nil
}

func nullTime(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

// runAccount carries out an account's request (the erasure job) and
// returns the replacement in force.
func (s *Service) runAccount(ctx context.Context, reqID int64, subject, replacement string) (string, error) {
	// Suppress first: from here on nothing personal about it is stored.
	rep, err := s.Sup.AddAccount(ctx, s.Pool, subject, replacement, &reqID)
	if err != nil {
		return "", err
	}
	s.audit(ctx, reqID, "suppressed", 1)
	if _, err := s.Personal(ctx, reqID, subject, rep, false); err != nil {
		return "", err
	}
	return rep, nil
}

// pstep is one step of a personal-data erasure. Its SQL takes the account
// as $1 and, with withReplacement, the replacement as $2. A step that
// returns rows (RETURNING) gives the records to publish again.
type pstep struct {
	name            string
	sql             string
	withReplacement bool
	republish       *outbox.Table // the rows it returns are this table's IDs
	media           bool          // the rows it returns are media keys
}

// contentKinds are the outbox kinds whose payload names a channel (the
// owner of the post) or, for comments, an author.
const contentKinds = `('video', 'video_metrics', 'post', 'post_metrics', 'playlist', 'comment', 'comment_metrics',
	'comment_coverage', 'media', 'media_ready', 'media_deleted')`

var personalSteps = []pstep{
	// The outbox first: its copies are found through the rows below.
	{name: "outbox events about the account", sql: `DELETE FROM event_outbox
		WHERE kind IN ('channel', 'channel_snapshot', 'author', 'candidate') AND entity_id = $1
			OR kind = 'xcandidate' AND partition_key = $1
			OR kind IN ('media', 'media_ready', 'media_deleted') AND (starts_with(entity_id, 'avatar:' || $1 || ':')
				OR starts_with(entity_id, 'banner:' || $1 || ':') OR starts_with(entity_id, 'author_avatar:' || $1 || ':'))`},
	// Copies already sent are only kept for a replay; the records go out
	// again below.
	{name: "sent copies naming the account", sql: `DELETE FROM event_outbox WHERE published_at IS NOT NULL
		AND kind IN ` + contentKinds + ` AND (payload->>'channel_id' = $1 OR payload->>'author_id' = $1)`},
	// Events not sent yet go out with the replacement.
	{name: "unsent comments by the account", withReplacement: true, sql: `UPDATE event_outbox
		SET payload = payload || jsonb_build_object('author_id', $2::text, 'author_handle', NULL, 'author_name', NULL,
			'author_avatar_url', NULL, 'author_badges', NULL)
		WHERE published_at IS NULL AND kind = 'comment' AND payload->>'author_id' = $1`},
	{name: "unsent events on the account's posts", withReplacement: true, sql: `UPDATE event_outbox
		SET payload = jsonb_set(payload, '{channel_id}', to_jsonb($2::text))
		WHERE published_at IS NULL AND kind IN ` + contentKinds + ` AND payload->>'channel_id' = $1`},
	{name: "outbox state", sql: `DELETE FROM outbox_state WHERE kind IN ('channel', 'author', 'candidate') AND entity_id = $1
		OR kind = 'xcandidate' AND entity_id IN (SELECT ref FROM platform_links WHERE channel_id = $1)`},

	// What describes the person.
	{name: "links and accounts found on the account", sql: `DELETE FROM platform_links WHERE channel_id = $1`},
	{name: "facebook links", sql: `DELETE FROM fb_candidates WHERE channel_id = $1`},
	{name: "candidate", sql: `DELETE FROM candidates WHERE channel_id = $1`},
	{name: "analysis's candidate score", sql: `DELETE FROM candidate_scores WHERE channel_id = $1`},
	{name: "handed-in inputs", sql: `DELETE FROM candidate_inputs WHERE channel_id = $1`},
	{name: "channel inputs", sql: `DELETE FROM channel_inputs WHERE channel_id = $1`},
	{name: "channel snapshots", sql: `DELETE FROM channel_snapshots WHERE channel_id = $1`},
	{name: "channel changes", sql: `DELETE FROM channel_changes WHERE channel_id = $1`},
	{name: "author profiles", sql: `DELETE FROM author_profiles WHERE author_id = $1`},
	{name: "author badges", sql: `DELETE FROM author_badges WHERE author_id = $1`},
	{name: "profile picture checks", sql: `DELETE FROM author_avatar_checks WHERE author_id = $1`},
	{name: "graph", sql: `DELETE FROM channel_links_graph WHERE from_channel = $1 OR to_channel = $1`},
	{name: "media acknowledgements", sql: `DELETE FROM media_acks WHERE (kind, entity_id, sha256) IN (
		SELECT kind, entity_id, sha256 FROM media WHERE kind IN ('avatar', 'banner', 'author_avatar') AND entity_id = $1)`},
	{name: "profile pictures and banners", sql: `DELETE FROM media WHERE kind IN ('avatar', 'banner', 'author_avatar') AND entity_id = $1`},
	{name: "webhook events", sql: `DELETE FROM webhook_events WHERE type <> 'erasure' AND (channel_id = $1 OR entity_id = $1)`},
	{name: "parse failures", sql: `DELETE FROM parse_failures WHERE entity_id = $1`},
	// The account's own checks stop (yts keeps no copy of its ID); the
	// checks of its videos and posts go on under the replacement.
	{name: "the account's jobs", sql: `DELETE FROM schedule
		WHERE entity_id IN ($1, 'avatar:' || $1, 'banner:' || $1, 'author_avatar:' || $1)`},
	{name: "author", sql: `DELETE FROM authors WHERE id = $1`},
	{name: "channel", sql: `DELETE FROM channels WHERE id = $1`},

	// What is kept, under the replacement.
	{name: "videos", withReplacement: true, republish: &outbox.Videos,
		sql: `UPDATE videos SET channel_id = $2 WHERE channel_id = $1 RETURNING id`},
	{name: "posts", withReplacement: true, republish: &outbox.Posts,
		sql: `UPDATE posts SET channel_id = $2 WHERE channel_id = $1 RETURNING id`},
	{name: "playlists", withReplacement: true, republish: &outbox.Playlists,
		sql: `UPDATE playlists SET channel_id = $2 WHERE channel_id = $1 RETURNING id`},
	{name: "comments by the account", withReplacement: true, republish: &outbox.Comments,
		sql: `UPDATE comments SET author_id = $2, author_handle = NULL, author_name = NULL, author_avatar_url = NULL,
			author_badges = NULL WHERE author_id = $1 RETURNING id`},
	{name: "comments on the account's posts", withReplacement: true, republish: &outbox.Comments,
		sql: `UPDATE comments SET channel_id = $2 WHERE channel_id = $1 RETURNING id`},
	{name: "images of the account's posts", withReplacement: true, media: true,
		sql: `UPDATE media SET channel_id = $2 WHERE channel_id = $1 RETURNING kind, entity_id, sha256`},
	{name: "search hits", withReplacement: true, sql: `UPDATE search_hits SET channel_id = $2 WHERE channel_id = $1`},
	{name: "jobs on the account's posts", withReplacement: true, sql: `UPDATE schedule SET channel_id = $2 WHERE channel_id = $1`},
	// Other members' badges on the account's channel.
	{name: "memberships of the account's channel", withReplacement: true, sql: `WITH moved AS (
			DELETE FROM author_badges WHERE channel_id = $1 RETURNING author_id, badge, detail, first_seen, last_seen)
		INSERT INTO author_badges (author_id, badge, detail, channel_id, first_seen, last_seen)
		SELECT author_id, badge, detail, $2, first_seen, last_seen FROM moved ON CONFLICT DO NOTHING`},
	{name: "usage", withReplacement: true, sql: `WITH moved AS (DELETE FROM usage_channel_daily WHERE channel_id = $1 RETURNING *)
		INSERT INTO usage_channel_daily (day, channel_id, jobs, failures, requests, bytes, blocks, run_ms, backfill_requests, backfill_bytes)
		SELECT day, $2, jobs, failures, requests, bytes, blocks, run_ms, backfill_requests, backfill_bytes FROM moved
		ON CONFLICT (day, channel_id) DO UPDATE SET jobs = usage_channel_daily.jobs + EXCLUDED.jobs,
			failures = usage_channel_daily.failures + EXCLUDED.failures, requests = usage_channel_daily.requests + EXCLUDED.requests,
			bytes = usage_channel_daily.bytes + EXCLUDED.bytes, blocks = usage_channel_daily.blocks + EXCLUDED.blocks,
			run_ms = usage_channel_daily.run_ms + EXCLUDED.run_ms,
			backfill_requests = usage_channel_daily.backfill_requests + EXCLUDED.backfill_requests,
			backfill_bytes = usage_channel_daily.backfill_bytes + EXCLUDED.backfill_bytes`},
}

// errDryRun rolls a preview back.
var errDryRun = errors.New("erasure: preview")

// Personal erases an account's personal data and puts replacement in its
// place in what is kept (see the package's D-098 notes), in one
// transaction, and records each step's row count under reqID (0 for the
// daily audit). With dry it changes nothing: the counts are recorded as
// "would …". It returns the counts.
func (s *Service) Personal(ctx context.Context, reqID int64, subject, replacement string, dry bool) (map[string]int64, error) {
	if strings.TrimSpace(subject) == "" || !privacy.IsReplacement(replacement) {
		return nil, errors.New("erasure: an account's erasure needs its ID and a replacement")
	}
	// Stored pictures go first: their rows are deleted with the rest, so a
	// file that could not be deleted keeps its row and the erasure retries.
	keys, err := media.ProfileKeys(ctx, s.Pool, subject)
	if err != nil {
		return nil, fmt.Errorf("erasure: media: %w", err)
	}
	if !dry {
		if len(keys) > 0 && s.Media == nil {
			return nil, fmt.Errorf("erasure: %d stored pictures, but no storage is configured to delete them from", len(keys))
		}
		for _, k := range keys {
			if err := s.Media.Delete(ctx, k); err != nil {
				return nil, fmt.Errorf("erasure: deleting a picture: %w", err)
			}
		}
	}
	counts := map[string]int64{"media files": int64(len(keys))}
	now := s.now()
	err = pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		again := map[*outbox.Table][]string{}
		var images []outbox.MediaKey
		for _, st := range personalSteps {
			args := []any{subject}
			if st.withReplacement {
				args = append(args, replacement)
			}
			if st.republish == nil && !st.media {
				tag, err := tx.Exec(ctx, st.sql, args...)
				if err != nil {
					return fmt.Errorf("erasure step %q: %w", st.name, err)
				}
				counts[st.name] += tag.RowsAffected()
				continue
			}
			rows, err := tx.Query(ctx, st.sql, args...)
			if err != nil {
				return fmt.Errorf("erasure step %q: %w", st.name, err)
			}
			n := 0
			for rows.Next() {
				n++
				if st.media {
					var k outbox.MediaKey
					if err := rows.Scan(&k.Kind, &k.EntityID, &k.SHA256); err != nil {
						rows.Close()
						return err
					}
					images = append(images, k)
					continue
				}
				var id string
				if err := rows.Scan(&id); err != nil {
					rows.Close()
					return err
				}
				again[st.republish] = append(again[st.republish], id)
			}
			rows.Close()
			if err := rows.Err(); err != nil {
				return fmt.Errorf("erasure step %q: %w", st.name, err)
			}
			counts[st.name] += int64(n)
		}
		// Anything found is noted with the change itself: the request's
		// answer is then "done", not "nothing held" (outcome.go).
		var found int64
		for _, n := range counts {
			found += n
		}
		if !dry && found > 0 {
			if err := s.Sup.MarkHeld(ctx, tx, privacy.Channel, subject); err != nil {
				return err
			}
		}
		// The kept records go out again with the replacement (their content
		// changed, so their version is now), then the account's tombstone.
		ev := outbox.New(ctx, now)
		for _, t := range []*outbox.Table{&outbox.Videos, &outbox.Posts, &outbox.Playlists, &outbox.Comments} {
			n, err := ev.Content(ctx, tx, *t, dedupe(again[t])...)
			if err != nil {
				return err
			}
			counts["records published again"] += n
		}
		n, err := ev.MediaEvent(ctx, tx, outbox.KindMedia, images...)
		if err != nil {
			return err
		}
		counts["records published again"] += n
		if err := ev.Tombstone(ctx, tx, subject); err != nil {
			return err
		}
		if dry {
			return errDryRun
		}
		return nil
	})
	if dry && errors.Is(err, errDryRun) {
		err = nil
	}
	if err != nil {
		return nil, err
	}
	// The raw files kept for good that name the account (those not read
	// yet are rewritten by the scheduler's raw scrub when it reads them).
	var raw *rawscrub.Result
	if s.Raw != nil {
		sc := &rawscrub.Scrubber{Pool: s.Pool, Store: s.Raw, Keyer: s.Keyer, Sup: s.Sup, Log: s.Log}
		r, err := sc.Account(ctx, subject, dry)
		if err != nil {
			return nil, fmt.Errorf("erasure: raw files: %w", err)
		}
		raw = &r
		counts["raw files"], counts["raw files rewritten"], counts["raw files deleted"] = int64(r.Named), int64(r.Rewritten), int64(r.Dropped)
	}
	prefix := ""
	if dry {
		prefix = "would: "
	}
	if len(keys) > 0 {
		s.audit(ctx, reqID, prefix+"media files", counts["media files"])
	}
	if raw != nil {
		if dry {
			s.audit(ctx, reqID, "would: raw files rewritten or deleted", counts["raw files"])
		} else {
			s.audit(ctx, reqID, "raw files rewritten", counts["raw files rewritten"])
			s.audit(ctx, reqID, "raw files deleted (nothing but the profile)", counts["raw files deleted"])
		}
	}
	for _, st := range personalSteps {
		s.audit(ctx, reqID, prefix+st.name, counts[st.name])
	}
	s.audit(ctx, reqID, prefix+"records published again", counts["records published again"])
	return counts, nil
}

func dedupe(ids []string) []string {
	seen := make(map[string]bool, len(ids))
	out := ids[:0]
	for _, id := range ids {
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}
