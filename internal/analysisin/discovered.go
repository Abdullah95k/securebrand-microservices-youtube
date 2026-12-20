package analysisin

import (
	"context"
	"errors"
	"strings"
	"time"

	contracts "github.com/abdullah95k/securebrand-contracts"
	analysisv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/analysis/v1"
	"github.com/twmb/franz-go/pkg/kgo"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/kwstore"
)

// TopicDiscoveredKeywords is analysis's compacted topic of discovered
// keywords (contracts v1.7.0; the owner, D-094 and REQ-027), keyed by the
// term's contracts.KeywordID.
const TopicDiscoveredKeywords = "analysis.discovered_keywords.v1"

// discovered keeps one of analysis's discovered keywords, which is then
// matched and searched like a variant at lower trust (kwstore.SetDiscovered),
// or, for a tombstone, stops matching and searching it.
func (c *Consumer) discovered(ctx context.Context, r *kgo.Record) (Result, error) {
	if len(r.Value) == 0 {
		if !contracts.ValidKeywordID(string(r.Key)) {
			return Invalid, nil
		}
		_, err := kwstore.DropDiscovered(ctx, c.Pool, string(r.Key))
		return Dropped, err
	}
	var m analysisv1.DiscoveredKeyword
	if err := proto.Unmarshal(r.Value, &m); err != nil {
		return Invalid, nil
	}
	ev := m.GetEvidence()
	d := kwstore.Discovered{
		KeywordID: m.GetKeywordId(), Spelling: m.GetSpelling(), Group: m.GetGroup(), Language: m.GetLanguage(),
		Script: m.GetScript(), EntityID: m.GetEntityId(), Source: SourceName(m.GetSource()), Score: m.GetScore(),
		Ambiguous: m.GetAmbiguous(), Pinned: m.GetPinned(),
		FirstSeenAt: when(m.GetFirstSeenAt()), LastMatchedAt: when(m.GetLastMatchedAt()), ExpiresAt: when(m.GetExpiresAt()),
		DecidedAt: when(m.GetDecidedAt()),
		Items:     ev.GetItems(), Authors: ev.GetAuthors(), Sources: ev.GetSources(), Trend: ev.GetTrend(),
		Version: m.GetVersion(), EventID: m.GetEventId(),
	}
	kept, err := kwstore.SetDiscovered(ctx, c.Pool, d)
	switch {
	case errors.Is(err, kwstore.ErrBadKeywordID), errors.Is(err, kwstore.ErrBadDiscovered):
		return Invalid, nil
	case err != nil:
		return "", err
	case !kept:
		return Older, nil
	}
	return Applied, nil
}

// SourceName is a discovered keyword's source as yts stores it: the enum's
// name in lower case without its prefix ("hashtag"); unspecified, or a
// source newer than this build, is "other".
func SourceName(s analysisv1.DiscoverySource) string {
	if s == analysisv1.DiscoverySource_DISCOVERY_SOURCE_UNSPECIFIED {
		return "other"
	}
	n := strings.ToLower(strings.TrimPrefix(s.String(), "DISCOVERY_SOURCE_"))
	if n == "" || strings.ContainsAny(n, "0123456789") {
		return "other"
	}
	return n
}

func when(t *timestamppb.Timestamp) *time.Time {
	if t == nil {
		return nil
	}
	at := t.AsTime()
	return &at
}
