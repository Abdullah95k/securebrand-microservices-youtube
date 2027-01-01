// Package monitor turns the system's state into Prometheus metrics (plan
// §8.13): the job queue, freshness and capacity, the API quota, comment
// completeness, fill rates and parse failures, discovery, privacy
// (erasure age, suppression violations), and each worker's proxy pool. It
// also keeps proxy health in the database (without credentials) and runs
// the canary checks.
package monitor

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/apiunits"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/db"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/fill"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/metrics"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/phase0"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/proxypool"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/ytapi"
)

// AuditKey stores the last privacy audit's result for the metrics.
const AuditKey = "privacy_audit_last"

// AuditResult is what the scheduler stores after each audit.
type AuditResult struct {
	Violations int       `json:"violations"`
	At         time.Time `json:"at"`
}

type gauge struct {
	name, help string
	sql        string
	args       []any
	labels     []string // column names of the label columns, in order
}

// DB refreshes the database-derived metrics.
func DB(ctx context.Context, pool *pgxpool.Pool, reg *metrics.Registry, now time.Time) error {
	day := now.Add(-24 * time.Hour)
	gauges := []gauge{
		{"yt_queue_jobs", "Jobs in the queue.", `SELECT kind, priority::text, count(*) FROM schedule GROUP BY 1, 2`, nil, []string{"kind", "priority"}},
		{"yt_queue_due", "Jobs due now and not running.", `SELECT kind, priority::text, count(*) FROM schedule
			WHERE due_at <= now() AND dead_at IS NULL AND (lease_until IS NULL OR lease_until < now()) GROUP BY 1, 2`, nil, []string{"kind", "priority"}},
		{"yt_queue_running", "Jobs running.", `SELECT kind, count(*) FROM schedule WHERE lease_until >= now() GROUP BY 1`, nil, []string{"kind"}},
		{"yt_queue_failing", "Jobs whose last run failed (dead jobs not counted).", `SELECT kind, count(*) FROM schedule
			WHERE last_error IS NOT NULL AND dead_at IS NULL GROUP BY 1`, nil, []string{"kind"}},
		{"yt_queue_dead", "Jobs dead after too many failures: not retried until requeued.", `SELECT kind, count(*) FROM schedule
			WHERE dead_at IS NOT NULL GROUP BY 1`, nil, []string{"kind"}},
		{"yt_queue_oldest_due_seconds", "How long the oldest due job has waited.", `SELECT kind,
			COALESCE(EXTRACT(EPOCH FROM now() - min(due_at)), 0) FROM schedule WHERE due_at <= now() AND dead_at IS NULL GROUP BY 1`, nil, []string{"kind"}},
		{"yt_channels_listed", "Listed channels.", `SELECT kind, tier, count(*) FROM channels WHERE status = 'listed' GROUP BY 1, 2`, nil, []string{"kind", "tier"}},
		{"yt_hot_channels", "Listed channels kept in tier A because a client watches them (registry.account_request.v1).",
			`SELECT count(*) FROM hot_channels h JOIN channels c ON c.id = h.channel_id WHERE c.status = 'listed'`, nil, nil},
		{"yt_channels_by_status", "Channels by status.", `SELECT status, count(*) FROM channels GROUP BY 1`, nil, []string{"status"}},
		{"yt_videos_new_24h", "Videos first seen in the last 24 hours.", `SELECT source, count(*) FROM videos WHERE first_seen >= $1 GROUP BY 1`, []any{day}, []string{"source"}},
		{"yt_comments_new_24h", "Comments first seen in the last 24 hours.", `SELECT count(*) FROM comments WHERE first_seen >= $1`, []any{day}, nil},
		{"yt_comments_complete_pct", "Average comment completeness of videos checked in 7 days.", `SELECT COALESCE(avg(comments_complete_pct), 100)
			FROM videos WHERE comments_complete_pct IS NOT NULL AND last_checked >= $1`, []any{now.Add(-7 * 24 * time.Hour)}, nil},
		{"yt_comments_partial_videos", "Videos whose comments hit the cap.", `SELECT count(*) FROM videos WHERE comments_partial`, nil, nil},
		{"yt_detection_delay_seconds", "Average delay from publish to first seen, last 24 hours, exact dates only.", `SELECT source,
			COALESCE(avg(EXTRACT(EPOCH FROM first_seen - published_at)), 0) FROM videos
			WHERE first_seen >= $1 AND published_precision_s = 0 AND published_at <= first_seen GROUP BY 1`, []any{day}, []string{"source"}},
		{"yt_parse_failures_open", "Parse failures not resolved.", `SELECT endpoint, count(*) FROM parse_failures WHERE resolved_at IS NULL GROUP BY 1`, nil, []string{"endpoint"}},
		{"yt_parse_failures_24h", "Parse failures in the last 24 hours.", `SELECT count(*) FROM parse_failures WHERE at >= $1`, []any{day}, nil},
		{"yt_fill_rate", "Share of readings with the field present, last 3 hours.", `SELECT endpoint, field,
			sum(present)::float / NULLIF(sum(seen), 0) FROM field_fill_rates WHERE window_start >= $1 GROUP BY 1, 2`,
			[]any{now.Add(-3 * time.Hour)}, []string{"endpoint", "field"}},
		{"yt_fill_rate_baseline", "The same over the 7 days before.", `SELECT endpoint, field,
			sum(present)::float / NULLIF(sum(seen), 0) FROM field_fill_rates WHERE window_start >= $1 AND window_start < $2 GROUP BY 1, 2`,
			[]any{now.Add(-7*24*time.Hour - 3*time.Hour), now.Add(-3 * time.Hour)}, []string{"endpoint", "field"}},
		{"yt_erasure_requests", "Erasure requests by status.", `SELECT status, count(*) FROM erasure_requests GROUP BY 1`, nil, []string{"status"}},
		{"yt_erasure_oldest_pending_seconds", "Age of the oldest erasure request not finished: pending, or done and not answered yet.", `SELECT COALESCE(EXTRACT(EPOCH FROM now() - min(received_at)), 0)
			FROM erasure_requests WHERE status = 'pending' OR status = 'done' AND source = 'contract' AND request_ref <> '' AND outcome_at IS NULL`, nil, nil},
		{"yt_suppression_entries", "Active suppression list entries.", `SELECT kind, count(*) FROM suppression_list WHERE override_at IS NULL GROUP BY 1`, nil, []string{"kind"}},
		{"yt_enrichment_backlog", "Commenters waiting for enrichment.", `SELECT count(*) FROM schedule WHERE kind = 'enrich' AND due_at <= now() AND dead_at IS NULL`, nil, nil},
		{"yt_discovery_candidates", "Discovery candidates by status.", `SELECT status, count(*) FROM candidates GROUP BY 1`, nil, []string{"status"}},
		{"yt_discovery_checked_24h", "Candidates checked in the last 24 hours, by what became of them (accepted: waiting in the ranking).", `SELECT CASE
				WHEN status = 'checked' THEN 'accepted' WHEN status = 'no_match' AND decision = 'channel not found' THEN 'gone'
				ELSE status END, count(*) FROM candidates WHERE checked_at >= $1 GROUP BY 1`, []any{day}, []string{"result"}},
		{"yt_discovery_ranking", "Channels waiting to be followed, by list (owner: imported into the ranking; found: by discovery), kind and follow score (0.7: 0.7 to under 0.8).", `SELECT
				CASE WHEN list_kind IS NULL THEN 'found' ELSE 'owner' END, follow_kind,
				to_char(LEAST(floor((follow_score + 1e-6) * 10), 9) / 10, 'FM0.0'), count(*)
			FROM candidates WHERE status = 'checked' GROUP BY 1, 2, 3`, nil, []string{"list", "kind", "score"}},
		{"yt_discovery_followed_24h", "Channels followed from the ranking in the last 24 hours, by list (owner, found).",
			`SELECT CASE WHEN list_kind IS NULL THEN 'found' ELSE 'owner' END, count(*) FROM candidates WHERE followed_at >= $1 GROUP BY 1`,
			[]any{day}, []string{"list"}},
		{"yt_discovery_owner_unchecked", "Channels of the owner's lists that wait for their check before the ranking.",
			`SELECT count(*) FROM candidates WHERE status = 'new' AND list_kind IS NOT NULL`, nil, nil},
		{"yt_discovery_looks", "Channels waiting for their check, by the first look over the official API (done, waiting).",
			`SELECT CASE WHEN looked_at IS NULL THEN 'waiting' ELSE 'done' END, count(*) FROM candidates WHERE status = 'new' GROUP BY 1`,
			nil, []string{"look"}},
		{"yt_discovery_reviews", "Channels reviewed over the official API beside the website's check, by what each says (core, mention, no_match, gone).",
			`SELECT CASE WHEN c.decision = 'channel not found' THEN 'gone' WHEN c.status = 'no_match' THEN 'no_match' ELSE COALESCE(c.follow_kind, 'unknown') END,
				CASE WHEN a.decision = 'channel not found' THEN 'gone' ELSE COALESCE(a.kind, 'no_match') END, count(*)
			FROM api_reviews a JOIN candidates c USING (channel_id) GROUP BY 1, 2`, nil, []string{"website", "api"}},
		{"yt_discovery_listed_24h", "Channels discovery listed in the last 24 hours.", `SELECT kind, count(*) FROM channels
			WHERE added_by = 'discovery' AND first_seen >= $1 GROUP BY 1`, []any{day}, []string{"kind"}},
		{"yt_fb_candidates", "Facebook links of listed channels for the Facebook collector, by its answer (unsent: not sent yet).",
			`SELECT COALESCE(result, 'unsent'), count(*) FROM fb_candidates GROUP BY 1`, nil, []string{"result"}},
		// Every route on (the owner, 20 December): what each one finds.
		{"yt_discovery_new_24h", "New discovery candidates in the last 24 hours, by the route that found them first (runbook §29).",
			`SELECT COALESCE(sources[1], 'unknown'), count(*) FROM candidates WHERE first_found >= $1 GROUP BY 1`, []any{day}, []string{"source"}},
		{"yt_discovery_candidates_by_source", "Discovery candidates by every route that found them (one found twice counts in both).",
			`SELECT s, count(*) FROM candidates, unnest(sources) AS s GROUP BY 1`, nil, []string{"source"}},
		{"yt_discovery_suggested_24h", "New discovery candidates from suggested videos in the last 24 hours.",
			`SELECT count(*) FROM candidates WHERE 'suggested' = ANY(sources) AND first_found >= $1`, []any{day}, nil},
		{"yt_analysis_variant_sets", "Keywords with analysis's variants (analysis.keyword_variants.v1, read by the relay).",
			`SELECT count(*) FROM analysis_variant_sets`, nil, nil},
		{"yt_analysis_variants", "Analysis's keyword spellings, by whether they count only beside another keyword.",
			`SELECT CASE WHEN ambiguous THEN 'ambiguous' ELSE 'plain' END, count(*) FROM analysis_variants GROUP BY 1`, nil, []string{"type"}},
		{"yt_discovered_keywords", "Analysis's discovered keywords (analysis.discovered_keywords.v1): active and plain, active and ambiguous (counted only beside another keyword), or expired.",
			`SELECT CASE WHEN NOT pinned AND expires_at <= now() THEN 'expired' WHEN ambiguous THEN 'ambiguous' ELSE 'plain' END, count(*)
			FROM discovered_keywords GROUP BY 1`, nil, []string{"state"}},
		{"yt_candidate_scores", "Discovery candidates analysis has scored (analysis.candidate_score.v1), by band.",
			`SELECT COALESCE(band, CASE WHEN score >= 0.7 THEN 'high' WHEN score < 0.3 THEN 'low' ELSE 'medium' END), count(*)
			FROM candidate_scores GROUP BY 1`, nil, []string{"band"}},
		{"yt_keyword_suggestions_new", "Keyword suggestions waiting for a decision.", `SELECT count(*) FROM keyword_suggestions WHERE status = 'new'`, nil, nil},
		{"yt_keywords_low_precision", "Keywords flagged for low precision today.", `SELECT count(*) FROM keyword_stats
			WHERE day = $1::date AND matches >= 20 AND confirmed::float / matches < 0.3`, []any{now.UTC().Format("2006-01-02")}, nil},
		{"yt_db_size_bytes", "Database size.", `SELECT pg_database_size(current_database())`, nil, nil},
		{"yt_outbox_unsent", "Outbox events not yet sent to Kafka, by kind (fix 12).",
			`SELECT kind, count(*) FROM event_outbox WHERE published_at IS NULL GROUP BY 1`, nil, []string{"kind"}},
		{"yt_outbox_failed", "Outbox events refused (by the contract, or too large for Kafka): not sent, tried again when the relay restarts.",
			`SELECT count(*) FROM event_outbox WHERE published_at IS NULL AND failure IS NOT NULL`, nil, nil},
		{"yt_outbox_oldest_unsent_seconds", "Age of the oldest outbox event waiting to be sent (refused events are yt_outbox_failed, not counted here).",
			`SELECT COALESCE(EXTRACT(EPOCH FROM now() - min(created_at)), 0) FROM event_outbox WHERE published_at IS NULL AND failure IS NULL`, nil, nil},
		{"yt_webhook_deliveries", "Webhook deliveries by endpoint and status (dead: gave up).",
			`SELECT endpoint, status, count(*) FROM webhook_deliveries GROUP BY 1, 2`, nil, []string{"endpoint", "status"}},
		{"yt_webhook_oldest_pending_seconds", "Age of the oldest event still waiting to be delivered, by endpoint.",
			`SELECT dl.endpoint, EXTRACT(EPOCH FROM now() - min(ev.created_at)) FROM webhook_deliveries dl
			JOIN webhook_events ev ON ev.id = dl.event_id WHERE dl.status = 'pending' GROUP BY 1`, nil, []string{"endpoint"}},
		{"yt_media_bytes", "Stored images, by kind (files still in storage).", `SELECT kind, COALESCE(sum(bytes), 0) FROM media
			WHERE deleted_at IS NULL GROUP BY kind`, nil, []string{"kind"}},
		{"yt_media_handoff", "Images by kind and hand-off state: stored, announced (waiting for analysis), deleted_processed, deleted_expired.",
			`SELECT kind, CASE WHEN deleted_at IS NOT NULL THEN 'deleted_' || COALESCE(delete_reason, 'unknown')
				WHEN announced_at IS NOT NULL THEN 'announced' ELSE 'stored' END, count(*) FROM media GROUP BY 1, 2`, nil, []string{"kind", "state"}},
		{"yt_media_past_deadline", "Announced images still in storage an hour after their deadline (the relay's deletion is failing or stopped).",
			`SELECT count(*) FROM media WHERE announced_at IS NOT NULL AND deleted_at IS NULL AND delete_after < $1`,
			[]any{now.Add(-time.Hour)}, nil},
		{"yt_commenter_avatars", "Commenters' profile pictures (D-097): commenters with one stored, looked at but missing, or waiting to be downloaded.",
			`SELECT 'stored', count(DISTINCT entity_id) FROM media WHERE kind = 'author_avatar'
			UNION ALL SELECT 'missing', count(*) FROM author_avatar_checks WHERE NOT found
			UNION ALL SELECT 'waiting', count(*) FROM schedule WHERE kind = 'media' AND starts_with(entity_id, 'author_avatar:') AND dead_at IS NULL`,
			nil, []string{"state"}},
		{"yt_commenter_avatars_24h", "Commenters' profile pictures stored in the last 24 hours.",
			`SELECT count(*) FROM media WHERE kind = 'author_avatar' AND first_seen >= $1`, []any{day}, nil},
		{"yt_media_jobs_due", "Image downloads waiting.", `SELECT count(*) FROM schedule WHERE kind = 'media' AND due_at <= now() AND dead_at IS NULL`, nil, nil},
		{"yt_archive_bytes", "Archive size (compressed), by table.", `SELECT table_name, COALESCE(sum(bytes), 0) FROM archive_index GROUP BY table_name`, nil, []string{"table"}},
		{"yt_archive_rows", "Archived rows, by table.", `SELECT table_name, COALESCE(sum(rows), 0) FROM archive_months GROUP BY table_name`, nil, []string{"table"}},
		{"yt_erasure_outcomes", "Erasure requests answered to the portal, by answer.", `SELECT outcome, count(*) FROM erasure_requests WHERE outcome_at IS NOT NULL GROUP BY 1`, nil, []string{"outcome"}},
		{"yt_archive_unscrubbed_seconds", "Age of the oldest erasure not yet applied to the archive (0: none).",
			`SELECT COALESCE(EXTRACT(EPOCH FROM now() - min(s.created_at)), 0) FROM suppression_list s
			WHERE EXISTS (SELECT 1 FROM archive_index a WHERE a.scrubbed_at <= s.created_at)`, nil, nil},
		{"yt_partition_oldest_age_days", "Age of the oldest month still in Postgres, by table (archived after 12 months).",
			`SELECT p.relname, EXTRACT(EPOCH FROM now() - to_date(substring(c.relname from '_y(\d{4}m\d{2})$'), 'YYYY"m"MM')) / 86400
			FROM pg_inherits i JOIN pg_class c ON c.oid = i.inhrelid JOIN pg_class p ON p.oid = i.inhparent
			JOIN pg_namespace n ON n.oid = p.relnamespace
			WHERE n.nspname = current_schema() AND c.relname ~ '_y\d{4}m\d{2}$'
			AND p.relname IN ('channel_snapshots', 'video_snapshots', 'post_snapshots', 'comment_versions', 'author_profiles')
			AND to_date(substring(c.relname from '_y(\d{4}m\d{2})$'), 'YYYY"m"MM') = (
				SELECT min(to_date(substring(c2.relname from '_y(\d{4}m\d{2})$'), 'YYYY"m"MM'))
				FROM pg_inherits i2 JOIN pg_class c2 ON c2.oid = i2.inhrelid
				WHERE i2.inhparent = p.oid AND c2.relname ~ '_y\d{4}m\d{2}$')`, nil, []string{"table"}},
		{"yt_proxies_quarantined", "Proxy IPs in quarantine (all workers).", `SELECT count(*) FROM proxy_health WHERE state = 'quarantined'
			AND updated_at >= now() - interval '10 minutes'`, nil, nil},
		{"yt_proxies_cooling", "Proxy IPs resting after a block (all workers).", `SELECT count(*) FROM proxy_health WHERE cooldown_until > now()
			AND updated_at >= now() - interval '10 minutes'`, nil, nil},
		{"yt_proxies_reporting", "Proxy IPs whose worker saved their health in the last 10 minutes (all workers).",
			`SELECT count(*) FROM proxy_health WHERE updated_at >= now() - interval '10 minutes'`, nil, nil},
	}
	for _, g := range gauges {
		if err := setFromQuery(ctx, pool, reg, g); err != nil {
			return fmt.Errorf("metric %s: %w", g.name, err)
		}
	}
	// API quota today.
	var used, cap int
	err := pool.QueryRow(ctx, `SELECT COALESCE(sum(units_used), 0), COALESCE(max(units_cap), 0) FROM quota_ledger WHERE day = $1::date`,
		ytapi.PacificDay(now)).Scan(&used, &cap)
	if err != nil {
		return err
	}
	reg.Set("yt_api_quota_used_units", "Official API units used today (Pacific day).", nil, float64(used))
	reg.Set("yt_api_quota_cap_units", "Today's official API ceiling.", nil, float64(cap))
	// Google counts all other methods apart from the searches.
	for _, a := range []struct {
		of                          apiunits.Allowance
		prefix, used, cap, whatElse string
	}{
		{apiunits.Shared, "yt_api_units", "Official API units used today (Pacific day) by all methods but the search and the most-popular chart.",
			"Today's limit for yt_api_units_used (worker -api-units-per-day); 0: no call yet today.", "the website goes on alone"},
		{apiunits.Stats, "yt_api_stats_units", "Units used today (Pacific day) of the official API's allowance for videos.batchGetStats: the daily look at every held video.",
			"Today's limit for yt_api_stats_units_used (worker -api-video-look-units-per-day); 0: no call yet today.", "the videos' own checks go on"},
	} {
		var refused int
		err = pool.QueryRow(ctx, `SELECT COALESCE(sum(used), 0), COALESCE(max(cap), 0), count(*) FILTER (WHERE refused_until > $2)
			FROM `+a.of.Table()+` WHERE day = $1::date`, ytapi.PacificDay(now), now).Scan(&used, &cap, &refused)
		if err != nil {
			return err
		}
		reg.Set(a.prefix+"_used", a.used, nil, float64(used))
		reg.Set(a.prefix+"_cap", a.cap, nil, float64(cap))
		reg.Set(a.prefix+"_refused", "1 while no call is made because Google refused one; "+a.whatElse+".", nil, float64(refused))
	}
	// Capacity: the latest planner report.
	var supply, demand float64
	var stretch float32
	var ips *int
	var debt, detail []byte
	var planAt time.Time
	err = pool.QueryRow(ctx, `SELECT at, supply_per_hour, demand_per_hour, stretch, recommended_ips, debt, detail FROM capacity_reports ORDER BY at DESC LIMIT 1`).
		Scan(&planAt, &supply, &demand, &stretch, &ips, &debt, &detail)
	if err == nil {
		reg.Set("yt_capacity_report_timestamp_seconds", "When the newest capacity plan was made (the yt_capacity_* values are from it).", nil, float64(planAt.Unix()))
		var parts struct {
			Fixed       float64 `json:"fixed_per_hour"`
			Stretchable float64 `json:"stretchable_per_hour"`
			SpareTime   float64 `json:"spare_time_per_hour"`
			SpareDebt   float64 `json:"spare_debt_hours"`
			TargetUse   float64 `json:"target_use"`
			Pages       float64 `json:"pages_per_hour"`
			IPs         float64 `json:"ips_per_hour"`
			Jobs        float64 `json:"jobs_per_hour"`
			MoreJobs    int     `json:"recommended_jobs"`
		}
		if json.Unmarshal(detail, &parts) == nil {
			reg.Set("yt_capacity_fixed_per_hour", "Requests per hour of work the stretch can't slow.", nil, parts.Fixed)
			reg.Set("yt_capacity_stretchable_per_hour", "Requests per hour of refreshes the stretch can slow, without any stretch.", nil, parts.Stretchable)
			reg.Set("yt_capacity_spare_time_per_hour", "Requests per hour of lowest-priority work (images, enrichment), done in spare time.", nil, parts.SpareTime)
			reg.Set("yt_capacity_spare_debt_hours", "Overdue job-hours of lowest-priority work (images, enrichment).", nil, parts.SpareDebt)
			reg.Set("yt_capacity_target_use", "The share of the proxies' limit that the plan may fill (scheduler -target-use).", nil, parts.TargetUse)
			reg.Reset("yt_capacity_limit_per_hour")
			reg.Reset("yt_capacity_recommended_jobs")
			limit := func(by string, v float64) {
				if v > 0 {
					reg.Set("yt_capacity_limit_per_hour", "Requests per hour that the proxies (at yt_capacity_target_use of their limit) and the jobs running at once (at 90% of their time) can do; the smaller one is the supply.", map[string]string{"by": by}, v)
				}
			}
			limit("ips", parts.IPs)
			limit("jobs", parts.Jobs)
			if parts.MoreJobs > 0 {
				reg.Set("yt_capacity_recommended_jobs", "Jobs at once (worker -workers) that would close the gap, each at most 90% busy.", nil, float64(parts.MoreJobs))
			}
			reg.Set("yt_capacity_pages_per_hour", "Requests per hour that comment checks' pages save the videos' own refreshes; not in the demand.", nil, parts.Pages)
		}
		reg.Set("yt_capacity_supply_per_hour", "Requests per hour the collector can do: the smaller of yt_capacity_limit_per_hour.", nil, supply)
		reg.Set("yt_capacity_demand_per_hour", "Requests per hour the schedule asks for, without any stretch.", nil, demand)
		reg.Set("yt_capacity_stretch", "Interval stretch for tiers C, D and M (1 = none).", nil, float64(stretch))
		if ips != nil {
			reg.Set("yt_capacity_recommended_ips", "Proxy IPs that would close the gap, each at most 70% busy whatever yt_capacity_target_use is.", nil, float64(*ips))
		}
		reg.Reset("yt_freshness_debt_hours")
		var d map[string]float64
		if json.Unmarshal(debt, &d) == nil {
			for tier, h := range d {
				reg.Set("yt_freshness_debt_hours", "Overdue job-hours per tier.", map[string]string{"tier": tier}, h)
			}
		}
	}
	var audit AuditResult
	if ok, err := db.GetSetting(ctx, pool, AuditKey, &audit); err == nil && ok {
		reg.Set("yt_suppression_violations", "Suppressed items found in the database by the last audit (must be 0).", nil, float64(audit.Violations))
		reg.Set("yt_privacy_audit_timestamp_seconds", "When the last privacy audit ran.", nil, float64(audit.At.Unix()))
	}
	reg.Set("yt_monitor_timestamp_seconds", "When these metrics were refreshed.", nil, float64(now.Unix()))
	return nil
}

