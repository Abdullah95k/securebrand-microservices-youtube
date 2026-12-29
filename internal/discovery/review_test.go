package discovery_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/apiunits"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/discovery"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/queue"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/ytapi"
)

// fakeReviewAPI answers channels.list and playlistItems.list. A channel in
// noList has no list of uploads; fail refuses every call of that method.
type fakeReviewAPI struct {
	channels map[string]map[string]any
	uploads  map[string][]string // titles, newest first, a day apart from now
	noList   map[string]bool
	fail     string
	status   int
	reason   string
	calls    map[string]int
}

func (f *fakeReviewAPI) start(t *testing.T, r *discovery.Runner, perDay int) {
	t.Helper()
	f.calls = map[string]int{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		method := strings.TrimPrefix(q.URL.Path, "/")
		f.calls[method]++
		refuse := func(status int, reason string) {
			w.WriteHeader(status)
			fmt.Fprintf(w, `{"error":{"errors":[{"reason":%q}]}}`, reason)
		}
		if f.fail == method {
			refuse(f.status, f.reason)
			return
		}
		items := []any{}
		switch method {
		case "channels":
			for id := range strings.SplitSeq(q.URL.Query().Get("id"), ",") {
				if it, ok := f.channels[id]; ok {
					it["id"] = id
					it["contentDetails"] = map[string]any{"relatedPlaylists": map[string]any{"uploads": "UU" + id[2:]}}
					items = append(items, it)
				}
			}
		case "playlistItems":
			id := "UC" + q.URL.Query().Get("playlistId")[2:]
			if f.noList[id] {
				refuse(404, "playlistNotFound")
				return
			}
			for i, title := range f.uploads[id] {
				items = append(items, map[string]any{"snippet": map[string]any{"title": title},
					"contentDetails": map[string]any{"videoPublishedAt": time.Now().Add(-time.Duration(i+1) * 24 * time.Hour).UTC().Format(time.RFC3339)}})
			}
		default:
			t.Errorf("a review asked for %s", method)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"items": items})
	}))
	t.Cleanup(srv.Close)
	ledger, _ := ytapi.NewLedger("", 1<<30)
	r.API = ytapi.New("fake-key", srv.URL, ledger)
	r.CompareReviews = true
	r.Units = apiunits.Budget{Pool: r.Pool, PerDay: perDay}
}

func review(t *testing.T, r *discovery.Runner) time.Time {
	t.Helper()
	next, err := r.Handlers()[queue.KindReview](context.Background(), queue.Job{Kind: queue.KindReview, EntityID: discovery.ReviewEntity})
	if err != nil {
		t.Fatal(err)
	}
	return next
}

