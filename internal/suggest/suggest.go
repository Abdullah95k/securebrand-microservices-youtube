// Package suggest proposes new keywords and measures how precise the
// existing ones are (plan §5.1):
//
//   - terms of Iraqi channels: hashtags, tags and title words that Iraqi
//     channels use, and channels from abroad rarely, become suggestions;
//   - trending terms: a term spiking in the last 24 hours against its usual
//     level becomes a temporary keyword with a 7-day expiry;
//   - suggestions above the quality threshold are activated automatically,
//     at most 20 a day (a setting switches this off). They count only beside
//     another keyword. You can reject any of them, and a rejected term is
//     never suggested again;
//   - general words: a suggested or discovered keyword in use that channels
//     from abroad use about as often counts only beside another keyword from
//     then on (count.go);
//   - precision: for every keyword, how many of the items it matched were
//     confirmed by another Iraq signal (a second keyword, or a channel whose
//     own page ties it to Iraq); keywords with low precision are flagged for
//     review.
package suggest

import (
	"context"
	"encoding/json"
	"maps"
	"math"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/db"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/keywords"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/kwstore"
)

// Defaults (plan §5.1).
const (
	MinSupport    = 10   // items of Iraqi channels a term must appear in
	MinPrecision  = 0.6  // see Term.Precision
	AutoThreshold = 0.75 // score above which a suggestion is activated
	MaxAutoPerDay = 20
	TrendRatio    = 3.0 // last 24 h against the previous days' average
	TrendMin      = 5   // items in the last 24 h
	AutoKey       = "suggestions_auto"
)

// Term is one candidate with its evidence, all of the last 7 days.
type Term struct {
	Term       string `json:"term"`
	Normalized string `json:"normalized"`
	Relevant   int    `json:"relevant"` // items of Iraqi channels that use it
	All        int    `json:"all"`      // those, and the ones of channels from abroad
	Last24     int    `json:"last_24h"` // items of Iraqi channels, last 24 hours
	// Precision is the share of its uses that would be at Iraqi channels if
	// both sides published equally much: 0.5 for a word as usual here as
	// there, 0.75 for one that is 3 times as frequent at Iraqi channels.
	Precision float64 `json:"precision"`
	Trending  bool    `json:"trending"`
	Score     float64 `json:"score"`

	Times          float64 `json:"times"` // as frequent at Iraqi channels as at ones from abroad
	IraqiChannels  int     `json:"iraqi_channels"`
	AbroadChannels int     `json:"abroad_channels"`
}

var stop = map[string]bool{}

func init() {
	for _, w := range strings.Fields(`the and for with from this that your you are was were have has will new video live news full
		official channel episode part watch youtube shorts short العاجل عاجل مباشر الحلقة حلقة فيديو قناة اخبار أخبار
		في من على الى إلى عن مع هذا هذه التي الذي اليوم بث`) {
		stop[keywords.Normalize(w)] = true
	}
}

// tokens returns a text's candidate terms: hashtags, and words of at least
// 4 letters; the key is the normalized form, the value the first spelling.
func tokens(text string, tags []string) map[string]string {
	out := map[string]string{}
	add := func(raw string, hashtag bool) {
		raw = strings.TrimFunc(raw, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '#' })
		n := keywords.Normalize(strings.TrimPrefix(raw, "#"))
		if n == "" || stop[n] || len([]rune(n)) < 4 && !hashtag {
			return
		}
		if hashtag {
			n = "#" + n
		}
		if _, ok := out[n]; !ok {
			out[n] = raw
		}
	}
	for _, w := range strings.Fields(text) {
		add(w, strings.HasPrefix(w, "#"))
	}
	for _, t := range tags {
		add(t, false)
	}
	return out
}

// Mine scores candidate terms from the last 7 days of videos and posts.
func Mine(ctx context.Context, pool *pgxpool.Pool, now time.Time) ([]Term, error) {
	c, err := count(ctx, pool, now)
	if err != nil {
		return nil, err
	}
	return c.terms(ctx, pool)
}

