package discovery_test

import (
	"context"
	"fmt"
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

// A listed channel's video that a search, a hashtag page or the trending
// page finds is stored, and goes out, with a date as precise as the text
// shown and with that text: "1 year ago" can be a year off (found by the
// portal, 26 December: such dates were all called precise to the day). The
// API's date isn't sent, and any date on the website replaces it, one known
// only to the day too.
func TestFoundVideosKeepTheirDatesPrecision(t *testing.T) {
	yt := fakeyt.New()
	t.Cleanup(yt.Close)
	yt.ServeChannels(nil, 30, 20)
	hit := func(id, ago string) fakeyt.FakeSearchHit {
		return fakeyt.FakeSearchHit{VideoID: id, ChannelID: listed, Title: "x", Ago: ago, Published: time.Now().Add(-50 * time.Hour)}
	}
	yt.ServeSearch(map[string][]fakeyt.FakeSearchHit{"Fakebasra": {hit("fakeDTa", "5 hours ago"), hit("fakeDTb", "3 weeks ago"),
		hit("fakeDTc", "قبل سنة واحدة"), hit("fakeDTd", "")}}, 10)
	yt.ServeHashtags(map[string][]fakeyt.FakeSearchHit{"Fakebasra": {hit("fakeDTe", "4 months ago")}})
	yt.ServeTrending([]fakeyt.FakeSearchHit{hit("fakeDTf", "2 days ago")}, map[string][]fakeyt.FakeSearchHit{"IQ": {hit("fakeDTg", "")}})
	px := fakeyt.NewForwardProxy("a")
	t.Cleanup(px.Close)
	ps, _ := proxypool.ParseList([]string{px.ProxyLine()})
	pp := proxypool.New(ps, proxypool.Config{MinInterval: time.Millisecond, Jitter: 1e-12, DisableBrake: true}, 1)
	debug, _ := phase0.OpenStore(t.TempDir())
	pool := dbtest.New(t)
	ctx := context.Background()
	if err := registry.List(ctx, pool, nil, listed, registry.Input{Input: listed, Tier: policy.B}); err != nil {
		t.Fatal(err)
	}
	if _, err := kwstore.Add(ctx, pool, kwstore.New{Label: "Fakebasra", Kind: "place"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := discovery.SyncTerms(ctx, pool); err != nil {
		t.Fatal(err)
	}
	live := &kwstore.Live{}
	_, _ = live.Refresh(ctx, pool)
	ledger, _ := ytapi.NewLedger("", 1<<30)
	r := &discovery.Runner{Pool: pool, Log: quiet,
		Fetch: &phase0.Collector{Client: innertube.New(innertube.Options{Pool: pp, BaseURL: yt.URL}), Store: debug, Now: time.Now, Log: quiet},
		Write: &writer.Writer{Pool: pool, KW: live}}
	if _, err := r.Handlers()[queue.KindSearch](ctx, queue.Job{Kind: queue.KindSearch, EntityID: "fakebasra"}); err != nil {
		t.Fatal(err)
	}
	r.API = ytapi.New("fake-key", yt.URL+"/youtube/v3", ledger)
	if _, err := r.Handlers()[queue.KindTrending](ctx, queue.Job{Kind: queue.KindTrending, EntityID: "IQ"}); err != nil {
		t.Fatal(err)
	}
	const day = 86400
	for _, tc := range []struct {
		id, source, text string
		precision        int // 0: no date
		sent             int
	}{
		{"fakeDTa", "web_search", "5 hours ago", 3600, 1}, {"fakeDTb", "web_search", "3 weeks ago", 7 * day, 1},
		{"fakeDTc", "web_search", "قبل سنة واحدة", 365 * day, 1}, {"fakeDTd", "web_search", "", 0, 1},
		{"fakeDTe", "hashtag_search", "4 months ago", 30 * day, 1}, {"fakeDTf", "trending", "2 days ago", day, 1},
		{"fakeDTg", "api_search", "", 2 * day, 0},
	} {
		var got string
		if err := pool.QueryRow(ctx, `SELECT concat_ws('|', source, COALESCE(published_text, ''), COALESCE(published_precision_s, 0), (published_at IS NOT NULL)::text)
			FROM videos WHERE id = $1`, tc.id).Scan(&got); err != nil {
			t.Fatalf("%s: %v", tc.id, err)
		}
		if want := fmt.Sprintf("%s|%s|%d|%t", tc.source, tc.text, tc.precision, tc.precision > 0); got != want {
			t.Errorf("%s: stored %q, want %q", tc.id, got, want)
		}
		if n := count(t, pool, `SELECT count(*) FROM event_outbox WHERE kind = 'video' AND entity_id = $1
			AND COALESCE((payload->>'published_precision_s')::int, 0) = $2 AND COALESCE(payload->>'published_text', '') = $3`,
			tc.id, tc.precision, tc.text); n != tc.sent {
			t.Errorf("%s: %d events with its date, want %d", tc.id, n, tc.sent)
		}
	}
}
