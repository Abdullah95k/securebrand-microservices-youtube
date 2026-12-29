package collect_test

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
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/collect"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/fakeyt"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/queue"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/ytapi"
)

// presenceRig is a pageRig beside an API that has every video but gone.
type presenceRig struct {
	*pageRig
	gone   map[string]bool
	asked  [][]string // the IDs of each call
	status int        // not 0: every call is refused with it
	clock  time.Time
}

func newPresenceRig(t *testing.T, mode collect.Presence, perDay int) *presenceRig {
	t.Helper()
	r := &presenceRig{pageRig: newPageRig(t, collect.PagesOn), gone: map[string]bool{}, clock: time.Now()}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		if q.URL.Path != "/videos:batchGetStats" || q.URL.Query().Get("part") != "id" {
			t.Errorf("called %s", q.URL)
		}
		ids := strings.Split(q.URL.Query().Get("id"), ",")
		r.asked = append(r.asked, ids)
		if r.status != 0 {
			w.WriteHeader(r.status)
			fmt.Fprint(w, `{"error":{"errors":[{"reason":"accessNotConfigured"}]}}`)
			return
		}
		items := []any{}
		for _, id := range ids {
			if !r.gone[id] {
				items = append(items, map[string]string{"id": id})
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"kind": "youtube#batchGetStatsResponse", "items": items})
	}))
	t.Cleanup(srv.Close)
	ledger, _ := ytapi.NewLedger("", 1<<30)
	r.svc.API, r.svc.Presence = ytapi.New("fake-key", srv.URL, ledger), mode
	r.svc.PresenceUnits = apiunits.Budget{Pool: r.pool, PerDay: perDay, Of: apiunits.Stats}
	r.svc.Now = func() time.Time { return r.clock }
	return r
}

// look runs the job once and returns how long until its next run.
func (r *presenceRig) look(t *testing.T) time.Duration {
	t.Helper()
	return r.lookAt(t, collect.PresenceEntity)
}

func (r *presenceRig) lookAt(t *testing.T, entity string) time.Duration {
	t.Helper()
	next, err := r.svc.Handlers()[queue.KindPresence](context.Background(), queue.Job{Kind: queue.KindPresence, EntityID: entity})
	if err != nil {
		t.Fatal(err)
	}
	if next.IsZero() {
		return 0
	}
	return next.Sub(r.clock)
}

// videos adds n videos last checked two days ago, with checks due in a week.
func (r *presenceRig) videos(t *testing.T, prefix string, n int) {
	t.Helper()
	r.exec(t, `INSERT INTO videos (id, channel_id, kind, title, published_at, published_precision_s, last_checked)
		SELECT $1 || lpad(g::text, 4, '0'), $2, 'video', 'old', now() - interval '90 days', 0, now() - interval '2 days' FROM generate_series(1, $3) g`, prefix, chID, n)
	r.exec(t, `INSERT INTO schedule (kind, entity_id, channel_id, priority, due_at, last_ok)
		SELECT 'video', id, channel_id, 2, now() + interval '5 days', now() - interval '2 days' FROM videos WHERE id LIKE $1 || '%' ON CONFLICT DO NOTHING`, prefix)
}

const dueNow = `SELECT COALESCE(string_agg(entity_id, ' ' ORDER BY entity_id), '') FROM schedule WHERE kind = 'video' AND due_at <= now()`

