package collect_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/db"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/fakeyt"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/policy"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/queue"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/registry"
)

// Migration 42: a date that a search's "3 weeks ago" gave, and that was
// marked precise to the day, gets the precision of that text; the video's
// next reading comes forward and puts the right date in its place. Dates
// from elsewhere, exact ones and those of the last week stay as they are.
func TestRoughDatesAreMarkedAndReadAgain(t *testing.T) {
	const day = 86400
	rows := []struct {
		id, source     string
		ago, precision int // days before it was first seen; what is stored
		category       any // nil: the player never answered
		wait           time.Duration
		want           int  // the precision after the migration
		forward        bool // its next reading comes forward
		after          int  // the precision after that reading; the date is then the page's, 700 days ago
	}{
		{"fakeRDweek", "web_search", 21, day, "News", 7 * 24 * time.Hour, 7 * day, true, day},
		{"fakeRDmonth", "hashtag_search", 30, day, "News", 7 * 24 * time.Hour, 30 * day, true, day},
		{"fakeRDmonth2", "web_search", 330, day, "News", 7 * 24 * time.Hour, 30 * day, true, day},
		{"fakeRDyear", "trending", 365, day, "News", 30 * 24 * time.Hour, 365 * day, true, day},
		{"fakeRDplayer", "web_search", 730, day, nil, 30 * 24 * time.Hour, 365 * day, true, 0},
		{"fakeRDapi", "api_search", 3, day, "News", 7 * 24 * time.Hour, 2 * day, true, day},
		{"fakeRDsoon", "web_search", 21, day, "News", 30 * time.Minute, 7 * day, false, day},
		{"fakeRDrecent", "web_search", 6, day, "News", 12 * time.Hour, day, false, -1},
		{"fakeRDexact", "web_search", 400, 0, "News", 7 * 24 * time.Hour, 0, false, -1},
		{"fakeRDtab", "tab", 21, day, "News", 7 * 24 * time.Hour, day, false, -1},
	}
	published := time.Now().Add(-700 * 24 * time.Hour)
	c := fakeChannel()
	c.Videos = nil
	for _, v := range rows {
		c.Videos = append(c.Videos, fakeyt.FakeVideo{ID: v.id, Title: "x", Ago: "1 year ago", LengthSec: 60, PublishDate: published.Format(time.RFC3339)})
	}
	r := newRig(t, []fakeyt.FakeChannel{c})
	ctx := context.Background()
	if err := registry.List(ctx, r.pool, nil, chID, registry.Input{Input: chID, Tier: policy.A}); err != nil {
		t.Fatal(err)
	}
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := r.pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`DELETE FROM schedule`)
	for _, v := range rows {
		exec(`INSERT INTO videos (id, channel_id, kind, title, source, first_seen, last_checked, category, published_precision_s, published_at)
			VALUES ($1, $2, 'video', 'x', $3, now() - interval '2 days', now() - interval '2 days', $4, $5,
				now() - interval '2 days' - make_interval(days => $6))`, v.id, chID, v.source, v.category, v.precision, v.ago)
		exec(`INSERT INTO schedule (kind, entity_id, channel_id, priority, due_at) VALUES ('video', $1, $2, 2, now() + $3::interval),
			('comments', $1, $2, 2, now() + interval '20 days')`, v.id, chID, v.wait.String())
	}
	// A job that runs now, and one set aside, keep their time.
	exec(`UPDATE schedule SET lease_until = now() + interval '5 minutes' WHERE kind = 'video' AND entity_id = 'fakeRDmonth2'`)
	exec(`UPDATE schedule SET dead_at = now() WHERE kind = 'video' AND entity_id = 'fakeRDmonth'`)
	before := map[string]string{}
	state := func(id string) string {
		t.Helper()
		var s string
		if err := r.pool.QueryRow(ctx, `SELECT concat_ws(' ', v.published_at, (SELECT due_at FROM schedule WHERE kind = 'comments' AND entity_id = v.id))
			FROM videos v WHERE id = $1`, id).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	for _, v := range rows {
		before[v.id] = state(v.id)
	}
	sql, err := db.MigrationSQL(42)
	if err != nil {
		t.Fatal(err)
	}
	exec(sql)
	for _, v := range rows {
		if v.id == "fakeRDmonth" || v.id == "fakeRDmonth2" {
			v.forward = false
		}
		var got int
		var in time.Duration
		if err := r.pool.QueryRow(ctx, `SELECT v.published_precision_s, s.due_at - now() FROM videos v
			JOIN schedule s ON s.kind = 'video' AND s.entity_id = v.id WHERE v.id = $1`, v.id).Scan(&got, &in); err != nil {
			t.Fatal(err)
		}
		forward := in > 59*time.Minute && in < 13*time.Hour
		if got != v.want || v.forward != (forward && v.wait > 13*time.Hour) || !v.forward && (in-v.wait).Abs() > time.Minute {
			t.Errorf("%s: precision %d, next reading in %v; want %d, brought forward: %t", v.id, got, in, v.want, v.forward)
		}
		if state(v.id) != before[v.id] {
			t.Errorf("%s: the migration must change no date and no comment job", v.id)
		}
		if v.after < 0 {
			continue
		}
		if _, err := r.svc.Handlers()[queue.KindVideo](ctx, queue.Job{Kind: queue.KindVideo, EntityID: v.id, ChannelID: chID, Priority: queue.P2}); err != nil {
			t.Fatal(err)
		}
		var off float64
		if err := r.pool.QueryRow(ctx, `SELECT published_precision_s, abs(EXTRACT(EPOCH FROM published_at - $2::timestamptz)) / 86400
			FROM videos WHERE id = $1`, v.id, published).Scan(&got, &off); err != nil {
			t.Fatal(err)
		}
		if got != v.after || off > 1 {
			t.Errorf("%s after its reading: precision %d, %.1f days off; want %d and the page's date", v.id, got, off, v.after)
		}
	}
	if n, want := r.count(t, `SELECT count(*) FROM videos WHERE published_precision_s > 86400`), 0; n != want {
		t.Error(fmt.Sprint(n, " rough dates left after the readings"))
	}
}
