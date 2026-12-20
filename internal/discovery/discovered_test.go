package discovery_test

import (
	"context"
	"strings"
	"testing"
	"time"

	contracts "github.com/abdullah95k/securebrand-contracts"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/discovery"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/keywords"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/kwstore"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/queue"
)

// Analysis's discovered keywords (D-094) are searched after the list's terms
// (rank 3), on the website only and at the base rate even when their
// group's keyword has a priority; a tombstone takes one out of the rotation,
// and a spelling the owner's list adds becomes the list's. Synthetic terms.
func TestDiscoveredTermsSearchedAfterTheList(t *testing.T) {
	pool, r := rig(t)
	ctx := context.Background()
	if _, err := kwstore.ImportList(ctx, pool, strings.NewReader("Fakeplace\ten\tfakeplace\n")); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE keywords SET priority = 1 WHERE list_group = 'fakeplace'`); err != nil {
		t.Fatal(err)
	}
	later := time.Now().Add(24 * time.Hour)
	d := kwstore.Discovered{KeywordID: contracts.KeywordID("fakeplace", "en", "fakefound"), Spelling: "fakefound", Group: "fakeplace",
		Language: "en", Source: "phrase", Score: 0.7, ExpiresAt: &later, Version: 1}
	if kept, err := kwstore.SetDiscovered(ctx, pool, d); err != nil || !kept {
		t.Fatalf("set: %v, err %v", kept, err)
	}
	if _, _, err := discovery.SyncTerms(ctx, pool); err != nil {
		t.Fatal(err)
	}
	found, place := keywords.Normalize("fakefound"), keywords.Normalize("Fakeplace")
	if n := count(t, pool, `SELECT count(*) FROM search_terms WHERE term = $1 AND discovered`, found); n != 1 {
		t.Error("the discovered term is in the rotation, marked")
	}
	rank := func(term string) int {
		return count(t, pool, `SELECT COALESCE(max(tier_rank), -1) FROM schedule WHERE kind = $1 AND entity_id = $2`, queue.KindSearch, term)
	}
	if got := rank(found); got != 3 {
		t.Errorf("the discovered term's search waits behind the list's: rank %d, want 3", got)
	}
	if got := rank(place); got != 2 {
		t.Errorf("the list's term keeps rank 2: %d", got)
	}
	next, err := r.Handlers()[queue.KindSearch](ctx, queue.Job{Kind: queue.KindSearch, EntityID: found})
	if err != nil {
		t.Fatal(err)
	}
	if left := time.Until(next); left < 5*time.Hour+55*time.Minute || left > 6*time.Hour+time.Minute {
		t.Errorf("a discovered term is searched again in %v; want 6 hours, whatever its group's priority", left)
	}
	if n := count(t, pool, `SELECT count(*) FROM search_terms WHERE term = $1 AND last_web IS NOT NULL AND last_api IS NULL`, found); n != 1 {
		t.Error("a discovered term is searched on the website only, never with the API's quota")
	}

	// The owner's list adds the spelling: it becomes the list's, rank 2.
	if _, err := kwstore.ImportList(ctx, pool, strings.NewReader("fakefound\ten\tfakeplace\n")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := discovery.SyncTerms(ctx, pool); err != nil {
		t.Fatal(err)
	}
	if n := count(t, pool, `SELECT count(*) FROM search_terms WHERE term = $1 AND NOT discovered`, found); n != 1 || rank(found) != 2 {
		t.Errorf("a spelling on the list is the list's: rank %d", rank(found))
	}

	// A tombstone takes a discovered term out of the rotation.
	other := d
	other.KeywordID, other.Spelling = contracts.KeywordID("fakeplace", "en", "fakegone"), "fakegone"
	if _, err := kwstore.SetDiscovered(ctx, pool, other); err != nil {
		t.Fatal(err)
	}
	if _, _, err := discovery.SyncTerms(ctx, pool); err != nil {
		t.Fatal(err)
	}
	gone := keywords.Normalize("fakegone")
	if rank(gone) != 3 {
		t.Fatal("the second term is searched")
	}
	if _, err := kwstore.DropDiscovered(ctx, pool, other.KeywordID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := discovery.SyncTerms(ctx, pool); err != nil {
		t.Fatal(err)
	}
	if rank(gone) != -1 {
		t.Error("a tombstone takes the term out of the rotation")
	}
}
