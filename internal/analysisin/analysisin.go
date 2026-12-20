// Package analysisin reads what analysis publishes for the collectors
// (contracts v1.3.0 to v1.7.0), while the relay holds the lease:
//
//   - analysis.keyword_variants.v1: its variants of each keyword on the
//     shared list (Iraqi dialect spellings, Arabizi, nicknames,
//     misspellings, Kurdish, hashtags), which join yts's keywords (the
//     owner, 20 December: expanded variants);
//   - analysis.candidate_score.v1: its score of yts's discovery candidates,
//     which orders the candidate checks still waiting (high first, low
//     last); nothing is dropped;
//   - analysis.discovered_keywords.v1 (contracts v1.7.0): extra search
//     terms it finds next to the tracked brands (the owner, D-094 and
//     REQ-027), matched and searched like variants at lower trust than the
//     owner's list, until they expire or a tombstone stops them.
//
// Nothing is logged that names a keyword: the list says who is monitored.
package analysisin

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	contracts "github.com/abdullah95k/securebrand-contracts"
	analysisv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/analysis/v1"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/twmb/franz-go/pkg/kgo"
	"google.golang.org/protobuf/proto"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/kwstore"
)

// TopicKeywordVariants is analysis's compacted variants topic, keyed by the
// source keyword's contracts.KeywordID.
const TopicKeywordVariants = "analysis.keyword_variants.v1"

// DefaultGroup is yts's consumer group on analysis's topics.
const DefaultGroup = "yts-analysis"

// TopicCandidateScore is analysis's compacted score topic, keyed as the
// candidate is ("yt:account:<channel ID>" for YouTube's).
const TopicCandidateScore = "analysis.candidate_score.v1"

// Topics are the topics the consumer reads.
func Topics() []string {
	return []string{TopicKeywordVariants, TopicCandidateScore, TopicDiscoveredKeywords}
}

// Consumer takes analysis's messages into yts.
type Consumer struct {
	Pool *pgxpool.Pool
	Log  *slog.Logger
}

// Result says what Process did with one record.
type Result string

const (
	Applied Result = "applied" // a keyword's variants replaced, a candidate's score or a discovered keyword kept
	Dropped Result = "dropped" // a tombstone: a keyword's variants, a candidate's score or a discovered keyword removed
	Older   Result = "older"   // older than what is kept: nothing changed
	Skipped Result = "skipped" // another platform's candidate, or one yts doesn't have
	Invalid Result = "invalid" // not a usable message: skipped
)

// Process takes one record.
func (c *Consumer) Process(ctx context.Context, r *kgo.Record) (Result, error) {
	switch r.Topic {
	case TopicKeywordVariants:
		return c.variants(ctx, r)
	case TopicCandidateScore:
		return c.score(ctx, r)
	case TopicDiscoveredKeywords:
		return c.discovered(ctx, r)
	}
	return Invalid, nil
}

func (c *Consumer) variants(ctx context.Context, r *kgo.Record) (Result, error) {
	// A tombstone: the keyword left the shared list.
	if len(r.Value) == 0 {
		if !contracts.ValidKeywordID(string(r.Key)) {
			return Invalid, nil
		}
		_, err := kwstore.DropVariants(ctx, c.Pool, string(r.Key))
		return Dropped, err
	}
	var m analysisv1.KeywordVariants
	if err := proto.Unmarshal(r.Value, &m); err != nil {
		return Invalid, nil
	}
	s := kwstore.VariantSet{
		KeywordID: m.GetKeywordId(), Spelling: m.GetSpelling(), Language: m.GetLanguage(),
		Version: m.GetVersion(), InputHash: m.GetInputHash(), EventID: m.GetEventId(),
	}
	if t := m.GetGeneratedAt(); t != nil {
		at := t.AsTime()
		s.GeneratedAt = &at
	}
	for _, v := range m.GetVariants() {
		s.Variants = append(s.Variants, kwstore.Variant{
			KeywordID: v.GetKeywordId(), Spelling: v.GetSpelling(), Language: v.GetLanguage(), Kind: KindName(v.GetKind()),
			Script: v.GetScript(), Confidence: v.GetConfidence(), Ambiguous: v.GetAmbiguous(),
		})
	}
	res, err := kwstore.SetVariants(ctx, c.Pool, s)
	switch {
	case errors.Is(err, kwstore.ErrBadKeywordID):
		return Invalid, nil
	case err != nil:
		return "", err
	case !res.Applied:
		return Older, nil
	}
	if res.Skipped > 0 {
		c.Log.Warn("analysis variants: spellings left out (no letters, or an ID that isn't KeywordID's)", "event_id", m.GetEventId(), "skipped", res.Skipped)
	}
	return Applied, nil
}

// KindName is a variant kind's name as yts stores it: the enum's name in
// lower case without its prefix ("dialect"); unspecified is "other".
func KindName(k analysisv1.VariantKind) string {
	if k == analysisv1.VariantKind_VARIANT_KIND_UNSPECIFIED {
		return "other"
	}
	n := strings.ToLower(strings.TrimPrefix(k.String(), "VARIANT_KIND_"))
	if n == "" || strings.ContainsAny(n, "0123456789") { // a kind newer than this build
		return "other"
	}
	return n
}

// Consume reads until ctx ends or a record can't be recorded (then it
// returns the error without committing, and the caller starts a new client,
// which reads from the last commit). Offsets are committed after each batch
// is recorded.
func (c *Consumer) Consume(ctx context.Context, cl *kgo.Client) error {
	for ctx.Err() == nil {
		fetches := cl.PollFetches(ctx)
		if ctx.Err() != nil {
			return nil
		}
		fetches.EachError(func(topic string, p int32, err error) {
			c.Log.Warn("reading analysis's topics", "topic", topic, "partition", p, "err", err)
		})
		var procErr error
		counts := map[Result]int{}
		fetches.EachRecord(func(r *kgo.Record) {
			if procErr != nil {
				return
			}
			res, err := c.Process(ctx, r)
			if err != nil {
				procErr = fmt.Errorf("analysisin: %w", err)
				return
			}
			counts[res]++
		})
		if procErr != nil {
			return procErr
		}
		if n := counts[Applied] + counts[Dropped] + counts[Invalid]; n > 0 {
			c.Log.Info("read from analysis (keyword variants, candidate scores, discovered keywords)", "applied", counts[Applied], "dropped", counts[Dropped],
				"older", counts[Older], "skipped", counts[Skipped], "invalid", counts[Invalid])
		}
		if err := cl.CommitUncommittedOffsets(ctx); err != nil && ctx.Err() == nil {
			return fmt.Errorf("analysisin: committing: %w", err)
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
			c.Log.Warn("reading analysis's topics failed; starting again", "err", err)
			select {
			case <-ctx.Done():
			case <-time.After(30 * time.Second):
			}
		}
	}
}
