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
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/proxypool"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/queue"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/writer"
)

// A one-word term's hashtag page is read beside the website's search, and
// its new channels become candidates found by hashtag (the owner, 20
// December: keyword and hashtag search).
func TestHashtagPages(t *testing.T) {
	const tagged = "UCfakeHASHTAG00000000001"
	yt := fakeyt.New()
	t.Cleanup(yt.Close)
	yt.ServeChannels([]fakeyt.FakeChannel{{ID: tagged, Handle: "@faketagged", Title: "Tagged", Subscribers: "1K subscribers"}}, 30, 20)
	yt.ServeSearch(map[string][]fakeyt.FakeSearchHit{"Fakebasra": nil, "Fake phrase here": nil}, 3)
	yt.ServeHashtags(map[string][]fakeyt.FakeSearchHit{
		"Fakebasra": {{VideoID: "fakeTAGv1", ChannelID: tagged, Title: "#Fakebasra today", Ago: "1 hour ago", Published: time.Now().Add(-time.Hour)}},
	})
	px := fakeyt.NewForwardProxy("a")
	t.Cleanup(px.Close)
	ps, _ := proxypool.ParseList([]string{px.ProxyLine()})
	pp := proxypool.New(ps, proxypool.Config{MinInterval: time.Millisecond, Jitter: 1e-12, DisableBrake: true}, 1)
	debug, _ := phase0.OpenStore(t.TempDir())
	pool := dbtest.New(t)
	ctx := context.Background()
	for _, label := range []string{"Fakebasra", "Fake phrase here"} {
		if _, err := kwstore.Add(ctx, pool, kwstore.New{Label: label, Kind: "place"}); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := discovery.SyncTerms(ctx, pool); err != nil {
		t.Fatal(err)
	}
	live := &kwstore.Live{}
	_, _ = live.Refresh(ctx, pool)
	r := &discovery.Runner{Pool: pool, Log: quiet,
		Fetch: &phase0.Collector{Client: innertube.New(innertube.Options{Pool: pp, BaseURL: yt.URL}), Store: debug, Now: time.Now, Log: quiet},
		Write: &writer.Writer{Pool: pool, KW: live}}
	for _, term := range []string{"fakebasra", "fake phrase here"} {
		if _, err := r.Handlers()[queue.KindSearch](ctx, queue.Job{Kind: queue.KindSearch, EntityID: term}); err != nil {
			t.Fatal(err)
		}
	}
	if n := count(t, pool, `SELECT count(*) FROM search_hits WHERE engine = 'hashtag' AND video_id = 'fakeTAGv1' AND channel_id = $1`, tagged); n != 1 {
		t.Error("the hashtag page's video is a hashtag hit")
	}
	if n := count(t, pool, `SELECT count(*) FROM candidates WHERE channel_id = $1 AND 'hashtag_search' = ANY(sources)`, tagged); n != 1 {
		t.Error("its channel is a candidate found by hashtag")
	}
	var hashtagRequests int
	for _, rec := range yt.Requests() {
		if rec.Endpoint == "navigation/resolve_url" {
			hashtagRequests++
		}
	}
	if hashtagRequests != 1 {
		t.Errorf("%d hashtag lookups, want one: a phrase has no hashtag page", hashtagRequests)
	}
}