// Each held video is looked at once a day, in calls of 50 at a set pace.
// Videos without checks of their own, and those of channels no longer
// followed, are left out.
func TestEveryHeldVideoIsLookedAtOnceADay(t *testing.T) {
	r := newPresenceRig(t, collect.PresenceOn, 9500)
	r.videos(t, "fakePRa", 1260) // 25 calls, then 10 videos more
	r.exec(t, `INSERT INTO channels (id, tier, kind, status) VALUES ('UCfakeMENTION0000000001', 'M', 'mention', 'listed'), ('UCfakeREMOVED0000000001', 'C', 'core', 'removed')`)
	r.exec(t, `INSERT INTO videos (id, channel_id, kind, relevant, last_checked) VALUES
		('fakePRb1', 'UCfakeMENTION0000000001', 'video', true, now()), ('fakePRb2', 'UCfakeMENTION0000000001', 'video', false, now()),
		('fakePRb3', 'UCfakeREMOVED0000000001', 'video', true, now()), ('fakePRb4', $1, 'video', true, NULL)`, chID)

	if d := r.look(t); d != 2*time.Minute || len(r.asked) != 25 {
		t.Fatalf("%d calls, the next run in %s; want 25 and 2 minutes", len(r.asked), d)
	}
	if d := r.look(t); d != 10*time.Minute || len(r.asked) != 26 {
		t.Fatalf("%d calls, the next run in %s; want 26 and 10 minutes", len(r.asked), d)
	}
	r.want(t, "the pass", `SELECT (value->>'looked') || ' ' || (value->>'absent') || ' ' || (value->>'back') FROM settings WHERE key = 'api_presence'`, "1261 0 0")
	seen := map[string]int{}
	for _, ids := range r.asked {
		if len(ids) > 50 {
			t.Errorf("%d videos in one call", len(ids))
		}
		for _, id := range ids {
			seen[id]++
		}
	}
	if len(seen) != 1261 || seen["fakePRa0001"] != 1 || seen["fakePRa1260"] != 1 || seen["fakePRb1"] != 1 {
		t.Errorf("%d videos looked at; want 1,261, each once", len(seen))
	}
	r.wantMetric(t, `yt_api_video_looks_total{api="there",held="there"} 1261`)
	r.want(t, "nothing differs", `SELECT count(*)::text FROM api_presence`, "0")
	r.want(t, "no own check is brought forward", dueNow, "")
	r.want(t, "its units are counted apart", `SELECT (SELECT used FROM api_stats_units) || ' ' || (SELECT count(*) FROM api_units)`, "26 0")

	r.clock = r.clock.Add(23*time.Hour + 50*time.Minute)
	if r.look(t); len(r.asked) != 26 {
		t.Error("looked again within the day")
	}
	r.clock = r.clock.Add(10 * time.Minute)
	if r.look(t); len(r.asked) != 51 {
		t.Errorf("%d calls; the next pass begins a day after the last one began", len(r.asked))
	}
	r.look(t)
	r.clock = r.clock.Add(23 * time.Hour)
	if r.look(t); len(r.asked) != 52 {
		t.Errorf("%d calls; the second pass ends like the first, and the third waits its day", len(r.asked))
	}
}

// Where the API differs, the video's own check comes at once and decides: a
// removal is noticed within a day, on one date, and so is a return. A video
// that the API wrongly leaves out stays, and is asked about again after a
// week.
func TestTheWebsiteDecidesWhereTheAPIDiffers(t *testing.T) {
	r := newPresenceRig(t, collect.PresenceOn, 9500)
	r.published(t, 40*24*time.Hour)
	for r.next(t) != "" { // its first readings
	}
	r.exec(t, `DELETE FROM schedule WHERE kind = 'comments'`)
	there := r.ch.Videos[0]
	later := func(d time.Duration) {
		t.Helper()
		r.pass(t, d)
		r.exec(t, `UPDATE api_presence SET since = since - make_interval(secs => $1), asked_at = asked_at - make_interval(secs => $1),
			decided_at = decided_at - make_interval(secs => $1)`, d.Seconds())
		r.exec(t, `UPDATE settings SET value = jsonb_set(value, '{started}', to_jsonb((value->>'started')::timestamptz - make_interval(secs => $1))) WHERE key = 'api_presence'`, d.Seconds())
		r.clock = time.Now()
	}
	const row = `SELECT COALESCE((SELECT format('api %s, asked %s, decided %s, right %s', api_has, asked_at IS NOT NULL, decided_at IS NOT NULL, COALESCE(was_right::text, '-')) FROM api_presence), 'none')`

	// It is removed.
	later(5 * time.Hour)
	r.show(takenDown)
	r.gone[pageVid] = true
	r.look(t)
	r.want(t, "found", row, "api f, asked f, decided f, right -")
	r.want(t, "the API never decides", removed, "0 false")
	r.look(t)
	r.want(t, "asked", row, "api f, asked t, decided f, right -")
	r.want(t, "its own check", dueNow, pageVid)
	r.next(t)
	r.look(t)
	r.want(t, "one miss doesn't decide", row, "api f, asked t, decided f, right -")
	r.want(t, "the second look stays an hour later", due, "1 h")
	later(time.Hour + time.Second)
	r.next(t)
	r.look(t)
	r.want(t, "gone", removed, "2 true")
	r.want(t, "decided", row, "api f, asked t, decided t, right true")
	r.wantMetric(t, `yt_api_video_looks_decided_total{api="gone",website="gone"} 1`)

	// The next day both know it. Then it is back.
	later(24 * time.Hour)
	r.look(t)
	r.wantMetric(t, `yt_api_video_looks_total{api="gone",held="gone"} 1`)
	r.want(t, "nothing new", row, "api f, asked t, decided t, right true")
	later(24 * time.Hour)
	r.show(func(v *fakeyt.FakeVideo) { *v = there })
	r.gone[pageVid] = false
	r.look(t)
	r.want(t, "back in the API", row, "api t, asked f, decided f, right -")
	r.look(t)
	r.next(t)
	r.look(t)
	r.want(t, "back", removed, "0 false")
	r.want(t, "decided", row, "api t, asked t, decided t, right true")
	r.wantMetric(t, `yt_api_video_looks_decided_total{api="there",website="there"} 1`)

	// The API leaves it out, but the website has it: no more often than once a week.
	r.exec(t, `DELETE FROM schedule WHERE kind = 'comments'`)
	later(24 * time.Hour)
	r.gone[pageVid] = true
	r.look(t)
	r.look(t)
	r.want(t, "its own check", dueNow, pageVid)
	r.next(t)
	r.look(t)
	r.want(t, "still there", removed, "0 false")
	r.want(t, "the API was wrong", row, "api f, asked t, decided t, right false")
	r.wantMetric(t, `yt_api_video_looks_decided_total{api="gone",website="there"} 1`)
	r.exec(t, `UPDATE schedule SET due_at = now() + interval '30 days' WHERE kind = 'video'`)
	later(6 * 24 * time.Hour)
	r.look(t)
	r.look(t)
	r.want(t, "within the week", dueNow, "")
	later(2 * 24 * time.Hour)
	r.look(t)
	r.look(t)
	r.want(t, "after a week", dueNow, pageVid)
}

