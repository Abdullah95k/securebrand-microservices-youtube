package comments_test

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
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/comments"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/fakeyt"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/queue"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/ytapi"
)

// countsAPI answers videos.list with the numbers in stats (as JSON); a video
// that isn't there is gone. A status other than 0 refuses with reason.
type countsAPI struct {
	stats  map[string]string
	status int
	reason string
	asked  [][]string
}

func startCounts(t *testing.T, e *comments.Engine, perDay int) *countsAPI {
	t.Helper()
	f := &countsAPI{stats: map[string]string{}}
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
			if s, ok := f.stats[id]; ok {
				items = append(items, map[string]any{"id": id, "statistics": json.RawMessage(s)})
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"items": items})
	}))
	t.Cleanup(srv.Close)
	ledger, _ := ytapi.NewLedger("", 1<<30)
	e.API, e.APICounts, e.Units = ytapi.New("fake-key", srv.URL, ledger), true, apiunits.Budget{Pool: e.Pool, PerDay: perDay}
	return f
}

func runCounts(t *testing.T, e *comments.Engine) time.Time {
	t.Helper()
	next, err := e.Handlers()[queue.KindCounts](context.Background(), queue.Job{Kind: queue.KindCounts, EntityID: comments.CountsEntity})
	if err != nil {
		t.Fatal(err)
	}
	return next
}

// The API's count is read before each check and compared with what the
// check then finds. The checks themselves stay as they are.
func TestAPICountsBesideTheChecks(t *testing.T) {
	c := newChecks(t, "B", 3*24*time.Hour)
	c.of = "yt_api_"
	now := time.Now()
	c.eng.Now = func() time.Time { return now }
	api := startCounts(t, c.eng, 100)
	due := func() {
		t.Helper()
		if _, err := c.pool.Exec(context.Background(), `INSERT INTO schedule (kind, entity_id, channel_id, priority, due_at) VALUES ('comments', $1, $2, 1, $3)
			ON CONFLICT (kind, entity_id) DO UPDATE SET due_at = $3`, vid, ch, now.Add(3*time.Minute)); err != nil {
			t.Fatal(err)
		}
	}
	ran := func() { // the queue ran the check
		t.Helper()
		if _, err := c.pool.Exec(context.Background(), `UPDATE schedule SET last_run = $1`, now); err != nil {
			t.Fatal(err)
		}
	}
	const l = `age="2-7d",count=`
	checks := func(count, found string) string {
		return `yt_api_comment_checks_total{` + l + fmt.Sprintf(`%q,new=%q,tier="B"} 1`, count, found)
	}
	reqs := func(count string, n int) string {
		return `yt_api_comment_check_requests_total{` + l + fmt.Sprintf(`%q,tier="B"} %d`, count, n)
	}
	numbers := func(gap, views, likes, comments string) []string {
		s := func(field, result string) string {
			return fmt.Sprintf(`yt_api_numbers_compare_total{field=%q,gap=%q,result=%q} 1`, field, gap, result)
		}
		return []string{s("views", views), s("likes", likes), s("comments", comments)}
	}
	all := func(first []string, more ...string) []string { return append(first, more...) }

	// The first reading isn't asked for and isn't compared.
	due()
	runCounts(t, c.eng)
	if len(api.asked) != 0 {
		t.Fatalf("asked %v for a video's first reading", api.asked)
	}
	cs := fakeComments(5)
	c.show(cs, "5")
	c.check()
	ran()

	// Asked once before the next check. No count from before: unknown.
	now = now.Add(26 * time.Minute)
	api.stats[vid] = `{"viewCount":"1","likeCount":"0","commentCount":"5"}`
	due()
	if next := runCounts(t, c.eng); next.Sub(now) != 2*time.Minute {
		t.Errorf("next in %s", next.Sub(now))
	}
	runCounts(t, c.eng)
	if len(api.asked) != 1 || !slices.Equal(api.asked[0], []string{vid}) {
		t.Fatalf("asked %v; want the video once", api.asked)
	}
	now = now.Add(3 * time.Minute)
	c.check(all(numbers("2-5m", "same", "same", "same"), checks("unknown", "no"), reqs("unknown", 4))...)
	ran()

	// The same count, and nothing new.
	next := func(count string, wait time.Duration) {
		t.Helper()
		now = now.Add(27 * time.Minute)
		if count == "" {
			api.stats[vid] = `{"viewCount":"1","likeCount":"0"}`
		} else {
			api.stats[vid] = fmt.Sprintf(`{"viewCount":"1","likeCount":"0","commentCount":%q}`, count)
		}
		due()
		runCounts(t, c.eng)
		now = now.Add(wait)
	}
	next("5", time.Minute)
	c.check(all(numbers("0-2m", "same", "same", "same"), checks("same", "no"), reqs("same", 4))...)
	ran()

	// A new comment that the API's count doesn't show yet, and then does.
	cs = append([]fakeyt.FakeComment{{ID: "fakeCnew1", Text: "new", Author: author(90), Ago: "1 minute ago"}}, cs...)
	c.show(cs, "6")
	next("5", time.Minute)
	c.check(all(numbers("0-2m", "same", "same", "close"), checks("same", "comments"), reqs("same", 5))...)
	ran()
	next("6", 6*time.Minute)
	c.check(all(numbers("5-15m", "same", "same", "same"), checks("changed", "no"), reqs("changed", 4),
		`yt_api_comment_count_late_total{age="2-7d",new="comments",next="changed",tier="B"} 1`)...)
	ran()

	// Numbers older than 15 minutes say nothing: the check counts as not
	// asked, and what was kept stays for the one after it.
	next("6", 16*time.Minute)
	c.check(checks("unasked", "no"), reqs("unasked", 4))
	ran()
	next("6", time.Minute)
	c.check(all(numbers("0-2m", "same", "same", "same"), checks("same", "no"), reqs("same", 4))...)
	ran()

	// No count from the API (comments switched off there).
	next("", time.Minute)
	c.check(all(numbers("0-2m", "same", "same", "extra"), checks("absent", "no"), reqs("absent", 4))...)
	ran()

	// Switched off: nothing more is counted.
	c.eng.APICounts = false
	c.check()
	if n := c.count(t, `SELECT count(*) FROM video_snapshots`); n != 0 {
		t.Errorf("%d readings stored from the API's numbers", n)
	}
}

