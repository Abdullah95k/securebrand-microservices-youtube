// Package outbox writes yts's events into the transactional outbox
// (REQ-010 fix 12, migration 0012), in the same transaction as the data
// they describe, for the relay to publish to Kafka.
//
// Two kinds of event, as the contract wants them:
//
//   - content: a channel, video, community post, comment, playlist or
//     commenter as stored after the write, whenever its content changed
//     (counts and bookkeeping left out of the comparison). The first write
//     of anything is a change. A removal or deletion is a change too.
//   - counts (metrics and channel snapshots): when any count read changed
//     since the last counts event, and at least daily for every item still
//     read (the contract's volume rule).
//
// A video's comment coverage is a third (CommentCoverage): after a reading
// of its comments, when its state or a count changed, or an hour after the
// last one.
//
// What was last emitted per entity is in outbox_state. Every event carries
// when it was read (the contract's version) and its provenance: the job,
// the operations and raw answers read since the previous write, the exit
// country, and the collector's and parser's versions.
package outbox

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/db"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/provenance"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/version"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/ytparse"
)

// Event kinds (event_outbox.kind). The relay maps each to its yt.* topic
// and its content.* message.
const (
	KindChannel         = "channel"          // content.account, yt.channel
	KindChannelSnapshot = "channel_snapshot" // content.account_snapshot, yt.channel_snapshot
	KindVideo           = "video"            // content.post, yt.video
	KindVideoMetrics    = "video_metrics"    // content.metrics, yt.video_metrics
	KindPost            = "post"             // content.post (community), yt.post
	KindPostMetrics     = "post_metrics"     // content.metrics, yt.post_metrics
	KindComment         = "comment"          // content.comment, yt.comment
	KindCommentMetrics  = "comment_metrics"  // content.metrics (target comment)
	KindPlaylist        = "playlist"         // content.playlist, yt.playlist
	KindAuthor          = "author"           // content.account (not monitored), yt.author_profile
	KindCandidate       = "candidate"        // discovery.candidate
	KindXCandidate      = "xcandidate"       // discovery.candidate for another platform's collector (xlinks)
	KindCoverage        = "coverage"         // collection.coverage (an hourly roll-up per job kind)
	KindCommentCoverage = "comment_coverage" // content.post (partial: a video's comment coverage alone)
	KindMedia           = "media"            // content.media (the record, kept forever), yt.media
	KindMediaReady      = "media_ready"      // content.media.ready (a file announced to analysis)
	KindMediaDeleted    = "media_deleted"    // content.media.deleted (a file removed from storage)
	// An erased account's key (D-098): an empty record for it on each
	// account-keyed topic. Deleted once sent, as it names the account.
	KindTombstone = "tombstone"
	// The answer to an erasure request: lifecycle.erasure_outcomes.
	KindErasureOutcome = "erasure_outcome"
)

// The answers to an erasure request (erasure_requests.outcome). The last
// two refuse it.
const (
	OutcomeDone             = "done"
	OutcomeNothingHeld      = "nothing_held"
	OutcomeInvalid          = "invalid"
	OutcomeReplacementTaken = "replacement_taken"
)

// Table is how one stored table becomes events. Its SQL reads the row as t;
// $2 is the time of the observation (the snapshot tables' taken_at).
type Table struct {
	name string // the table
	id   string // its key column ("id" when empty)
	kind string // its content events' kind, and its outbox_state kind
	// SQL: the Kafka key's YouTube ID (the post, for comments).
	key string
	// SQL (jsonb): the content event's payload.
	payload string
	// SQL (jsonb): what decides that the content changed.
	compare string
	// Counts events: their kind ("" for none), and their payload (jsonb):
	// "counts" (the stored counts, which a read that missed one keeps) and
	// "observed" (this read's snapshot). A change is a change of "counts",
	// or of the live viewers read, so a read that missed a count, or a
	// removal, is not one.
	metricsKind string
	metrics     string
	// said (SQL, of t) is true when the content event carries all that the
	// counts event would: only then can an item's first counts be left out
	// (SaveComments). Empty: never.
	said string

	contentSQL, metricsSQL string
}

