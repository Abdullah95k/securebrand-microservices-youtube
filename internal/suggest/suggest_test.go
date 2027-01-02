package suggest_test

import (
	"context"
	"fmt"
	"runtime"
	"slices"
	"testing"
	"time"

	contracts "github.com/abdullah95k/securebrand-contracts"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/db"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/db/dbtest"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/kwstore"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/policy"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/registry"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/suggest"
)

const day = 24 * time.Hour

// world is a database with Iraqi channels and channels from abroad.
type world struct {
	t            *testing.T
	pool         *pgxpool.Pool
	iraq, abroad []string
	n            int
}

func newWorld(t *testing.T) *world {
	w := &world{t: t, pool: dbtest.New(t)}
	for i := range 4 {
		w.iraq = append(w.iraq, w.channel(fmt.Sprintf("UCfakeSUGGESTiraq0000%03d", i), "Iraq"))
		w.abroad = append(w.abroad, w.channel(fmt.Sprintf("UCfakeSUGGESTabroad00%03d", i), "Egypt"))
	}
	return w
}

func (w *world) exec(sql string, args ...any) {
	w.t.Helper()
	if _, err := w.pool.Exec(context.Background(), sql, args...); err != nil {
		w.t.Fatal(err)
	}
}

func (w *world) channel(id, country string) string {
	w.t.Helper()
	if err := registry.List(context.Background(), w.pool, nil, id, registry.Input{Input: id, Tier: policy.B}); err != nil {
		w.t.Fatal(err)
	}
	w.exec(`UPDATE channels SET country = NULLIF($2, '') WHERE id = $1`, id, country)
	return id
}

type item struct {
	title    string
	relevant bool
	age      time.Duration // 3 days when 0
	tags     []string
	keywords []string
}

// add gives n such videos to channels, in turns.
func (w *world) add(n int, channels []string, it item) {
	w.t.Helper()
	if it.age == 0 {
		it.age = 3 * day
	}
	if it.tags == nil {
		it.tags = []string{}
	}
	if it.keywords == nil {
		it.keywords = []string{}
	}
	for i := range n {
		w.n++
		w.exec(`INSERT INTO videos (id, channel_id, kind, title, tags, relevant, matched_keywords, first_seen)
			VALUES ($1, $2, 'video', $3, $4, $5, $6, now() - make_interval(secs => $7))`,
			fmt.Sprintf("fakeSG%05d", w.n), channels[i%len(channels)], it.title, it.tags, it.relevant, it.keywords, it.age.Seconds())
	}
}

// filler gives every channel n items whose words say nothing.
func (w *world) filler(n int) {
	all := slices.Concat(w.iraq, w.abroad)
	w.add(n*len(all), all, item{title: "a b c"})
}

func (w *world) mine() map[string]suggest.Term {
	w.t.Helper()
	terms, err := suggest.Mine(context.Background(), w.pool, time.Now())
	if err != nil {
		w.t.Fatal(err)
	}
	by := map[string]suggest.Term{}
	for _, tm := range terms {
		by[tm.Normalized] = tm
	}
	return by
}

func (w *world) run() suggest.Result {
	w.t.Helper()
	r, err := suggest.Run(context.Background(), w.pool, time.Now())
	if err != nil {
		w.t.Fatal(err)
	}
	return r
}