func setFromQuery(ctx context.Context, pool *pgxpool.Pool, reg *metrics.Registry, g gauge) error {
	rows, err := pool.Query(ctx, g.sql, g.args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	reg.Reset(g.name)
	found := false
	for rows.Next() {
		vals := make([]any, len(g.labels)+1)
		strs := make([]*string, len(g.labels))
		for i := range g.labels {
			vals[i] = &strs[i]
		}
		var v *float64
		vals[len(g.labels)] = &v
		if err := rows.Scan(vals...); err != nil {
			return err
		}
		labels := map[string]string{}
		for i, l := range g.labels {
			if strs[i] != nil {
				labels[l] = *strs[i]
			}
		}
		val := 0.0
		if v != nil {
			val = *v
		}
		reg.Set(g.name, g.help, labels, val)
		found = true
	}
	if !found && len(g.labels) == 0 {
		reg.Set(g.name, g.help, nil, 0)
	}
	return rows.Err()
}

// Database exports how the process uses its database connections: whether
// it waits for one of its own (worker.dbConnections).
func Database(reg *metrics.Registry, st *pgxpool.Stat) {
	for state, n := range map[string]int32{"in_use": st.AcquiredConns(), "idle": st.IdleConns()} {
		reg.Set("yt_db_connections", "The worker's database connections, by state.", map[string]string{"state": state}, float64(n))
	}
	reg.Set("yt_db_connections_max", "The most database connections the worker may open.", nil, float64(st.MaxConns()))
	reg.Set("yt_db_uses_total", "Times a database connection was taken.", nil, float64(st.AcquireCount()))
	reg.Set("yt_db_waits_total", "Times none was free and the work waited for one.", nil, float64(st.EmptyAcquireCount()))
	reg.Set("yt_db_wait_seconds_total", "Seconds of work spent waiting for a free one.", nil, st.EmptyAcquireWaitTime().Seconds())
}

// Pool exports a worker's proxy pool and saves proxy health (opaque IDs
// and states only).
func Pool(ctx context.Context, q db.Querier, reg *metrics.Registry, owner string, st proxypool.Stats, now time.Time) error {
	reg.Set("yt_pool_speed", "Pool speed (1 = normal; lower while the brake is on).", map[string]string{"worker": owner}, st.Speed)
	reg.Set("yt_pool_pauses_total", "Times the brake paused every request.", map[string]string{"worker": owner}, float64(st.Pauses))
	reg.Set("yt_pool_subnet_cooldowns_total", "Times a whole subnet was rested.", map[string]string{"worker": owner}, float64(st.SubnetCooldowns))
	for c, cs := range st.Classes {
		l := map[string]string{"worker": owner, "class": string(c)}
		reg.Set("yt_pool_blocked_requests_total", "Requests that met at least one block.", l, float64(cs.BlockedRequests))
		reg.Set("yt_pool_failover_ok_total", "Blocked requests that succeeded on another IP.", l, float64(cs.FailoverOK))
		reg.Set("yt_pool_parked_total", "Requests given up after several IPs.", l, float64(cs.Parked))
	}
	wl := map[string]string{"worker": owner}
	reg.Set("yt_images_refused_total", "Pictures that every IP asked was refused (set aside, not an IP's block).", wl, float64(st.PicturesRefused))
	reg.Set("yt_images_stops_total", "Times image downloads stopped for a while after several refusals.", wl, float64(st.ImageStops))
	stopped := 0.0
	if !st.ImagesStoppedUntil.IsZero() {
		stopped = 1
	}
	reg.Set("yt_images_stopped", "1 while image downloads are stopped after several refusals.", wl, stopped)
	healthy := 0
	for _, p := range st.Proxies {
		if Healthy(p) {
			healthy++
		}
	}
	reg.Set("yt_proxies_total", "Proxy IPs in this worker's pool.", wl, float64(len(st.Proxies)))
	reg.Set("yt_proxies_healthy", "Proxy IPs usable for page requests: not quarantined, not resting (player and image rests don't count).",
		wl, float64(healthy))
	for _, p := range st.Proxies {
		l := map[string]string{"worker": owner, "proxy": p.ID, "subnet": p.Subnet}
		reg.Set("yt_proxy_requests_total", "Requests per proxy IP.", l, float64(p.Requests))
		reg.Set("yt_proxy_blocks_total", "Block signals per proxy IP.", l, float64(p.Blocks))
		reg.Set("yt_proxy_bytes_total", "Bytes per proxy IP (requests and responses, compressed, on the wire).", l, float64(p.Bytes))
		state := "ok"
		var cool *time.Time
		for _, until := range p.CoolUntil {
			if cool == nil || until.After(*cool) {
				u := until
				cool = &u
			}
		}
		switch {
		case p.Quarantined:
			state = "quarantined"
		case cool != nil:
			state = "cooling"
		}
		q01 := 0.0
		if p.Quarantined {
			q01 = 1
		}
		reg.Set("yt_proxy_quarantined", "1 when the IP is in quarantine.", l, q01)
		var since *time.Time
		if p.Quarantined && !p.QuarantinedSince.IsZero() {
			since = &p.QuarantinedSince
		}
		if _, err := q.Exec(ctx, `INSERT INTO proxy_health (proxy_key, label, subnet, proxy_kind, state, cooldown_until, requests_24h, blocks_24h, updated_at, quarantined_since, player_blocks)
			VALUES ($1, $1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
			ON CONFLICT (proxy_key) DO UPDATE SET subnet = EXCLUDED.subnet, proxy_kind = EXCLUDED.proxy_kind, state = EXCLUDED.state,
				cooldown_until = EXCLUDED.cooldown_until, requests_24h = EXCLUDED.requests_24h, blocks_24h = EXCLUDED.blocks_24h,
				updated_at = EXCLUDED.updated_at, quarantined_since = EXCLUDED.quarantined_since, player_blocks = EXCLUDED.player_blocks`,
			p.ID, p.Subnet, string(p.Kind), state, cool, p.Requests, p.Blocks, now, since, p.BlocksByClass[proxypool.ClassPlayer]); err != nil {
			return err
		}
	}
	return nil
}

// RestoreQuarantine sets aside again, at a worker's start, the IPs of its
// pool that were quarantined before (and not released since). It returns
// how many it restored.
func RestoreQuarantine(ctx context.Context, q db.Querier, pp *proxypool.Pool) (int, error) {
	rows, err := q.Query(ctx, `SELECT proxy_key, quarantined_since FROM proxy_health
		WHERE quarantined_since IS NOT NULL AND (released_at IS NULL OR released_at < quarantined_since)`)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		var key string
		var since time.Time
		if err := rows.Scan(&key, &since); err != nil {
			return n, err
		}
		if pp.Quarantine(key, since) {
			n++
		}
	}
	return n, rows.Err()
}