// Comparing brings no check forward; what the videos' own checks find in
// their time says who was right.
func TestPresenceComparesOnly(t *testing.T) {
	r := newPresenceRig(t, collect.PresenceCompare, 9500)
	r.videos(t, "fakePRc", 4)
	r.exec(t, `UPDATE videos SET removed_at = last_checked, missed_checks = 2 WHERE id IN ('fakePRc0003', 'fakePRc0004')`)
	r.gone["fakePRc0001"], r.gone["fakePRc0003"] = true, true
	r.look(t)
	r.look(t)
	r.wantMetric(t, `yt_api_video_looks_total{api="gone",held="there"} 1`)
	r.wantMetric(t, `yt_api_video_looks_total{api="there",held="there"} 1`)
	r.wantMetric(t, `yt_api_video_looks_total{api="gone",held="gone"} 1`)
	r.wantMetric(t, `yt_api_video_looks_total{api="there",held="gone"} 1`)
	r.want(t, "kept", `SELECT string_agg(video_id || ' ' || api_has, ', ' ORDER BY video_id) FROM api_presence WHERE asked_at IS NULL AND decided_at IS NULL`,
		"fakePRc0001 false, fakePRc0004 true")
	r.want(t, "no own check is brought forward", dueNow, "")
	r.exec(t, `UPDATE videos SET last_checked = now() + interval '1 minute', removed_at = now(), missed_checks = 2 WHERE id = 'fakePRc0001'`)
	r.look(t)
	r.wantMetric(t, `yt_api_video_looks_decided_total{api="gone",website="gone"} 1`)
}

// Which differences are new: those the other way round, and one that comes
// back after the API was right. One that waits for its decision stays as it
// is, and one where the API was wrong stays decided for a week.
func TestWhichDifferencesAreNew(t *testing.T) {
	r := newPresenceRig(t, collect.PresenceCompare, 9500)
	r.videos(t, "fakePRf", 5)
	r.exec(t, `UPDATE videos SET removed_at = last_checked, missed_checks = 2 WHERE id = 'fakePRf0002'`)
	r.exec(t, `INSERT INTO api_presence (video_id, api_has, since, asked_at, decided_at, was_right) VALUES
		('fakePRf0001', false, now() - interval '1 day', NULL, NULL, NULL),
		('fakePRf0002', false, now() - interval '1 day', now(), now() - interval '1 day', false),
		('fakePRf0003', false, now() - interval '1 day', now(), now() - interval '1 day', true),
		('fakePRf0004', false, now() - interval '1 day', now(), now() - interval '1 day', false),
		('fakePRf0005', false, now() - interval '9 days', now(), now() - interval '8 days', false)`)
	for i := range 5 {
		r.gone[fmt.Sprintf("fakePRf%04d", i+1)] = i != 1
	}
	r.look(t)
	r.want(t, "new", `SELECT string_agg(right(video_id, 1) || ' ' || api_has, ', ' ORDER BY video_id) FROM api_presence
		WHERE since > now() - interval '1 hour' AND asked_at IS NULL AND decided_at IS NULL AND was_right IS NULL`, "2 true, 3 false, 5 false")
}

