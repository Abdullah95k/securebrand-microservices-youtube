// Package handin reads discovery.candidate.v1 for candidates that the
// platform's other collectors found on YouTube (a channel linked from an
// Instagram bio, say) and hands them to yts's candidate check (the owner, 20
// December: discovery made more complete). Candidates for other platforms,
// and yts's own, are skipped.
package handin

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	discoveryv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/discovery/v1"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/twmb/franz-go/pkg/kgo"
	"google.golang.org/protobuf/proto"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/discovery"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/privacy"
)

// Topic is the contract's candidates topic.
const Topic = "discovery.candidate.v1"

// DefaultGroup is yts's consumer group on it.
const DefaultGroup = "yts-discovery"

// Consumer takes candidates aimed at YouTube.
type Consumer struct {
	Pool *pgxpool.Pool
	Sup  *privacy.Suppressor
	Log  *slog.Logger
	Now  func() time.Time
}

func (c *Consumer) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

// Result says what Process did with one candidate.
type Result string

const (
	Skipped    Result = "skipped"    // another platform's, yts's own, or nothing usable
	HandedIn   Result = "handed_in"  // a channel ID, now a candidate (or counted again)
	ToResolve  Result = "to_resolve" // a handle or address, queued to resolve
	NotChanged Result = "unchanged"  // listed, erased, or already waiting
)

// Process hands one candidate in.
func (c *Consumer) Process(ctx context.Context, m *discoveryv1.Candidate) (Result, error) {
	if m.GetTargetPlatform() != "yt" || m.GetFoundBy() == "yts" || m.GetFoundBy() == "" {
		return Skipped, nil
	}
	a := m.GetAccount()
	id, input := discovery.Target(a.GetId(), a.GetNativeId(), a.GetHandle(), a.GetUrl())
	h := discovery.HandOff{By: m.GetFoundBy(), From: m.GetSourcePlatform(), Source: m.GetSource().String()}
	switch {
	case id != "":
		isNew, err := discovery.HandIn(ctx, c.Pool, c.Sup, id, h, c.now())
		if err != nil {
			return "", err
		}
		if isNew {
			return HandedIn, nil
		}
		return NotChanged, nil
	case input != "":
		return ToResolve, discovery.HandInInput(ctx, c.Pool, input, h, c.now())
	}
	return Skipped, nil
}

// Consume reads candidates until ctx ends or one can't be recorded (then it
// returns the error without committing, and the caller starts a new
// client, which reads from the last commit). Offsets are committed after
// each batch is recorded.
func (c *Consumer) Consume(ctx context.Context, cl *kgo.Client) error {
	for ctx.Err() == nil {
		fetches := cl.PollFetches(ctx)
		if ctx.Err() != nil {
			return nil
		}
		fetches.EachError(func(topic string, p int32, err error) {
			c.Log.Warn("reading candidates", "topic", topic, "partition", p, "err", err)
		})
		var procErr error
		counts := map[Result]int{}
		fetches.EachRecord(func(r *kgo.Record) {
			if procErr != nil {
				return
			}
			var m discoveryv1.Candidate
			if err := proto.Unmarshal(r.Value, &m); err != nil {
				c.Log.Warn("a record that isn't a Candidate: skipped", "offset", r.Offset, "err", err)
				return
			}
			res, err := c.Process(ctx, &m)
			if err != nil {
				procErr = fmt.Errorf("handin: %w", err)
				return
			}
			counts[res]++
		})
		if procErr != nil {
			return procErr
		}
		if n := counts[HandedIn] + counts[ToResolve]; n > 0 {
			c.Log.Info("candidates handed in by other collectors", "channels", counts[HandedIn], "to_resolve", counts[ToResolve])
		}
		if err := cl.CommitUncommittedOffsets(ctx); err != nil && ctx.Err() == nil {
			return fmt.Errorf("handin: committing: %w", err)
		}
	}
	return nil
}

// Run reads with clients from newClient until ctx ends, starting again 30
// seconds after a failure.
func (c *Consumer) Run(ctx context.Context, newClient func() (*kgo.Client, error)) {
	for ctx.Err() == nil {
		cl, err := newClient()
		if err == nil {
			err = c.Consume(ctx, cl)
			cl.Close()
		}
		if err != nil && ctx.Err() == nil {
			c.Log.Warn("reading candidates from the other collectors failed; starting again", "err", err)
			select {
			case <-ctx.Done():
			case <-time.After(30 * time.Second):
			}
		}
	}
}
