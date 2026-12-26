package discovery_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/apiunits"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/discovery"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/queue"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/ytapi"
)

// fakeChannelsAPI answers channels.list from a map of channel to item; a
// status other than 200 refuses with reason.
type fakeChannelsAPI struct {
	items  map[string]map[string]any
	status int
	reason string
	asked  [][]string
}

func (f *fakeChannelsAPI) start(t *testing.T, r *discovery.Runner, perDay int) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		ids := strings.Split(q.URL.Query().Get("id"), ",")
		f.asked = append(f.asked, ids)
		if f.status != 0 {
			w.WriteHeader(f.status)
			fmt.Fprintf(w, `{"error":{"errors":[{"reason":%q}]}}`, f.reason)
			return
		}
		items := []any{}
		for _, id := range ids {
			if it, ok := f.items[id]; ok {
				it["id"] = id
				items = append(items, it)
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"items": items})
	}))
	t.Cleanup(srv.Close)
	ledger, _ := ytapi.NewLedger("", 1<<30)
	r.API = ytapi.New("fake-key", srv.URL, ledger)
	r.Look = true
	r.Units = apiunits.Budget{Pool: r.Pool, PerDay: perDay}
}

func apiChannel(title, country, subs, videos string) map[string]any {
	return map[string]any{"snippet": map[string]any{"title": title, "description": "", "country": country},
		"statistics": map[string]any{"subscriberCount": subs, "videoCount": videos}}
}

func look(t *testing.T, r *discovery.Runner) time.Time {
	t.Helper()
	next, err := r.Handlers()[queue.KindLook](context.Background(), queue.Job{Kind: queue.KindLook, EntityID: discovery.LookEntity})
	if err != nil {
		t.Fatal(err)
	}
	return next
}

const (
	lookIraq    = "UCfakeLOOKiraq0000000001"
	lookSmall   = "UCfakeLOOKsmall000000002"
	lookHuge    = "UCfakeLOOKhuge0000000003"
	lookEmpty   = "UCfakeLOOKempty000000004"
	lookGone    = "UCfakeLOOKgone0000000005"
	lookChecked = "UCfakeLOOKchecked0000006"
)

// The first look orders the checks: Iraqi channels first, whatever their
// size and however often they were found. It decides nothing.
func TestLookOrdersTheChecks(t *testing.T) {
	pool, r := rig(t)
	ctx := context.Background()
	now := time.Now()
	for i, id := range []string{lookGone, lookEmpty, lookHuge, lookSmall, lookIraq, chErase} { // the best is found least often
		do(t, pool, `INSERT INTO candidates (channel_id, sources, hits) VALUES ($1, '{web_search}', $2)`, id, 100-i)
		do(t, pool, `INSERT INTO schedule (kind, entity_id, channel_id, priority, due_at) VALUES ('candidate', $1, $1, 3, $2)`, id, now.Add(-time.Hour))
	}
	do(t, pool, `INSERT INTO candidates (channel_id, sources, status) VALUES ($1, '{web_search}', 'no_match')`, lookChecked)
	// The small channel names no country, but most of its few uploads were
	// found on the website. The API's own hits don't count.
	do(t, pool, `INSERT INTO search_hits (engine, video_id, channel_id, title) VALUES
		('web', 'fakeL1', $1, 'أخبار بغداد'), ('web', 'fakeL2', $1, 'سوق البصرة'), ('web', 'fakeL3', $1, 'pasta night'),
		('web', 'fakeL4', $2, 'travel to Basra'), ('api', 'fakeL5', $2, 'أخبار بغداد'), ('api', 'fakeL6', $2, 'سوق البصرة')`, lookSmall, lookHuge)
	api := &fakeChannelsAPI{items: map[string]map[string]any{
		lookIraq:  apiChannel("قناة تجريبية", "IQ", "20000", "300"),
		lookSmall: apiChannel("example channel", "", "900", "4"),
		lookHuge:  apiChannel("example world", "US", "20000000", "90000"),
		lookEmpty: apiChannel("بغداد", "IQ", "5000000", "0"),
	}}
	api.start(t, r, 5)
	if next := look(t, r); next.Sub(now) < 9*time.Minute || next.Sub(now) > 11*time.Minute {
		t.Errorf("next look in %s; want 10 minutes: nobody waits for one", next.Sub(now))
	}
	if len(api.asked) != 1 || len(api.asked[0]) != 5 || slices.Contains(api.asked[0], chErase) || slices.Contains(api.asked[0], lookChecked) {
		t.Errorf("asked %v; want one call with the 5 that wait, without the erased one", api.asked)
	}
	rows, _ := pool.Query(ctx, `SELECT channel_id, look_score FROM candidates WHERE looked_at IS NOT NULL ORDER BY look_score DESC, channel_id`)
	var order []string
	score := map[string]float64{}
	for rows.Next() {
		var id string
		var s float64
		if err := rows.Scan(&id, &s); err != nil {
			t.Fatal(err)
		}
		order, score[id] = append(order, id), s
	}
	if len(order) != 6 || order[0] != lookIraq || order[1] != lookSmall || order[2] != lookHuge {
		t.Fatalf("order %v with %v", order, score)
	}
	if score[lookIraq] < 0.5 || score[lookHuge] <= 0 || score[lookHuge] > 0.25 || score[lookEmpty] != 0 || score[lookGone] != 0 || score[chErase] != 0 {
		t.Errorf("scores %v", score)
	}
	if n := count(t, pool, `SELECT count(*) FROM candidates WHERE status = 'new'`); n != 6 {
		t.Errorf("%d still wait for their check; want all 6: the look decides nothing", n)
	}
	// The checks follow it: a channel not looked at comes between.
	const later = "UCfakeLOOKlater000000007"
	do(t, pool, `INSERT INTO candidates (channel_id, sources, hits) VALUES ($1, '{web_search}', 1)`, later)
	do(t, pool, `INSERT INTO schedule (kind, entity_id, channel_id, priority, due_at) VALUES ('candidate', $1, $1, 3, $2)`, later, now.Add(-time.Hour))
	for i, want := range []string{lookIraq, lookSmall, later, lookHuge} {
		if n, err := discovery.PaceChecks(ctx, pool, 24, now.Add(time.Duration(i)*time.Hour)); err != nil || n != 1 {
			t.Fatalf("moved %d (err %v)", n, err)
		}
		if n := count(t, pool, `SELECT count(*) FROM schedule WHERE priority = 1 AND entity_id = $1`, want); n != 1 {
			t.Errorf("check %d isn't %s's", i+1, want)
		}
		do(t, pool, `DELETE FROM schedule WHERE priority = 1`)
	}
	// Looked at once: only the new one is asked for.
	look(t, r)
	if len(api.asked) != 2 || !slices.Equal(api.asked[1], []string{later}) {
		t.Errorf("asked %v", api.asked)
	}
}

