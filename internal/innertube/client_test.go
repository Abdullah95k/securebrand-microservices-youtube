package innertube

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/fakeyt"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/jsonx"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/proxypool"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/usage"
)

func fastPool(t *testing.T, lines []string) *proxypool.Pool {
	t.Helper()
	ps, err := proxypool.ParseList(lines)
	if err != nil {
		t.Fatal(err)
	}
	return proxypool.New(ps, proxypool.Config{
		MinInterval:        time.Millisecond,
		Jitter:             1e-12,
		FailoverDelayMin:   time.Millisecond,
		FailoverDelayMax:   2 * time.Millisecond,
		TransientBackoff:   time.Millisecond,
		ProxyErrorCooldown: time.Hour,
		DisableBrake:       true,
	}, 1)
}

type rig struct {
	yt      *fakeyt.Server
	proxies []*fakeyt.ForwardProxy
	client  *Client
}

func newRig(t *testing.T, nProxies int) *rig {
	t.Helper()
	r := &rig{yt: fakeyt.New()}
	t.Cleanup(r.yt.Close)
	var lines []string
	for i := 0; i < nProxies; i++ {
		fp := fakeyt.NewForwardProxy(string(rune('a' + i)))
		t.Cleanup(fp.Close)
		r.proxies = append(r.proxies, fp)
		lines = append(lines, fp.ProxyLine())
	}
	r.client = New(Options{Pool: fastPool(t, lines), BaseURL: r.yt.URL})
	r.yt.Handle("browse", func(body map[string]any) (int, any) {
		return 200, map[string]any{"contents": map[string]any{"echo": body["browseId"]}}
	})
	return r
}

func (r *rig) endpointRequests(ep string) []fakeyt.Recorded {
	var out []fakeyt.Recorded
	for _, q := range r.yt.Requests() {
		if q.Endpoint == ep {
			out = append(out, q)
		}
	}
	return out
}

func TestCallSendsWebClientContext(t *testing.T) {
	r := newRig(t, 1)
	resp, err := r.client.Call(context.Background(), Browse, map[string]any{"browseId": "UCfakeAAAAAAAAAAAAAAAAAA"})
	if err != nil {
		t.Fatal(err)
	}
	if jsonx.String(resp.Data, "contents", "echo") != "UCfakeAAAAAAAAAAAAAAAAAA" {
		t.Errorf("unexpected response %v", resp.Data)
	}
	if r.client.ClientVersion() != fakeyt.DefaultClientVersion {
		t.Errorf("client version = %q, want the one from the homepage", r.client.ClientVersion())
	}
	reqs := r.endpointRequests("browse")
	if len(reqs) != 1 {
		t.Fatalf("browse requests = %d", len(reqs))
	}
	q := reqs[0]
	if jsonx.String(q.Body, "context", "client", "clientName") != "WEB" ||
		jsonx.String(q.Body, "context", "client", "clientVersion") != fakeyt.DefaultClientVersion ||
		jsonx.String(q.Body, "context", "client", "hl") != "ar" ||
		jsonx.String(q.Body, "context", "client", "gl") != "IQ" {
		t.Errorf("client context = %v", q.Body["context"])
	}
	if q.Header.Get("X-Goog-Visitor-Id") != fakeyt.DefaultVisitorData {
		t.Errorf("visitor id header = %q; want the anonymous ID this IP got", q.Header.Get("X-Goog-Visitor-Id"))
	}
	if q.Header.Get("Authorization") != "" || strings.Contains(q.Header.Get("Cookie"), "SID=") {
		t.Error("no account credentials may ever be sent")
	}
	if q.Via != "a" {
		t.Errorf("request did not go through the proxy (via %q)", q.Via)
	}
	if resp.WireBytes <= 0 || resp.WireBytes >= int64(len(resp.Body))+64 {
		t.Errorf("wire bytes %d vs body %d: compressed size should be measured", resp.WireBytes, len(resp.Body))
	}
}

// Fix 4: every request's bytes are counted on the proxy that carried it.
func TestProxyCountsBytes(t *testing.T) {
	r := newRig(t, 1)
	px := r.client.opt.Pool.Stats().Proxies
	if len(px) != 1 || px[0].Bytes != 0 {
		t.Fatalf("before: %+v", px)
	}
	for i := 0; i < 3; i++ {
		if _, err := r.client.Call(context.Background(), Browse, map[string]any{"browseId": "UCfakeAAAAAAAAAAAAAAAAAA"}); err != nil {
			t.Fatal(err)
		}
	}
	after := r.client.opt.Pool.Stats().Proxies[0].Bytes
	// Each call sends a JSON body of a few hundred bytes and gets a small
	// JSON answer back.
	if after < 3*100 {
		t.Errorf("bytes after 3 calls = %d; want the request and response bytes counted", after)
	}
}

