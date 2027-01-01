package capacity_test

import (
	"context"
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/capacity"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/db"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/db/dbtest"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/policy"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/registry"
)

func near(t *testing.T, what string, got, want, tol float64) {
	t.Helper()
	if math.Abs(got-want) > tol {
		t.Errorf("%s = %.3f; want %.3f", what, got, want)
	}
}

// fixture is a tier C channel with 6,000 comment scans due today
// (stretchable) and 1,200 searches (fixed), on one worker with 2 IPs at a
// 4 s gap, and the planner's first run on it.
type fixture struct {
	t     *testing.T
	pool  *pgxpool.Pool
	at    time.Time
	first capacity.Report
}

func setup(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{t: t, pool: dbtest.New(t), at: time.Now()}
	ctx := context.Background()
	// 2 IPs, a request every 4 s + 0.7 s answer: 766 an hour each, 536 at
	// 70% busy: 1,072 an hour.
	if err := capacity.Announce(ctx, f.pool, "w1", capacity.Worker{Proxies: 2, IntervalS: 4, At: f.at}); err != nil {
		t.Fatal(err)
	}
	_ = capacity.Announce(ctx, f.pool, "stale", capacity.Worker{Proxies: 50, IntervalS: 4, At: f.at.Add(-time.Hour)})
	if err := registry.List(ctx, f.pool, nil, "UCfakeCAPACITY0000000001", registry.Input{Input: "UCfakeCAPACITY0000000001", Tier: policy.C}); err != nil {
		t.Fatal(err)
	}
	for _, sql := range []string{
		// 6,000 comment scans at 4 requests: 1,000 an hour, stretchable.
		`INSERT INTO schedule (kind, entity_id, channel_id, priority, due_at)
			SELECT 'comments', 'fakeV' || i, 'UCfakeCAPACITY0000000001', 1, $1::timestamptz + make_interval(secs => i * 14) FROM generate_series(0, 5999) i`,
		// 1,200 searches at 4 requests: 200 an hour, fixed.
		`INSERT INTO schedule (kind, entity_id, priority, due_at)
			SELECT 'search', 'fake term ' || i, 2, $1::timestamptz + make_interval(secs => i * 70) FROM generate_series(0, 1199) i`,
		// 2,400 images at P4: spare-time work, never in the demand.
		`INSERT INTO schedule (kind, entity_id, priority, due_at)
			SELECT 'media', 'thumb:fakeIMG' || i, 4, $1::timestamptz + make_interval(secs => i * 35) FROM generate_series(0, 2399) i`,
		`UPDATE schedule SET due_at = $1::timestamptz - interval '2 hours' WHERE kind = 'rss'`,
	} {
		if _, err := f.pool.Exec(ctx, sql, f.at); err != nil {
			t.Fatal(err)
		}
	}
	f.first = f.plan(capacity.Options{})
	return f
}

// plan runs the planner a minute after the last run.
func (f *fixture) plan(o capacity.Options) capacity.Report {
	f.t.Helper()
	f.at = f.at.Add(time.Minute)
	r, err := capacity.PlanWith(context.Background(), f.pool, f.at, o)
	if err != nil {
		f.t.Fatal(err)
	}
	return r
}

func (f *fixture) setStretch(v float64) {
	f.t.Helper()
	if err := db.SetSetting(context.Background(), f.pool, capacity.StretchKey, v); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) exec(sql string) {
	f.t.Helper()
	if _, err := f.pool.Exec(context.Background(), sql); err != nil {
		f.t.Fatal(err)
	}
}

