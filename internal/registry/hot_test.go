package registry_test

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/db/dbtest"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/policy"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/registry"
)

func is(t *testing.T, pool *pgxpool.Pool, when, kind string, tier policy.Tier) {
	t.Helper()
	c, err := registry.Get(context.Background(), pool, ch)
	if err != nil || c.Kind != kind || c.Tier != tier {
		t.Errorf("%s: %s in tier %s (err %v); want %s in tier %s", when, c.Kind, c.Tier, err, kind, tier)
	}
}

// A hot channel stays core in tier A whatever else sets its tier, and goes
// back to its own kind and tier when released.
func TestHotAndRelease(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	set := func(want registry.HotResult) {
		t.Helper()
		if got, err := registry.Hot(ctx, pool, ch, 1); err != nil || got != want {
			t.Fatalf("Hot: %q (%v), want %q", got, err, want)
		}
	}
	free := func(want registry.HotResult) {
		t.Helper()
		if got, err := registry.Release(ctx, pool, ch); err != nil || got != want {
			t.Fatalf("Release: %q (%v), want %q", got, err, want)
		}
	}
	soon := func(kind, within string) bool {
		t.Helper()
		var ok bool
		must(pool.QueryRow(ctx, `SELECT due_at <= now() + $2::text::interval AND priority <= 2 FROM schedule WHERE kind = $1 AND entity_id = $3`,
			kind, within, ch).Scan(&ok))
		return ok
	}
	set(registry.HotUnlisted)

	// A mention channel is collected in full while it is hot.
	must(registry.List(ctx, pool, nil, ch, registry.Input{Input: ch, Kind: registry.Mention}))
	_, err := pool.Exec(ctx, `UPDATE schedule SET due_at = now() + interval '7 days'`)
	must(err)
	set(registry.HotSet)
	is(t, pool, "hot", registry.Core, policy.A)
	for kind, within := range map[string]string{"rss": "1 minute", "tabs": "61 minutes", "channel": "7 hours", "posts": "61 minutes"} {
		if !soon(kind, within) {
			t.Errorf("the %s job waits longer than %s", kind, within)
		}
	}
	// A repeat changes nothing, the jobs' times included.
	_, err = pool.Exec(ctx, `UPDATE schedule SET due_at = now() + interval '7 days' WHERE kind = 'rss'`)
	must(err)
	set(registry.HotUnchanged)
	if soon("rss", "1 day") {
		t.Error("a repeat moved the feed check")
	}
	free(registry.HotReleased)
	is(t, pool, "released", registry.Mention, policy.M)
	if got, want := scheduled(t, pool), "channel playlists posts rss"; got != want {
		t.Errorf("jobs %q after the release; want a mention channel's, %q", got, want)
	}
	free(registry.HotUnchanged)

	// Set by hand or imported again while hot: kept for the release.
	set(registry.HotSet)
	must(registry.Set(ctx, pool, ch, registry.Core, policy.D))
	is(t, pool, "set by hand while hot", registry.Core, policy.A)
	free(registry.HotReleased)
	is(t, pool, "released to the tier set by hand", registry.Core, policy.D)
	set(registry.HotSet)
	must(registry.List(ctx, pool, nil, ch, registry.Input{Input: ch, Tier: policy.B}))
	is(t, pool, "imported again while hot", registry.Core, policy.A)

	// Unlisting ends it and frees its place; a repeat doesn't bring it back.
	must(registry.Unlist(ctx, pool, ch, ""))
	is(t, pool, "unlisted", registry.Core, policy.B)
	set(registry.HotUnlisted)
	free(registry.HotUnlisted)
	var n int
	must(pool.QueryRow(ctx, `SELECT count(*) FROM hot_channels`).Scan(&n))
	if n != 0 {
		t.Errorf("%d hot channels left", n)
	}
}

// A newly hot channel's young videos and posts don't wait out their old intervals.
func TestHotMovesCommentScansUp(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	if err := registry.List(ctx, pool, nil, ch, registry.Input{Input: ch, Tier: policy.C}); err != nil {
		t.Fatal(err)
	}
	for id, age := range map[string]string{"fakeHOTnew": "3 hours", "fakeHOTday3": "60 hours", "fakeHOTold": "5 days"} {
		if _, err := pool.Exec(ctx, `INSERT INTO videos (id, channel_id, kind, title, published_at) VALUES ($1, $2, 'video', 'x', now() - $3::text::interval)`,
			id, ch, age); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO schedule (kind, entity_id, channel_id, priority, due_at) VALUES ('comments', $1, $2, 2, now() + interval '2 days')`,
			id, ch); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := pool.Exec(ctx, `INSERT INTO posts (id, channel_id, published_at) VALUES ('UgkxFAKEHOTPOST', $1, now() - interval '5 hours')`, ch); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO schedule (kind, entity_id, channel_id, priority, due_at) VALUES ('post_comments', 'UgkxFAKEHOTPOST', $1, 3, now() + interval '2 days')`, ch); err != nil {
		t.Fatal(err)
	}
	if res, err := registry.Hot(ctx, pool, ch, 1); err != nil || res != registry.HotSet {
		t.Fatalf("%q (%v)", res, err)
	}
	for id, want := range map[string]struct {
		minutes float64
		prio    int
	}{"fakeHOTnew": {45, 1}, "fakeHOTday3": {180, 1}, "fakeHOTold": {2880, 2}, "UgkxFAKEHOTPOST": {45, 1}} {
		var minutes float64
		var prio int
		if err := pool.QueryRow(ctx, `SELECT EXTRACT(EPOCH FROM due_at - now())::float8 / 60, priority FROM schedule WHERE kind IN ('comments', 'post_comments') AND entity_id = $1`,
			id).Scan(&minutes, &prio); err != nil {
			t.Fatal(err)
		}
		if minutes < want.minutes-2 || minutes > want.minutes+1 || prio != want.prio {
			t.Errorf("%s: comments in %.0f minutes at P%d; want %.0f at P%d", id, minutes, prio, want.minutes, want.prio)
		}
	}
}