func TestSuggestions(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	w.filler(50)
	w.add(40, w.iraq, item{title: "تغطية خاصة #الانتخابات", tags: []string{"مفوضية"}})
	w.add(2, w.abroad, item{title: "#الانتخابات elsewhere"})
	w.add(40, w.abroad, item{title: "تغطية خاصة للمباراة"})
	w.add(12, w.iraq, item{title: "football highlights", relevant: true})
	w.add(20, w.abroad, item{title: "football highlights"})
	w.add(6, w.iraq, item{title: "فيضانات دهوك", age: 2 * time.Hour}) // a spike today

	by := w.mine()
	if tm, ok := by["football"]; ok {
		t.Errorf("a word as usual abroad must not be suggested: %+v", tm)
	}
	var hashtag, spike suggest.Term
	for k, v := range by {
		if v.Relevant == 40 && k[0] == '#' {
			hashtag = v
		}
		if v.Trending {
			spike = v
		}
	}
	// 40 of 258 items at Iraqi channels, 2 of 262 abroad.
	if hashtag.Term == "" || hashtag.All != 42 || hashtag.Times < 16 || hashtag.Times > 17 || hashtag.Precision < 0.9 ||
		hashtag.IraqiChannels != 4 || hashtag.AbroadChannels != 2 {
		t.Fatalf("the hashtag should be a strong suggestion: %+v (all: %+v)", hashtag, by)
	}
	if spike.Term == "" || spike.Last24 != 6 {
		t.Errorf("a term spiking today should be trending: %+v", spike)
	}
	r := w.run()
	if r.Suggested == 0 || r.Activated != 2 {
		t.Fatalf("run: %+v; the hashtag and its tag clear the threshold", r)
	}
	// A keyword nobody chose counts only beside another one, and isn't searched.
	var kinds string
	var beside bool
	if err := w.pool.QueryRow(ctx, `SELECT string_agg(kind, ',' ORDER BY kind), bool_and(ambiguous) FROM keywords WHERE source = 'suggestion'`).
		Scan(&kinds, &beside); err != nil || kinds != "hashtag,term" || !beside {
		t.Errorf("activated keywords: kinds %q, beside another only %v (err %v)", kinds, beside, err)
	}
	if terms, err := kwstore.SearchTerms(ctx, w.pool); err != nil || len(terms) != 0 {
		t.Errorf("searched: %+v (err %v)", terms, err)
	}
	// A rejected suggestion switches its keyword off and never comes back.
	var id int64
	_ = w.pool.QueryRow(ctx, `SELECT id FROM keyword_suggestions WHERE status = 'accepted' AND normalized LIKE '#%'`).Scan(&id)
	if err := suggest.Reject(ctx, w.pool, id); err != nil {
		t.Fatal(err)
	}
	var active bool
	_ = w.pool.QueryRow(ctx, `SELECT active FROM keywords WHERE source = 'suggestion' AND kind = 'hashtag'`).Scan(&active)
	if active {
		t.Error("rejecting must switch the keyword off")
	}
	if r := w.run(); r.Activated != 0 {
		t.Error("a rejected term must not be activated again")
	}
	// Switched off: nothing is activated automatically.
	_ = db.SetSetting(ctx, w.pool, suggest.AutoKey, false)
	w.add(40, w.iraq, item{title: "another fakeword here"})
	if r := w.run(); r.Activated != 0 || r.Suggested == 0 {
		t.Errorf("switched off: %+v", r)
	}
}

// Once most videos counted as about Iraq, every usual word became a keyword,
// and its videos then counted too (found on 2 January). What counts as about
// Iraq no longer plays a part.
func TestKeywordsDoNotMakeKeywords(t *testing.T) {
	w := newWorld(t)
	w.filler(10)
	for i := range 40 { // words as usual here as there, 9 of 10 of their items marked
		for _, side := range [][]string{w.iraq, w.abroad} {
			w.add(18, side, item{title: fmt.Sprintf("usual%02d words", i), relevant: true})
			w.add(2, side, item{title: fmt.Sprintf("usual%02d words", i)})
		}
	}
	// The channels from abroad stay under 70 of 100.
	w.add(4*400, w.abroad, item{title: "a b c"})
	w.add(4*400, w.iraq, item{title: "a b c"})
	if r := w.run(); r.Activated != 0 || r.Suggested != 0 {
		t.Errorf("usual words of marked videos: %+v; want none", r)
	}
}

// How often is counted per item of each side: a side with ten times the
// items has ten times the uses of a usual word.
func TestSidesOfDifferentSize(t *testing.T) {
	w := newWorld(t)
	for _, c := range []struct {
		where []string
		n     int
	}{{w.iraq, 100}, {w.abroad, 10}} {
		w.add(c.n, c.where, item{title: "usualword here"})
		w.add(9*c.n, c.where, item{title: "a b c"})
	}
	if tm, ok := w.mine()["usualword"]; ok {
		t.Errorf("a tenth of the items on both sides: %+v; want no suggestion", tm)
	}
}

// Which words are left out, and why.
func TestWhoUsesAWord(t *testing.T) {
	w := newWorld(t)
	w.filler(50)
	w.add(60, w.iraq[:2], item{title: "twochannels only"}) // a word of two channels may be their own affair
	w.add(60, w.iraq[:3], item{title: "threechannels use"})
	// Its own name, in more than half of its items, says nothing of Iraq.
	named := w.channel("UCfakeSUGGESTnamed000001", "Iraq")
	w.add(100, []string{named}, item{title: "namedfake daily"})
	w.add(90, []string{named}, item{title: "a b c"})
	// Iraqi, and its page doesn't say so: its words must not count as foreign.
	silent := w.channel("UCfakeSUGGESTsilent00001", "")
	w.add(40, []string{silent}, item{title: "threechannels use", relevant: true})
	w.add(30, []string{silent}, item{title: "d e f", relevant: true})
	w.add(30, []string{silent}, item{title: "a b c"})
	// In channels with a few items only, a word can't be told from their
	// name: it is counted.
	tiny := []string{w.channel("UCfakeSUGGESTtiny0000001", "Iraq"), w.channel("UCfakeSUGGESTtiny0000002", "Iraq")}
	w.add(18, tiny, item{title: "tinyfake daily"})

	by := w.mine()
	if tm := by["namedfake"]; tm.Term != "" {
		t.Errorf("a channel's own name: %+v", tm)
	}
	if tm := by["tinyfake"]; tm.All != 18 || tm.IraqiChannels != 2 {
		t.Errorf("a word of two channels with 9 items each: %+v; want it counted", tm)
	}
	if tm := by["threechannels"]; tm.All != 60 || tm.AbroadChannels != 0 {
		t.Errorf("a silent Iraqi channel's use counted as foreign: %+v", tm)
	}
	r := w.run()
	var words []string
	if err := w.pool.QueryRow(context.Background(), `SELECT array_agg(label ORDER BY label) FROM keywords WHERE source = 'suggestion'`).Scan(&words); err != nil {
		t.Fatal(err)
	}
	if r.Activated != 1 || !slices.Equal(words, []string{"threechannels"}) {
		t.Errorf("%+v, keywords %q; want the word of three channels alone", r, words)
	}
}

