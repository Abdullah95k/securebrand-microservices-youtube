package discovery_test

import (
	"context"
	"testing"
	"time"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/db/dbtest"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/discovery"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/fakeyt"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/innertube"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/kwstore"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/phase0"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/policy"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/proxypool"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/queue"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/registry"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/writer"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/ytapi"
)

// What is trending in Iraq feeds the candidate check: the website's trending
// page, and the API's most-popular chart for IQ (stored as API hits, so the
// API's 30-day rule applies). Without the website's page the chart still
// runs (the owner, 20 December). A listed channel's upload comes from the
// website only, never from the API (the owner, D-171, 29 December).
func TestTrendingInIraq(t *testing.T) {
	const onWeb, onAPI, listed = "UCfakeTRENDWEB0000000001", "UCfakeTRENDAPI0000000001", "UCfakeTRENDLIST000000001"
	for _, tc := range []struct {
		name    string
		web     []fakeyt.FakeSearchHit
		wantWeb int
	}{
		{"page and chart", []fakeyt.FakeSearchHit{{VideoID: "fakeTRv1", ChannelID: onWeb, Title: "trending", Ago: "3 hours ago"},
			{VideoID: "fakeTRw2", ChannelID: listed, Title: "trending", Ago: "3 hours ago"}}, 1},
		{"chart only (the page retired)", nil, 0},
	} {
		yt := fakeyt.New()
		yt.ServeChannels(nil, 30, 20)
		yt.ServeTrending(tc.web, map[string][]fakeyt.FakeSearchHit{
			"IQ": {{VideoID: "fakeTRa1", ChannelID: onAPI, Title: "popular", Published: time.Now().Add(-2 * time.Hour)},
				{VideoID: "fakeTRa2", ChannelID: listed, Title: "popular", Published: time.Now().Add(-2 * time.Hour)}},
		})
		px := fakeyt.NewForwardProxy("a")
		ps, _ := proxypool.ParseList([]string{px.ProxyLine()})
		pp := proxypool.New(ps, proxypool.Config{MinInterval: time.Millisecond, Jitter: 1e-12, DisableBrake: true}, 1)
		debug, _ := phase0.OpenStore(t.TempDir())
		pool := dbtest.New(t)
		ctx := context.Background()
		live := &kwstore.Live{}
		_, _ = live.Refresh(ctx, pool)
		ledger, _ := ytapi.NewLedger("", 1<<30)
		r := &discovery.Runner{Pool: pool, Log: quiet,
			Fetch: &phase0.Collector{Client: innertube.New(innertube.Options{Pool: pp, BaseURL: yt.URL}), Store: debug, Now: time.Now, Log: quiet},
			API:   ytapi.New("fake-key", yt.URL+"/youtube/v3", ledger),
			Write: &writer.Writer{Pool: pool, KW: live}}
		if err := registry.List(ctx, pool, nil, listed, registry.Input{Input: listed, Tier: policy.B}); err != nil {
			t.Fatal(err)
		}
		if _, _, err := discovery.SyncTerms(ctx, pool); err != nil {
			t.Fatal(err)
		}
		if n := count(t, pool, `SELECT count(*) FROM schedule WHERE kind = 'trending' AND entity_id = 'IQ'`); n != 1 {
			t.Fatalf("%s: the trending job is kept by the terms' sync", tc.name)
		}
		next, err := r.Handlers()[queue.KindTrending](ctx, queue.Job{Kind: queue.KindTrending, EntityID: "IQ"})
		if err != nil {
			t.Fatal(err)
		}
		if d := time.Until(next); d < 50*time.Minute || d > 70*time.Minute {
			t.Errorf("%s: next run in %v, want an hour", tc.name, d)
		}
		if n := count(t, pool, `SELECT count(*) FROM search_hits WHERE engine = 'trending' AND channel_id = $1 AND keyword_id IS NULL`, onWeb); n != tc.wantWeb {
			t.Errorf("%s: %d website trending hits, want %d", tc.name, n, tc.wantWeb)
		}
		if n := count(t, pool, `SELECT count(*) FROM candidates WHERE channel_id = $1 AND sources = ARRAY['trending']`, onWeb); n != tc.wantWeb {
			t.Errorf("%s: website trending candidates %d, want %d", tc.name, n, tc.wantWeb)
		}
		if n := count(t, pool, `SELECT count(*) FROM search_hits WHERE engine = 'api' AND channel_id = $1`, onAPI) +
			count(t, pool, `SELECT count(*) FROM candidates WHERE channel_id = $1 AND sources = ARRAY['api_search']`, onAPI); n != 2 {
			t.Errorf("%s: the chart's channel is an API hit and a candidate", tc.name)
		}
		if n := count(t, pool, `SELECT count(*) FROM videos WHERE id = 'fakeTRw2' AND source = 'trending'`) +
			count(t, pool, `SELECT count(*) FROM schedule WHERE kind = 'video' AND entity_id = 'fakeTRw2' AND priority = 1`); n != 2*tc.wantWeb {
			t.Errorf("%s: the listed channel's upload on the website's page must be stored and queued", tc.name)
		}
		if n := count(t, pool, `SELECT count(*) FROM videos WHERE id = 'fakeTRa2'`) + count(t, pool, `SELECT count(*) FROM schedule WHERE entity_id = 'fakeTRa2'`); n != 0 {
			t.Errorf("%s: the chart must bring in no video of a listed channel", tc.name)
		}
		// A second run adds no duplicate hits.
		if _, err := r.Handlers()[queue.KindTrending](ctx, queue.Job{Kind: queue.KindTrending, EntityID: "IQ"}); err != nil {
			t.Fatal(err)
		}
		if n := count(t, pool, `SELECT count(*) FROM search_hits`); n != 2+2*tc.wantWeb {
			t.Errorf("%s: %d hits after a second run, want no duplicates", tc.name, n)
		}
		px.Close()
		yt.Close()
	}
}