// Kind is the table's content event kind.
func (t Table) Kind() string { return t.kind }

// MetricsKind is the table's counts event kind ("" when it has none).
func (t Table) MetricsKind() string { return t.metricsKind }

// The stored tables, as the writer, the comment engine and enrichment
// write them.
var (
	Channels = build(Table{
		name: "channels", kind: KindChannel, key: "t.id",
		// relevance_score (the Iraq filter) and score (the channel score)
		// order the crawl; they are not in yt.channel.v1.
		payload: "to_jsonb(t) - ARRAY['relevance_score', 'score']",
		compare: `to_jsonb(t) - ARRAY['subscribers_min', 'subscribers_text', 'videos_min', 'videos_text', 'views_min',
			'last_checked', 'missed_checks', 'backfill_until', 'backfill_done_at', 'relevance_score', 'score']`,
		metricsKind: KindChannelSnapshot,
		metrics: `jsonb_build_object(
			'counts', jsonb_build_object('subscribers_min', t.subscribers_min, 'subscribers_text', t.subscribers_text,
				'videos_min', t.videos_min, 'videos_text', t.videos_text, 'views_min', t.views_min),
			'observed', (SELECT to_jsonb(s) - 'channel_id' FROM channel_snapshots s WHERE s.channel_id = t.id AND s.taken_at = $2),
			'handle', t.handle, 'title', t.title, 'status', t.status, 'removed_at', t.removed_at)`,
	})
	Videos = build(Table{
		name: "videos", kind: KindVideo, key: "t.id",
		// The comment coverage as it is now, so the event never carries an
		// older one than CommentCoverage's (its writers hold the row's lock).
		payload: `to_jsonb(t) || jsonb_build_object('` + CommentRead + `',
			(SELECT to_jsonb(r) - 'video_id' FROM comment_reads r WHERE r.video_id = t.id))`,
		compare: `to_jsonb(t) - ARRAY['views', 'likes_min', 'likes_text', 'comments_min', 'comments_text',
			'last_checked', 'missed_checks', 'comments_complete_pct']`,
		metricsKind: KindVideoMetrics,
		metrics: `jsonb_build_object(
			'counts', jsonb_build_object('views', t.views, 'likes_min', t.likes_min, 'likes_text', t.likes_text,
				'comments_min', t.comments_min, 'comments_text', t.comments_text),
			'observed', (SELECT to_jsonb(s) - 'video_id' FROM video_snapshots s WHERE s.video_id = t.id AND s.taken_at = $2),
			'channel_id', t.channel_id, 'live_status', t.live_status)`,
	})
	Posts = build(Table{
		name: "posts", kind: KindPost, key: "t.id",
		payload: "to_jsonb(t)",
		compare: `to_jsonb(t) - ARRAY['likes_min', 'likes_text', 'comments_min', 'comments_text',
			'last_checked', 'comments_read_at', 'detail_params']`,
		metricsKind: KindPostMetrics,
		metrics: `jsonb_build_object(
			'counts', jsonb_build_object('likes_min', t.likes_min, 'likes_text', t.likes_text,
				'comments_min', t.comments_min, 'comments_text', t.comments_text),
			'observed', (SELECT to_jsonb(s) - 'post_id' FROM post_snapshots s WHERE s.post_id = t.id AND s.taken_at = $2),
			'channel_id', t.channel_id)`,
	})
	Comments = build(Table{
		name: "comments", kind: KindComment, key: "t.parent_id",
		payload: "to_jsonb(t) - 'text_hash'",
		compare: `to_jsonb(t) - ARRAY['likes_min', 'likes_text', 'reply_count',
			'text_hash', 'last_seen', 'missed_sweeps']`,
		metricsKind: KindCommentMetrics,
		metrics: `jsonb_build_object(
			'counts', jsonb_build_object('likes_min', t.likes_min, 'likes_text', t.likes_text, 'reply_count', t.reply_count),
			'parent_kind', t.parent_kind, 'parent_id', t.parent_id, 'thread_id', t.thread_id, 'channel_id', t.channel_id)`,
		// As package contract writes both: no counts for a deleted comment,
		// and no number of replies for a reply.
		said: `t.deleted_at IS NULL AND t.likes_min IS NOT NULL AND (t.reply_count IS NOT NULL OR t.thread_id <> '')`,
	})
	// A playlist's event carries its items, removed ones too (with when).
	Playlists = build(Table{
		name: "playlists", kind: KindPlaylist, key: "t.id",
		payload: `to_jsonb(t) || jsonb_build_object('items', COALESCE((SELECT jsonb_agg(to_jsonb(i) - 'playlist_id'
			ORDER BY i.position, i.video_id) FROM playlist_items i WHERE i.playlist_id = t.id), '[]'::jsonb))`,
		compare: `(to_jsonb(t) - 'last_checked') || jsonb_build_object('items', COALESCE((SELECT jsonb_agg(
			to_jsonb(i) - ARRAY['playlist_id', 'last_seen'] ORDER BY i.position, i.video_id)
			FROM playlist_items i WHERE i.playlist_id = t.id), '[]'::jsonb))`,
	})
	// A commenter's event carries their latest About-panel profile, once
	// enriched, and whether they are a listed channel too (whose own events
	// then describe the account).
	Authors = build(Table{
		name: "authors", kind: KindAuthor, key: "t.id",
		payload: `to_jsonb(t) || jsonb_build_object('profile', (SELECT to_jsonb(p) - 'author_id' FROM author_profiles p
			WHERE p.author_id = t.id ORDER BY p.fetched_at DESC LIMIT 1),
			'monitored', EXISTS (SELECT 1 FROM channels c WHERE c.id = t.id AND c.status = 'listed'))`,
		compare: `(to_jsonb(t) - ARRAY['last_seen', 'comments_seen', 'relevant_comments', 'enriched_at'])
			|| jsonb_build_object('profile', (SELECT to_jsonb(p) - ARRAY['author_id', 'fetched_at', 'subscribers_min', 'videos_min']
			FROM author_profiles p WHERE p.author_id = t.id ORDER BY p.fetched_at DESC LIMIT 1))`,
	})
)