func TestPlanFitsTheIPs(t *testing.T) {
	f := setup(t)
	r := f.first
	supply := 2 * 3600 / 4.7 * 0.7
	if r.Workers != 1 {
		t.Errorf("%d workers; the stale one must not count", r.Workers)
	}
	near(t, "supply", r.SupplyPerHour, supply, 0.01)
	// Fixed: the searches (200), and the channel's feed (2) and backfill (40)
	// once each today. Stretchable: the comment scans (1,000), and the
	// channel snapshot (2), posts (2) and playlists (4) once each.
	near(t, "fixed", r.FixedPerHour, 200+42.0/24, 0.01)
	near(t, "stretchable", r.StretchablePerHour, 1000+8.0/24, 0.01)
	near(t, "demand", r.DemandPerHour, r.FixedPerHour+r.StretchablePerHour, 0.001)
	near(t, "spare-time work", r.SpareTimePerHour, 2400*2.0/24, 0.01) // images, 2 requests each by the estimate
	near(t, "comment scans", r.DemandByKind["comments"], 1000, 0.01)
	near(t, "searches", r.DemandByKind["search"], 200, 0.01)
	if _, ok := r.DemandByKind["media"]; ok {
		t.Error("spare-time work is not in the demand by kind")
	}
	if got := r.TopKinds(2); got != "comments=1000 search=200" {
		t.Errorf("top kinds %q", got)
	}
	// 1,000.3 / (1,072.3 - 201.75) = 1.149.
	near(t, "stretch", r.Stretch, 1.15, 0.001)
	if r.RecommendedIPs != 3 {
		t.Errorf("recommended IPs %d; want 3 (1,202 an hour at 536 each)", r.RecommendedIPs)
	}
	if r.DebtHours["C"] == 0 {
		t.Error("the channel's overdue feed check is tier C debt")
	}
	if v := (&capacity.Stretcher{Q: f.pool}).Value(); v != r.Stretch {
		t.Errorf("workers read stretch %v", v)
	}
	if policy.Stretch(time.Hour, policy.A, 4) != time.Hour {
		t.Error("tier A is never stretched")
	}
}

// The stretch in force thins out the stretched jobs due today, so the
// planner counts them at that much: the same schedule under a stretch of 2
// is 2,000 an hour of stretchable work.
func TestPlanAllowsForTheStretchInForce(t *testing.T) {
	f := setup(t)
	f.setStretch(2)
	r := f.plan(capacity.Options{})
	near(t, "stretchable", r.StretchablePerHour, 2*(1000+8.0/24), 0.01)
	// 2,000.7 / 870.6 = 2.298.
	near(t, "stretch", r.Stretch, 2.3, 0.001)
}

// A kind's measured cost replaces the estimate once 20 jobs finished in
// the last day; failed jobs don't count. The stretch moves at most 1.5
// times per run.
func TestPlanUsesMeasuredCosts(t *testing.T) {
	f := setup(t)
	f.setStretch(1)
	f.exec(`INSERT INTO usage_hourly (hour, kind, jobs, failures, requests, bytes, blocks, run_ms)
		VALUES (date_trunc('hour', now(), 'UTC'), 'comments', 110, 10, 800, 0, 0, 0),
		       (date_trunc('hour', now(), 'UTC'), 'search', 15, 0, 1500, 0, 0, 0)`)
	r := f.plan(capacity.Options{})
	if r.Measured["comments"] != 8 {
		t.Errorf("measured %v; want comments at 8 requests a job", r.Measured)
	}
	if _, ok := r.Measured["search"]; ok {
		t.Error("15 searches are too few to replace the estimate")
	}
	near(t, "stretchable", r.StretchablePerHour, 2000+8.0/24, 0.01)
	near(t, "stretch", r.Stretch, 1.5, 0.001) // wants 2.3; one step from 1
	r = f.plan(capacity.Options{})
	near(t, "stretch", r.Stretch, 2.25, 0.001) // the next step: 1.5 x 1.5
}

// The owner's floor applies at once and whatever the demand; without a
// live worker the stretch stays as it is.
func TestPlanFloorAndNoWorker(t *testing.T) {
	f := setup(t)
	f.exec(`DELETE FROM schedule WHERE kind IN ('comments', 'search')`)
	f.setStretch(1)
	if r := f.plan(capacity.Options{MinStretch: 3}); r.Stretch != 3 || r.MinStretch != 3 {
		t.Errorf("stretch %v (floor %v); want the floor, 3", r.Stretch, r.MinStretch)
	}
	if r := f.plan(capacity.Options{MinStretch: 20}); r.Stretch != capacity.MaxStretch {
		t.Errorf("stretch %v; the floor can't pass %v", r.Stretch, capacity.MaxStretch)
	}
	if r := f.plan(capacity.Options{}); r.Stretch != 5.33 {
		t.Errorf("stretch %v; with little demand it falls one step at a time (8 / 1.5)", r.Stretch)
	}
	f.exec(`DELETE FROM settings WHERE key = 'capacity/w1'`)
	f.setStretch(2.5)
	if r := f.plan(capacity.Options{}); r.Stretch != 2.5 || r.SupplyPerHour != 0 {
		t.Errorf("stretch %v with no live worker; want it kept at 2.5", r.Stretch)
	}
}

