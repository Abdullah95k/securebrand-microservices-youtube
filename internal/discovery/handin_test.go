package discovery_test

import (
	"context"
	"testing"
	"time"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/db/dbtest"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/discovery"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/privacy"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/registry"
)

func TestTarget(t *testing.T) {
	for _, c := range []struct {
		name, id, native, handle, url string
		wantID, wantInput             string
	}{
		{"contract ID", "yt:account:UCfakeHANDIN000000000001", "", "", "", "UCfakeHANDIN000000000001", ""},
		{"native ID", "", "UCfakeHANDIN000000000002", "", "", "UCfakeHANDIN000000000002", ""},
		{"channel address", "", "", "", "https://www.youtube.com/channel/UCfakeHANDIN000000000003?si=x", "UCfakeHANDIN000000000003", ""},
		{"handle address", "", "", "", "https://m.youtube.com/@fakehandin/videos", "", "@fakehandin"},
		{"custom address", "", "", "", "https://youtube.com/c/FakeCustom", "", "https://www.youtube.com/c/FakeCustom"},
		{"handle without @", "", "", "fakehandle", "", "", "@fakehandle"},
		{"another site", "", "", "", "https://www.instagram.com/fake/", "", ""},
		{"nothing", "", "", "", "", "", ""},
	} {
		id, in := discovery.Target(c.id, c.native, c.handle, c.url)
		if id != c.wantID || in != c.wantInput {
			t.Errorf("%s: (%q, %q), want (%q, %q)", c.name, id, in, c.wantID, c.wantInput)
		}
	}
}

// A channel another collector found becomes a candidate with its check
// queued, once; listed and erased channels are left alone.
func TestHandIn(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	k, _ := privacy.NewKeyer([]byte("test-secret-0123456789abcdef-0123456789"))
	sup := privacy.NewSuppressor(k)
	const fresh, listed, erased = "UCfakeHANDIN000000000010", "UCfakeHANDIN000000000011", "UCfakeHANDIN000000000012"
	_ = registry.List(ctx, pool, nil, listed, registry.Input{Input: listed})
	_ = sup.Add(ctx, pool, privacy.Channel, erased, "erasure request", nil)
	h := discovery.HandOff{By: "igs", From: "ig", Source: "SOURCE_PROFILE_LINK"}
	count := func(sql string, args ...any) int {
		t.Helper()
		var n int
		if err := pool.QueryRow(ctx, sql, args...).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if isNew, err := discovery.HandIn(ctx, pool, sup, fresh, h, now); err != nil || !isNew {
		t.Fatalf("hand-in: new %v, err %v", isNew, err)
	}
	if isNew, err := discovery.HandIn(ctx, pool, sup, fresh, discovery.HandOff{By: "tks", From: "tt"}, now.Add(time.Hour)); err != nil || isNew {
		t.Fatalf("again: new %v, err %v", isNew, err)
	}
	if n := count(`SELECT count(*) FROM candidates WHERE channel_id = $1 AND hits = 2 AND sources = ARRAY['handoff']
		AND handoff_by = 'igs' AND handoff_from = 'ig' AND handoff_source = 'SOURCE_PROFILE_LINK'`, fresh); n != 1 {
		t.Error("the candidate keeps its first hand-off and counts the second")
	}
	if n := count(`SELECT count(*) FROM schedule WHERE kind = 'candidate' AND entity_id = $1`, fresh); n != 1 {
		t.Error("its check is queued once")
	}
	if n := count(`SELECT count(*) FROM event_outbox WHERE kind = 'candidate' AND entity_id = $1`, fresh); n < 1 {
		t.Error("a candidate event goes out")
	}
	for _, id := range []string{listed, erased} {
		if isNew, err := discovery.HandIn(ctx, pool, sup, id, h, now); err != nil || isNew {
			t.Errorf("%s: new %v, err %v", id, isNew, err)
		}
		if n := count(`SELECT count(*) FROM candidates WHERE channel_id = $1`, id); n != 0 {
			t.Errorf("%s: a listed or erased channel is not a candidate", id)
		}
	}
	// A handle is kept and queued to resolve, once.
	for i := 0; i < 2; i++ {
		if err := discovery.HandInInput(ctx, pool, "@fakehandin", h, now); err != nil {
			t.Fatal(err)
		}
	}
	if n := count(`SELECT count(*) FROM candidate_inputs WHERE input = '@fakehandin' AND found_by = 'igs'`) +
		count(`SELECT count(*) FROM schedule WHERE kind = 'handin' AND entity_id = '@fakehandin'`); n != 2 {
		t.Errorf("the handle and its resolve job, once each: %d rows", n)
	}
}