// terms are the words counted that no keyword has yet, best first.
func (c *counts) terms(ctx context.Context, pool *pgxpool.Pool) ([]Term, error) {
	known, err := knownTerms(ctx, pool)
	if err != nil {
		return nil, err
	}
	var out []Term
	for n, u := range c.words {
		if known[strings.TrimPrefix(n, "#")] || u.iraqi < MinSupport && u.last24 < TrendMin {
			continue
		}
		t := Term{Term: u.spelling, Normalized: n, Relevant: int(u.iraqi), All: int(u.iraqi + u.abroad), Last24: int(u.last24),
			Times: c.times(u), IraqiChannels: int(u.iraqiChannels), AbroadChannels: int(u.abroadChannels)}
		t.Precision = t.Times / (1 + t.Times)
		if t.Precision < MinPrecision {
			continue
		}
		avg := float64(u.iraqi-u.last24) / 6
		t.Trending = u.last24 >= TrendMin && float64(u.last24) >= TrendRatio*math.Max(avg, 1)
		// Score: precision, raised with support (saturating at 50 items),
		// and a lift for trending terms.
		t.Score = t.Precision * math.Min(1, 0.5+float64(u.iraqi)/100)
		if t.Trending {
			t.Score = math.Min(1, t.Score+0.15)
		}
		t.Score = math.Round(t.Score*1000) / 1000
		if u.iraqi < MinSupport && !t.Trending {
			continue
		}
		out = append(out, t)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Score != out[j].Score {
			return out[i].Score > out[j].Score
		}
		return out[i].Normalized < out[j].Normalized
	})
	return out, nil
}

// iraqi says whether a word is one of Iraqi channels: several of them use
// it, and far more often than channels from abroad.
func (t Term) iraqi() bool { return t.Times >= MinTimes && t.IraqiChannels >= MinChannels }

func knownTerms(ctx context.Context, pool *pgxpool.Pool) (map[string]bool, error) {
	rows, err := pool.Query(ctx, `SELECT normalized FROM keyword_variants UNION SELECT normalized FROM analysis_variants
		UNION SELECT normalized FROM discovered_keywords UNION SELECT normalized FROM keyword_suggestions WHERE status = 'rejected'`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		out[strings.TrimPrefix(n, "#")] = true
	}
	return out, rows.Err()
}

// Result says what a run did, in numbers.
type Result struct {
	Suggested int // suggestions stored
	Activated int // of them, keywords from now on
	// General words in use that count only beside another keyword from now
	// on: suggested keywords, and analysis's discovered ones.
	General, GeneralDiscovered int
}

// Run mines terms, stores them as suggestions, and activates the best ones
// (at most MaxAutoPerDay a day, unless switched off): words of Iraqi
// channels, which count only beside another keyword. Then it judges the
// words in use (general).
func Run(ctx context.Context, pool *pgxpool.Pool, now time.Time) (Result, error) {
	var res Result
	c, err := count(ctx, pool, now)
	if err != nil {
		return res, err
	}
	terms, err := c.terms(ctx, pool)
	if err != nil {
		return res, err
	}
	if err := activate(ctx, pool, terms, now, &res); err != nil {
		return res, err
	}
	res.General, res.GeneralDiscovered, err = c.general(ctx, pool)
	return res, err
}

