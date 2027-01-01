package collect_test

import (
	"context"
	"testing"
	"time"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/collect"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/policy"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/queue"
)

// fewer is what the owner may choose: tier A's new videos once an hour, those
// of 7 to 30 days once a day.
var fewer = policy.Refresh{New: time.Hour, Month: 24 * time.Hour}

// Both readings, the video's own and the comment check's page, bring the next
// one after the interval chosen: in tier A, at the two ages, and never for a
// client's channel or a stream about to start.
func TestFewerReadingsOnlyWhereChosen(t *testing.T) {
	const day = 24 * time.Hour
	const hot = `INSERT INTO hot_channels (channel_id, kind, tier) VALUES ('` + chID + `', 'core', 'A')`
	for name, c := range map[string]struct {
		tier      string
		age       time.Duration
		sql       string
		was, want time.Duration
		ownOnly   bool // the comment check's page never stands for its reading
	}{
		"new":                       {"A", 10 * time.Hour, "", 30 * time.Minute, time.Hour, false},
		"five days old":             {"A", 5 * day, "", 6 * time.Hour, 6 * time.Hour, false},
		"ten days old":              {"A", 10 * day, "", 6 * time.Hour, day, false},
		"forty days old":            {"A", 40 * day, "", 7 * day, 7 * day, false},
		"new, tier B":               {"B", 10 * time.Hour, "", 2 * time.Hour, 2 * time.Hour, false},
		"ten days old, tier B":      {"B", 10 * day, "", 12 * time.Hour, 12 * time.Hour, false},
		"new, a client's":           {"A", 10 * time.Hour, hot, 30 * time.Minute, 30 * time.Minute, false},
		"ten days old, a client's":  {"A", 10 * day, hot, 6 * time.Hour, 6 * time.Hour, false},
		"new, about to start":       {"A", 10 * time.Hour, `UPDATE videos SET kind = 'live', live_status = 'upcoming'`, 30 * time.Minute, 30 * time.Minute, true},
		"announced ten days before": {"A", 10 * day, `UPDATE videos SET kind = 'live', live_status = 'upcoming'`, 6 * time.Hour, 6 * time.Hour, true},
	} {
		for mode, want := range map[string]time.Duration{"as ever": c.was, "fewer": c.want} {
			t.Run(name+", "+mode, func(t *testing.T) {
				t.Parallel()
				r := newPageRig(t, collect.PagesOn)
				if mode == "fewer" {
					r.svc.Refresh = fewer
				}
				r.published(t, c.age)
				r.exec(t, `UPDATE channels SET tier = $1`, c.tier)
				if c.sql != "" {
					r.exec(t, c.sql)
				}
				clock := time.Now().Truncate(time.Second)
				r.svc.Now = func() time.Time { return clock }
				next, err := r.handler(queue.KindVideo)(context.Background(), queue.Job{Kind: queue.KindVideo, EntityID: pageVid, ChannelID: chID, Priority: queue.P1})
				if err != nil {
					t.Fatal(err)
				}
				if got := next.Sub(clock); got != want {
					t.Errorf("its own reading: the next in %s; want %s", got, want)
				}
				if c.ownOnly {
					return
				}
				// The comment check's page, half an interval later.
				r.exec(t, `UPDATE schedule SET priority = 2, due_at = $1, last_ok = $2, lease_until = NULL WHERE kind = 'video'`, next, clock)
				clock = clock.Add(want / 2)
				r.check(t, queue.KindComments)
				var due time.Time
				if err := r.pool.QueryRow(context.Background(), `SELECT due_at FROM schedule WHERE kind = 'video'`).Scan(&due); err != nil {
					t.Fatal(err)
				}
				if got := due.Sub(clock).Round(time.Minute); got != want { // it may be put a second behind the next comment check
					t.Errorf("the comment check's page: the next in %s; want %s", got, want)
				}
			})
		}
	}
}

// With the comment checks' pages standing for readings, the intervals chosen
// leave a video no readings of its own: what the calculation of 1 January
// counts on. Every reading still comes within its interval and a tenth.
func TestFewerReadingsNeedNoneOfTheirOwn(t *testing.T) {
	for name, c := range map[string]struct {
		age, run, interval time.Duration
		was, commentChecks int
	}{
		"new":          {2 * time.Hour, 10*time.Hour + 20*time.Minute, time.Hour, 10, 10},
		"ten days old": {10 * 24 * time.Hour, 3*24*time.Hour + time.Hour, 24 * time.Hour, 9, 3},
	} {
		for mode, want := range map[string]int{"as ever": c.was, "fewer": 0} {
			t.Run(name+", "+mode, func(t *testing.T) {
				t.Parallel()
				r := newPageRig(t, collect.PagesOn)
				if mode == "fewer" {
					r.svc.Refresh = fewer
				}
				r.published(t, c.age)
				if ran := r.aday(t, c.run, c.interval); ran["video"] != want || ran["comments"] != c.commentChecks {
					t.Errorf("%v; want %d readings of its own and %d comment checks", ran, want, c.commentChecks)
				}
			})
		}
	}
}