// Which videos are asked for, 50 for one unit, in the queue's own order.
func TestAPICountsLimits(t *testing.T) {
	fill := func(t *testing.T, r *rig, n int, prefix string, prio int, due time.Duration, read bool) {
		t.Helper()
		ctx := context.Background()
		if _, err := r.pool.Exec(ctx, `INSERT INTO videos (id, channel_id, kind, comments_complete_pct) SELECT $1 || lpad(i::text, 5, '0'), $2, 'video',
			CASE WHEN $4 THEN 100 END FROM generate_series(1, $3::int) i`, prefix, ch, n, read); err != nil {
			t.Fatal(err)
		}
		if _, err := r.pool.Exec(ctx, `INSERT INTO schedule (kind, entity_id, channel_id, priority, due_at) SELECT 'comments', $1 || lpad(i::text, 5, '0'), $2, $4,
			now() + $5::int * interval '1 second' + i * interval '1 millisecond' FROM generate_series(1, $3::int) i`, prefix, ch, n, prio, int(due.Seconds())); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("which", func(t *testing.T) {
		r := newRig(t)
		fill(t, r, 60, "fakeP2", 2, -time.Hour, true)
		fill(t, r, 30, "fakeP1", 1, 3*time.Minute, true)
		fill(t, r, 5, "fakeP3", 3, -time.Hour, true)
		fill(t, r, 5, "fakeLT", 1, 10*time.Minute, true)
		fill(t, r, 5, "fakeNW", 1, -time.Hour, false)
		if _, err := r.pool.Exec(context.Background(), `UPDATE schedule SET lease_until = now() + interval '5 minutes' WHERE entity_id = 'fakeP100001'`); err != nil {
			t.Fatal(err)
		}
		if _, err := r.pool.Exec(context.Background(), `UPDATE schedule SET dead_at = now() WHERE entity_id = 'fakeP100002'`); err != nil {
			t.Fatal(err)
		}
		api := startCounts(t, r.eng, 100)
		runCounts(t, r.eng)
		if len(api.asked) != 2 || len(api.asked[0]) != 50 || len(api.asked[1]) != 38 {
			t.Fatalf("%d calls", len(api.asked))
		}
		if api.asked[0][0] != "fakeP100003" || api.asked[0][27] != "fakeP100030" || api.asked[0][28] != "fakeP200001" {
			t.Errorf("order: %v", api.asked[0])
		}
		runCounts(t, r.eng) // gone from YouTube: not asked for again
		if len(api.asked) != 2 {
			t.Errorf("%d calls", len(api.asked))
		}
		// A check that waited long gets fresh numbers.
		r.eng.Now = func() time.Time { return time.Now().Add(16 * time.Minute) }
		runCounts(t, r.eng)
		if len(api.asked) != 4 {
			t.Errorf("%d calls after 16 minutes; want 2 more", len(api.asked))
		}
	})
	t.Run("a backlog", func(t *testing.T) {
		r := newRig(t)
		fill(t, r, 1200, "fakeP2", 2, -time.Hour, true)
		api := startCounts(t, r.eng, 100)
		runCounts(t, r.eng)
		runCounts(t, r.eng)
		if len(api.asked) != 20 {
			t.Errorf("%d calls; want 20, for the 1,000 checks the queue takes next", len(api.asked))
		}
	})
	for _, tc := range []struct {
		name   string
		units  int
		status int
		reason string
		calls  int // of the first run
		after  int // with a second one
	}{
		{"the day's limit", 2, 0, "", 2, 2},
		{"refused", 100, 403, "quotaExceeded", 1, 1},
		{"Google's own fault", 100, 503, "backendError", 1, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t)
			fill(t, r, 200, "fakeP1", 1, -time.Minute, true)
			api := startCounts(t, r.eng, tc.units)
			api.status, api.reason = tc.status, tc.reason
			if next := time.Until(runCounts(t, r.eng)); next < 9*time.Minute || next > 10*time.Minute {
				t.Errorf("again in %s; want 10 minutes", next)
			}
			if len(api.asked) != tc.calls {
				t.Errorf("%d calls; want %d", len(api.asked), tc.calls)
			}
			if runCounts(t, r.eng); len(api.asked) != tc.after {
				t.Errorf("%d calls after a second run; want %d", len(api.asked), tc.after)
			}
		})
	}
	// Switched off, or without a key: the job goes, without a call.
	r := newRig(t)
	fill(t, r, 5, "fakeP1", 1, -time.Minute, true)
	api := startCounts(t, r.eng, 100)
	r.eng.APICounts = false
	if next := runCounts(t, r.eng); !next.IsZero() {
		t.Error("switched off, the job must go")
	}
	r.eng.APICounts, r.eng.API = true, nil
	if next := runCounts(t, r.eng); !next.IsZero() || len(api.asked) != 0 {
		t.Error("without a key, the job must go")
	}
}
