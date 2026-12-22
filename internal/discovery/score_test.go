package discovery_test

import (
	"context"
	"testing"
	"time"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/db/dbtest"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/discovery"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/policy"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/registry"
)

// The channel score (the owner, 20 December): reach, relevance and activity
// give the tier, so the best channels get the budget and dormant ones move
// down.
func TestChannelScore(t *testing.T) {
	now := time.Now()
	day := 24 * time.Hour
	f := func(v float64) *float64 { return &v }
	for _, c := range []struct {
		name string
		s    discovery.Signals
		want policy.Tier
	}{
		{"large, weekly, the owner's own", discovery.Signals{Subscribers: 2_000_000, Newest: now.Add(-day), Uploads90: 20}, policy.A},
		{"medium, weekly, clearly Iraqi: up from B", discovery.Signals{Subscribers: 150_000, Relevance: f(1), Newest: now.Add(-2 * day), Uploads90: 13}, policy.A},
		{"medium, quiet for two months: down from B", discovery.Signals{Subscribers: 150_000, Relevance: f(1), Newest: now.Add(-60 * day), Uploads90: 1}, policy.C},
		{"small, daily, clearly Iraqi: up from C", discovery.Signals{Subscribers: 10_000, Relevance: f(1), Newest: now.Add(-3 * day), Uploads90: 30}, policy.B},
		{"large, quiet for four months: down from A", discovery.Signals{Subscribers: 1_000_000, Relevance: f(1), Newest: now.Add(-120 * day), Uploads90: 1}, policy.B},
		{"large, weakly Iraqi, quiet", discovery.Signals{Subscribers: 2_000_000, Relevance: f(0.2), Newest: now.Add(-100 * day)}, policy.C},
		{"dormant, whatever its size", discovery.Signals{Subscribers: 2_000_000, Newest: now.Add(-200 * day)}, policy.D},
		{"tiny, no upload known yet", discovery.Signals{Subscribers: 500}, policy.C},
	} {
		sc := discovery.ScoreChannel(c.s, now)
		if sc.Tier != c.want || sc.Total < 0 || sc.Total > 1 {
			t.Errorf("%s: tier %s, score %.3f (reach %.2f, relevance %.2f, activity %.2f); want %s",
				c.name, sc.Tier, sc.Total, sc.Reach, sc.Relevance, sc.Activity, c.want)
		}
	}
}

// The weekly recompute scores every core channel, keeps tiers set by hand,
// and moves a channel that went quiet down.
func TestRecomputeScores(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	now := time.Now()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	_ = registry.List(ctx, pool, nil, chCore, registry.Input{Input: chCore, Tier: policy.A})
	_ = registry.List(ctx, pool, nil, chMent, registry.Input{Input: chMent, Tier: policy.C})
	_ = registry.Set(ctx, pool, chMent, registry.Core, policy.A) // set by hand
	exec(`UPDATE channels SET subscribers_min = 3000000`)
	// One upload, five months ago, on each.
	for i, ch := range []string{chCore, chMent} {
		exec(`INSERT INTO videos (id, channel_id, kind, title, published_at, published_precision_s, first_seen, last_checked, source)
			VALUES ($1, $2, 'video', 'example title', $3, 86400, $3, $3, 'web')`, []string{"vidQUIET001", "vidQUIET002"}[i], ch, now.Add(-150*24*time.Hour))
	}
	if moved, err := discovery.RecomputeTiers(ctx, pool, now); err != nil || moved != 1 {
		t.Fatalf("moved %d (err %v); only the channel not set by hand", moved, err)
	}
	if n := count(t, pool, `SELECT count(*) FROM channels WHERE id = $1 AND tier = 'B'`, chCore); n != 1 {
		t.Error("3M subscribers but quiet for five months: tier B")
	}
	if n := count(t, pool, `SELECT count(*) FROM channels WHERE id = $1 AND tier = 'A' AND tier_manual`, chMent); n != 1 {
		t.Error("a tier set by hand stays")
	}
	if n := count(t, pool, `SELECT count(*) FROM channels WHERE score BETWEEN 0.72 AND 0.80`); n != 2 {
		t.Error("both channels are scored, the hand-set one too")
	}
	// Nothing changed: nothing is rewritten.
	if moved, err := discovery.RecomputeTiers(ctx, pool, now); err != nil || moved != 0 {
		t.Errorf("second run moved %d (err %v)", moved, err)
	}
}

// The weekly recompute leaves a channel clients watch in tier A, and
// decides again once it is released.
func TestRecomputeKeepsHot(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	now := time.Now()
	if err := registry.List(ctx, pool, nil, chCore, registry.Input{Input: chCore, Tier: policy.B}); err != nil {
		t.Fatal(err)
	}
	if res, err := registry.Hot(ctx, pool, chCore, 1); err != nil || res != registry.HotSet {
		t.Fatalf("%q (%v)", res, err)
	}
	if moved, err := discovery.RecomputeTiers(ctx, pool, now); err != nil || moved != 0 {
		t.Errorf("moved %d (err %v); a hot channel stays", moved, err)
	}
	if n := count(t, pool, `SELECT count(*) FROM channels WHERE id = $1 AND tier = 'A' AND score IS NOT NULL AND NOT tier_manual`, chCore); n != 1 {
		t.Error("a hot channel stays in tier A, is still scored, and isn't marked as set by hand")
	}
	if res, err := registry.Release(ctx, pool, chCore); err != nil || res != registry.HotReleased {
		t.Fatalf("%q (%v)", res, err)
	}
	if moved, err := discovery.RecomputeTiers(ctx, pool, now); err != nil || moved != 1 {
		t.Errorf("moved %d (err %v); released, the weekly task decides", moved, err)
	}
	if n := count(t, pool, `SELECT count(*) FROM channels WHERE id = $1 AND tier = 'C'`, chCore); n != 1 {
		t.Error("a small channel goes to tier C")
	}
}
