package discovery_test

import (
	"context"
	"testing"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/db/dbtest"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/policy"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/registry"
)

// A channel with a low Iraq score is crawled last within each priority,
// whatever its tier; a better score moves its jobs back (the owner, 20
// December: low-relevance channels are kept but crawled last).
func TestLowRelevanceCrawledLast(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	const low = "UCfakeLOWRELEVANCE000001"
	if err := registry.List(ctx, pool, nil, low, registry.Input{Input: low, Tier: policy.A, AddedBy: "discovery"}); err != nil {
		t.Fatal(err)
	}
	rank := func() int { return count(t, pool, `SELECT max(tier_rank) FROM schedule WHERE channel_id = $1`, low) }
	if r := rank(); r != 0 {
		t.Fatalf("tier A without a score: rank %d, want 0", r)
	}
	if _, err := pool.Exec(ctx, `UPDATE channels SET relevance_score = 0.1 WHERE id = $1`, low); err != nil {
		t.Fatal(err)
	}
	if r := count(t, pool, `SELECT min(tier_rank) FROM schedule WHERE channel_id = $1`, low); r != 3 {
		t.Errorf("a low score: rank %d, want 3 (last)", r)
	}
	if _, err := pool.Exec(ctx, `UPDATE channels SET relevance_score = 0.8 WHERE id = $1`, low); err != nil {
		t.Fatal(err)
	}
	if r := rank(); r != 0 {
		t.Errorf("a good score: rank %d, want 0 again", r)
	}
}