// Words in use that channels from abroad use as often count only beside
// another keyword from then on, once.
func TestGeneralWords(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	id := map[string]int64{}
	suggested := func(word, note string) string {
		t.Helper()
		n, err := kwstore.Add(ctx, w.pool, kwstore.New{Label: word, Kind: "term", Source: "suggestion", Note: note})
		if err != nil {
			t.Fatal(err)
		}
		id[word] = n
		return fmt.Sprintf("kw-%d", n)
	}
	discovered := func(word string, pinned bool) {
		t.Helper()
		if _, err := kwstore.SetDiscovered(ctx, w.pool, kwstore.Discovered{KeywordID: contracts.KeywordID("fakegroup", "en", word), Spelling: word,
			Group: "fakegroup", Language: "en", Source: "phrase", Score: 0.9, Pinned: pinned, Version: 1}); err != nil {
			t.Fatal(err)
		}
	}
	auto := "suggested automatically"
	w.filler(50)
	both := slices.Concat(w.iraq, w.abroad)
	for _, c := range []struct {
		word, note string
		where      []string
		n          int
	}{
		{"general", auto, both, 80},
		{"iraqi", auto, slices.Concat(w.iraq, w.iraq, w.iraq, w.iraq, w.abroad), 80}, // 4 times as frequent
		{"rare", auto, both, 24}, // too few uses to tell
		{"fewchannels", auto, w.abroad[:2], 40},
		{"chosen", "accepted by hand", both, 80},
	} {
		w.add(c.n, c.where, item{title: "x y", relevant: true, keywords: []string{suggested(c.word, c.note)}})
	}
	admin, err := kwstore.Add(ctx, w.pool, kwstore.New{Label: "yours", Kind: "term"})
	if err != nil {
		t.Fatal(err)
	}
	w.add(80, both, item{title: "x y", relevant: true, keywords: []string{fmt.Sprintf("kw-%d", admin)}})
	discovered("regarding", false)
	discovered("fakebrand", false)
	discovered("pinnedword", true)
	w.add(80, both, item{title: "something regarding pinnedword"})
	w.add(40, w.iraq, item{title: "the fakebrand"})

	// What each word alone makes of a text.
	alone := func() map[string]bool {
		t.Helper()
		kws, err := kwstore.List(ctx, w.pool)
		if err != nil {
			t.Fatal(err)
		}
		m, out := kwstore.NewMatcher(kws), map[string]bool{}
		for _, word := range []string{"general", "iraqi", "rare", "fewchannels", "chosen", "yours", "regarding", "fakebrand", "pinnedword"} {
			out[word], _ = m.Match(word)
		}
		return out
	}
	for word, ok := range alone() {
		if !ok {
			t.Fatalf("%q doesn't count alone to begin with", word)
		}
	}
	var live kwstore.Live
	if _, err := live.Refresh(ctx, w.pool); err != nil {
		t.Fatal(err)
	}
	if r := w.run(); r.General != 1 || r.GeneralDiscovered != 1 {
		t.Errorf("judged: %+v; want 1 and 1", r)
	}
	for word, ok := range alone() {
		if want := word != "general" && word != "regarding"; ok != want {
			t.Errorf("%q counts alone: %v, want %v", word, ok, want)
		}
	}
	if fresh, err := live.Refresh(ctx, w.pool); err != nil || !fresh {
		t.Errorf("the matchers in use load again: %v (err %v)", fresh, err)
	}
	kws, _ := kwstore.List(ctx, w.pool)
	if ok, ids := kwstore.NewMatcher(kws).Match("general regarding"); !ok || len(ids) != 2 {
		t.Errorf("two such words together: %v %v; want about Iraq", ok, ids)
	}
	terms, err := kwstore.SearchTerms(ctx, w.pool)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range terms {
		if s.Normalized == "general" || s.Normalized == "regarding" {
			t.Errorf("%q is still searched", s.Normalized)
		}
	}
	// Set back by hand, and sent again by analysis: both stay as they are.
	no := false
	if err := kwstore.Update(ctx, w.pool, id["general"], kwstore.Change{Ambiguous: &no}); err != nil {
		t.Fatal(err)
	}
	discovered("regarding", false)
	if r := w.run(); r.General != 0 || r.GeneralDiscovered != 0 {
		t.Errorf("judged again: %+v", r)
	}
	if now := alone(); !now["general"] || now["regarding"] {
		t.Errorf("after the second run: set back by hand %v (want true), sent again %v (want false)", now["general"], now["regarding"])
	}
	// A discovered word alone, judged later: the matchers load again too.
	discovered("latergeneral", false)
	w.add(80, both, item{title: "latergeneral words"})
	if _, err := live.Refresh(ctx, w.pool); err != nil {
		t.Fatal(err)
	}
	if r := w.run(); r.General != 0 || r.GeneralDiscovered != 1 {
		t.Errorf("a discovered word alone: %+v", r)
	}
	if fresh, err := live.Refresh(ctx, w.pool); err != nil || !fresh {
		t.Errorf("the matchers in use load again after a discovered word: %v (err %v)", fresh, err)
	}
	// Pinned by a person at analysis, it counts alone again.
	discovered("regarding", true)
	if !alone()["regarding"] {
		t.Error("a pinned word counts alone")
	}
}