// The job's meter (REQ-010 fix 5) counts every attempt, a failover
// included, the same bytes the proxy counts, and the block signal.
func TestJobMeterCountsRequestsBytesAndBlocks(t *testing.T) {
	r := newRig(t, 2)
	if _, err := r.client.DetectClientVersion(context.Background()); err != nil {
		t.Fatal(err)
	}
	var before int64
	for _, px := range r.client.opt.Pool.Stats().Proxies {
		before += px.Bytes
	}
	r.yt.BlockNext("browse", 1, fakeyt.Block429)
	sent := len(r.yt.Requests())
	ctx, m := usage.With(context.Background())
	if _, err := r.client.Call(ctx, Browse, map[string]any{"browseId": "UCfakeCCCCCCCCCCCCCCCCCC"}); err != nil {
		t.Fatal(err)
	}
	var after int64
	for _, px := range r.client.opt.Pool.Stats().Proxies {
		after += px.Bytes
	}
	got := m.Totals()
	// The blocked request, the retry on the other IP, and whatever that IP
	// needed first (its visitor ID): every request YouTube received.
	if want := int64(len(r.yt.Requests()) - sent); got.Requests != want || want < 2 || got.Blocks != 1 {
		t.Errorf("meter = %+v; want %d requests (one blocked, then another IP) and 1 block", got, want)
	}
	if got.Bytes == 0 || got.Bytes != after-before {
		t.Errorf("meter bytes = %d; want the proxies' count for this call, %d", got.Bytes, after-before)
	}
	// Outside a job there is no meter, and nothing breaks.
	if _, err := r.client.Call(context.Background(), Browse, map[string]any{"browseId": "UCfakeCCCCCCCCCCCCCCCCCC"}); err != nil {
		t.Fatal(err)
	}
}

func TestBlockFailsOverToAnotherProxy(t *testing.T) {
	for _, kind := range []fakeyt.Block{fakeyt.Block429, fakeyt.Block403, fakeyt.BlockSorryRedirect, fakeyt.BlockCaptchaPage} {
		r := newRig(t, 2)
		if _, err := r.client.DetectClientVersion(context.Background()); err != nil {
			t.Fatal(err)
		}
		r.yt.BlockNext("browse", 1, kind)
		resp, err := r.client.Call(context.Background(), Browse, map[string]any{"browseId": "UCfakeBBBBBBBBBBBBBBBBBB"})
		if err != nil {
			t.Fatalf("block %d: %v", kind, err)
		}
		if len(resp.Attempt.BlockedOn) != 1 || resp.Attempt.BlockedOn[0] == resp.Proxy {
			t.Errorf("block %d: want one block then success on another IP, got %+v (final %s)", kind, resp.Attempt, resp.Proxy)
		}
		reqs := r.endpointRequests("browse")
		if len(reqs) != 2 || reqs[0].Via == reqs[1].Via {
			t.Errorf("block %d: the retry must use a different proxy", kind)
		}
	}
}

func TestPlayerBotCheckIsBlockButAgeGateIsNot(t *testing.T) {
	r := newRig(t, 2)
	r.yt.Handle("player", func(map[string]any) (int, any) {
		return 200, map[string]any{"playabilityStatus": map[string]any{"status": "OK"}, "videoDetails": map[string]any{"videoId": "fakevid0001"}}
	})
	r.yt.BlockNext("player", 1, fakeyt.BlockPlayerBotCheck)
	resp, err := r.client.Call(context.Background(), Player, map[string]any{"videoId": "fakevid0001"})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.Attempt.BlockedOn) != 1 {
		t.Errorf("player bot check should count as a block: %+v", resp.Attempt)
	}

	age := map[string]any{"playabilityStatus": map[string]any{"status": "LOGIN_REQUIRED", "reason": "Sign in to confirm your age", "desktopLegacyAgeGateReason": 1}}
	if PlayerSignal(age) != SignalOK {
		t.Error("an age gate is not a block")
	}
}

func TestBlockedEverywhereParks(t *testing.T) {
	r := newRig(t, 2)
	if _, err := r.client.DetectClientVersion(context.Background()); err != nil {
		t.Fatal(err)
	}
	r.yt.BlockNext("browse", 10, fakeyt.Block429)
	_, err := r.client.Call(context.Background(), Browse, map[string]any{"browseId": "UCfakeCCCCCCCCCCCCCCCCCC"})
	if !errors.Is(err, proxypool.ErrParked) {
		t.Fatalf("err = %v, want ErrParked", err)
	}
}

