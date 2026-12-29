// Package discovery finds Iraq-relevant channels that are not on the list
// yet (plan §5):
//
//   - the search runner searches every keyword spelling on the website on
//     rotation (priority keywords hourly, the rest every 6 hours), newest
//     first, and sweeps priority keywords on the official API every 3 hours
//     with an exact time window, under a hard daily quota ceiling kept in
//     the database;
//   - every hit (keyword → video → channel) is recorded; API hits are
//     deleted after 30 days (YouTube's API rule);
//   - a channel not on the list becomes a candidate; the candidate check
//     lists it when the channel itself posted at least one item matching
//     the keywords (D10, no size minimum), as core (country Iraq, ≥ 30% of
//     recent items matching, or its own page matching) or mention;
//   - no-match candidates are checked again after 90 days; erased channels
//     are never added back.
package discovery

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/apiunits"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/db"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/innertube"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/iraq"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/jsonx"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/kwstore"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/outbox"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/phase0"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/policy"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/privacy"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/queue"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/registry"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/worker"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/writer"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/ytapi"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/ytparse"
)

// DefaultQuotaCap is the daily ceiling of official API units this system
// may use (Google's default allowance is 10,000; 500 stay in reserve).
const DefaultQuotaCap = 9500

// DefaultWebParams sorts website search results by upload date, newest
// first. It can be changed in the settings (key "search_web_params").
const DefaultWebParams = "CAI%3D"

// Runner is the search runner and the candidate check.
type Runner struct {
	Pool     *pgxpool.Pool
	Fetch    *phase0.Collector
	API      *ytapi.Client // nil: website search only
	Write    *writer.Writer
	Sup      *privacy.Suppressor
	Log      *slog.Logger
	Now      func() time.Time
	QuotaCap int
	WebPages int // pages per website search (default 5)
	// Ranked: a candidate check lists nothing; the channels it accepts wait
	// in one ranking, and Follow lists the best of them.
	Ranked bool
	// Look: the official API has a first look at the channels that wait for
	// their check, within Units, and sets the checks' order.
	Look  bool
	Units apiunits.Budget
}

func (r *Runner) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// Handlers maps the discovery job kinds to their handlers.
func (r *Runner) Handlers() map[string]worker.Handler {
	return map[string]worker.Handler{
		queue.KindSearch:    r.search,
		queue.KindCandidate: r.candidate,
		queue.KindHandIn:    r.handIn,
		queue.KindTrending:  r.trending,
		queue.KindLook:      r.look,
	}
}

// Reserve takes units from today's official API quota (the quota day
// resets at midnight Pacific time). It returns false when the ceiling would
// be passed; the ceiling holds across every process, since it is checked
// in the database.
func Reserve(ctx context.Context, q db.Querier, now time.Time, units, ceiling int) (bool, error) {
	day := ytapi.PacificDay(now)
	if _, err := q.Exec(ctx, `INSERT INTO quota_ledger (day, units_used, units_cap) VALUES ($1, 0, $2) ON CONFLICT (day) DO NOTHING`,
		day, ceiling); err != nil {
		return false, err
	}
	tag, err := q.Exec(ctx, `UPDATE quota_ledger SET units_used = units_used + $2, updated_at = now()
		WHERE day = $1 AND units_used + $2 <= LEAST(units_cap, $3)`, day, units, ceiling)
	return tag.RowsAffected() == 1, err
}

// SyncTerms makes the search rotation match the keywords: a new keyword's
// spellings get search jobs at once, a removed one's jobs go. Analysis's
// discovered keywords wait behind the list's terms (rank 3, not 2), and get
// their jobs in score order. It returns how many terms were added and
// removed.
func SyncTerms(ctx context.Context, pool *pgxpool.Pool) (added, removed int, err error) {
	terms, err := kwstore.SearchTerms(ctx, pool)
	if err != nil {
		return 0, 0, err
	}
	keep := make([]string, 0, len(terms))
	for _, t := range terms {
		keep = append(keep, t.Normalized)
		if _, err := pool.Exec(ctx, `INSERT INTO search_terms (term, query, keyword_id, discovered) VALUES ($1, $2, $3, $4)
			ON CONFLICT (term) DO UPDATE SET query = EXCLUDED.query, keyword_id = EXCLUDED.keyword_id, discovered = EXCLUDED.discovered`,
			t.Normalized, t.Term, t.KeywordID, t.Discovered); err != nil {
			return added, removed, err
		}
		ok, err := queue.Ensure(ctx, pool, queue.KindSearch, t.Normalized, "", queue.P2, time.Now())
		if err != nil {
			return added, removed, err
		}
		if ok {
			added++
		}
		rank := 2
		if t.Discovered {
			rank = 3
		}
		if _, err := pool.Exec(ctx, `UPDATE schedule SET tier_rank = $3 WHERE kind = $1 AND entity_id = $2 AND tier_rank <> $3`,
			queue.KindSearch, t.Normalized, rank); err != nil {
			return added, removed, err
		}
	}
	// Trending in Iraq, hourly (the owner, 20 December).
	if _, err := queue.Ensure(ctx, pool, queue.KindTrending, TrendingRegion, "", queue.P2, time.Now()); err != nil {
		return added, removed, err
	}
	tag, err := pool.Exec(ctx, `DELETE FROM search_terms WHERE NOT (term = ANY($1))`, keep)
	if err != nil {
		return added, removed, err
	}
	removed = int(tag.RowsAffected())
	_, err = pool.Exec(ctx, `DELETE FROM schedule WHERE kind = $1 AND NOT (entity_id = ANY($2))`, queue.KindSearch, keep)
	return added, removed, err
}