// Candidates are the channels discovery found. An event goes out when one
// is found, gains a source, or is decided; more sightings alone are not a
// change. It carries the latest evidence: the keywords and, for the
// website's search, the videos that matched. Official-API hits give their
// keyword only, never the API's video IDs or fields (the YouTube terms).
// The ranking's columns (migrations 0043 to 0045) stay here; of them only the time
// the channel was followed goes out, as when it was decided.
var Candidates = build(Table{
	name: "candidates", kind: KindCandidate, key: "t.channel_id", id: "channel_id",
	payload: `(to_jsonb(t) - ARRAY[` + rankingColumns + `]) || jsonb_build_object(
		'channel', (SELECT jsonb_build_object('kind', c.kind, 'status', c.status) FROM channels c WHERE c.id = t.channel_id),
		'evidence', COALESCE((SELECT jsonb_agg(e ORDER BY e.found_at DESC) FROM (
			SELECT h.engine, k.label AS keyword, h.found_at,
				CASE WHEN h.engine IN ('web', 'hashtag', 'trending') THEN h.video_id END AS video_id,
				CASE WHEN h.engine IN ('web', 'hashtag', 'trending') THEN h.published_at END AS published_at
			FROM search_hits h LEFT JOIN keywords k ON k.id = h.keyword_id
			WHERE h.channel_id = t.channel_id ORDER BY h.found_at DESC LIMIT 20) e), '[]'::jsonb))`,
	compare: `to_jsonb(t) - ARRAY['last_found', 'hits', 'followed_at', ` + rankingColumns + `]`,
})

const rankingColumns = `'title', 'subscribers', 'channel_score', 'follow_score', 'follow_kind', 'follow_tier',
	'list_kind', 'list_added_by', 'list_reason', 'looked_at', 'look_score'`