func activate(ctx context.Context, pool *pgxpool.Pool, terms []Term, now time.Time, res *Result) error {
	auto := true
	if ok, err := db.GetSetting(ctx, pool, AutoKey, &auto); err != nil {
		return err
	} else if !ok {
		auto = true
	}
	var today int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM keywords WHERE source = 'suggestion' AND created_at >= $1`,
		now.Add(-24*time.Hour)).Scan(&today); err != nil {
		return err
	}
	for _, t := range terms {
		evidence, _ := json.Marshal(t)
		var status string
		err := pool.QueryRow(ctx, `INSERT INTO keyword_suggestions (term, normalized, score, evidence) VALUES ($1, $2, $3, $4)
			ON CONFLICT (normalized) DO UPDATE SET score = EXCLUDED.score, evidence = EXCLUDED.evidence
			RETURNING status`, t.Term, t.Normalized, t.Score, evidence).Scan(&status)
		if err != nil {
			return err
		}
		res.Suggested++
		if !auto || status != "new" || t.Score < AutoThreshold || !t.iraqi() || today+res.Activated >= MaxAutoPerDay {
			continue
		}
		kind := "term"
		label := t.Term
		if strings.HasPrefix(t.Normalized, "#") {
			kind = "hashtag"
			label = strings.TrimPrefix(t.Term, "#")
		}
		n := kwstore.New{Label: label, Kind: kind, Source: "suggestion", Note: "suggested automatically", Ambiguous: true}
		if t.Trending {
			exp := now.Add(7 * 24 * time.Hour)
			n.ExpiresAt = &exp
		}
		if _, err := kwstore.Add(ctx, pool, n); err != nil {
			return err
		}
		if _, err := pool.Exec(ctx, `UPDATE keyword_suggestions SET status = 'accepted', decided_at = now() WHERE normalized = $1`,
			t.Normalized); err != nil {
			return err
		}
		res.Activated++
	}
	return nil
}

// Reject marks a suggestion rejected (it is never suggested again) and
// switches off the keyword it became, if any.
func Reject(ctx context.Context, pool *pgxpool.Pool, id int64) error {
	var term string
	if err := pool.QueryRow(ctx, `UPDATE keyword_suggestions SET status = 'rejected', decided_at = now() WHERE id = $1 RETURNING term`,
		id).Scan(&term); err != nil {
		return err
	}
	_, err := pool.Exec(ctx, `UPDATE keywords SET active = false, updated_at = now()
		WHERE source = 'suggestion' AND (label = $1 OR '#' || label = $1)`, term)
	return err
}

// acceptedByHand is the note of a suggestion that a person accepted.
const acceptedByHand = "accepted by hand"

// Accept turns a suggestion into a keyword by hand. It counts on its own.
func Accept(ctx context.Context, pool *pgxpool.Pool, id int64) error {
	var term, norm string
	if err := pool.QueryRow(ctx, `SELECT term, normalized FROM keyword_suggestions WHERE id = $1 AND status = 'new'`, id).Scan(&term, &norm); err != nil {
		return err
	}
	kind, label := "term", term
	if strings.HasPrefix(norm, "#") {
		kind, label = "hashtag", strings.TrimPrefix(term, "#")
	}
	if _, err := kwstore.Add(ctx, pool, kwstore.New{Label: label, Kind: kind, Source: "suggestion", Note: acceptedByHand}); err != nil {
		return err
	}
	_, err := pool.Exec(ctx, `UPDATE keyword_suggestions SET status = 'accepted', decided_at = now() WHERE id = $1`, id)
	return err
}

// Precision is one keyword's measured precision.
type Precision struct {
	KeywordID int64
	Label     string
	Matches   int
	Confirmed int
	Share     float64
	Low       bool // flagged for review
}

// MeasurePrecision counts, for every keyword, the last 30 days of matched
// videos and posts and how many another Iraq signal confirmed: a second
// keyword, or a channel whose own page ties it to Iraq. That a channel is
// collected in full is none: its keywords may have brought it there. It
// stores today's numbers in keyword_stats. Keywords with at least 20 matches
// and under 30% confirmed are flagged.
func MeasurePrecision(ctx context.Context, pool *pgxpool.Pool, now time.Time) ([]Precision, error) {
	kws, err := kwstore.List(ctx, pool)
	if err != nil {
		return nil, err
	}
	tied, err := iraqiChannels(ctx, pool)
	if err != nil {
		return nil, err
	}
	var out []Precision
	for _, k := range kws {
		id := kwstore.MatchID(k)
		var matches, confirmed int
		err := pool.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE confirmed) FROM (
				SELECT cardinality(v.matched_keywords) > 1 OR v.channel_id = ANY($3) AS confirmed
				FROM videos v WHERE $1 = ANY(v.matched_keywords) AND v.first_seen >= $2
				UNION ALL
				SELECT cardinality(p.matched_keywords) > 1 OR p.channel_id = ANY($3)
				FROM posts p WHERE $1 = ANY(p.matched_keywords) AND p.first_seen >= $2) x`,
			id, now.Add(-30*24*time.Hour), slices.Collect(maps.Keys(tied))).Scan(&matches, &confirmed)
		if err != nil {
			return nil, err
		}
		if matches == 0 {
			continue
		}
		p := Precision{KeywordID: k.ID, Label: k.Label, Matches: matches, Confirmed: confirmed,
			Share: math.Round(float64(confirmed)/float64(matches)*1000) / 1000}
		p.Low = matches >= 20 && p.Share < 0.3
		out = append(out, p)
		if _, err := pool.Exec(ctx, `INSERT INTO keyword_stats (keyword_id, day, matches, confirmed) VALUES ($1, $2, $3, $4)
			ON CONFLICT (keyword_id, day) DO UPDATE SET matches = EXCLUDED.matches, confirmed = EXCLUDED.confirmed`,
			k.ID, now.UTC().Format("2006-01-02"), matches, confirmed); err != nil {
			return nil, err
		}
	}
	return out, nil
}