// ApplyReleases takes out of quarantine the IPs of the pool released with
// "ytcollect proxies release" since they went in. It returns their IDs.
func ApplyReleases(ctx context.Context, q db.Querier, pp *proxypool.Pool) ([]string, error) {
	rows, err := q.Query(ctx, `SELECT proxy_key FROM proxy_health
		WHERE quarantined_since IS NOT NULL AND released_at IS NOT NULL AND released_at >= quarantined_since`)
	if err != nil {
		return nil, err
	}
	var keys []string
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			rows.Close()
			return nil, err
		}
		keys = append(keys, key)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	quarantined := map[string]bool{}
	for _, p := range pp.Stats().Proxies {
		quarantined[p.ID] = p.Quarantined
	}
	var released []string
	for _, key := range keys {
		if quarantined[key] && pp.Unquarantine(key) {
			released = append(released, key)
		}
	}
	return released, nil
}

// Healthy reports whether a proxy can serve page requests now: not
// quarantined, and not resting for any class but the player and images. The
// player is blocked often and asked sparingly (Phase 0 E1), and an image's
// refusal rests an IP for images only, so neither makes an IP unhealthy.
func Healthy(p proxypool.ProxyStats) bool {
	if p.Quarantined {
		return false
	}
	for c := range p.CoolUntil {
		if c != proxypool.ClassPlayer && c != proxypool.ClassCDN {
			return false
		}
	}
	return true
}

