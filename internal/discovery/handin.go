package discovery

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/found"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/innertube"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/phase0"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/privacy"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/proxypool"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/queue"
)

// SourceHandIn is the candidates' source for channels another collector
// handed in.
const SourceHandIn = found.SourceHandIn

// HandOff is who handed a candidate in, and how they found it.
type HandOff = found.HandOff

// Target is what a hand-off names on YouTube: a channel ID when it gives
// one, otherwise a handle or address to resolve. Both empty: nothing usable.
func Target(id, nativeID, handle, address string) (channelID, input string) {
	for _, s := range []string{nativeID, strings.TrimPrefix(id, "yt:account:")} {
		if isChannelID(s) {
			return s, ""
		}
	}
	if address != "" {
		if u, err := url.Parse(address); err == nil {
			host := strings.TrimPrefix(strings.ToLower(u.Host), "www.")
			host = strings.TrimPrefix(host, "m.")
			if host == "youtube.com" {
				segs := strings.Split(strings.Trim(u.Path, "/"), "/")
				switch {
				case len(segs) >= 2 && segs[0] == "channel" && isChannelID(segs[1]):
					return segs[1], ""
				case len(segs) >= 1 && strings.HasPrefix(segs[0], "@") && len(segs[0]) > 1:
					return "", segs[0]
				case len(segs) >= 2 && (segs[0] == "c" || segs[0] == "user") && segs[1] != "":
					return "", "https://www.youtube.com/" + segs[0] + "/" + segs[1]
				}
			}
		}
	}
	if h := strings.TrimSpace(handle); h != "" && !strings.ContainsAny(h, " /") {
		if !strings.HasPrefix(h, "@") {
			h = "@" + h
		}
		return "", h
	}
	return "", ""
}

func isChannelID(s string) bool { return found.IsChannelID(s) }

// HandIn makes channelID a candidate handed in by h, unless it is listed or
// erased, and queues its check (P3). A candidate already waiting counts the
// hand-off as another sighting. It reports whether the candidate is new.
func HandIn(ctx context.Context, pool *pgxpool.Pool, sup *privacy.Suppressor, channelID string, h HandOff, now time.Time) (bool, error) {
	return found.Channel(ctx, pool, sup, channelID, found.SourceHandIn, &h, now)
}

// HandInInput keeps a handed-in handle or address and queues its
// resolution (P3), once per input.
func HandInInput(ctx context.Context, pool *pgxpool.Pool, input string, h HandOff, now time.Time) error {
	return found.Input(ctx, pool, input, h.By, h.From, h.Source, now)
}

// handIn resolves a handed-in handle or address to a channel and hands the
// channel in.
func (r *Runner) handIn(ctx context.Context, j queue.Job) (time.Time, error) {
	var h HandOff
	var from, source *string
	var done *time.Time
	err := r.Pool.QueryRow(ctx, `SELECT found_by, from_platform, source, resolved_at FROM candidate_inputs WHERE input = $1`,
		j.EntityID).Scan(&h.By, &from, &source, &done)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && done != nil {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, err
	}
	h.From, h.Source = deref(from), deref(source)
	var cost phase0.Cost
	id, err := r.Fetch.Resolve(ctx, j.EntityID, &cost)
	if err != nil {
		if j.Attempts < 5 && retryable(err) {
			return time.Time{}, err
		}
		_, uerr := r.Pool.Exec(ctx, `UPDATE candidate_inputs SET resolved_at = $2, error = left($3, 300) WHERE input = $1`,
			j.EntityID, r.now(), err.Error())
		return time.Time{}, uerr
	}
	if _, err := r.Pool.Exec(ctx, `UPDATE candidate_inputs SET resolved_at = $2, channel_id = $3, error = NULL WHERE input = $1`,
		j.EntityID, r.now(), id); err != nil {
		return time.Time{}, err
	}
	if h.By == found.Own { // yts's own find: a link or a mention
		_, err = found.Channel(ctx, r.Pool, r.Sup, id, h.Source, nil, r.now())
		return time.Time{}, err
	}
	_, err = HandIn(ctx, r.Pool, r.Sup, id, h, r.now())
	return time.Time{}, err
}

// retryable: blocks, proxy trouble, timeouts and server errors are tried
// again; "not found" and "not a channel" are answers.
func retryable(err error) bool {
	if errors.Is(err, innertube.ErrNotFound) {
		return false
	}
	return errors.Is(err, innertube.ErrBlocked) || errors.Is(err, proxypool.ErrParked) || errors.Is(err, proxypool.ErrNoProxy) ||
		errors.Is(err, context.DeadlineExceeded) || errors.Unwrap(err) != nil || strings.Contains(err.Error(), "HTTP 5")
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