// PlatformLinks are accounts on the other collectors' platforms seen on
// YouTube (package xlinks). An event goes out once per account; more
// sightings are not a change. Keyed by the YouTube channel it was found on,
// so erasing that channel removes its unsent events.
var PlatformLinks = build(Table{
	name: "platform_links", kind: KindXCandidate, key: "t.channel_id", id: "ref",
	payload: "to_jsonb(t)",
	compare: "to_jsonb(t) - 'last_seen'",
})

// build writes a table's two statements. $1: the IDs; $2: the observation
// time; $3: the provenance; of the counts' $4: the IDs whose first counts
// are left out where the content event said them.
func build(t Table) Table {
	if t.id == "" {
		t.id = "id"
	}
	t.contentSQL = fmt.Sprintf(`WITH cur AS (
			SELECT t.%[6]s AS id, %[3]s AS key, %[4]s AS payload, sha256(convert_to((%[5]s)::text, 'UTF8')) AS h
			FROM %[1]s t WHERE t.%[6]s = ANY($1::text[])
		), changed AS (
			INSERT INTO outbox_state AS s (kind, entity_id, content_hash)
			SELECT '%[2]s', id, h FROM cur
			ON CONFLICT (kind, entity_id) DO UPDATE SET content_hash = EXCLUDED.content_hash
				WHERE s.content_hash IS DISTINCT FROM EXCLUDED.content_hash
			RETURNING entity_id
		)
		INSERT INTO event_outbox (kind, entity_id, partition_key, observed_at, payload, provenance)
		SELECT '%[2]s', cur.id, cur.key, $2::timestamptz, cur.payload, $3::jsonb
		FROM cur JOIN changed ON changed.entity_id = cur.id ORDER BY cur.id
		RETURNING entity_id`,
		t.name, t.kind, t.key, t.payload, t.compare, t.id)
	if t.metricsKind != "" {
		if t.said == "" {
			t.said = "false"
		}
		t.metricsSQL = fmt.Sprintf(`WITH cur AS (
				SELECT t.id, %[4]s AS key, %[5]s AS payload, %[6]s AS said FROM %[1]s t WHERE t.id = ANY($1::text[])
			), h AS (
				SELECT id, key, payload, said, sha256(convert_to(jsonb_build_object('counts', payload->'counts',
					'live_viewers', payload #> '{observed,live_viewers}')::text, 'UTF8')) AS mh FROM cur
			), sent AS (
				SELECT entity_id, metrics_hash AS mh FROM outbox_state
				WHERE kind = '%[2]s' AND entity_id = ANY($1::text[])
			), changed AS (
				INSERT INTO outbox_state AS s (kind, entity_id, metrics_hash, metrics_at)
				SELECT '%[2]s', id, mh, $2::timestamptz FROM h
				ON CONFLICT (kind, entity_id) DO UPDATE SET metrics_hash = EXCLUDED.metrics_hash, metrics_at = EXCLUDED.metrics_at
					WHERE s.metrics_hash IS DISTINCT FROM EXCLUDED.metrics_hash OR s.metrics_at IS NULL
						OR s.metrics_at <= EXCLUDED.metrics_at - interval '1 day'
				RETURNING entity_id
			), due AS (
				SELECT h.id, h.key, h.payload, h.mh, sent.mh AS was,
					COALESCE(sent.mh IS NULL AND h.said AND h.id = ANY($4::text[]), false) AS left_out
				FROM h JOIN changed ON changed.entity_id = h.id LEFT JOIN sent ON sent.entity_id = h.id
			), added AS (
				INSERT INTO event_outbox (kind, entity_id, partition_key, observed_at, payload, provenance)
				SELECT '%[3]s', id, key, $2::timestamptz, payload, $3::jsonb FROM due WHERE NOT left_out ORDER BY id
			)
			SELECT count(*) FILTER (WHERE was IS NULL AND NOT left_out), count(*) FILTER (WHERE was <> mh),
				count(*) FILTER (WHERE was = mh), count(*) FILTER (WHERE left_out) FROM due`,
			t.name, t.kind, t.metricsKind, t.key, t.metrics, t.said)
	}
	return t
}

// Events adds one write's events. Make one per transaction with New: it
// takes the provenance read since the previous write.
type Events struct {
	at   time.Time
	prov []byte
}