// A picture that every address is refused says so, with the status; no
// address rests for it, and page requests go on.
func TestPictureRefusedEverywhere(t *testing.T) {
	r := newRig(t, 4)
	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusForbidden) }))
	defer cdn.Close()
	r.client.opt.CDNBase = cdn.URL
	_, err := r.client.Image(context.Background(), cdn.URL+"/fakepicture=s176")
	if !errors.Is(err, proxypool.ErrPictureRefused) || !errors.Is(err, proxypool.ErrParked) || !strings.Contains(err.Error(), "HTTP 403") {
		t.Fatalf("err = %v, want ErrPictureRefused with the status", err)
	}
	st := r.client.opt.Pool.Stats()
	for _, p := range st.Proxies {
		if len(p.CoolUntil) > 0 {
			t.Errorf("%s rests for a picture that every address was refused", p.ID)
		}
	}
	if st.PicturesRefused != 1 {
		t.Errorf("pictures refused: %d, want 1", st.PicturesRefused)
	}
}

func TestConsentMovesToAnotherProxy(t *testing.T) {
	r := newRig(t, 2)
	if _, err := r.client.DetectClientVersion(context.Background()); err != nil {
		t.Fatal(err)
	}
	r.yt.BlockNext("browse", 1, fakeyt.ConsentRedirect)
	resp, err := r.client.Call(context.Background(), Browse, map[string]any{"browseId": "UCfakeDDDDDDDDDDDDDDDDDD"})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Attempt.ProxyFailures != 1 || len(resp.Attempt.BlockedOn) != 0 {
		t.Errorf("consent page should be a proxy failure, not a block: %+v", resp.Attempt)
	}
}

func TestServerErrorRetries(t *testing.T) {
	r := newRig(t, 1)
	if _, err := r.client.DetectClientVersion(context.Background()); err != nil {
		t.Fatal(err)
	}
	r.yt.BlockNext("browse", 2, fakeyt.ServerError)
	resp, err := r.client.Call(context.Background(), Browse, map[string]any{"browseId": "UCfakeEEEEEEEEEEEEEEEEEE"})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Attempt.Transient != 2 {
		t.Errorf("transient = %d, want 2", resp.Attempt.Transient)
	}
}

func TestNotFound(t *testing.T) {
	r := newRig(t, 1)
	resp, err := r.client.Call(context.Background(), Next, map[string]any{"videoId": "fakevid0404"})
	if !errors.Is(err, ErrNotFound) || resp == nil || resp.Status != http.StatusNotFound {
		t.Fatalf("err = %v resp = %+v; want ErrNotFound with the response", err, resp)
	}
}

// An unexpected redirect is not followed; the error says where it pointed,
// so a failed channel lookup can be diagnosed from the log.
func TestUnexpectedRedirectSaysWhere(t *testing.T) {
	r := newRig(t, 1)
	r.yt.SetRedirect("/@moved", "https://www.youtube.com/@elsewhere?x=1")
	_, err := r.client.Get(context.Background(), proxypool.ClassWatch, "/@moved", nil)
	var re *RedirectError
	if !errors.As(err, &re) || re.Location.Path != "/@elsewhere" || !strings.Contains(err.Error(), "HTTP 302 redirect to www.youtube.com/@elsewhere") {
		t.Fatalf("err = %v; want a RedirectError naming the target", err)
	}
}

func TestFallbackVersionWhenHomepageUnreadable(t *testing.T) {
	// Two proxies: the one blocked on the homepage rests, the other serves.
	r := newRig(t, 2)
	r.yt.BlockNext("home", 10, fakeyt.Block429)
	if _, err := r.client.Call(context.Background(), Browse, map[string]any{"browseId": "UCfakeFFFFFFFFFFFFFFFFFF"}); err != nil {
		t.Fatal(err)
	}
	if r.client.ClientVersion() != FallbackClientVersion {
		t.Errorf("version = %q, want fallback", r.client.ClientVersion())
	}
}

func TestClassify(t *testing.T) {
	loc := func(l string) http.Header { h := http.Header{}; h.Set("Location", l); return h }
	tests := []struct {
		status int
		header http.Header
		body   string
		want   Signal
	}{
		{200, nil, `{"ok":true}`, SignalOK},
		{304, nil, "", SignalOK},
		{429, nil, "", SignalBlocked},
		{403, nil, "", SignalBlocked},
		{302, loc("https://www.google.com/sorry/index?continue=x"), "", SignalBlocked},
		{303, loc("https://consent.youtube.com/m"), "", SignalConsent},
		{302, loc("https://example.com/elsewhere"), "", SignalBadRequest},
		{404, nil, "", SignalNotFound},
		{503, nil, "", SignalServerError},
		{400, nil, "", SignalBadRequest},
		{200, nil, "<html>Our systems have detected unusual traffic</html>", SignalBlocked},
		{200, nil, "<html>normal page</html>", SignalOK},
	}
	for _, tc := range tests {
		if got := Classify(tc.status, tc.header, []byte(tc.body)); got != tc.want {
			t.Errorf("Classify(%d, %v, %q) = %v, want %v", tc.status, tc.header, tc.body, got, tc.want)
		}
	}
}
