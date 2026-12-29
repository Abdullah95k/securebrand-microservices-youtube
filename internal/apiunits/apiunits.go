// Package apiunits keeps the official YouTube Data API within a number of
// units a day, over all processes. Google counts search.list apart from all
// other methods: discovery.Reserve keeps the searches, this package the
// rest (channels.list, videos.list, playlistItems.list; 1 unit a call), and
// videos.batchGetStats, which Google counts by itself too (Stats).
//
// Every use of the API has the website behind it: when the units are used
// up, or Google refuses, Take says no and the caller leaves the work to the
// website.
package apiunits

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/ytapi"
)

// DefaultPerDay leaves 500 of Google's 10,000 units a day for the hourly
// most-popular chart (about 100, counted with the searches) and calls by hand.
const DefaultPerDay = 9500

// refusedFor is how long no call is made after Google refused one for
// another reason than the day's quota: a key switched off, too many calls
// at once.
const refusedFor = time.Hour

// Budget is the day's units.
type Budget struct {
	Pool   *pgxpool.Pool
	PerDay int       // 0: no calls
	Of     Allowance // "": the shared one
}

// Allowance is a number of units a day that Google counts by itself.
type Allowance string

const (
	Shared Allowance = ""      // of all methods without one of their own
	Stats  Allowance = "stats" // of videos.batchGetStats
)

// Table holds the allowance's days.
func (a Allowance) Table() string {
	if a == Stats {
		return "api_stats_units"
	}
	return "api_units"
}

// Take takes units for one call, before it is made. It returns false when
// they would pass PerDay, or while Google refuses.
func (b Budget) Take(ctx context.Context, now time.Time, units int) (bool, error) {
	if b.Pool == nil || units > b.PerDay {
		return false, nil
	}
	day := ytapi.PacificDay(now)
	tag, err := b.Pool.Exec(ctx, `INSERT INTO `+b.Of.Table()+` AS u (day, used, cap) VALUES ($1, $2, $3)
		ON CONFLICT (day) DO UPDATE SET used = u.used + $2, cap = $3, updated_at = now()
		WHERE u.used + $2 <= $3 AND (u.refused_until IS NULL OR u.refused_until <= $4)`, day, units, b.PerDay, now)
	if err != nil || tag.RowsAffected() == 1 {
		return err == nil, err
	}
	_, err = b.Pool.Exec(ctx, `UPDATE `+b.Of.Table()+` SET cap = $2 WHERE day = $1 AND cap <> $2`, day, b.PerDay) // a limit lowered since
	return false, err
}

// Refused notes a call's error when it is a refusal, so that no more calls
// are made for now: until the next quota day when the day's quota is used
// up, else for an hour. Other errors (the network, Google's own faults) are
// not one: it returns false.
func (b Budget) Refused(ctx context.Context, now time.Time, callErr error) (bool, error) {
	var e *ytapi.APIError
	if !errors.As(callErr, &e) || e.Status < 400 || e.Status >= 500 {
		return false, nil
	}
	until := now.Add(refusedFor)
	if e.Reason == "quotaExceeded" || e.Reason == "dailyLimitExceeded" {
		until = now.Add(25 * time.Hour) // the next day has a row of its own
	}
	_, err := b.Pool.Exec(ctx, `UPDATE `+b.Of.Table()+` SET refused_until = $2, refused_reason = left($3, 60), updated_at = now() WHERE day = $1`,
		ytapi.PacificDay(now), until, e.Reason)
	return true, err
}