// APIDataMaxAge is how long data from the official Data API may be kept
// (its terms: refresh or delete within 30 days).
const APIDataMaxAge = 30 * 24 * time.Hour

// apiCheckDeadline is when an unchecked candidate found only by the API is
// moved to the front of the queue, so its check (which reads the channel by
// scraping) happens before APIDataMaxAge.
const apiCheckDeadline = 20 * 24 * time.Hour

// PurgeAPIHits deletes official-API hits older than 30 days.
func PurgeAPIHits(ctx context.Context, q db.Querier, now time.Time) (int64, error) {
	tag, err := q.Exec(ctx, `DELETE FROM search_hits WHERE engine = 'api' AND found_at < $1`, now.Add(-APIDataMaxAge))
	return tag.RowsAffected(), err
}

// APIExpiry is what ExpireAPIData did.
type APIExpiry struct {
	Hits        int64 // official-API search hits deleted
	Videos      int64 // api_search videos whose API title and time were cleared
	Candidates  int64 // API-only candidates removed, unchecked after 30 days
	Prioritised int64 // API-only candidate checks moved to the front of the queue
	Looks       int64 // first looks cleared; a channel still waiting gets a new one
	Counts      int64 // videos' numbers from the API deleted (api_counts)
}

// ExpireAPIData keeps the official Data API's 30-day rule for everything yts
// first learned from the API (REQ-010 fix 10; REQ-004 §1):
//
//   - search hits from the API are deleted after 30 days;
//   - a video first stored from an API hit (source api_search) starts with
//     the API's title and time, and its website read replaces them. If that
//     read never succeeded within 30 days (last_checked still empty), the
//     API's title and time are cleared; the row keeps the video ID, so a
//     later website read fills it;
//   - a candidate found only by the API is checked by reading its channel
//     page, after which its ID is scraped data. A check still waiting after
//     20 days is moved to the front of the queue; a candidate still
//     unchecked after 30 days is removed, with its job;
//   - the score of a first look (look) is cleared after 30 days, and a
//     video's numbers read for its comment checks (api_counts) are deleted.
//
// Data read from the website is never touched.
func ExpireAPIData(ctx context.Context, q db.Querier, now time.Time) (APIExpiry, error) {
	var e APIExpiry
	var err error
	if e.Hits, err = PurgeAPIHits(ctx, q, now); err != nil {
		return e, err
	}
	cutoff := now.Add(-APIDataMaxAge)
	tag, err := q.Exec(ctx, `UPDATE videos SET title = NULL, published_at = NULL, published_precision_s = NULL
		WHERE source = 'api_search' AND last_checked IS NULL AND first_seen < $1
		  AND (title IS NOT NULL OR published_at IS NOT NULL)`, cutoff)
	if err != nil {
		return e, err
	}
	e.Videos = tag.RowsAffected()
	// One statement, so a candidate, its job and its unsent outbox copies
	// (fix 12) go together: nothing learned from the API outlives 30 days.
	err = q.QueryRow(ctx, `WITH gone AS (
			DELETE FROM candidates
			WHERE status = 'new' AND sources = ARRAY['api_search']::text[] AND first_found < $1
			RETURNING channel_id),
		jobs AS (DELETE FROM schedule WHERE kind = $2 AND entity_id IN (SELECT channel_id FROM gone) RETURNING 1),
		events AS (DELETE FROM event_outbox WHERE kind = 'candidate' AND entity_id IN (SELECT channel_id FROM gone) RETURNING 1),
		state AS (DELETE FROM outbox_state WHERE kind = 'candidate' AND entity_id IN (SELECT channel_id FROM gone) RETURNING 1)
		SELECT (SELECT count(*) FROM gone), (SELECT count(*) FROM jobs), (SELECT count(*) FROM events), (SELECT count(*) FROM state)`,
		cutoff, queue.KindCandidate).Scan(&e.Candidates, new(int64), new(int64), new(int64))
	if err != nil {
		return e, err
	}
	tag, err = q.Exec(ctx, `UPDATE schedule SET priority = 1, due_at = LEAST(due_at, now())
		WHERE kind = $1 AND priority > 1 AND entity_id IN (
			SELECT channel_id FROM candidates
			WHERE status = 'new' AND sources = ARRAY['api_search']::text[] AND first_found < $2)`,
		queue.KindCandidate, now.Add(-apiCheckDeadline))
	if err != nil {
		return e, err
	}
	e.Prioritised = tag.RowsAffected()
	if tag, err = q.Exec(ctx, `UPDATE candidates SET looked_at = NULL, look_score = NULL WHERE looked_at < $1`, cutoff); err != nil {
		return e, err
	}
	e.Looks = tag.RowsAffected()
	if tag, err = q.Exec(ctx, `DELETE FROM api_counts WHERE read_at < $1`, cutoff); err != nil {
		return e, err
	}
	e.Counts = tag.RowsAffected()
	return e, nil
}