// A video whose own check has just looked isn't counted as asked: that check,
// or its second look an hour later, may decide. One that was asked stays so
// for a day.
func TestOnlyWaitingChecksAreAskedFor(t *testing.T) {
	r := newPresenceRig(t, collect.PresenceOn, 9500)
	r.videos(t, "fakePRg", 3)
	r.exec(t, `UPDATE videos SET last_checked = now() - interval '10 minutes', missed_checks = 1 WHERE id = 'fakePRg0001'`)
	r.exec(t, `INSERT INTO api_presence (video_id, api_has, since, asked_at) VALUES ('fakePRg0001', false, now(), NULL),
		('fakePRg0002', false, now() - interval '3 hours', now() - interval '2 hours'), ('fakePRg0003', false, now() - interval '30 hours', now() - interval '26 hours')`)
	const asked = `SELECT string_agg(right(video_id, 1) || ' ' || COALESCE(round(EXTRACT(EPOCH FROM now() - asked_at) / 3600)::text, 'no'), ', ' ORDER BY video_id) FROM api_presence`
	r.look(t)
	r.want(t, "asked, hours ago", asked, "1 no, 2 2, 3 0")
	r.want(t, "brought forward", dueNow, "fakePRg0003")
	r.exec(t, `UPDATE videos SET last_checked = now() - interval '2 hours' WHERE id = 'fakePRg0001'`)
	r.look(t)
	r.want(t, "asked later", asked, "1 0, 2 2, 3 0")
}

// At most 2,000 own checks are brought forward in a day, the oldest
// differences first; an erased video leaves nothing.
func TestPresenceBringsALimitedNumberForward(t *testing.T) {
	r := newPresenceRig(t, collect.PresenceOn, 9500)
	r.videos(t, "fakePRd", 2010)
	r.exec(t, `INSERT INTO api_presence (video_id, api_has, since) SELECT id, false, now() - interval '1 hour' FROM videos WHERE id LIKE 'fakePRd%'`)
	r.exec(t, `UPDATE api_presence SET since = now() - interval '2 hours' WHERE video_id > 'fakePRd1000'`)
	for i := range 2010 {
		r.gone[fmt.Sprintf("fakePRd%04d", i+1)] = true
	}
	const n = `SELECT count(*) || ' ' || count(*) FILTER (WHERE entity_id > 'fakePRd1000') FROM schedule WHERE kind = 'video' AND due_at <= now()`
	r.look(t)
	r.want(t, "a day's checks", n, "2000 1010")
	r.want(t, "the pass counts over all its calls", `SELECT (value->>'looked') || ' ' || (value->>'absent') FROM settings WHERE key = 'api_presence'`, "1250 1250")
	r.look(t)
	r.want(t, "and no more", n, "2000 1010")
	r.clock = r.clock.Add(25 * time.Hour)
	r.look(t)
	r.want(t, "the next day", n, "2010 1010")
	r.clock = r.clock.Add(2 * time.Hour)
	r.exec(t, `UPDATE schedule SET due_at = now() + interval '1 day'`)
	r.look(t)
	r.want(t, "none is asked again within its day", n, "0 0")
	r.exec(t, `DELETE FROM videos WHERE id = 'fakePRd0001'`)
	r.want(t, "erased", `SELECT count(*)::text FROM api_presence`, "2009")
}

// Without units, or when Google refuses, the pass waits where it is.
// Switched off, or without a key, the job goes.
func TestPresenceWithoutTheAPI(t *testing.T) {
	r := newPresenceRig(t, collect.PresenceOn, 2)
	r.videos(t, "fakePRe", 130)
	if d := r.look(t); d != 10*time.Minute || len(r.asked) != 2 {
		t.Fatalf("%d calls, the next run in %s; want 2 (its units) and 10 minutes", len(r.asked), d)
	}
	r.svc.PresenceUnits.PerDay = 9500
	r.status = http.StatusForbidden
	if d := r.look(t); d != 10*time.Minute || len(r.asked) != 3 {
		t.Fatalf("%d calls, the next run in %s", len(r.asked), d)
	}
	if r.look(t); len(r.asked) != 3 {
		t.Error("asked again while Google refuses")
	}
	r.want(t, "the reason", `SELECT refused_reason FROM api_stats_units`, "accessNotConfigured")
	r.status = 0
	r.clock = r.clock.Add(61 * time.Minute)
	if r.look(t); len(r.asked) != 4 || len(r.asked[3]) != 30 || r.asked[3][0] != "fakePRe0101" {
		t.Errorf("the pass must go on with the 30 videos it had not looked at: %v", r.asked[len(r.asked)-1])
	}
	r.want(t, "nothing differs", `SELECT count(*)::text FROM api_presence`, "0")

	for name, off := range map[string]func(){
		"off":    func() { r.svc.Presence = collect.PresenceOff },
		"no key": func() { r.svc.Presence, r.svc.API = collect.PresenceOn, nil },
	} {
		if off(); r.look(t) != 0 {
			t.Errorf("%s: the job must go", name)
		}
	}
}