func TestPrecision(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	if _, err := kwstore.ImportSeed(ctx, w.pool); err != nil {
		t.Fatal(err)
	}
	// At channels from abroad, collected in full: 25 of "baghdad" alone
	// (unconfirmed), 5 confirmed; at Iraqi ones "iraq" alone.
	w.add(25, w.abroad, item{title: "x", relevant: true, keywords: []string{"baghdad"}})
	w.add(5, w.abroad, item{title: "x", relevant: true, keywords: []string{"baghdad", "iraq"}})
	w.add(40, w.iraq, item{title: "x", relevant: true, keywords: []string{"iraq"}})
	ps, err := suggest.MeasurePrecision(ctx, w.pool, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]suggest.Precision{}
	for _, p := range ps {
		got[p.Label] = p
	}
	if p := got["baghdad"]; p.Matches != 30 || p.Confirmed != 5 || !p.Low {
		t.Errorf("baghdad %+v; want 5 of 30 confirmed, flagged", p)
	}
	if p := got["iraq"]; p.Matches != 45 || p.Confirmed != 45 || p.Low {
		t.Errorf("iraq %+v; want all 45 confirmed by Iraqi channels or a second keyword", p)
	}
}

// A week can hold several hundred thousand videos: the mining keeps counts,
// never the videos' words (1 January: the scheduler ran out of memory).
func TestMiningKeepsOnlyCounts(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	// Every fifth title has the 20 tags: more often, and they were the
	// channels' own.
	w.exec(`INSERT INTO videos (id, channel_id, kind, title, tags, relevant, first_seen)
		SELECT 'fakeMEM' || i, ($1::text[])[1 + i % 4], 'video', 'several fakeword' || i % 50 || ' words that every title here repeats',
			CASE WHEN i % 5 = 0 THEN ARRAY(SELECT 'faketag number ' || w FROM generate_series(1, 20) w) ELSE '{}' END, true, now() - interval '2 days'
		FROM generate_series(1, 20000) i`, w.iraq)
	w.exec(`INSERT INTO videos (id, channel_id, kind, title, first_seen)
		SELECT 'fakeMEMabroad' || i, $1, 'video', 'a b c', now() - interval '2 days' FROM generate_series(1, 20000) i`, w.abroad[0])
	live := func() uint64 {
		var m runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&m)
		return m.HeapAlloc
	}
	before, most := live(), uint64(0)
	stop, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		for {
			most = max(most, live())
			select {
			case <-stop:
				return
			case <-time.After(5 * time.Millisecond):
			}
		}
	}()
	terms, err := suggest.Mine(ctx, w.pool, time.Now())
	close(stop)
	<-stopped
	if err != nil {
		t.Fatal(err)
	}
	if len(terms) != 70 || terms[0].Relevant != 4000 {
		t.Fatalf("%d terms, the first %+v; want the 50 words and 20 tags", len(terms), terms[0])
	}
	if grown := (int64(most) - int64(before)) >> 20; grown > 12 {
		t.Errorf("mining 20,000 videos held %d MB; want the counts alone", grown)
	}
}
