package suggest

import (
	"context"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/iraq"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/keywords"
)

// Which words say "Iraq" is measured by who uses them: how often they come
// at Iraqi channels and how often at channels from abroad. Until 2 January it
// was measured by how many of a word's items counted as about Iraq. But that
// mark comes from the keywords themselves, so once most items carried it,
// every usual word passed: words made keywords, and keywords made words pass.
//
// An Iraqi channel is one whose own page says so (iraq.OwnPage), by signals
// that don't move with the keywords. All others are from abroad, except the
// ones with unclearPct of their items about Iraq: many of those are Iraqi and
// don't say it, so they stand on neither side.
const (
	MinTimes    = 3.0 // as frequent at Iraqi channels as at ones from abroad
	MinChannels = 3   // Iraqi channels that use it

	unclearPct = 70
	// A word in half or more of a channel's items is its own name or rubric.
	// It tells about that channel and isn't counted there. In a channel with
	// fewer items than ownNameItems it can't be told apart.
	ownNamePct   = 50
	ownNameItems = 10

	// A word in use is called general only on good grounds: this many uses,
	// by this many channels from abroad.
	generalUses     = 30
	generalChannels = 3
)

// use is how a word is used.
type use struct {
	spelling                      string
	iraqi, abroad                 int32 // items
	last24                        int32 // items of Iraqi channels in the last 24 hours
	iraqiChannels, abroadChannels int32
}

// counts are the words of the last 7 days of videos and posts.
type counts struct {
	words map[string]*use // by normalized form
	// inUse are the keywords to judge (general): suggested ones by their
	// match ID, discovered ones by discoveredPrefix and their keyword ID.
	inUse         map[string]*use
	iraqi, abroad int // items on each side
}

const discoveredPrefix = "discovered/"

// times is how many times as frequent a word is at Iraqi channels as at ones
// from abroad. The halves keep a word that one side never uses finite.
func (c *counts) times(u *use) float64 {
	return (float64(u.iraqi) + 0.5) / float64(c.iraqi+1) / ((float64(u.abroad) + 0.5) / float64(c.abroad+1))
}

// iraqiChannels are the channels whose own page ties them to Iraq.
func iraqiChannels(ctx context.Context, pool *pgxpool.Pool) (map[string]bool, error) {
	rows, err := pool.Query(ctx, `SELECT c.id, COALESCE(c.country, ''), concat_ws(E'\n', c.title, c.description, c.keywords),
			COALESCE(k.relevance_rules, '{}')
		FROM channels c LEFT JOIN candidates k ON k.channel_id = c.id`)
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	var id, country, own string
	var checked []string
	_, err = pgx.ForEachRow(rows, []any{&id, &country, &own, &checked}, func() error {
		if iraq.OwnPage(country, own, checked) {
			out[id] = true
		}
		return nil
	})
	return out, err
}

// judged are the keywords in use that nobody chose: the match IDs of
// suggested ones, and a matcher of analysis's discovered ones. Left out are
// those that count only beside another keyword already, were judged before, or
// that a person accepted or pinned.
func judged(ctx context.Context, pool *pgxpool.Pool) (map[string]bool, *keywords.Matcher, error) {
	rows, err := pool.Query(ctx, `SELECT id FROM keywords WHERE source = 'suggestion' AND active AND NOT ambiguous
		AND general_at IS NULL AND note IS DISTINCT FROM $1`, acceptedByHand)
	if err != nil {
		return nil, nil, err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return nil, nil, err
	}
	suggested := map[string]bool{}
	for _, id := range ids {
		suggested["kw-"+strconv.FormatInt(id, 10)] = true
	}
	rows, err = pool.Query(ctx, `SELECT keyword_id, spelling FROM discovered_keywords WHERE NOT ambiguous AND NOT pinned AND general_at IS NULL`)
	if err != nil {
		return nil, nil, err
	}
	discovered, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (keywords.Keyword, error) {
		k := keywords.Keyword{Variants: []string{""}}
		err := r.Scan(&k.ID, &k.Variants[0])
		k.ID = discoveredPrefix + k.ID
		return k, err
	})
	return suggested, keywords.NewMatcher(discovered), err
}