// 50 a unit and 10 calls a run; at the day's limit, or when Google refuses,
// the rest waits without a look and no more calls are made.
func TestLookLimits(t *testing.T) {
	fill := func(t *testing.T, r *discovery.Runner, n int) {
		do(t, r.Pool, `INSERT INTO candidates (channel_id, sources) SELECT 'UCfakeLOOK' || lpad(i::text, 14, '0'), '{web_search}' FROM generate_series(1, $1::int) i`, n)
	}
	waiting := func(t *testing.T, r *discovery.Runner) int {
		return count(t, r.Pool, `SELECT count(*) FROM candidates WHERE looked_at IS NULL`)
	}
	for _, tc := range []struct {
		name            string
		channels, units int
		status          int
		reason          string
		calls, left     int
		next            time.Duration
		callsAfter      int // after a second run
	}{
		{"a run's share", 620, 100, 0, "", 10, 120, time.Minute, 13},
		{"the day's limit", 620, 3, 0, "", 3, 470, time.Hour, 3},
		{"no units", 60, 0, 0, "", 0, 60, time.Hour, 0},
		{"refused", 620, 100, 403, "quotaExceeded", 1, 620, time.Hour, 1},
		{"Google's own fault", 620, 100, 503, "backendError", 1, 620, 10 * time.Minute, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, r := rig(t)
			now := time.Now()
			r.Now = func() time.Time { return now }
			fill(t, r, tc.channels)
			api := &fakeChannelsAPI{status: tc.status, reason: tc.reason}
			api.start(t, r, tc.units)
			if next := look(t, r); next.Sub(now) != tc.next {
				t.Errorf("next in %s; want %s", next.Sub(now), tc.next)
			}
			if len(api.asked) != tc.calls || waiting(t, r) != tc.left {
				t.Errorf("%d calls, %d left; want %d and %d", len(api.asked), waiting(t, r), tc.calls, tc.left)
			}
			look(t, r)
			if len(api.asked) != tc.callsAfter {
				t.Errorf("%d calls after a second run; want %d", len(api.asked), tc.callsAfter)
			}
		})
	}
	// Switched off, or without a key: the job goes, without a call.
	_, r := rig(t)
	fill(t, r, 5)
	api := &fakeChannelsAPI{}
	api.start(t, r, 100)
	r.Look = false
	if next := look(t, r); !next.IsZero() {
		t.Error("switched off, the job must go")
	}
	r.Look, r.API = true, nil
	if next := look(t, r); !next.IsZero() || len(api.asked) != 0 {
		t.Error("without a key, the job must go")
	}
}
