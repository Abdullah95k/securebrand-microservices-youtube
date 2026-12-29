package apiunits_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/apiunits"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/db/dbtest"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/ytapi"
)

func TestBudget(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 26, 20, 0, 0, 0, time.UTC) // noon in Los Angeles
	take := func(perDay int, at time.Time, want bool) {
		t.Helper()
		if ok, err := (apiunits.Budget{Pool: pool, PerDay: perDay}).Take(ctx, at, 1); err != nil || ok != want {
			t.Errorf("take of %d a day at %s: %v (err %v); want %v", perDay, at.Format(time.DateTime), ok, err, want)
		}
	}
	take(0, now, false)
	take(2, now, true)
	take(2, now, true)
	take(2, now, false)
	take(3, now, true) // a limit raised counts on the same day
	take(1, now, false)
	var used, limit int
	if err := pool.QueryRow(ctx, `SELECT used, cap FROM api_units`).Scan(&used, &limit); err != nil || used != 3 || limit != 1 {
		t.Errorf("used %d of %d (err %v); want 3 of 1", used, limit, err)
	}
	take(2, now.Add(11*time.Hour), false)
	take(2, now.Add(13*time.Hour), true) // after midnight Pacific time
	if ok, err := (apiunits.Budget{PerDay: 5}).Take(ctx, now, 1); ok || err != nil {
		t.Error("no database: no units")
	}
}

// What Google counts by itself has days of its own: used up or refused, it
// leaves the shared units alone, and the other way round.
func TestAllowancesAreApart(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 26, 20, 0, 0, 0, time.UTC)
	stats, shared := apiunits.Budget{Pool: pool, PerDay: 1, Of: apiunits.Stats}, apiunits.Budget{Pool: pool, PerDay: 1}
	for _, b := range []apiunits.Budget{stats, shared} {
		if ok, err := b.Take(ctx, now, 1); err != nil || !ok {
			t.Errorf("%q: %v, %v; want its own unit", b.Of, ok, err)
		}
		if ok, _ := b.Take(ctx, now, 1); ok {
			t.Errorf("%q: a second unit of 1", b.Of)
		}
	}
	stats.PerDay, shared.PerDay = 5, 5
	if _, err := stats.Refused(ctx, now, &ytapi.APIError{Status: 403, Reason: "quotaExceeded"}); err != nil {
		t.Fatal(err)
	}
	if ok, _ := stats.Take(ctx, now, 1); ok {
		t.Error("stats: refused, but taken")
	}
	if ok, err := shared.Take(ctx, now, 1); err != nil || !ok {
		t.Error("the shared units must go on")
	}
}

func TestRefused(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 26, 9, 0, 0, 0, time.UTC) // 1 at night in Los Angeles
	for _, tc := range []struct {
		name    string
		err     error
		refused bool
		again   time.Duration // when calls go on
	}{
		{"the day's quota", &ytapi.APIError{Status: 403, Reason: "quotaExceeded"}, true, 23 * time.Hour},
		{"the key", &ytapi.APIError{Status: 400, Reason: "keyInvalid"}, true, time.Hour},
		{"too fast", &ytapi.APIError{Status: 429, Reason: "rateLimitExceeded"}, true, time.Hour},
		{"Google's own fault", &ytapi.APIError{Status: 503, Reason: "backendError"}, false, 0},
		{"the network", errors.New("reset"), false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := apiunits.Budget{Pool: dbtest.New(t), PerDay: 100}
			take := func(at time.Time, want bool) {
				t.Helper()
				if ok, err := b.Take(ctx, at, 1); err != nil || ok != want {
					t.Errorf("after %s: %v (err %v); want %v", at.Sub(now), ok, err, want)
				}
			}
			take(now, true)
			if refused, err := b.Refused(ctx, now, tc.err); err != nil || refused != tc.refused {
				t.Fatalf("refused %v (err %v)", refused, err)
			}
			if tc.again > 0 {
				take(now, false)
				take(now.Add(tc.again-time.Minute), false)
			}
			take(now.Add(tc.again), true)
		})
	}
}