// A worker that stopped is no longer supply, even while its announcement is
// fresh: the pod that replaced it announces itself too (10 November: the
// first plan after a restart counted 10 IPs twice).
func TestPlanSkipsAStoppedWorker(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	old := capacity.Worker{Proxies: 2, IntervalS: 4, At: f.at}
	if err := capacity.Announce(ctx, f.pool, "w-old", old); err != nil {
		t.Fatal(err)
	}
	if r := f.plan(capacity.Options{}); r.Workers != 2 {
		t.Fatalf("%d workers before the stop", r.Workers)
	}
	if err := capacity.Withdraw(ctx, f.pool, "w-old", old, f.at); err != nil {
		t.Fatal(err)
	}
	r := f.plan(capacity.Options{})
	if r.Workers != 1 {
		t.Errorf("%d workers; the stopped one must not count", r.Workers)
	}
	near(t, "supply", r.SupplyPerHour, 2*3600/4.7*0.7, 0.01)
}

// Overdue P4 work (images, enrichment) runs in spare time: its backlog is
// reported apart and never counts as a tier's freshness debt.
func TestPlanKeepsSpareTimeBacklogOutOfDebt(t *testing.T) {
	f := setup(t)
	f.exec(`UPDATE schedule SET due_at = now() - interval '5 hours' WHERE kind = 'media' AND entity_id IN ('thumb:fakeIMG0', 'thumb:fakeIMG1')`)
	f.exec(`INSERT INTO schedule (kind, entity_id, priority, due_at) VALUES ('search', 'fake overdue term', 2, now() - interval '3 hours')`)
	r := f.plan(capacity.Options{})
	near(t, "spare-time debt", r.SpareDebtHours, 10, 0.2)
	if _, ok := r.DebtHours["spare"]; ok {
		t.Error("spare-time work must not be a tier")
	}
	near(t, "debt of no listed channel", r.DebtHours["-"], 3, 0.2)
}

// A job that comes back within the day counts as often as it runs, by its
// own last interval, late or not; under a stretch, as often as it would run
// without one. The planner used to count each once a day.
func TestPlanCountsRepeats(t *testing.T) {
	f := setup(t)
	f.exec(`DELETE FROM schedule`)
	ctx := context.Background()
	const chA = "UCfakeCAPACITY0000000002"
	if err := registry.List(ctx, f.pool, nil, chA, registry.Input{Input: chA, Tier: policy.A}); err != nil {
		t.Fatal(err)
	}
	f.exec(`DELETE FROM schedule`)
	add := func(kind, id, channel, lastOK, due string) {
		t.Helper()
		if _, err := f.pool.Exec(ctx, `INSERT INTO schedule (kind, entity_id, channel_id, priority, last_ok, due_at)
			VALUES ($1, $2, $3, 1, $4::timestamptz + NULLIF($5, '')::interval, $4::timestamptz + $6::text::interval)`,
			kind, id, channel, f.at, lastOK, due); err != nil {
			t.Fatal(err)
		}
	}
	const chC = "UCfakeCAPACITY0000000001"
	add("rss", "on time", chA, "-10 minutes", "20 minutes")           // every 30 minutes: 48 runs of 2 requests
	add("rss", "late", chA, "-5 hours", "-4 hours")                   // hourly and 4 hours late: 24 runs
	add("tabs", "daily", chA, "-14 hours", "10 hours")                // once, 4 requests
	add("tabs", "weekly", chA, "-1 day", "6 days")                    // not today
	add("posts", "never run", chA, "", "1 hour")                      // once, 2 requests
	add("posts", "check now", chA, "-1 minute", "0 minutes")          // at most every 5 minutes: 288 runs of 2
	add("posts", "asked for in a run", chA, "0 minutes", "-1 minute") // no interval known: once
	add("comments", "tier C", chC, "-6 hours", "6 hours")             // every 12 hours under a stretch of 2: every 6 without, 4 runs of 4
	f.setStretch(2)
	r := f.plan(capacity.Options{})
	near(t, "feeds", r.DemandByKind["rss"], (48+24)*2.0/24, 0.01)
	near(t, "tabs", r.DemandByKind["tabs"], 4.0/24, 0.01)
	near(t, "posts", r.DemandByKind["posts"], (1+288+1)*2.0/24, 0.01)
	near(t, "comment scans, without the stretch", r.DemandByKind["comments"], 4*4.0/24, 0.01)
	near(t, "stretchable", r.StretchablePerHour, 4*4.0/24, 0.01)
	near(t, "fixed", r.FixedPerHour, (72*2+4+290*2)/24.0, 0.01)
}