// Dead counts jobs that reached their failure limit (the worker's OnDead
// hook).
func Dead(reg *metrics.Registry) func(kind string) {
	return func(kind string) {
		reg.Add("yt_jobs_dead_total", "Jobs that reached their failure limit, by kind.", map[string]string{"kind": kind}, 1)
	}
}

// Raw counts raw responses (REQ-010 fix 8) by class (keep, 30d) and result
// (stored, failed, dropped), and the bytes stored.
func Raw(reg *metrics.Registry) func(class, result string, n int) {
	return func(class, result string, n int) {
		reg.Add("yt_raw_objects_total", "Raw responses, by class and result.", map[string]string{"class": class, "result": result}, 1)
		if result == "stored" {
			reg.Add("yt_raw_bytes_total", "Bytes of raw responses stored (gzipped), by class.", map[string]string{"class": class}, float64(n))
		}
	}
}

// Jobs counts job outcomes (the worker's OnResult hook).
func Jobs(reg *metrics.Registry) func(kind string, err error, took time.Duration) {
	return func(kind string, err error, took time.Duration) {
		result := "ok"
		if err != nil {
			result = "error"
		}
		reg.Add("yt_jobs_total", "Jobs run, by kind and result.", map[string]string{"kind": kind, "result": result}, 1)
		reg.Add("yt_job_seconds_total", "Time spent in jobs, by kind.", map[string]string{"kind": kind}, took.Seconds())
	}
}