// From the same page and uploads a review comes to the check's outcome, and
// nothing but its own row follows from it.
func TestReviewAgreesWithTheCheck(t *testing.T) {
	pool, r := rig(t)
	ctx := context.Background()
	r.Ranked = true
	const (
		gone   = "UCfakeREVIEWgone00000001"
		owners = "UCfakeREVIEWowner0000001"
		old    = "UCfakeREVIEWold000000001"
		unread = "UCfakeREVIEWunread000001"
		waits  = "UCfakeREVIEWwaits0000001"
	)
	for _, id := range []string{chCore, chMent, chNone} {
		do(t, pool, `INSERT INTO candidates (channel_id, sources) VALUES ($1, '{web_search}')`, id)
		if _, err := r.Handlers()[queue.KindCandidate](ctx, queue.Job{Kind: queue.KindCandidate, EntityID: id}); err != nil {
			t.Fatal(err)
		}
	}
	do(t, pool, `INSERT INTO candidates (channel_id, sources, status, checked_at, list_kind, decision) VALUES
		($1, '{web_search}', 'no_match', now(), NULL, 'channel not found'), ($2, '{import}', 'checked', now(), 'core', 'core: on the owner''s list'),
		($3, '{web_search}', 'no_match', now() - interval '8 days', NULL, 'x'), ($4, '{web_search}', 'no_match', now(), NULL, 'x'),
		($5, '{web_search}', 'new', NULL, NULL, NULL)`, gone, owners, old, unread, waits)
	// The API's own search titles don't count, as in the check.
	do(t, pool, `INSERT INTO search_hits (engine, video_id, channel_id, title) VALUES ('api', 'fakeREVhit1', $1, 'travel to Basra')`, chNone)
	api := &fakeReviewAPI{channels: map[string]map[string]any{
		chCore: apiChannel("Daily", "IQ", "250000", "2"),
		chMent: apiChannel("World", "", "2000000", "5"),
		chNone: apiChannel("Kitchen", "", "10000", "2"),
		unread: apiChannel("example", "IQ", "1000", "9"),
	}, uploads: map[string][]string{
		chCore: {"x", "y"}, chMent: {"football", "music", "travel to Basra", "cars", "phones"}, chNone: {"pasta", "bread"},
	}, noList: map[string]bool{unread: true}}
	api.start(t, r, 100)
	var before string
	state := `SELECT md5(string_agg(c::text, '|' ORDER BY channel_id)) || (SELECT count(*) FROM event_outbox) || (SELECT count(*) FROM videos)
		|| (SELECT count(*) FROM schedule) || (SELECT count(*) FROM channels) FROM candidates c`
	if err := pool.QueryRow(ctx, state).Scan(&before); err != nil {
		t.Fatal(err)
	}

	now := time.Now()
	if next := review(t, r); next.Sub(now) < 50*time.Second || next.Sub(now) > 70*time.Second {
		t.Errorf("the next run comes in %v; want a minute", next.Sub(now))
	}
	// 5 of the 7: one call for the pages, one for each channel with uploads.
	if api.calls["channels"] != 1 || api.calls["playlistItems"] != 4 {
		t.Errorf("calls %v; want 1 and 4", api.calls)
	}
	if used := count(t, pool, `SELECT used FROM api_units`); used != 5 {
		t.Errorf("%d units counted; want 5", used)
	}
	if n := count(t, pool, `SELECT count(*) FROM api_reviews`); n != 5 {
		t.Errorf("%d reviews; want 5: not the owner's, not an old check, not one without a check", n)
	}
	if n := count(t, pool, `SELECT count(*) FROM api_reviews a JOIN candidates c USING (channel_id) WHERE c.status = 'checked'
		AND a.kind = c.follow_kind AND a.tier = c.follow_tier AND a.kind || ': ' || a.decision = c.decision
		AND abs(a.channel_score - c.channel_score) < 0.001 AND abs(a.follow_score - c.follow_score) < 0.001
		AND abs(a.relevance_score - c.relevance_score) < 0.001 AND a.uploads = CASE channel_id WHEN $1 THEN 2 ELSE 5 END`, chCore); n != 2 {
		t.Errorf("%d of the 2 accepted channels have the check's outcome", n)
	}
	if n := count(t, pool, `SELECT count(*) FROM api_reviews a JOIN candidates c USING (channel_id) WHERE channel_id = $1
		AND a.kind IS NULL AND a.tier IS NULL AND c.status = 'no_match' AND a.relevance_score = c.relevance_score`, chNone); n != 1 {
		t.Error("a channel the check turns down isn't accepted by the review")
	}
	if n := count(t, pool, `SELECT count(*) FROM api_reviews WHERE channel_id = $1 AND decision = 'channel not found' AND kind IS NULL AND uploads IS NULL`, gone); n != 1 {
		t.Error("a channel the API doesn't have is noted as not found")
	}
	if n := count(t, pool, `SELECT count(*) FROM api_reviews WHERE channel_id = $1 AND kind = 'core' AND uploads IS NULL`, unread); n != 1 {
		t.Error("a channel without a readable list of uploads is judged by its page, and marked")
	}
	var after string
	if err := pool.QueryRow(ctx, state).Scan(&after); err != nil || after != before {
		t.Errorf("a review changed something else (err %v)", err)
	}
	// Reviewed once.
	if next := review(t, r); next.Sub(now) < 9*time.Minute || api.calls["channels"] != 1 {
		t.Errorf("next in %v after %v", next.Sub(now), api.calls)
	}
}