// A tier A channel in steady state, with 1.2 uploads a day (what the pilot's
// median channel's requests come to): the planner sees all of its work. It
// used to see a fifth to a quarter.
func TestPlanSeesTierAsWork(t *testing.T) {
	f := setup(t)
	f.exec(`DELETE FROM schedule`)
	ctx := context.Background()
	const chA = "UCfakeCAPACITY0000000002"
	if err := registry.List(ctx, f.pool, nil, chA, registry.Input{Input: chA, Tier: policy.A}); err != nil {
		t.Fatal(err)
	}
	f.exec(`DELETE FROM schedule`)
	want, once := 0.0, 0.0
	add := func(kind, id string, every time.Duration) {
		t.Helper()
		// Half-way between two runs.
		if _, err := f.pool.Exec(ctx, `INSERT INTO schedule (kind, entity_id, channel_id, priority, last_ok, due_at)
			VALUES ($1, $2, $3, 1, $4, $5)`, kind, id, chA, f.at.Add(-every/2), f.at.Add(every/2)); err != nil {
			t.Fatal(err)
		}
		want += float64(24*time.Hour) / float64(every) * capacity.Cost[kind]
		once += capacity.Cost[kind]
	}
	add("rss", "c", policy.RSS(policy.A))
	add("channel", "c", policy.ChannelSnapshot(policy.A))
	add("tabs", "c", policy.TabCheck(policy.A))
	add("posts", "c", policy.Posts(policy.A))
	for i := range 36 { // 30 days of uploads
		age := time.Duration(i) * 20 * time.Hour
		add("video", fmt.Sprint("v", i), policy.VideoStats(policy.A, age))
		add("comments", fmt.Sprint("v", i), policy.CommentScan(policy.A, age))
	}
	r := f.plan(capacity.Options{})
	near(t, "tier A's demand a day", r.FixedPerHour*24, want, 1)
	if once > want/3 {
		t.Errorf("%.0f requests with each job once, %.0f with its repeats; the test should tell them apart", once, want)
	}
}

// With a pace for candidate checks, the plan counts the pace, not the checks
// that wait behind it: their number only grows and would slow tier C.
func TestPlanCountsCandidateChecksAtTheirPace(t *testing.T) {
	f := setup(t)
	f.exec(`INSERT INTO schedule (kind, entity_id, priority, due_at)
		SELECT 'candidate', 'UCfakeWAIT' || g, CASE WHEN g <= 40 THEN 1 ELSE 3 END, now() - interval '1 day' FROM generate_series(1, 48000) g`)
	r := f.plan(capacity.Options{})
	near(t, "without a pace", r.DemandByKind["candidate"], 6000, 0.01)
	near(t, "fixed without a pace", r.FixedPerHour, f.first.FixedPerHour+6000, 0.01)
	r = f.plan(capacity.Options{ChecksPerDay: 480})
	near(t, "480 a day", r.DemandByKind["candidate"], 60, 0.01)
	near(t, "fixed at 480 a day", r.FixedPerHour, f.first.FixedPerHour+60, 0.01)
	near(t, "spare-time work", r.SpareTimePerHour, f.first.SpareTimePerHour+6000, 0.01)
}

// repeats adds n jobs of a kind for a tier's channel that come back every
// interval, each half-way between two runs.
func (f *fixture) repeats(kind, prefix, channel string, prio, n int, every time.Duration) {
	f.t.Helper()
	if _, err := f.pool.Exec(context.Background(), `INSERT INTO schedule (kind, entity_id, channel_id, priority, last_ok, due_at)
		SELECT $1, $2::text || i, $3, $4, $5, $6 FROM generate_series(1, $7::int) i`,
		kind, prefix, channel, prio, f.at.Add(-every/2), f.at.Add(every/2), n); err != nil {
		f.t.Fatal(err)
	}
}

// announce makes w1 the only live worker, with pages of comment checks
// standing for videos' own readings or not.
func (f *fixture) announce(proxies int, pages bool) {
	f.t.Helper()
	if err := capacity.Announce(context.Background(), f.pool, "w1",
		capacity.Worker{Proxies: proxies, IntervalS: 2, PageNumbers: pages, At: f.at}); err != nil {
		f.t.Fatal(err)
	}
}