// hit is one search result.
type hit struct {
	videoID, channelID, title string
	published                 ytparse.TimeEstimate // as precise as the list's text ("1 year ago"), with it
}

// apiDate is the publish time in an official-API answer. It counts as less
// precise than any date on the website, also one known only to the day.
func apiDate(t time.Time) ytparse.TimeEstimate {
	return ytparse.TimeEstimate{At: t, Precision: 48 * time.Hour, OK: !t.IsZero()}
}

func (r *Runner) search(ctx context.Context, j queue.Job) (time.Time, error) {
	var query string
	var keywordID int64
	var prio int
	var lastAPI, lastWeb *time.Time
	// A discovered keyword's term is searched at the base rate, on the
	// website only, whatever its group's priority.
	err := r.Pool.QueryRow(ctx, `SELECT t.query, t.keyword_id, CASE WHEN t.discovered THEN 0 ELSE k.priority END, t.last_api, t.last_web
		FROM search_terms t JOIN keywords k ON k.id = t.keyword_id WHERE t.term = $1`, j.EntityID).
		Scan(&query, &keywordID, &prio, &lastAPI, &lastWeb)
	if errors.Is(err, pgx.ErrNoRows) {
		return time.Time{}, nil // the keyword was removed
	}
	if err != nil {
		return time.Time{}, err
	}
	now := r.now()
	// Website search: newest first, stopping at results already found.
	webHits, err := r.webSearch(ctx, query)
	if err != nil {
		return time.Time{}, err
	}
	nWeb, err := r.record(ctx, "web", keywordID, webHits)
	if err != nil {
		return time.Time{}, err
	}
	// The hashtag page of a one-word term (the owner, 20 December: keyword
	// and hashtag search). A failure here doesn't hold up the search.
	if tag := hashtagOf(query); tag != "" {
		tagHits, err := r.hashtagSearch(ctx, tag)
		if err != nil {
			r.Log.Warn("hashtag page failed", "err", err)
		} else {
			n, err := r.record(ctx, "hashtag", keywordID, tagHits)
			if err != nil {
				return time.Time{}, err
			}
			nWeb += n
		}
	}
	nAPI := 0
	apiDue := r.API != nil && prio >= 1 && (lastAPI == nil || now.Sub(*lastAPI) >= 3*time.Hour)
	if apiDue {
		cap := r.QuotaCap
		if cap <= 0 {
			cap = DefaultQuotaCap
		}
		ok, err := Reserve(ctx, r.Pool, now, ytapi.CostSearch, cap)
		if err != nil {
			return time.Time{}, err
		}
		if ok {
			since := now.Add(-3*time.Hour - 30*time.Minute)
			if lastAPI != nil && lastAPI.Before(since) {
				since = lastAPI.Add(-30 * time.Minute)
			}
			res, err := r.API.Search(ctx, query, ytapi.SearchOptions{RegionCode: "IQ", RelevanceLanguage: "ar", MaxResults: 50, PublishedAfter: since})
			if err != nil && !errors.Is(err, ytapi.ErrQuota) {
				r.Log.Warn("API search failed", "err", err)
			} else if res != nil {
				var hs []hit
				for _, h := range res.Hits {
					hs = append(hs, hit{videoID: h.VideoID, channelID: h.ChannelID, title: h.Title, published: apiDate(h.PublishedAt)})
				}
				if nAPI, err = r.record(ctx, apiEngine, keywordID, hs); err != nil {
					return time.Time{}, err
				}
				_, _ = r.Pool.Exec(ctx, `UPDATE search_terms SET last_api = $2 WHERE term = $1`, j.EntityID, now)
			}
		}
	}
	if _, err := r.Pool.Exec(ctx, `UPDATE search_terms SET last_web = $2, web_hits = web_hits + $3, api_hits = api_hits + $4
		WHERE term = $1`, j.EntityID, now, nWeb, nAPI); err != nil {
		return time.Time{}, err
	}
	if prio >= 1 {
		return now.Add(time.Hour), nil
	}
	return now.Add(6 * time.Hour), nil
}

func (r *Runner) webParams(ctx context.Context) string {
	var p string
	if ok, err := db.GetSetting(ctx, r.Pool, "search_web_params", &p); err == nil && ok {
		return p
	}
	return DefaultWebParams
}