// Provenance is an event's provenance (event_outbox.provenance).
type Provenance struct {
	provenance.Source
	Collector        string `json:"collector"`
	CollectorVersion string `json:"collector_version"`
	CollectorRev     string `json:"collector_revision,omitempty"`
	ParserVersion    string `json:"parser_version"`
}

// New starts a write observed at at, with the provenance in ctx.
func New(ctx context.Context, at time.Time) *Events {
	p := Provenance{Source: provenance.From(ctx).Take(), Collector: "yts",
		CollectorVersion: version.Version, CollectorRev: version.Revision, ParserVersion: ytparse.Version}
	b, err := json.Marshal(p)
	if err != nil {
		b = []byte("{}")
	}
	return &Events{at: at, prov: b}
}

// At is the observation time.
func (e *Events) At() time.Time { return e.at }

// Content adds a content event for each of ids whose stored content
// changed since its last one. It returns how many it added.
func (e *Events) Content(ctx context.Context, q db.Querier, t Table, ids ...string) (int64, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	tag, err := q.Exec(ctx, t.contentSQL, ids, e.at, e.prov)
	if err != nil {
		return 0, fmt.Errorf("outbox: %s events: %w", t.kind, err)
	}
	return tag.RowsAffected(), nil
}

// Counts is how many counts events a write added, by why they went out.
type Counts struct {
	First    int64 // the item's first counts
	Changed  int64 // a count changed since the last one
	Repeated int64 // nothing changed, but the last one went out a day or more before
	LeftOut  int64 // not added: the item's first counts, which its content event said (SaveComments)
}

// All is how many it added in all.
func (c Counts) All() int64 { return c.First + c.Changed + c.Repeated }

// Metrics adds a counts event for each of ids whose counts changed since
// the last one, or whose last one went out a day or more before. It
// returns how many it added.
func (e *Events) Metrics(ctx context.Context, q db.Querier, t Table, ids ...string) (Counts, error) {
	return e.metrics(ctx, q, t, nil, ids)
}

// metrics is Metrics. The first counts of those in said are left out when
// the content event carries them (Table.said): they count as sent, so the
// next change and the daily repeat go out as always.
func (e *Events) metrics(ctx context.Context, q db.Querier, t Table, said, ids []string) (Counts, error) {
	var c Counts
	if len(ids) == 0 || t.metricsSQL == "" {
		return c, nil
	}
	if err := q.QueryRow(ctx, t.metricsSQL, ids, e.at, e.prov, said).Scan(&c.First, &c.Changed, &c.Repeated, &c.LeftOut); err != nil {
		return Counts{}, fmt.Errorf("outbox: %s events: %w", t.metricsKind, err)
	}
	return c, nil
}

// SaveComments adds comments' events as Write does, and returns why their
// counts went out. With leaveOut, a comment's first counts don't go out
// again as counts when the content event of this same save carries them
// (the platform's agreement of 1 January).
func (e *Events) SaveComments(ctx context.Context, q db.Querier, leaveOut bool, ids ...string) (Counts, error) {
	if len(ids) == 0 {
		return Counts{}, nil
	}
	rows, err := q.Query(ctx, Comments.contentSQL, ids, e.at, e.prov)
	if err != nil {
		return Counts{}, fmt.Errorf("outbox: %s events: %w", Comments.kind, err)
	}
	said, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return Counts{}, fmt.Errorf("outbox: %s events: %w", Comments.kind, err)
	}
	if !leaveOut {
		said = nil
	}
	return e.metrics(ctx, q, Comments, said, ids)
}

// Write adds both: content events, then counts events.
func (e *Events) Write(ctx context.Context, q db.Querier, t Table, ids ...string) error {
	if _, err := e.Content(ctx, q, t, ids...); err != nil {
		return err
	}
	_, err := e.Metrics(ctx, q, t, ids...)
	return err
}

// CommentRead is the payload key of a video's last comment reading
// (comment_reads), in the video's and the comment coverage's events. It is
// not a column of videos, and yt.video.v1 doesn't have it.
const CommentRead = "comment_read"