// CanariesKey lists canary channel IDs in the settings; when it is unset,
// two listed channels are picked at random each round.
const CanariesKey = "canaries"

// Canary fetches a few public channels and their newest video, parses them
// and records only health: fill rates (endpoints "canary.*") and an ok
// gauge per check (plan §8.11).
func Canary(ctx context.Context, pool *pgxpool.Pool, fetch *phase0.Collector, rec *fill.Recorder, reg *metrics.Registry, log *slog.Logger) {
	var ids []string
	if ok, err := db.GetSetting(ctx, pool, CanariesKey, &ids); err != nil || !ok || len(ids) == 0 {
		rows, err := pool.Query(ctx, `SELECT id FROM channels WHERE status = 'listed' ORDER BY random() LIMIT 2`)
		if err != nil {
			return
		}
		for rows.Next() {
			var id string
			if rows.Scan(&id) == nil {
				ids = append(ids, id)
			}
		}
		rows.Close()
	}
	okCh, okV := 0, 0
	for _, id := range ids {
		var cost phase0.Cost
		ch, err := fetch.Channel(ctx, id, &cost)
		good := err == nil && ch.Channel.Title != "" && len(ch.Channel.Tabs) > 0
		rec.Observe("canary.channel", "title", err == nil && ch.Channel.Title != "")
		rec.Observe("canary.channel", "tabs", err == nil && len(ch.Channel.Tabs) > 0)
		rec.Observe("canary.channel", "subscribers", err == nil && (ch.Channel.Subscribers.OK || ch.About.Subscribers.OK))
		if !good {
			continue
		}
		okCh++
		tab, has := ch.Channel.Tabs["videos"]
		if !has {
			continue
		}
		tr, err := fetch.Tab(ctx, id, tab.Params, time.Time{}, 1, &cost)
		if err != nil || len(tr.Items) == 0 {
			rec.Observe("canary.tab", "items", false)
			continue
		}
		rec.Observe("canary.tab", "items", true)
		v, err := fetch.Video(ctx, tr.Items[0].VideoID, false, &cost)
		vgood := err == nil && v.Watch.Title != ""
		rec.Observe("canary.watch", "title", vgood)
		rec.Observe("canary.watch", "views", err == nil && v.Watch.Views.OK)
		if vgood {
			okV++
		}
	}
	reg.Set("yt_canary_channels_ok", "Canary channels read and parsed in the last round.", nil, float64(okCh))
	reg.Set("yt_canary_videos_ok", "Canary videos read and parsed in the last round.", nil, float64(okV))
	reg.Set("yt_canary_targets", "Canary channels tried in the last round.", nil, float64(len(ids)))
	reg.Set("yt_canary_timestamp_seconds", "When the last canary round ran.", nil, float64(time.Now().Unix()))
	if len(ids) > 0 && okCh == 0 && log != nil {
		log.Warn("canary: no channel could be read and parsed", "tried", strconv.Itoa(len(ids)))
	}
}