func TestReviewLimits(t *testing.T) {
	const quota = "quotaExceeded"
	for _, tc := range []struct {
		name              string
		channels, units   int
		reviewed          int // before
		fail              string
		status            int
		reason            string
		pages, lists, new int
		next              time.Duration
		callsAfter        int // of both, after a second run
	}{
		{"a run's share", 70, 1000, 0, "", 0, "", 1, 50, 50, time.Minute, 72},
		{"the sample's end", 70, 1000, 2990, "", 0, "", 1, 10, 10, time.Minute, 11},
		{"the sample is full", 70, 1000, 3000, "", 0, "", 0, 0, 0, 10 * time.Minute, 0},
		{"the day's limit", 70, 21, 0, "", 0, "", 1, 20, 20, time.Hour, 21},
		{"no units", 70, 0, 0, "", 0, "", 0, 0, 0, time.Hour, 0},
		{"the pages refused", 70, 1000, 0, "channels", 403, quota, 1, 0, 0, time.Hour, 1},
		{"a list refused", 70, 1000, 0, "playlistItems", 403, quota, 1, 1, 0, time.Hour, 2},
		{"a list shown to nobody", 3, 1000, 0, "playlistItems", 403, "playlistItemsNotAccessible", 1, 3, 3, time.Minute, 4},
		{"Google's own fault", 70, 1000, 0, "playlistItems", 503, "backendError", 1, 1, 0, 10 * time.Minute, 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool, r := rig(t)
			now := time.Now()
			r.Now = func() time.Time { return now }
			do(t, pool, `INSERT INTO candidates (channel_id, sources, status, checked_at) SELECT 'UCfakeREVDONE' || lpad(i::text, 11, '0'), '{web_search}', 'no_match', now()
				FROM generate_series(1, $1::int) i`, tc.reviewed)
			do(t, pool, `INSERT INTO api_reviews (channel_id, reviewed_at, decision) SELECT channel_id, now(), 'x' FROM candidates`)
			do(t, pool, `INSERT INTO candidates (channel_id, sources, status, checked_at) SELECT 'UCfakeREVIEW' || lpad(i::text, 12, '0'), '{web_search}', 'no_match', now()
				FROM generate_series(1, $1::int) i`, tc.channels)
			api := &fakeReviewAPI{channels: map[string]map[string]any{}, fail: tc.fail, status: tc.status, reason: tc.reason}
			for i := range tc.channels {
				api.channels[fmt.Sprintf("UCfakeREVIEW%012d", i+1)] = apiChannel("example", "", "10", "3")
			}
			api.start(t, r, tc.units)
			if next := review(t, r); next.Sub(now) != tc.next {
				t.Errorf("next in %s; want %s", next.Sub(now), tc.next)
			}
			n := count(t, pool, `SELECT count(*) FROM api_reviews`) - tc.reviewed
			if api.calls["channels"] != tc.pages || api.calls["playlistItems"] != tc.lists || n != tc.new {
				t.Errorf("calls %v, %d reviews; want %d, %d and %d", api.calls, n, tc.pages, tc.lists, tc.new)
			}
			review(t, r)
			if got := api.calls["channels"] + api.calls["playlistItems"]; got != tc.callsAfter {
				t.Errorf("%d calls after a second run; want %d", got, tc.callsAfter)
			}
		})
	}
	// Switched off, or without a key: the job goes, without a call.
	pool, r := rig(t)
	do(t, pool, `INSERT INTO candidates (channel_id, sources, status, checked_at) VALUES ('UCfakeREVIEW000000000001', '{web_search}', 'no_match', now())`)
	api := &fakeReviewAPI{}
	api.start(t, r, 100)
	r.CompareReviews = false
	if next := review(t, r); !next.IsZero() {
		t.Error("switched off, the job must go")
	}
	r.CompareReviews, r.API = true, nil
	if next := review(t, r); !next.IsZero() || len(api.calls) != 0 {
		t.Error("without a key, the job must go")
	}
}