// coverageEvery is how often a video's coverage goes out when only the
// time of its last reading moved.
const coverageEvery = "1 hour"

var commentCoverageSQL = fmt.Sprintf(`WITH cur AS (
		SELECT v.id, jsonb_build_object('id', v.id, 'channel_id', v.channel_id, 'comments_disabled', v.comments_disabled,
			'comments_partial', v.comments_partial, 'comments_complete_pct', v.comments_complete_pct,
			'%[1]s', to_jsonb(r) - 'video_id') AS payload
		FROM videos v JOIN comment_reads r ON r.video_id = v.id WHERE v.id = ANY($1::text[])
	), h AS (
		SELECT id, payload, sha256(convert_to((payload #- '{%[1]s,read_at}' #- '{channel_id}')::text, 'UTF8')) AS mh FROM cur
	), changed AS (
		INSERT INTO outbox_state AS s (kind, entity_id, metrics_hash, metrics_at)
		SELECT '%[2]s', id, mh, $2::timestamptz FROM h
		ON CONFLICT (kind, entity_id) DO UPDATE SET metrics_hash = EXCLUDED.metrics_hash, metrics_at = EXCLUDED.metrics_at
			WHERE s.metrics_hash IS DISTINCT FROM EXCLUDED.metrics_hash OR s.metrics_at IS NULL
				OR s.metrics_at <= EXCLUDED.metrics_at - interval '%[3]s'
		RETURNING entity_id
	)
	INSERT INTO event_outbox (kind, entity_id, partition_key, observed_at, payload, provenance)
	SELECT '%[2]s', h.id, h.id, $2::timestamptz, h.payload, $3::jsonb
	FROM h JOIN changed ON changed.entity_id = h.id ORDER BY h.id`, CommentRead, KindCommentCoverage, coverageEvery)

// CommentCoverage adds an event with the comment coverage of each of the
// videos whose comments were read, when the state or a count changed since
// its last one, or that one went out an hour or more before. It returns how
// many it added.
//
// The store takes the newest event that carries coverage, and a video's own
// event carries it too. So the caller first locks the videos' rows, then
// takes the events' time: a video event written before has an earlier time,
// and one written after sees this coverage.
func (e *Events) CommentCoverage(ctx context.Context, q db.Querier, videoIDs ...string) (int64, error) {
	if len(videoIDs) == 0 {
		return 0, nil
	}
	tag, err := q.Exec(ctx, commentCoverageSQL, videoIDs, e.at, e.prov)
	if err != nil {
		return 0, fmt.Errorf("outbox: comment coverage events: %w", err)
	}
	return tag.RowsAffected(), nil
}

// Coverage adds an hourly roll-up event per job kind (the contract's
// JobCoverage, job_count jobs) for each hour of usage_hourly (fix 5) that
// started at or after from and ended by to, once each. It returns how many
// it added.
func (e *Events) Coverage(ctx context.Context, q db.Querier, from, to time.Time) (int64, error) {
	tag, err := q.Exec(ctx, `WITH cur AS (
			SELECT u.kind || '@' || to_char(u.hour AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24":00Z"') AS id, to_jsonb(u) AS payload
			FROM usage_hourly u WHERE u.hour >= $1 AND u.hour + interval '1 hour' <= $2
		), fresh AS (
			INSERT INTO outbox_state (kind, entity_id, content_hash) SELECT 'coverage', id, '\x00'::bytea FROM cur
			ON CONFLICT (kind, entity_id) DO NOTHING RETURNING entity_id
		)
		INSERT INTO event_outbox (kind, entity_id, partition_key, observed_at, payload, provenance)
		SELECT 'coverage', cur.id, cur.id, $3::timestamptz, cur.payload, $4::jsonb
		FROM cur JOIN fresh ON fresh.entity_id = cur.id ORDER BY cur.id`, from, to, e.at, e.prov)
	if err != nil {
		return 0, fmt.Errorf("outbox: coverage events: %w", err)
	}
	return tag.RowsAffected(), nil
}