func (r *Runner) webSearch(ctx context.Context, query string) ([]hit, error) {
	pages := r.WebPages
	if pages <= 0 {
		pages = 5
	}
	payload := map[string]any{"query": query}
	if p := r.webParams(ctx); p != "" {
		payload["params"] = p
	}
	var out []hit
	prefer := ""
	for page := 0; page < pages; page++ {
		res, err := r.Fetch.Client.CallPrefer(ctx, innertube.Search, payload, prefer)
		if err != nil {
			if page > 0 {
				return out, nil // keep what the first pages found
			}
			return nil, err
		}
		prefer = res.Proxy
		l := ytparse.ParseList(res.Data, r.now())
		known := 0
		for _, v := range l.Videos {
			if v.VideoID == "" || v.ChannelID == "" {
				continue
			}
			h := hit{videoID: v.VideoID, channelID: v.ChannelID, title: v.Title, published: v.Published}
			out = append(out, h)
			var seen bool
			_ = r.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM search_hits WHERE engine = 'web' AND video_id = $1)`, v.VideoID).Scan(&seen)
			if seen {
				known++
			}
		}
		if l.NextToken == "" || len(l.Videos) == 0 || known == len(l.Videos) {
			break // reached what the last run found
		}
		payload = map[string]any{"continuation": l.NextToken}
	}
	return out, nil
}

// sourceOf is the candidates' (and videos') source for a search engine.
func sourceOf(engine string) string {
	if engine == "trending" {
		return "trending"
	}
	return engine + "_search"
}

// TrendingRegion is the region whose trending videos are read.
const TrendingRegion = "IQ"

// trending reads what is trending in Iraq: the website's trending page (the
// client already asks as region IQ) and, with an API key, the API's
// most-popular chart for IQ (1 unit per 50). Their channels go to the
// candidate check, and listed channels' uploads on the website's page are
// queued, as with search. Hourly.
func (r *Runner) trending(ctx context.Context, j queue.Job) (time.Time, error) {
	now := r.now()
	next := now.Add(time.Hour)
	res, err := r.Fetch.Client.CallPrefer(ctx, innertube.Browse, map[string]any{"browseId": "FEtrending"}, "")
	if err != nil {
		// YouTube retired the trending page in 2025: an answer without one is
		// expected, and the API's chart still runs.
		r.Log.Debug("trending page unavailable", "err", err)
	} else {
		var hs []hit
		for _, v := range ytparse.ParseList(res.Data, now).Videos {
			if v.VideoID == "" || v.ChannelID == "" {
				continue
			}
			h := hit{videoID: v.VideoID, channelID: v.ChannelID, title: v.Title, published: v.Published}
			hs = append(hs, h)
		}
		if _, err := r.record(ctx, "trending", 0, hs); err != nil {
			return time.Time{}, err
		}
	}
	if r.API == nil {
		return next, nil
	}
	cap := r.QuotaCap
	if cap <= 0 {
		cap = DefaultQuotaCap
	}
	const pages = 4
	ok, err := Reserve(ctx, r.Pool, now, pages*ytapi.CostVideosList, cap)
	if err != nil || !ok {
		return next, err
	}
	vs, err := r.API.MostPopular(ctx, j.EntityID, pages)
	if err != nil && !errors.Is(err, ytapi.ErrQuota) {
		r.Log.Warn("API most-popular chart failed", "err", err)
		return next, nil
	}
	var hs []hit
	for _, v := range vs {
		hs = append(hs, hit{videoID: v.VideoID, channelID: v.ChannelID, title: v.Title, published: apiDate(v.PublishedAt)})
	}
	_, err = r.record(ctx, apiEngine, 0, hs)
	return next, err
}

// hashtagOf is the hashtag of a one-word search term ("#بغداد" or "بغداد"
// gives "بغداد"); "" for a phrase or a word too short to be one.
func hashtagOf(query string) string {
	t := strings.TrimPrefix(strings.TrimSpace(query), "#")
	if utf8.RuneCountInString(t) < 2 || strings.ContainsAny(t, " \t#") {
		return ""
	}
	return t
}

// hashtagSearch reads the first pages of a hashtag's page, newest first,
// stopping at what an earlier run found.
func (r *Runner) hashtagSearch(ctx context.Context, tag string) ([]hit, error) {
	res, err := r.Fetch.Client.CallPrefer(ctx, innertube.ResolveURL,
		map[string]any{"url": "https://www.youtube.com/hashtag/" + url.PathEscape(tag)}, "")
	if err != nil {
		return nil, err
	}
	browseID := jsonx.String(res.Data, "endpoint", "browseEndpoint", "browseId")
	if browseID == "" {
		return nil, nil // no hashtag page for it
	}
	payload := map[string]any{"browseId": browseID}
	if p := jsonx.String(res.Data, "endpoint", "browseEndpoint", "params"); p != "" {
		payload["params"] = p
	}
	var out []hit
	prefer := res.Proxy
	for page := 0; page < 3; page++ {
		res, err := r.Fetch.Client.CallPrefer(ctx, innertube.Browse, payload, prefer)
		if err != nil {
			if page > 0 {
				return out, nil
			}
			return nil, err
		}
		prefer = res.Proxy
		l := ytparse.ParseList(res.Data, r.now())
		known := 0
		for _, v := range l.Videos {
			if v.VideoID == "" || v.ChannelID == "" {
				continue
			}
			h := hit{videoID: v.VideoID, channelID: v.ChannelID, title: v.Title, published: v.Published}
			out = append(out, h)
			var seen bool
			_ = r.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM search_hits WHERE engine = 'hashtag' AND video_id = $1)`, v.VideoID).Scan(&seen)
			if seen {
				known++
			}
		}
		if l.NextToken == "" || len(l.Videos) == 0 || known == len(l.Videos) {
			break
		}
		payload = map[string]any{"continuation": l.NextToken}
	}
	return out, nil
}

