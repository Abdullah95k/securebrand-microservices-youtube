package discovery_test

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/fakeyt"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/innertube"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/proxypool"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/queue"
)

// breakable puts a server before the fake YouTube that spoils the answers
// to requests holding *part: "{}" with the status *status.
func breakable(t *testing.T, chs []fakeyt.FakeChannel) (cl *innertube.Client, part *string, status *int) {
	t.Helper()
	yt := fakeyt.New()
	t.Cleanup(yt.Close)
	yt.ServeChannels(chs, 30, 20)
	part, status = new(string), new(int)
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		body, _ := io.ReadAll(q.Body)
		if *part != "" && bytes.Contains(body, []byte(*part)) {
			w.WriteHeader(*status)
			_, _ = io.WriteString(w, "{}")
			return
		}
		res, err := http.Post(yt.URL+q.URL.String(), "application/json", bytes.NewReader(body))
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		defer res.Body.Close()
		w.WriteHeader(res.StatusCode)
		_, _ = io.Copy(w, res.Body)
	}))
	t.Cleanup(front.Close)
	px := fakeyt.NewForwardProxy("b")
	t.Cleanup(px.Close)
	ps, _ := proxypool.ParseList([]string{px.ProxyLine()})
	pp := proxypool.New(ps, proxypool.Config{MinInterval: time.Millisecond, Jitter: 1e-12, DisableBrake: true}, 1)
	return innertube.New(innertube.Options{Pool: pp, BaseURL: front.URL}), part, status
}

// A check that couldn't read the About panel or the Videos tab never turns
// a channel down: it fails, and leaves the candidate as it was. What it
// could read may still accept the channel, which is then checked again soon.
func TestCheckUnreadNeverRejects(t *testing.T) {
	pool, r := rig(t)
	ctx := context.Background()
	r.Ranked = true
	var part *string
	var status *int
	r.Fetch.Client, part, status = breakable(t, []fakeyt.FakeChannel{
		{ID: chCore, Handle: "@fakecore", Title: "Daily", Country: "Iraq", Subscribers: "250K subscribers", Videos: videos("fakeDc", "x", "y")},
		{ID: chMent, Handle: "@fakemention", Title: "World", Subscribers: "2M subscribers", Videos: videos("fakeDm", "travel to Basra", "cars")},
		{ID: chNone, Handle: "@fakenone", Title: "Kitchen", Subscribers: "10K subscribers", Videos: videos("fakeDn", "pasta", "bread")},
	})
	const about, tab = "ABOUT_", `"params"`
	for _, id := range []string{chCore, chMent, chNone} {
		do(t, pool, `INSERT INTO candidates (channel_id, sources) VALUES ($1, '{web_search}')`, id)
	}
	check := func(id, broken string, code int) (time.Duration, error) {
		t.Helper()
		*part, *status = broken, code
		next, err := r.Handlers()[queue.KindCandidate](ctx, queue.Job{Kind: queue.KindCandidate, EntityID: id})
		return time.Until(next), err
	}
	days := func(d time.Duration) int { return int(d.Hours()/24 + 0.5) }

	for _, c := range []struct {
		id, part string
		status   int
		says     string
	}{
		{chCore, about, 200, "About panel"}, // an answer without the panel
		{chCore, about, 404, "About panel"}, // no answer
		{chMent, tab, 404, "Videos tab"},
		{chNone, about, 200, "About panel"},
	} {
		if _, err := check(c.id, c.part, c.status); err == nil || !strings.Contains(err.Error(), c.says) {
			t.Errorf("%s with %s broken (%d): err %v; want one about the %s", c.id, c.part, c.status, err, c.says)
		}
	}
	if n := count(t, pool, `SELECT count(*) FROM candidates WHERE status = 'new' AND checked_at IS NULL AND decision IS NULL
		AND relevance_score IS NULL`); n != 3 {
		t.Errorf("%d of 3 channels were left as they were", n)
	}

	// Its titles accept it without the About panel; the country may still
	// change its place, so it is checked again after a day, not 30.
	if d, err := check(chMent, about, 200); err != nil || days(d) != 1 {
		t.Errorf("accepted without the About panel: next in %v, err %v; want a day", d, err)
	}
	if n := count(t, pool, `SELECT count(*) FROM candidates WHERE channel_id = $1 AND status = 'checked' AND follow_score > 0`, chMent); n != 1 {
		t.Error("titles that match no longer accept a channel whose About panel can't be read")
	}

	// Everything read: decided as before.
	for id, want := range map[string]struct {
		status string
		days   int
	}{chCore: {"checked", 30}, chMent: {"checked", 30}, chNone: {"no_match", 90}} {
		d, err := check(id, "", 0)
		if err != nil || days(d) != want.days {
			t.Errorf("%s read in full: next in %v, err %v; want %d days", id, d, err, want.days)
		}
		if n := count(t, pool, `SELECT count(*) FROM candidates WHERE channel_id = $1 AND status = $2 AND relevance_score IS NOT NULL`, id, want.status); n != 1 {
			t.Errorf("%s read in full is not %s", id, want.status)
		}
	}

	// A repeat that can't read the About panel keeps the place it has.
	if _, err := check(chCore, about, 200); err == nil {
		t.Error("a repeat without the About panel turned an Iraqi channel down")
	}
	if n := count(t, pool, `SELECT count(*) FROM candidates WHERE channel_id = $1 AND status = 'checked' AND 'region-IQ' = ANY(relevance_rules)
		AND decision = 'core: country is Iraq'`, chCore); n != 1 {
		t.Error("a repeat without the About panel changed what the check before had found")
	}
}