// uploads fills the schedule with a tier's videos and their comment checks in
// steady state: perDay new ones a day for 30 days, as the policy times them.
func (f *fixture) uploads(tier policy.Tier, channel string, perDay int) {
	f.t.Helper()
	const day = 24 * time.Hour
	for _, a := range []struct {
		age  time.Duration
		days int
	}{{day, 2}, {4 * day, 5}, {15 * day, 23}} {
		id := fmt.Sprintf("fake%s%d-", tier, a.age/day)
		f.repeats("video", id, channel, 2, perDay*a.days, policy.VideoStats(tier, a.age))
		f.repeats("comments", id, channel, 1, perDay*a.days, policy.CommentScan(tier, a.age))
	}
}

// With comment checks' pages standing for videos' own readings, the plan
// counts the refreshes that really run. On 28 December production had 1,377
// uploads a day in tier A and 1,043 in tier B. Its videos took 10,374 jobs
// and 10,658 requests an hour that evening; counting every refresh by
// itself, as the planner did, gives 18,400 requests. Here at a tenth, at that
// day's 10,610 jobs and 12,653 requests an hour.
func TestPlanCountsRefreshesAsTheyRun(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	const chA, chB = "UCfakeCAPACITY0000000002", "UCfakeCAPACITY0000000003"
	for id, tier := range map[string]policy.Tier{chA: policy.A, chB: policy.B} {
		if err := registry.List(ctx, f.pool, nil, id, registry.Input{Input: id, Tier: tier}); err != nil {
			t.Fatal(err)
		}
	}
	f.exec(`DELETE FROM schedule`)
	f.exec(`INSERT INTO usage_hourly (hour, kind, jobs, failures, requests, bytes, blocks, run_ms)
		VALUES (date_trunc('hour', now(), 'UTC'), 'video', 10610, 0, 12653, 0, 0, 0)`)
	f.uploads(policy.A, chA, 138)
	f.uploads(policy.B, chB, 104)

	f.announce(4, false)
	own := f.plan(capacity.Options{})
	near(t, "every refresh by itself", own.DemandByKind["video"], 1840, 40)
	if own.PagesPerHour != 0 {
		t.Errorf("%v requests on pages that stand for nothing", own.PagesPerHour)
	}
	f.announce(4, true)
	r := f.plan(capacity.Options{})
	near(t, "with the pages", r.DemandByKind["video"], 1141, 5)
	near(t, "beside the measured requests", r.DemandByKind["video"], 1066, 107) // within a tenth
	near(t, "beside the measured jobs", r.DemandByKind["video"]*10610/12653, 1037, 104)
	near(t, "what the pages save", r.PagesPerHour, own.DemandByKind["video"]-r.DemandByKind["video"], 0.01)
	near(t, "comment checks", r.DemandByKind["comments"], own.DemandByKind["comments"], 0.01)
	near(t, "fixed", r.FixedPerHour, own.FixedPerHour-r.PagesPerHour, 0.01)
	if r.RecommendedIPs >= own.RecommendedIPs {
		t.Errorf("recommended IPs %d with the pages, %d without", r.RecommendedIPs, own.RecommendedIPs)
	}
}