// apiEngine marks what the official API's searches and its chart found. They
// only find channels: posts are collected on the website (the owner, D-171,
// 29 December).
const apiEngine = "api"

// record stores the hits, queues new uploads of listed channels (not the
// official API's: apiEngine), and makes candidates of channels not on the
// list. It returns how many hits were new.
func (r *Runner) record(ctx context.Context, engine string, keywordID int64, hs []hit) (int, error) {
	fresh := 0
	for _, h := range hs {
		if h.channelID == "" || r.Sup != nil && (r.Sup.Suppressed(privacy.Channel, h.channelID) || r.Sup.Suppressed(privacy.Video, h.videoID)) {
			continue
		}
		var published *time.Time
		if h.published.OK {
			published = &h.published.At
		}
		var kw *int64 // none for trending
		if keywordID != 0 {
			kw = &keywordID
		}
		tag, err := r.Pool.Exec(ctx, `INSERT INTO search_hits (engine, keyword_id, video_id, channel_id, title, published_at, found_at)
			SELECT $1, $2, $3, $4, $5, $6, $7
			WHERE NOT EXISTS (SELECT 1 FROM search_hits WHERE engine = $1 AND video_id = $3 AND keyword_id IS NOT DISTINCT FROM $2)`,
			engine, kw, h.videoID, h.channelID, nz(h.title), published, r.now())
		if err != nil {
			return fresh, err
		}
		if tag.RowsAffected() == 0 {
			continue
		}
		fresh++
		var status string
		err = r.Pool.QueryRow(ctx, `SELECT status FROM channels WHERE id = $1`, h.channelID).Scan(&status)
		switch {
		case err == nil && status == "listed" && engine == apiEngine:
			// Its uploads are found on the website: feeds, tabs, searches.
		case err == nil && status == "listed":
			// A listed channel's upload seen in search: make sure we have it.
			item := ytparse.VideoItem{VideoID: h.videoID, Title: h.title, Kind: ytparse.KindVideo,
				Published: h.published, PublishedText: h.published.Text}
			isNew, err := r.Write.ListedVia(ctx, h.channelID, item, sourceOf(engine))
			if err != nil && !errors.Is(err, writer.ErrSuppressed) {
				return fresh, err
			}
			if isNew {
				if err := queue.Now(ctx, r.Pool, queue.KindVideo, h.videoID, h.channelID, queue.P1); err != nil {
					return fresh, err
				}
			}
		case err == nil:
			// Known but not listed (unlisted by you, or removed): leave it.
		case errors.Is(err, pgx.ErrNoRows):
			src := sourceOf(engine)
			if err := r.decide(ctx, h.channelID, `INSERT INTO candidates (channel_id, sources) VALUES ($1, ARRAY[$2])
				ON CONFLICT (channel_id) DO UPDATE SET hits = candidates.hits + 1, last_found = now(),
					sources = CASE WHEN $2 = ANY(candidates.sources) THEN candidates.sources ELSE array_append(candidates.sources, $2::text) END`,
				h.channelID, src); err != nil {
				return fresh, err
			}
			if _, err := queue.Ensure(ctx, r.Pool, queue.KindCandidate, h.channelID, h.channelID, queue.P3, r.now()); err != nil {
				return fresh, err
			}
		default:
			return fresh, err
		}
	}
	return fresh, nil
}

func nonNilStrings(xs []string) []string {
	if xs == nil {
		return []string{}
	}
	return xs
}