// count reads the items channel by channel and keeps only the counts: a week
// can hold several hundred thousand videos when new channels are loaded (1
// January: their words, all held at once, took the scheduler over its memory
// limit).
func count(ctx context.Context, pool *pgxpool.Pool, now time.Time) (*counts, error) {
	tied, err := iraqiChannels(ctx, pool)
	if err != nil {
		return nil, err
	}
	suggested, discovered, err := judged(ctx, pool)
	if err != nil {
		return nil, err
	}
	rows, err := pool.Query(ctx, `SELECT channel_id, relevant, first_seen >= $2::timestamptz, COALESCE(title, ''), COALESCE(tags, '{}'), matched_keywords
		FROM videos WHERE first_seen >= $1
		UNION ALL
		SELECT channel_id, relevant, first_seen >= $2::timestamptz, COALESCE(text, ''), '{}', matched_keywords FROM posts WHERE first_seen >= $1
		ORDER BY 1`, now.Add(-7*24*time.Hour), now.Add(-24*time.Hour))
	if err != nil {
		return nil, err
	}
	c := &counts{words: map[string]*use{}, inUse: map[string]*use{}}
	one := newChannel("")
	var id, text string
	var relevant, recent bool
	var tags, matched []string
	_, err = pgx.ForEachRow(rows, []any{&id, &relevant, &recent, &text, &tags, &matched}, func() error {
		if id != one.id {
			c.add(one, tied[one.id])
			one = newChannel(strings.Clone(id))
		}
		one.items++
		if relevant {
			one.relevant++
		}
		for n, raw := range tokens(text, tags) {
			tally(one.words, n, raw, recent)
		}
		for _, k := range matched {
			if suggested[k] {
				tally(one.inUse, k, "", recent)
			}
		}
		seen := map[string]bool{}
		for _, h := range discovered.Match(text + "\n" + strings.Join(tags, "\n")) {
			if !seen[h.KeywordID] {
				seen[h.KeywordID] = true
				tally(one.inUse, h.KeywordID, "", recent)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	c.add(one, tied[one.id])
	return c, nil
}

// channel is what one channel's items use.
type channel struct {
	id              string
	items, relevant int
	words, inUse    map[string]*uses
}

type uses struct {
	spelling    string
	all, last24 int32
}

func newChannel(id string) *channel {
	return &channel{id: id, words: map[string]*uses{}, inUse: map[string]*uses{}}
}

func tally(by map[string]*uses, key, spelling string, recent bool) {
	u := by[key]
	if u == nil {
		// Copies: a piece of the title would keep all of it in memory.
		u = &uses{spelling: strings.Clone(spelling)}
		by[strings.Clone(key)] = u
	}
	u.all++
	if recent {
		u.last24++
	}
}

// add adds a channel's words to its side.
func (c *counts) add(ch *channel, iraqi bool) {
	switch {
	case ch.items == 0 || !iraqi && ch.relevant*100 >= unclearPct*ch.items:
		return
	case iraqi:
		c.iraqi += ch.items
	default:
		c.abroad += ch.items
	}
	put := func(into map[string]*use, from map[string]*uses) {
		for key, u := range from {
			if ch.items >= ownNameItems && int(u.all)*100 >= ownNamePct*ch.items {
				continue
			}
			t := into[key]
			if t == nil {
				t = &use{spelling: u.spelling}
				into[key] = t
			}
			if iraqi {
				t.iraqi += u.all
				t.last24 += u.last24
				t.iraqiChannels++
			} else {
				t.abroad += u.all
				t.abroadChannels++
			}
		}
	}
	put(c.words, ch.words)
	put(c.inUse, ch.inUse)
}

// general makes the general words among the keywords in use count only
// beside another keyword. It returns how many of the suggested and of the
// discovered ones. Each is called general once: what somebody sets by hand
// afterwards stays.
func (c *counts) general(ctx context.Context, pool *pgxpool.Pool) (suggested, discovered int, err error) {
	var own []int64
	var theirs []string
	for key, u := range c.inUse {
		if u.iraqi+u.abroad < generalUses || u.abroadChannels < generalChannels || c.times(u) >= MinTimes {
			continue
		}
		if id, ok := strings.CutPrefix(key, discoveredPrefix); ok {
			theirs = append(theirs, id)
		} else if id, err := strconv.ParseInt(strings.TrimPrefix(key, "kw-"), 10, 64); err == nil {
			own = append(own, id)
		}
	}
	err = pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE keywords SET ambiguous = true, general_at = now(), updated_at = now() WHERE id = ANY($1) AND NOT ambiguous`, own)
		if err != nil {
			return err
		}
		suggested = int(tag.RowsAffected())
		// The group's keyword is touched: the matchers load again when a
		// keyword changed (kwstore.Live).
		tag, err = tx.Exec(ctx, `WITH g AS (UPDATE discovered_keywords SET general_at = now() WHERE keyword_id = ANY($1) AND general_at IS NULL
				RETURNING yts_keyword), touched AS (UPDATE keywords SET updated_at = now() WHERE id IN (SELECT yts_keyword FROM g))
			SELECT yts_keyword FROM g`, theirs)
		discovered = int(tag.RowsAffected())
		return err
	})
	return suggested, discovered, err
}