// Each video's share of refreshes that run, by how its two intervals fit, and
// the jobs whose refreshes all run.
func TestPlanRefreshesBetweenChecks(t *testing.T) {
	const chA, chC = "UCfakeCAPACITY0000000002", "UCfakeCAPACITY0000000001"
	const hour = time.Hour
	f := setup(t)
	if err := registry.List(context.Background(), f.pool, nil, chA, registry.Input{Input: chA, Tier: policy.A}); err != nil {
		t.Fatal(err)
	}
	f.announce(1, true)
	for _, c := range []struct {
		name            string
		refresh, checks time.Duration
		change          string
		want            float64 // refreshes a day, if every page stood for a reading
	}{
		{"one between two checks", hour / 2, hour, "", 24},
		{"the check a little later than planned", hour / 2, hour + time.Minute, "", 24 / (61.0 / 60)},
		{"one between two checks, the second waits", 2 * hour, 3 * hour, "", 8},
		{"none: they come together", 6 * hour, 6 * hour, "", 0},
		{"none: checks come more often", 6 * hour, 2 * hour, "", 0},
		{"none: checks come far more often", 24 * hour, hour, "", 0},
		{"three of four", 6 * hour, 24 * hour, "", 3},
		{"six of seven", 24 * hour, 7 * 24 * hour, "", 6.0 / 7},
		{"no comment check", hour, 0, "", 24},
		{"a dead comment check", hour, hour, `UPDATE schedule SET dead_at = now() WHERE kind = 'comments'`, 24},
		{"comments never read yet", hour, hour, `UPDATE schedule SET last_ok = NULL WHERE kind = 'comments'`, 24},
		{"an older video's first comment check, in spare time", hour, hour, `UPDATE schedule SET priority = 3 WHERE kind = 'comments'`, 24},
		{"a live stream", hour, hour, `UPDATE schedule SET priority = 0 WHERE kind = 'video'`, 24},
		{"another video's comment check", hour, hour, `UPDATE schedule SET entity_id = 'fakeOTHER' WHERE kind = 'comments'`, 24},
	} {
		t.Run(c.name, func(t *testing.T) {
			f.t = t
			f.exec(`DELETE FROM schedule`)
			f.repeats("video", "fakeV", chA, 2, 1, c.refresh)
			if c.checks > 0 {
				f.repeats("comments", "fakeV", chA, 1, 1, c.checks)
			}
			if c.change != "" {
				f.exec(c.change)
			}
			r := f.plan(capacity.Options{})
			all := float64(24*hour) / float64(c.refresh)
			near(t, "refreshes a day", r.DemandByKind["video"]*24/capacity.Cost["video"], all-0.9*(all-c.want), 0.01)
			near(t, "all of them", (r.DemandByKind["video"]+r.PagesPerHour)*24/capacity.Cost["video"], all, 0.01)
		})
	}

	// Under a stretch both intervals are longer: the share is the same, and
	// the demand is what it would be without the stretch.
	f.t = t
	f.exec(`DELETE FROM schedule`)
	f.repeats("video", "fakeV", chC, 2, 1, 2*4*hour)
	f.repeats("comments", "fakeV", chC, 1, 1, 2*8*hour)
	f.setStretch(2)
	r := f.plan(capacity.Options{})
	near(t, "tier C's refreshes a day, without the stretch", r.DemandByKind["video"]*24/capacity.Cost["video"], 6-0.9*3, 0.01)
	near(t, "on pages", r.PagesPerHour*24/capacity.Cost["video"], 0.9*3, 0.01)
}

// The share of the IPs' limit that the plan may fill is a setting. A plan
// that asks for more than that still slows tier C, and the IPs it recommends
// don't change with the setting.
func TestPlanTargetUse(t *testing.T) {
	f := setup(t)
	full := 2 * 3600 / 4.7
	r := f.plan(capacity.Options{TargetUse: 0.9})
	near(t, "supply at 90%", r.SupplyPerHour, full*0.9, 0.01)
	near(t, "the share", r.TargetUse, 0.9, 0)
	near(t, "the default share", f.first.TargetUse, 0.7, 0)
	// 1,000 of comment scans fit beside the 202 of fixed work: 1,379.
	near(t, "stretch at 90%", r.Stretch, 1, 0)
	if r.RecommendedIPs != f.first.RecommendedIPs {
		t.Errorf("recommended IPs %d at 90%%, %d at 70%%; the advice must not depend on the setting", r.RecommendedIPs, f.first.RecommendedIPs)
	}
	// Twice the comment scans don't: 2,000 / (1,379 - 202) = 1.7, one step.
	f.exec(`INSERT INTO usage_hourly (hour, kind, jobs, failures, requests, bytes, blocks, run_ms)
		VALUES (date_trunc('hour', now(), 'UTC'), 'comments', 100, 0, 800, 0, 0, 0)`)
	f.setStretch(1)
	near(t, "the first step", f.plan(capacity.Options{TargetUse: 0.9}).Stretch, 1.5, 0.001)
	// Fixed work alone over the limit: slowed further each hour, to 8 times.
	f.exec(`INSERT INTO schedule (kind, entity_id, priority, due_at)
		SELECT 'search', 'fake more ' || i, 2, now() + make_interval(secs => i * 10) FROM generate_series(0, 7999) i`)
	f.setStretch(1)
	for i := range 6 {
		r = f.plan(capacity.Options{TargetUse: 0.9})
		if i == 0 {
			near(t, "over the limit, the first step", r.Stretch, 1.5, 0.001)
		}
	}
	near(t, "over the limit", r.Stretch, capacity.MaxStretch, 0.001)
}