func nz(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// Decision is the outcome of a candidate check.
type Decision struct {
	List     bool
	Kind     string // registry.Core or registry.Mention
	Tier     policy.Tier
	Matching int // matching items found
	Checked  int // items looked at
	Why      string
}

// Classify applies plan §5.4 to what a candidate check read.
func Classify(country string, ownPageMatches bool, recentTitles []string, hitTitles []string, match func(string) bool,
	subscribers int64, newestUpload time.Time, now time.Time) Decision {
	d := Decision{}
	recentMatching := 0
	for _, t := range recentTitles {
		if match(t) {
			recentMatching++
		}
	}
	hitMatching := 0
	for _, t := range hitTitles {
		if match(t) {
			hitMatching++
		}
	}
	d.Checked = len(recentTitles) + len(hitTitles)
	d.Matching = recentMatching + hitMatching
	iraq := strings.Contains(strings.ToLower(country), "iraq") || strings.Contains(country, "العراق") || strings.Contains(country, "عێراق")
	if d.Matching == 0 && !ownPageMatches && !iraq {
		d.Why = fmt.Sprintf("no matching item in %d looked at", d.Checked)
		return d
	}
	d.List = true
	switch {
	case iraq:
		d.Kind, d.Why = registry.Core, "country is Iraq"
	case len(recentTitles) > 0 && recentMatching*100 >= CoreSharePct*len(recentTitles):
		d.Kind, d.Why = registry.Core, fmt.Sprintf("%d%% of recent items match", recentMatching*100/len(recentTitles))
	case ownPageMatches:
		d.Kind, d.Why = registry.Core, "the channel's own page matches the keywords"
	default:
		d.Kind, d.Why = registry.Mention, fmt.Sprintf("%d matching item(s)", d.Matching)
	}
	if d.Kind == registry.Mention {
		d.Tier = policy.M
	} else {
		d.Tier = TierFor(subscribers, newestUpload, now)
	}
	return d
}

// CoreSharePct is the share of a non-Iraqi channel's recent items, in
// percent, that must relate to Iraq for discovery to collect the channel in
// full as a core channel (the owner, D-076, 14 November, option 2: "a
// foreign channel is collected in full once at least 10% of its recent
// videos relate to Iraq; below that it stays as now: its Iraq-related videos
// are still collected, but not its whole channel"; the same bar as
// Instagram's D-055). It was 30% before.
const CoreSharePct = 10

// MentionToCore makes a mention channel that discovery admitted a core
// channel once at least CoreSharePct of its recent items relate to Iraq
// (D-076): its feed check calls it with the feed's latest uploads and how
// many of them match, so a channel moves as soon as enough of its uploads
// do. It gets the core jobs, tab checks and its full backfill among them,
// and its tier by its channel score, as a listed channel does. Mention
// channels the owner listed, and any whose kind or tier was set by hand,
// stay as they are. It reports whether the channel moved.
func MentionToCore(ctx context.Context, q db.Querier, channelID string, matching, total int, now time.Time) (bool, error) {
	if total == 0 || matching*100 < CoreSharePct*total {
		return false, nil
	}
	var s Signals
	var newest *time.Time
	var ranked bool
	err := q.QueryRow(ctx, `SELECT COALESCE(c.subscribers_min, 0), c.relevance_score, max(v.published_at),
			count(v.id) FILTER (WHERE v.published_at > $2), `+followedByRanking+`
		FROM channels c LEFT JOIN videos v ON v.channel_id = c.id
		WHERE c.id = $1 AND c.status = 'listed' AND c.kind = 'mention' AND c.added_by = 'discovery' AND NOT c.tier_manual
		GROUP BY c.id`, channelID, now.Add(-90*24*time.Hour)).Scan(&s.Subscribers, &s.Relevance, &newest, &s.Uploads90, &ranked)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if newest != nil {
		s.Newest = *newest
	}
	sc := ScoreChannel(s, now)
	if ranked {
		sc.Tier = atMostC(sc.Tier)
	}
	err = registry.List(ctx, q, nil, channelID, registry.Input{Input: channelID, Kind: registry.Core,
		Tier: sc.Tier, AddedBy: registry.ByDiscovery})
	if err == nil {
		_, err = q.Exec(ctx, `UPDATE channels SET score = $2 WHERE id = $1`, channelID, sc.Total)
	}
	return err == nil, err
}

// TierFor assigns a core channel's tier by size and activity (plan §6.1):
// A large (≥ 1M subscribers), B medium (≥ 100K), C small and active, D
// dormant (nothing uploaded in 180 days). It is Classify's first guess; the
// channel score (ScoreChannel) gives the tier a channel is listed with.
func TierFor(subscribers int64, newestUpload, now time.Time) policy.Tier {
	if !newestUpload.IsZero() && now.Sub(newestUpload) > 180*24*time.Hour {
		return policy.D
	}
	switch {
	case subscribers >= 1_000_000:
		return policy.A
	case subscribers >= 100_000:
		return policy.B
	default:
		return policy.C
	}
}

// unreadAgain is how soon a channel is checked again that was accepted
// although a part of its page couldn't be read: its kind and score may be
// too low.
const unreadAgain = 24 * time.Hour

// candidate checks a channel discovery found. When its About panel (the
// country) or its Videos tab can't be read, what was read may still accept
// the channel but never turns it down: the job fails and is tried again.
func (r *Runner) candidate(ctx context.Context, j queue.Job) (time.Time, error) {
	id := j.EntityID
	if r.Sup != nil && r.Sup.Suppressed(privacy.Channel, id) {
		_, err := r.Pool.Exec(ctx, `DELETE FROM candidates WHERE channel_id = $1`, id)
		return time.Time{}, err
	}
	var status string
	if err := r.Pool.QueryRow(ctx, `SELECT status FROM channels WHERE id = $1`, id).Scan(&status); err == nil && status == "listed" {
		return time.Time{}, r.decide(ctx, id, listedElsewhere, id)
	}
	var cost phase0.Cost
	ch, err := r.Fetch.Channel(ctx, id, &cost)
	if errors.Is(err, innertube.ErrNotFound) {
		return time.Time{}, r.decide(ctx, id, `UPDATE candidates SET status = 'no_match', checked_at = now(), decision = 'channel not found'
			WHERE channel_id = $1`, id)
	}
	if err != nil {
		return time.Time{}, err
	}
	var unread error
	if ch.AboutErr != nil {
		unread = fmt.Errorf("the About panel couldn't be read: %w", ch.AboutErr)
	}
	var recent []string
	var newest time.Time
	uploads90 := 0
	if tab, ok := ch.Channel.Tabs["videos"]; ok {
		tr, err := r.Fetch.Tab(ctx, id, tab.Params, time.Time{}, 1, &cost)
		if err != nil {
			unread = errors.Join(unread, fmt.Errorf("the Videos tab couldn't be read: %w", err))
		}
		for _, it := range tr.Items {
			recent = append(recent, it.Title)
			if it.Published.OK && it.Published.At.After(newest) {
				newest = it.Published.At
			}
			if it.Published.OK && r.now().Sub(it.Published.At) <= 90*24*time.Hour {
				uploads90++
			}
		}
	}
	// Titles from the official API stay out: its terms allow no decision or
	// score made from its data.
	rows, err := r.Pool.Query(ctx, `SELECT title FROM search_hits WHERE channel_id = $1 AND engine <> 'api' AND title <> '' LIMIT 50`, id)
	if err != nil {
		return time.Time{}, err
	}
	hitTitles, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return time.Time{}, err
	}
	match := func(s string) bool { ok, _ := r.Write.Match(s); return ok }
	own := match(ch.Channel.Title + "\n" + ch.Channel.Description + "\n" + ch.Channel.Keywords + "\n" + ch.About.Description)
	subs := ch.About.Subscribers.Min
	if !ch.About.Subscribers.OK {
		subs = ch.Channel.Subscribers.Min
	}
	d := Classify(ch.About.Country, own, recent, hitTitles, match, subs, newest, r.now())
	// The Iraq filter (the owner, 20 December): its signals and score go out
	// with the decision, and order the crawl (low scores last).
	ownText := ch.Channel.Title + "\n" + ch.Channel.Description + "\n" + ch.Channel.Keywords + "\n" + ch.About.Description
	rules := iraq.Signals(ch.About.Country, append([]string{ownText}, recent...)...)
	share := 0.0
	if len(recent) > 0 {
		m := 0
		for _, t := range recent {
			if match(t) {
				m++
			}
		}
		share = float64(m) / float64(len(recent))
	}
	if share*100 >= CoreSharePct {
		rules = append(rules, iraq.RuleShare)
	}
	allText := strings.Join(append(append([]string{ownText}, recent...), hitTitles...), "\n")
	_, matched := r.Write.Match(allText)
	kwIDs := r.Write.ContractIDs(allText, matched)
	score := iraq.Score(rules, len(kwIDs), share)
	// A core channel's tier comes from its channel score (the owner, 20
	// December).
	sc := ScoreChannel(Signals{Subscribers: subs, Relevance: &score, Newest: newest, Uploads90: uploads90}, r.now())
	if d.List && d.Kind == registry.Core {
		d.Tier = sc.Tier
	}
	// On the owner's list it is followed whatever the check says, as the list
	// has it. One that discovery found as a mention channel is followed in
	// full when the check says so (D-076); one the owner chose never moves.
	addedBy := registry.ByDiscovery
	var listKind, listBy, listReason *string
	if err := r.Pool.QueryRow(ctx, `SELECT list_kind, list_added_by, list_reason FROM candidates WHERE channel_id = $1`, id).
		Scan(&listKind, &listBy, &listReason); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return time.Time{}, err
	}
	if listKind != nil {
		addedBy = deref(listBy)
		if !d.List || d.Kind != *listKind && (*listKind == registry.Core || addedBy != registry.ByDiscovery) {
			d = Decision{List: true, Kind: *listKind, Tier: policy.M, Why: "on the owner's list"}
			if d.Kind == registry.Core {
				d.Tier = sc.Tier
			}
		}
	}
	if !d.List && unread != nil {
		return time.Time{}, unread
	}
	if _, err := r.Pool.Exec(ctx, `UPDATE candidates SET relevance_score = $2, relevance_rules = $3, relevance_keywords = $4
		WHERE channel_id = $1`, id, score, nonNilStrings(rules), nonNilStrings(kwIDs)); err != nil {
		return time.Time{}, err
	}
	if !d.List {
		if err := r.decide(ctx, id, `UPDATE candidates SET status = 'no_match', checked_at = now(), decision = $2 WHERE channel_id = $1`,
			id, d.Why); err != nil {
			return time.Time{}, err
		}
		return r.now().Add(90 * 24 * time.Hour), nil // check again later (plan §5.4)
	}
	if r.Ranked {
		next, err := r.wait(ctx, id, d, sc, ch.Channel.Title, subs)
		if unread != nil && err == nil {
			next = r.now().Add(unreadAgain)
		}
		return next, err
	}
	err = registry.List(ctx, r.Pool, r.Sup, id, registry.Input{Input: id, Kind: d.Kind, Tier: d.Tier, AddedBy: addedBy, Reason: cmp.Or(deref(listReason), d.Why)})
	if err == nil {
		_, err = r.Pool.Exec(ctx, `UPDATE channels SET relevance_score = $2, score = CASE WHEN kind = 'core' THEN $3::real END
			WHERE id = $1 AND added_by = 'discovery'`, id, score, sc.Total)
	}
	if errors.Is(err, registry.ErrSuppressed) {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, err
	}
	if err := r.decide(ctx, id, `UPDATE candidates SET status = 'listed', checked_at = now(), decision = $2 WHERE channel_id = $1`,
		id, d.Kind+": "+d.Why); err != nil {
		return time.Time{}, err
	}
	r.Log.Info("discovery listed a channel", "channel", id, "kind", d.Kind, "tier", string(d.Tier), "why", d.Why)
	return time.Time{}, nil
}

