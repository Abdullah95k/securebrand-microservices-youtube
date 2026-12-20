package kwstore_test

import (
	"context"
	"strings"
	"testing"
	"time"

	contracts "github.com/abdullah95k/securebrand-contracts"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/db/dbtest"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/kwstore"
)

// discovered is a synthetic discovered keyword of group g.
func discovered(g, lang, spelling string, score float32) kwstore.Discovered {
	later := time.Now().Add(24 * time.Hour)
	return kwstore.Discovered{
		KeywordID: contracts.KeywordID(g, lang, spelling), Spelling: spelling, Group: g, Language: lang, Source: "phrase",
		Score: score, ExpiresAt: &later, Version: 1, EventID: "evt-fake-dk", Items: 12, Authors: 5, Sources: 3,
	}
}

// Analysis's discovered keywords (analysis.discovered_keywords.v1, D-094)
// are matched and searched like variants, at lower trust than the owner's
// list: the list keeps its spellings, ambiguous terms count only beside
// another keyword and aren't searched, searches come after the list's
// (best score first), expired terms stop without a tombstone unless pinned,
// a tombstone stops a term, and switching the group's keyword off switches
// its terms off. Synthetic terms only.
func TestDiscoveredKeywords(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	if _, err := kwstore.ImportList(ctx, pool, strings.NewReader("Fakeplace\ten\tfakeplace\nFakeother\ten\n")); err != nil {
		t.Fatal(err)
	}
	// Your own keyword, ambiguous: a discovered term with its spelling must
	// not make it count on its own.
	if _, err := kwstore.Add(ctx, pool, kwstore.New{Label: "Fakecommon", Kind: "term", Ambiguous: true}); err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-time.Hour)
	tag := discovered("fakeplace", "en", "#fakeplacetag", 0.9)
	tag.Source = "hashtag"
	amb := discovered("fakeplace", "en", "fakeword", 0.8)
	amb.Ambiguous = true
	same := discovered("fakeplace", "en", "fakecommon", 0.95)
	old := discovered("fakeplace", "en", "fakeold", 0.7)
	old.ExpiresAt = &past
	pinned := discovered("fakeplace", "ar", "فيكبين", 0.6)
	pinned.Pinned, pinned.ExpiresAt, pinned.Source = true, &past, "pinned"
	brand := discovered("ent-fakebrand", "en", "fakebrandtag", 0.5)
	brand.EntityID, brand.Source = "ent-fakebrand", "entity"
	for _, d := range []kwstore.Discovered{tag, amb, same, old, pinned, brand} {
		if kept, err := kwstore.SetDiscovered(ctx, pool, d); err != nil || !kept {
			t.Fatalf("%s: kept %v, err %v", d.KeywordID, kept, err)
		}
	}
	var label, source string
	if err := pool.QueryRow(ctx, `SELECT label, source FROM keywords WHERE list_group = 'ent-fakebrand'`).Scan(&label, &source); err != nil ||
		label != "ent-fakebrand" {
		t.Fatalf("a group the list hasn't named gets a keyword labelled with the group: %q %q, err %v", label, source, err)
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
		{"news #fakeplacetag", true, []string{tag.KeywordID}},
		{"a fakeword alone", false, []string{amb.KeywordID}},
		{"fakeword in fakeother", true, []string{contracts.KeywordID("fakeother", "en", "Fakeother"), amb.KeywordID}},
		{"fakecommon alone", false, []string{contracts.KeywordID("term", "en", "Fakecommon")}},
		{"fakeold", false, nil},
		{"أخبار فيكبين", true, []string{pinned.KeywordID}},
		{"fakebrandtag", true, []string{brand.KeywordID}},
	} {
		ok, matched := m.Match(tc.text)
		got := m.ContractIDs(tc.text, matched)
		if ok != tc.relevant || strings.Join(got, " ") != strings.Join(tc.ids, " ") {
			t.Errorf("%q: relevant %v, IDs %v; want %v, %v", tc.text, ok, got, tc.relevant, tc.ids)
		}
	}

	// Searches: the list's first, then the discovered ones, best score
	// first; ambiguous, expired and the list's own spellings are not
	// discovered searches.
	terms, err := kwstore.SearchTerms(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	var order []string
	seenDiscovered := false
	for _, tm := range terms {
		if tm.Discovered {
			seenDiscovered = true
			order = append(order, tm.Term)
		} else if seenDiscovered {
			t.Errorf("a list term after the discovered ones: %v", terms)
		}
	}
	if want := "#fakeplacetag فيكبين fakebrandtag"; strings.Join(order, " ") != want {
		t.Errorf("discovered searches %q, want %q", strings.Join(order, " "), want)
	}

	// An older version changes nothing; a newer one replaces.
	older := tag
	older.Version, older.Ambiguous = 0, true
	if kept, err := kwstore.SetDiscovered(ctx, pool, older); err != nil || kept {
		t.Fatalf("an older version: kept %v, err %v", kept, err)
	}
	newer := tag
	newer.Version, newer.Ambiguous = 2, true
	if kept, err := kwstore.SetDiscovered(ctx, pool, newer); err != nil || !kept {
		t.Fatalf("a newer version: kept %v, err %v", kept, err)
	}
	if rebuilt, err := live.Refresh(ctx, pool); err != nil || !rebuilt {
		t.Fatalf("a newer version rebuilds the matcher: %v %v", rebuilt, err)
	}
	if ok, _ := live.Matcher().Match("#fakeplacetag"); ok {
		t.Error("now ambiguous, it counts only beside another keyword")
	}

	// It expires without a tombstone: the matcher rebuilds.
	if _, err := pool.Exec(ctx, `UPDATE discovered_keywords SET expires_at = now() - interval '1 second' WHERE keyword_id = $1`,
		brand.KeywordID); err != nil {
		t.Fatal(err)
	}
	if rebuilt, err := live.Refresh(ctx, pool); err != nil || !rebuilt {
		t.Fatalf("an expiry rebuilds the matcher: %v %v", rebuilt, err)
	}
	if ok, _ := live.Matcher().Match("fakebrandtag"); ok {
		t.Error("an expired term no longer matches")
	}

	// A tombstone stops a term, pinned or not.
	if gone, err := kwstore.DropDiscovered(ctx, pool, pinned.KeywordID); err != nil || !gone {
		t.Fatalf("drop: %v, err %v", gone, err)
	}
	if gone, err := kwstore.DropDiscovered(ctx, pool, pinned.KeywordID); err != nil || gone {
		t.Errorf("drop again: %v, err %v", gone, err)
	}
	live.Refresh(ctx, pool)
	if ok, _ := live.Matcher().Match("فيكبين"); ok {
		t.Error("a dropped term no longer matches")
	}

	// Switching the group's keyword off switches its terms off.
	if _, err := kwstore.SetDiscovered(ctx, pool, discovered("fakeplace", "en", "fakelive", 0.4)); err != nil {
		t.Fatal(err)
	}
	live.Refresh(ctx, pool)
	if ok, _ := live.Matcher().Match("fakelive"); !ok {
		t.Fatal("a new term matches")
	}
	var listID int64
	if err := pool.QueryRow(ctx, `SELECT id FROM keywords WHERE list_group = 'fakeplace'`).Scan(&listID); err != nil {
		t.Fatal(err)
	}
	off := false
	if err := kwstore.Update(ctx, pool, listID, kwstore.Change{Active: &off}); err != nil {
		t.Fatal(err)
	}
	live.Refresh(ctx, pool)
	if ok, _ := live.Matcher().Match("fakelive"); ok {
		t.Error("the group's keyword is off: its discovered terms are off")
	}

	// Bad records.
	bad := discovered("fakeplace", "en", "fakebad", 0.5)
	bad.Spelling = "fakeother spelling"
	if _, err := kwstore.SetDiscovered(ctx, pool, bad); err != kwstore.ErrBadDiscovered {
		t.Errorf("an ID that isn't KeywordID's for its spelling: %v", err)
	}
	if _, err := kwstore.SetDiscovered(ctx, pool, kwstore.Discovered{KeywordID: "not an id"}); err != kwstore.ErrBadKeywordID {
		t.Errorf("a bad keyword ID: %v", err)
	}
}
