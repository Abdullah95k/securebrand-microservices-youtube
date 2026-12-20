package kwstore_test

import (
	"context"
	"strings"
	"testing"

	contracts "github.com/abdullah95k/securebrand-contracts"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/db/dbtest"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/kwstore"
)

// variant is a synthetic analysis spelling of group g.
func variant(g, lang, spelling, kind string, ambiguous bool) kwstore.Variant {
	return kwstore.Variant{KeywordID: contracts.KeywordID(g, lang, spelling), Spelling: spelling, Language: lang, Kind: kind, Ambiguous: ambiguous}
}

// Analysis's variants (analysis.keyword_variants.v1) join the list keyword
// of their group: matched with the variant's own ID, searched unless
// ambiguous; an ambiguous one counts only beside another keyword; an older
// version changes nothing, a newer one replaces, a tombstone drops them and
// leaves the list's spellings. Synthetic terms only.
func TestAnalysisVariants(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	if _, err := kwstore.ImportList(ctx, pool, strings.NewReader("Fakeplace\ten\tfakeplace\nFakeother\ten\n")); err != nil {
		t.Fatal(err)
	}
	src := contracts.KeywordID("fakeplace", "en", "Fakeplace")
	set := kwstore.VariantSet{
		KeywordID: src, Spelling: "Fakeplace", Language: "en", Version: 2, InputHash: "sha256:fake", EventID: "evt-fake-1",
		Variants: []kwstore.Variant{
			variant("fakeplace", "ar-Latn", "fakeblace", "arabizi", false),
			variant("fakeplace", "ar", "فيكبلاس", "dialect", false),
			variant("fakeplace", "en", "#fakeplacetag", "hashtag", false),
			variant("fakeplace", "en", "common", "nickname", true),                                        // also a common word
			{KeywordID: "fakeplace:en:wrong", Spelling: "fakeplase", Language: "en", Kind: "misspelling"}, // its ID isn't KeywordID's
			variant("fakeplace", "en", "!!!", "other", false),                                             // no letters
		},
	}
	res, err := kwstore.SetVariants(ctx, pool, set)
	if err != nil || !res.Applied || res.Variants != 5 || res.Skipped != 2 {
		t.Fatalf("set: %+v, err %v; want applied, 5 spellings (the keyword's own included), 2 left out", res, err)
	}
	var listID, sets int64
	if err := pool.QueryRow(ctx, `SELECT k.id, (SELECT count(*) FROM analysis_variant_sets WHERE yts_keyword = k.id)
		FROM keywords k WHERE list_group = 'fakeplace'`).Scan(&listID, &sets); err != nil || sets != 1 {
		t.Fatalf("the set joins the list keyword of its group: %d sets, err %v", sets, err)
	}

	var live kwstore.Live
	if _, err := live.Refresh(ctx, pool); err != nil {
		t.Fatal(err)
	}
	m := live.Matcher()
	for _, tc := range []struct {
		text     string
		relevant bool
		ids      []string
	}{
		{"fakeblace news", true, []string{contracts.KeywordID("fakeplace", "ar-latn", "fakeblace")}},
		{"أخبار فيكبلاس", true, []string{contracts.KeywordID("fakeplace", "ar", "فيكبلاس")}},
		{"a very common word", false, []string{contracts.KeywordID("fakeplace", "en", "common")}},
		{"common in fakeother", true, []string{contracts.KeywordID("fakeother", "en", "Fakeother"), contracts.KeywordID("fakeplace", "en", "common")}},
		{"fakeplase", false, nil},
	} {
		ok, matched := m.Match(tc.text)
		got := m.ContractIDs(tc.text, matched)
		if ok != tc.relevant || strings.Join(got, " ") != strings.Join(tc.ids, " ") {
			t.Errorf("%q: relevant %v, IDs %v; want %v, %v", tc.text, ok, got, tc.relevant, tc.ids)
		}
	}
	terms, err := kwstore.SearchTerms(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	searched := map[string]bool{}
	for _, tm := range terms {
		searched[tm.Term] = true
	}
	if !searched["fakeblace"] || !searched["فيكبلاس"] || searched["common"] {
		t.Errorf("analysis's spellings are searched, the ambiguous one not: %v", searched)
	}

	// An older version changes nothing.
	old := set
	old.Version, old.Variants = 1, nil
	if res, err := kwstore.SetVariants(ctx, pool, old); err != nil || res.Applied {
		t.Fatalf("older version: %+v, err %v", res, err)
	}
	// A newer one replaces the spellings, and the matcher rebuilds.
	newer := set
	newer.Version, newer.Variants = 3, []kwstore.Variant{variant("fakeplace", "en", "fakeplaceville", "nickname", false)}
	if res, err := kwstore.SetVariants(ctx, pool, newer); err != nil || !res.Applied || res.Variants != 2 {
		t.Fatalf("newer version: %+v, err %v", res, err)
	}
	if rebuilt, err := live.Refresh(ctx, pool); err != nil || !rebuilt {
		t.Fatalf("a new set must rebuild the matcher: %v %v", rebuilt, err)
	}
	if ok, _ := live.Matcher().Match("fakeblace"); ok {
		t.Error("a replaced spelling no longer matches")
	}
	if ok, _ := live.Matcher().Match("fakeplaceville"); !ok {
		t.Error("the new spelling matches")
	}

	// A tombstone drops analysis's spellings; the list's stay.
	if n, err := kwstore.DropVariants(ctx, pool, src); err != nil || n != 2 {
		t.Fatalf("drop: %d, err %v", n, err)
	}
	if rebuilt, err := live.Refresh(ctx, pool); err != nil || !rebuilt {
		t.Fatalf("a tombstone must rebuild the matcher: %v %v", rebuilt, err)
	}
	if ok, _ := live.Matcher().Match("fakeplaceville"); ok {
		t.Error("a dropped spelling no longer matches")
	}
	if ok, _ := live.Matcher().Match("fakeplace"); !ok {
		t.Error("the list's spelling stays")
	}
	if n, err := kwstore.DropVariants(ctx, pool, src); err != nil || n != 0 {
		t.Errorf("drop again: %d, err %v", n, err)
	}

	// A set for a group the list hasn't named yet gets its own list keyword.
	other := kwstore.VariantSet{KeywordID: contracts.KeywordID("fakenew", "en", "Fakenew"), Spelling: "Fakenew", Language: "en",
		Variants: []kwstore.Variant{variant("fakenew", "en", "fakenoo", "misspelling", false)}}
	if res, err := kwstore.SetVariants(ctx, pool, other); err != nil || !res.Applied {
		t.Fatalf("a new group: %+v, err %v", res, err)
	}
	live.Refresh(ctx, pool)
	if ok, _ := live.Matcher().Match("fakenoo"); !ok {
		t.Error("a new group's variants match")
	}
	if _, err := kwstore.SetVariants(ctx, pool, kwstore.VariantSet{KeywordID: "not an id"}); err != kwstore.ErrBadKeywordID {
		t.Errorf("a bad keyword ID: %v", err)
	}
}