// A channel whose own number of videos falls by 10 or more between two exact
// readings gets a look at all its videos at once, and at no other channel's.
// A shortened number says nothing.
func TestAFallOfTheNumberOfVideosStartsALook(t *testing.T) {
	r := newPresenceRig(t, collect.PresenceOn, 9500)
	r.videos(t, "fakePRh", 120)
	r.exec(t, `INSERT INTO channels (id, tier, kind, status) VALUES ('UCfakeOTHER000000000001', 'A', 'core', 'listed')`)
	r.exec(t, `INSERT INTO videos (id, channel_id, kind, last_checked) VALUES ('fakePRi1', 'UCfakeOTHER000000000001', 'video', now() - interval '2 days')`)
	r.gone["fakePRh0007"], r.gone["fakePRi1"] = true, true
	const looks = `SELECT count(*)::text FROM schedule WHERE kind = 'presence' AND entity_id = channel_id AND channel_id = $1`
	check := func(shown, wantLooks string) {
		t.Helper()
		r.ch.VideosTxt = shown
		r.yt.ServeChannels([]fakeyt.FakeChannel{r.ch}, 2, 2)
		if _, err := r.svc.Handlers()[queue.KindChannel](context.Background(), queue.Job{Kind: queue.KindChannel, EntityID: chID, ChannelID: chID}); err != nil {
			t.Fatal(err)
		}
		if n := r.text(t, looks, chID); n != wantLooks {
			t.Errorf("after %s: %s looks planned, want %s", shown, n, wantLooks)
		}
	}
	check("1,325 videos", "0") // the first number with its text
	r.want(t, "stored with its text", `SELECT (SELECT videos_min || ' ' || videos_text FROM channels WHERE videos_text IS NOT NULL) || '; ' ||
		(SELECT videos_min || ' ' || videos_text FROM channel_snapshots)`, "1325 1,325 videos; 1325 1,325 videos")
	check("1.3K videos", "0")
	check("1,300 videos", "0")
	check("1,291 videos", "0")
	check("1,281 videos", "1")
	r.wantMetric(t, `yt_channel_videos_fell_total 1`)
	r.exec(t, `DELETE FROM schedule WHERE kind = 'presence'`)
	check("1.2K videos", "0")
	check("1,190 videos", "1") // at least 1,200 before

	if d := r.lookAt(t, chID); d != 0 {
		t.Errorf("the next run in %s; the look at one channel is done once", d)
	}
	if len(r.asked) != 3 {
		t.Errorf("%d calls; want 3 for the channel's 120 videos", len(r.asked))
	}
	r.want(t, "what differs", `SELECT string_agg(video_id, ' ') FROM api_presence WHERE asked_at IS NOT NULL`, "fakePRh0007")
	r.want(t, "its own check comes at once", dueNow, "fakePRh0007")
	r.want(t, "the daily pass goes on by itself", `SELECT count(*)::text FROM settings WHERE key = 'api_presence'`, "0")

	// Without units it starts again later; comparing, it brings nothing
	// forward; switched off, a fall is only counted.
	r.svc.PresenceUnits.PerDay = 4
	if d := r.lookAt(t, chID); d != 10*time.Minute || len(r.asked) != 4 {
		t.Errorf("%d calls, the next run in %s; want 4 and 10 minutes", len(r.asked), d)
	}
	r.svc.PresenceUnits.PerDay, r.svc.Presence = 9500, collect.PresenceCompare
	r.gone["fakePRh0008"] = true
	r.lookAt(t, chID)
	r.want(t, "comparing", dueNow, "fakePRh0007")
	r.exec(t, `DELETE FROM schedule WHERE kind = 'presence'`)
	r.svc.Presence = collect.PresenceOff
	check("900 videos", "0")
	r.wantMetric(t, `yt_channel_videos_fell_total 3`)
}

func TestParsePresence(t *testing.T) {
	for _, s := range []string{"off", "compare", "on"} {
		if p, err := collect.ParsePresence(s); err != nil || string(p) != s {
			t.Errorf("%q: %q, %v", s, p, err)
		}
	}
	for _, s := range []string{"", "true", "On"} {
		if _, err := collect.ParsePresence(s); err == nil {
			t.Errorf("%q must be refused", s)
		}
	}
}