// Tombstone adds an erased account's tombstone (D-098): the relay sends an
// empty record keyed by the account on each topic keyed by accounts, so a
// compacted copy forgets it.
func (e *Events) Tombstone(ctx context.Context, q db.Querier, accountID string) error {
	// One waiting tombstone is enough (an erasure runs twice).
	_, err := q.Exec(ctx, `INSERT INTO event_outbox (kind, entity_id, partition_key, observed_at, payload, provenance)
		SELECT $1, $2, $2, $3, '{}'::jsonb, '{}'::jsonb
		WHERE NOT EXISTS (SELECT 1 FROM event_outbox WHERE kind = $1 AND entity_id = $2 AND published_at IS NULL)`,
		KindTombstone, accountID, e.at)
	if err != nil {
		return fmt.Errorf("outbox: tombstone: %w", err)
	}
	return nil
}

// ErasureOutcome adds the answer to the erasure request whose reference is
// ref, finished (or refused) at the events' time. It holds nothing else:
// never the account or its replacement.
func (e *Events) ErasureOutcome(ctx context.Context, q db.Querier, ref, outcome string) error {
	_, err := q.Exec(ctx, `INSERT INTO event_outbox (kind, entity_id, partition_key, observed_at, payload, provenance)
		VALUES ($1, $2, $2, $3, jsonb_build_object('request_id', $2::text, 'outcome', $4::text, 'finished_at', $3::timestamptz), '{}'::jsonb)`,
		KindErasureOutcome, ref, e.at, outcome)
	if err != nil {
		return fmt.Errorf("outbox: erasure outcome: %w", err)
	}
	return nil
}

// MediaKey names one stored image (the media table's key).
type MediaKey struct{ Kind, EntityID, SHA256 string }

// ID is the image's media ID: kind, owner and the first 16 hex of its
// SHA-256 ("thumb:<video>:<hash>"); the contract's is "yt:media:" and this.
func (k MediaKey) ID() string {
	h := k.SHA256
	if len(h) > 16 {
		h = h[:16]
	}
	return k.Kind + ":" + k.EntityID + ":" + h
}

// MediaEvent adds an event of kind (KindMedia, KindMediaReady or
// KindMediaDeleted) for each image, from its row as it is now, keyed by
// its media ID.
func (e *Events) MediaEvent(ctx context.Context, q db.Querier, kind string, keys ...MediaKey) (int64, error) {
	if len(keys) == 0 {
		return 0, nil
	}
	ks, es, hs := make([]string, len(keys)), make([]string, len(keys)), make([]string, len(keys))
	for i, k := range keys {
		ks[i], es[i], hs[i] = k.Kind, k.EntityID, k.SHA256
	}
	tag, err := q.Exec(ctx, `INSERT INTO event_outbox (kind, entity_id, partition_key, observed_at, payload, provenance)
		SELECT $1, m.kind || ':' || m.entity_id || ':' || left(m.sha256, 16), m.kind || ':' || m.entity_id || ':' || left(m.sha256, 16),
			$5::timestamptz, to_jsonb(m), $6::jsonb
		FROM media m JOIN unnest($2::text[], $3::text[], $4::text[]) AS k (kind, entity_id, sha256) USING (kind, entity_id, sha256)
		ORDER BY m.kind, m.entity_id, m.sha256`, kind, ks, es, hs, e.at, e.prov)
	if err != nil {
		return 0, fmt.Errorf("outbox: %s events: %w", kind, err)
	}
	return tag.RowsAffected(), nil
}

// Keep is how long sent events stay when the scheduler isn't told (the
// chart tells it: 6 hours, the owner, 1 January): they are copies made for
// sending, and the data stays in its tables.
const Keep = 7 * 24 * time.Hour

// Prune deletes events sent before cutoff, a batch at a time, and returns
// how many. Unsent events are never deleted.
func Prune(ctx context.Context, q db.Querier, cutoff time.Time) (int64, error) {
	const batch = 10000
	var total int64
	for {
		tag, err := q.Exec(ctx, `DELETE FROM event_outbox WHERE id IN (
			SELECT id FROM event_outbox WHERE published_at < $1 ORDER BY published_at LIMIT $2)`, cutoff, batch)
		if err != nil {
			return total, fmt.Errorf("outbox: pruning sent events: %w", err)
		}
		total += tag.RowsAffected()
		if tag.RowsAffected() < batch || ctx.Err() != nil {
			return total, ctx.Err()
		}
	}
}