// More IPs alone make no more requests: the plan also counts what the jobs
// that run at once make, by the last day, and takes the smaller.
func TestPlanCountsTheJobsToo(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	ips := 2 * 3600 / 4.7 * 0.7 // 1,072
	announce := func(name string, jobs, pictures int) {
		t.Helper()
		if err := capacity.Announce(ctx, f.pool, name, capacity.Worker{Proxies: 2, IntervalS: 4, Jobs: jobs, PictureJobs: pictures, At: f.at}); err != nil {
			t.Fatal(err)
		}
	}
	// used adds busy hours of the last day: requests made and hours run.
	used := func(kind string, requests, hours float64) {
		t.Helper()
		f.exec(fmt.Sprintf(`INSERT INTO usage_hourly (hour, kind, jobs, failures, requests, bytes, blocks, run_ms)
			VALUES (date_trunc('hour', now() - interval '2 hours', 'UTC'), '%s', 1, 0, %f, 0, 0, %f)`, kind, requests, hours*3.6e6))
	}
	limits := func(what string, r capacity.Report, jobs, supply float64, recommended int) {
		t.Helper()
		near(t, what+": by IPs", r.IPsPerHour, ips, 0.01)
		near(t, what+": by jobs", r.JobsPerHour, jobs, 0.01)
		near(t, what+": supply", r.SupplyPerHour, supply, 0.01)
		if r.RecommendedJobs != recommended {
			t.Errorf("%s: %d jobs recommended; want %d", what, r.RecommendedJobs, recommended)
		}
	}
	plan := func(o capacity.Options) capacity.Report {
		f.setStretch(1) // each plan on its own
		return f.plan(o)
	}
	limits("nothing measured", f.first, 0, ips, 0)
	announce("w1", 4, 1)
	used("search", 900, 9) // pictures don't count, so this is under 10 hours
	used("media", 50000, 10)
	limits("under 10 hours measured", plan(capacity.Options{}), 0, ips, 0)
	used("video", 1100, 11) // 2,000 requests in 20 job-hours: 100 an hour
	r := plan(capacity.Options{})
	near(t, "requests of a job-hour", r.PerJobHour, 100, 0.01)
	// 4 jobs make 400, at 90% of their time 360. The 1,200 asked for need
	// 13.4 jobs, and the one for pictures.
	need := int(math.Ceil(r.DemandPerHour/90)) + 1
	limits("4 jobs", r, 360, 360, need)
	if need != 15 || r.Stretch != 1.5 {
		t.Errorf("%d jobs needed, stretch %v; want 15, and refreshes slowed", need, r.Stretch)
	}
	if r.RecommendedIPs != f.first.RecommendedIPs {
		t.Errorf("recommended IPs %d; want %d as before", r.RecommendedIPs, f.first.RecommendedIPs)
	}
	near(t, "the setting is for the IPs", plan(capacity.Options{TargetUse: 0.9}).SupplyPerHour, 360, 0.01)
	announce("w1", 20, 1)
	limits("20 jobs", plan(capacity.Options{}), 1800, ips, need)
	// Each kind counts at its own pace: the comments asked for take 2 hours
	// for 100 requests, so the same jobs make less of them. A kind that ran
	// for under an hour counts at the pace of all together, 2,105 in 22.5.
	announce("w1", 4, 1)
	used("comments", 100, 2)
	used("rss", 5, 0.5)
	r = plan(capacity.Options{})
	slow := r.DemandByKind["comments"]
	pace := r.DemandPerHour / (slow/50 + r.DemandByKind["search"]/100 + (r.DemandPerHour-slow-r.DemandByKind["search"])/(2105/22.5))
	near(t, "requests of a job-hour, by kind", r.PerJobHour, pace, 0.001)
	limits("slow comments", r, 4*pace*0.9, 4*pace*0.9, int(math.Ceil(r.DemandPerHour/pace/0.9))+1)
	if pace > 60 {
		t.Errorf("%.1f requests a job-hour; want it near the comments' 50", pace)
	}
	// A second worker that doesn't say how many jobs it runs: IPs only.
	announce("w2", 0, 0)
	ips *= 2
	limits("one doesn't say", plan(capacity.Options{}), 0, ips, 0)
}
