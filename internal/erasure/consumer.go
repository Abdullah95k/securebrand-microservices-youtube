package erasure

// The client service's erasure requests (contracts v1.8.0, the owner's
// D-098), read while the relay holds the lease. A mode setting decides what
// a request does:
//   - off: the topic is not read;
//   - record (the start): the request is kept and what it would change is
//     counted in erasure_audit; nothing is erased;
//   - apply (switched on by the owner in gitops once this is pinned): the
//     account is suppressed at once and a worker erases its personal data
//     at P0. Requests kept while recording are carried out first.
//
// Only YouTube accounts concern yts; a person (subject_type PERSON) names no
// account, and the client service sends each of their accounts in a record
// of its own. A tombstone is ignored: an erasure is never undone. Nothing
// logged names a subject: counts only.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/abdullah95k/securebrand-contracts/conformance"
	lifecyclev1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/lifecycle/v1"
	"github.com/twmb/franz-go/pkg/kgo"
	"google.golang.org/protobuf/proto"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/found"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/metrics"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/outbox"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/privacy"
)

// Topic is the client service's compacted erasure topic, keyed by the
// subject's ID and kept for good.
const Topic = "lifecycle.erasure.v1"

// DefaultGroup is yts's consumer group on it.
const DefaultGroup = "yts-erasure"

// Platform is yts's platform code: only its accounts are erased here.
const Platform = "yt"

// The modes.
const (
	ModeOff    = "off"
	ModeRecord = "record"
	ModeApply  = "apply"
)

// ValidMode reports whether m is one of the modes.
func ValidMode(m string) bool { return m == ModeOff || m == ModeRecord || m == ModeApply }

// Consumer reads lifecycle.erasure.v1.
type Consumer struct {
	Service *Service
	Mode    string // record or apply
	Options conformance.Options
	Log     *slog.Logger
	Metrics *metrics.Registry // nil: none
}

// Result says what Process did with one record.
type Result string

const (
	Accepted   Result = "accepted"          // apply: the account is suppressed and its erasure queued
	Recorded   Result = "recorded"          // record: kept and counted, nothing erased
	NotYouTube Result = "not_youtube"       // another platform's account
	Person     Result = "person"            // a person: their accounts come in records of their own
	Tombstone  Result = "tombstone"         // ignored: an erasure is never undone
	Invalid    Result = "invalid"           // not a usable request: skipped; in apply mode answered "refused" if it says which request it is
	Taken      Result = "replacement_taken" // apply: refused, the replacement already stands for another account
)

const prefix = Platform + ":account:"

// Process takes one record.
func (c *Consumer) Process(ctx context.Context, r *kgo.Record) (Result, error) {
	if len(r.Value) == 0 {
		return Tombstone, nil
	}
	var m lifecyclev1.Erasure
	if err := proto.Unmarshal(r.Value, &m); err != nil {
		return Invalid, nil
	}
	if m.GetSubjectType() == lifecyclev1.SubjectType_SUBJECT_TYPE_ACCOUNT && m.GetPlatform() != Platform {
		return NotYouTube, nil
	}
	if err := conformance.Erasure(&m, c.Options); err != nil {
		return Invalid, c.refuseInvalid(ctx, &m)
	}
	if m.GetSubjectType() == lifecyclev1.SubjectType_SUBJECT_TYPE_PERSON {
		return Person, nil
	}
	subject := strings.TrimPrefix(m.GetSubjectId(), prefix)
	replacement := strings.TrimPrefix(m.GetReplacementId(), prefix)
	if !strings.HasPrefix(m.GetSubjectId(), prefix) || !found.IsChannelID(subject) || !privacy.IsReplacement(replacement) {
		return Invalid, c.refuseInvalid(ctx, &m)
	}
	sub := Subject{ID: subject, Replacement: replacement, RequestRef: m.GetRequestId(), EventID: m.GetEventId(),
		OrderRef: m.GetOwnerOrderRef()}
	if t := m.GetRequestedAt(); t != nil {
		sub.RequestedAt = t.AsTime()
	}
	if c.Mode == ModeApply {
		_, err := c.Service.Accept(ctx, sub)
		switch {
		case errors.Is(err, ErrReplacementTaken):
			return Taken, nil
		case err != nil:
			return "", err
		}
		return Accepted, nil
	}
	if _, err := c.Service.Record(ctx, sub); err != nil {
		return "", err
	}
	return Recorded, nil
}