// decide writes a candidate (found, or decided) and its outbox event in
// one transaction (fix 12).
func (r *Runner) decide(ctx context.Context, id, sql string, args ...any) error {
	ev := outbox.New(ctx, r.now())
	return pgx.BeginFunc(ctx, r.Pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, sql, args...); err != nil {
			return err
		}
		_, err := ev.Content(ctx, tx, outbox.Candidates, id)
		return err
	})
}

// RecomputeTiers scores every listed core channel and re-assigns the tier
// of those whose tier was not set by hand and that no client keeps hot
// (registry.Hot) (weekly, plan §6.1; the channel score, the owner, 20
// December). A channel the ranking listed stays in tier C at most. It
// returns how many moved.
func RecomputeTiers(ctx context.Context, q db.Querier, now time.Time) (int, error) {
	rows, err := q.Query(ctx, `SELECT c.id, c.tier, c.tier_manual OR EXISTS (SELECT 1 FROM hot_channels h WHERE h.channel_id = c.id),
			`+followedByRanking+`, COALESCE(c.subscribers_min, 0), c.relevance_score, c.score,
			max(v.published_at), count(v.id) FILTER (WHERE v.published_at > $1)
		FROM channels c LEFT JOIN videos v ON v.channel_id = c.id
		WHERE c.status = 'listed' AND c.kind = 'core'
		GROUP BY c.id`, now.Add(-90*24*time.Hour))
	if err != nil {
		return 0, err
	}
	type row struct {
		id, tier  string
		keep      bool // set by hand, or hot
		ranked    bool // listed by the ranking
		subs      int64
		relevance *float64
		score     *float64
		newest    *time.Time
		uploads   int
	}
	var all []row
	for rows.Next() {
		var x row
		if err := rows.Scan(&x.id, &x.tier, &x.keep, &x.ranked, &x.subs, &x.relevance, &x.score, &x.newest, &x.uploads); err != nil {
			rows.Close()
			return 0, err
		}
		all = append(all, x)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	moved := 0
	for _, x := range all {
		s := Signals{Subscribers: x.subs, Relevance: x.relevance, Uploads90: x.uploads}
		if x.newest != nil {
			s.Newest = *x.newest
		}
		sc := ScoreChannel(s, now)
		if x.ranked {
			sc.Tier = atMostC(sc.Tier)
		}
		// Only a score that changed is written (a weekly rewrite of every
		// row would cost WAL for nothing).
		if x.score == nil || math.Abs(*x.score-sc.Total) >= 0.01 {
			if _, err := q.Exec(ctx, `UPDATE channels SET score = $2 WHERE id = $1`, x.id, sc.Total); err != nil {
				return moved, err
			}
		}
		if x.keep || string(sc.Tier) == x.tier {
			continue
		}
		if _, err := q.Exec(ctx, `UPDATE channels SET tier = $2 WHERE id = $1`, x.id, string(sc.Tier)); err != nil {
			return moved, err
		}
		moved++
	}
	return moved, nil
}

// CommenterGraph records, from stored comments, which channels each author
// comments on (relation "commenter", weight = comments). Enrichment turns
// commenters with uploads of their own into candidates (plan §5.3).
//
// Only new pairs and pairs whose count or last sighting changed are
// written (14 November: rewriting every pair each day made as much WAL and
// as many dead rows as the whole table, on a database under strain). It
// returns how many pairs were added or changed.
func CommenterGraph(ctx context.Context, q db.Querier) (int64, error) {
	tag, err := q.Exec(ctx, `INSERT INTO channel_links_graph (from_channel, to_channel, relation, weight, first_seen, last_seen)
		SELECT author_id, channel_id, 'commenter', count(*), min(first_seen), max(last_seen)
		FROM comments WHERE author_id IS NOT NULL AND author_id <> channel_id GROUP BY author_id, channel_id
		ON CONFLICT (from_channel, to_channel, relation) DO UPDATE SET weight = EXCLUDED.weight, last_seen = EXCLUDED.last_seen
		WHERE channel_links_graph.weight IS DISTINCT FROM EXCLUDED.weight
			OR channel_links_graph.last_seen IS DISTINCT FROM EXCLUDED.last_seen`)
	return tag.RowsAffected(), err
}