// Row is one outbox event as stored.
type Row struct {
	ID           int64
	Kind         string
	EntityID     string
	PartitionKey string
	ObservedAt   time.Time
	Payload      []byte // JSON
	Provenance   []byte // JSON: Provenance
}

// Unsent returns up to limit events not yet sent, after id after, oldest
// first.
func Unsent(ctx context.Context, q db.Querier, after int64, limit int) ([]Row, error) {
	rows, err := q.Query(ctx, `SELECT id, kind, entity_id, partition_key, observed_at, payload, provenance
		FROM event_outbox WHERE published_at IS NULL AND id > $1 ORDER BY id LIMIT $2`, after, limit)
	if err != nil {
		return nil, fmt.Errorf("outbox: reading unsent events: %w", err)
	}
	defer rows.Close()
	var out []Row
	for rows.Next() {
		var r Row
		if err := rows.Scan(&r.ID, &r.Kind, &r.EntityID, &r.PartitionKey, &r.ObservedAt, &r.Payload, &r.Provenance); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// Pending returns up to limit events to send, oldest first: not sent, and
// not refused (failure set) since the relay started. The answers to erasure
// requests are not among them (PendingAnswers).
func Pending(ctx context.Context, q db.Querier, limit int) ([]Row, error) {
	return pending(ctx, q, "kind <> $2", limit)
}

// PendingAnswers returns up to limit answers to erasure requests to send,
// oldest first. The relay sends them apart (relay.Answers).
func PendingAnswers(ctx context.Context, q db.Querier, limit int) ([]Row, error) {
	return pending(ctx, q, "kind = $2", limit)
}

func pending(ctx context.Context, q db.Querier, kind string, limit int) ([]Row, error) {
	rows, err := q.Query(ctx, `SELECT id, kind, entity_id, partition_key, observed_at, payload, provenance
		FROM event_outbox WHERE published_at IS NULL AND failure IS NULL AND `+kind+` ORDER BY id LIMIT $1`, limit, KindErasureOutcome)
	if err != nil {
		return nil, fmt.Errorf("outbox: reading pending events: %w", err)
	}
	defer rows.Close()
	var out []Row
	for rows.Next() {
		var r Row
		if err := rows.Scan(&r.ID, &r.Kind, &r.EntityID, &r.PartitionKey, &r.ObservedAt, &r.Payload, &r.Provenance); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// MarkSent records that the events were published, at now. A sent
// tombstone is deleted: it names an erased account (D-098), and its copy
// serves no replay.
func MarkSent(ctx context.Context, q db.Querier, ids []int64, now time.Time) error {
	if len(ids) == 0 {
		return nil
	}
	if _, err := q.Exec(ctx, `UPDATE event_outbox SET published_at = $2, attempts = attempts + 1, failure = NULL
		WHERE id = ANY($1)`, ids, now); err != nil {
		return err
	}
	_, err := q.Exec(ctx, `DELETE FROM event_outbox WHERE id = ANY($1) AND kind = $2`, ids, KindTombstone)
	return err
}

// MarkFailed records why an event can't be published (the contract
// refused it, or Kafka can't take it). It stays unsent, and is tried again
// when the relay restarts (after a fix).
func MarkFailed(ctx context.Context, q db.Querier, id int64, reason string) error {
	if len(reason) > 2000 {
		reason = reason[:2000]
	}
	_, err := q.Exec(ctx, `UPDATE event_outbox SET failure = $2, attempts = attempts + 1 WHERE id = $1`, id, reason)
	return err
}

// RetryFailed clears the failures of unsent events, so they are tried
// again; the relay calls it when it starts. It returns how many.
func RetryFailed(ctx context.Context, q db.Querier) (int64, error) {
	tag, err := q.Exec(ctx, `UPDATE event_outbox SET failure = NULL WHERE published_at IS NULL AND failure IS NOT NULL`)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}