// refuseInvalid answers a record for a YouTube account that isn't a usable
// request, in apply mode, if its reference can key an answer; else it is
// only counted.
func (c *Consumer) refuseInvalid(ctx context.Context, m *lifecyclev1.Erasure) error {
	if c.Mode != ModeApply || m.GetSubjectType() != lifecyclev1.SubjectType_SUBJECT_TYPE_ACCOUNT ||
		!answerable(m.GetRequestId(), strings.TrimPrefix(m.GetSubjectId(), prefix), strings.TrimPrefix(m.GetReplacementId(), prefix)) {
		return nil
	}
	return outbox.New(ctx, c.Service.now()).ErasureOutcome(ctx, c.Service.Pool, m.GetRequestId(), outbox.OutcomeInvalid)
}

// Consume reads until ctx ends or a request can't be kept (then it returns
// the error without committing, and the caller starts a new client, which
// reads from the last commit). Offsets are committed after each batch is
// kept.
func (c *Consumer) Consume(ctx context.Context, cl *kgo.Client) error {
	for ctx.Err() == nil {
		fetches := cl.PollFetches(ctx)
		if ctx.Err() != nil {
			return nil
		}
		fetches.EachError(func(topic string, p int32, err error) {
			c.Log.Warn("reading the erasure requests", "topic", topic, "partition", p, "err", err)
		})
		var procErr error
		counts := map[Result]int{}
		fetches.EachRecord(func(r *kgo.Record) {
			if procErr != nil {
				return
			}
			res, err := c.Process(ctx, r)
			if err != nil {
				procErr = fmt.Errorf("erasure: %w", err)
				return
			}
			counts[res]++
		})
		if procErr != nil {
			return procErr
		}
		total := 0
		for res, n := range counts {
			total += n
			if c.Metrics != nil {
				c.Metrics.Add("yt_erasure_records_total", "Erasure requests read from lifecycle.erasure.v1, by what was done with them",
					map[string]string{"result": string(res)}, float64(n))
			}
		}
		if total > 0 {
			c.Log.Info("erasure requests read", "mode", c.Mode, "accepted", counts[Accepted], "recorded", counts[Recorded],
				"not_youtube", counts[NotYouTube], "person", counts[Person], "tombstone", counts[Tombstone], "invalid", counts[Invalid],
				"replacement_taken", counts[Taken])
		}
		if err := cl.CommitUncommittedOffsets(ctx); err != nil && ctx.Err() == nil {
			return fmt.Errorf("erasure: committing: %w", err)
		}
	}
	return nil
}

// Run reads with clients from newClient until ctx ends, starting again 30
// seconds after a failure. In apply mode it first carries out the requests
// kept while recording.
func (c *Consumer) Run(ctx context.Context, newClient func() (*kgo.Client, error)) {
	if c.Metrics != nil {
		for _, m := range []string{ModeRecord, ModeApply} {
			v := 0.0
			if m == c.Mode {
				v = 1
			}
			c.Metrics.Set("yt_erasure_mode", "The erasure mode: 1 for the one in force (record: count only; apply: erase)",
				map[string]string{"mode": m}, v)
		}
	}
	started := c.Mode != ModeApply
	for ctx.Err() == nil {
		var err error
		if !started {
			var n int
			if n, err = c.Service.AcceptRecorded(ctx); err == nil {
				started = true
				if n > 0 {
					c.Log.Info("erasure requests kept while recording are now carried out", "requests", n)
				}
			}
		}
		if started {
			var cl *kgo.Client
			if cl, err = newClient(); err == nil {
				err = c.Consume(ctx, cl)
				cl.Close()
			}
		}
		if err != nil && ctx.Err() == nil {
			c.Log.Warn("reading the erasure requests failed; starting again", "err", err)
			select {
			case <-ctx.Done():
			case <-time.After(30 * time.Second):
			}
		}
	}
}
