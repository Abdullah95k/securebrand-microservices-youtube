package analysisin_test

import (
	"context"
	"testing"
	"time"

	contracts "github.com/abdullah95k/securebrand-contracts"
	analysisv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/analysis/v1"
	"github.com/twmb/franz-go/pkg/kgo"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/analysisin"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/db/dbtest"
)

// term is a synthetic DiscoveredKeyword message, shaped like the contract's
// sample.
func term(version uint32, spelling string, ambiguous bool) *analysisv1.DiscoveredKeyword {
	return &analysisv1.DiscoveredKeyword{
		EventId: "evt-fake-dk", KeywordId: contracts.KeywordID("fakeplace", "en", spelling), Spelling: spelling,
		Group: "fakeplace", Language: "en", Script: "latin", EntityId: "ent-fakebrand",
		Source: analysisv1.DiscoverySource_DISCOVERY_SOURCE_HASHTAG, Score: 0.8, Ambiguous: ambiguous,
		FirstSeenAt: timestamppb.New(time.Now().Add(-48 * time.Hour)), LastMatchedAt: timestamppb.New(time.Now().Add(-time.Hour)),
		ExpiresAt: timestamppb.New(time.Now().Add(7 * 24 * time.Hour)), DecidedAt: timestamppb.New(time.Now().Add(-time.Hour)),
		Evidence: &analysisv1.DiscoveryEvidence{Items: 40, Authors: 12, Sources: 6, Trend: 2.5},
		Version:  version,
	}
}

func termRecord(t *testing.T, m *analysisv1.DiscoveredKeyword) *kgo.Record {
	t.Helper()
	v, err := proto.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return &kgo.Record{Topic: analysisin.TopicDiscoveredKeywords, Key: []byte(m.GetKeywordId()), Value: v}
}

func TestDiscoveredKeywords(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	c := &analysisin.Consumer{Pool: pool, Log: quiet}
	key := contracts.KeywordID("fakeplace", "en", "#fakeplacetag")
	mismatch := term(1, "#fakeplacetag", false)
	mismatch.Spelling = "fakeother"
	for _, tc := range []struct {
		name string
		r    *kgo.Record
		want analysisin.Result
	}{
		{"a term", termRecord(t, term(2, "#fakeplacetag", false)), analysisin.Applied},
		{"an older one", termRecord(t, term(1, "#fakeplacetag", true)), analysisin.Older},
		{"an ID that isn't its spelling's", termRecord(t, mismatch), analysisin.Invalid},
		{"a bad keyword ID", termRecord(t, &analysisv1.DiscoveredKeyword{KeywordId: "nope"}), analysisin.Invalid},
		{"not a message", &kgo.Record{Topic: analysisin.TopicDiscoveredKeywords, Key: []byte(key), Value: []byte{0xff, 0x01}}, analysisin.Invalid},
	} {
		got, err := c.Process(ctx, tc.r)
		if err != nil || got != tc.want {
			t.Errorf("%s: %q (%v), want %q", tc.name, got, err, tc.want)
		}
	}
	if n := count(t, pool, `SELECT count(*) FROM discovered_keywords WHERE keyword_id = $1 AND version = 2 AND NOT ambiguous
		AND source = 'hashtag' AND entity_id = 'ent-fakebrand' AND evidence_items = 40 AND expires_at > now()`, key); n != 1 {
		t.Error("version 2 is kept, with its source, entity, evidence and expiry")
	}
	if n := count(t, pool, `SELECT count(*) FROM keywords WHERE list_group = 'fakeplace'`); n != 1 {
		t.Error("the term joins its group's keyword")
	}
	// A tombstone stops it.
	if got, err := c.Process(ctx, &kgo.Record{Topic: analysisin.TopicDiscoveredKeywords, Key: []byte(key)}); err != nil || got != analysisin.Dropped {
		t.Errorf("tombstone: %q (%v)", got, err)
	}
	if n := count(t, pool, `SELECT count(*) FROM discovered_keywords`); n != 0 {
		t.Errorf("a tombstone removes the term: %d left", n)
	}
	if got, _ := c.Process(ctx, &kgo.Record{Topic: analysisin.TopicDiscoveredKeywords, Key: []byte("nope")}); got != analysisin.Invalid {
		t.Errorf("a tombstone without a keyword ID: %q", got)
	}
}

func TestSourceName(t *testing.T) {
	for s, want := range map[analysisv1.DiscoverySource]string{
		analysisv1.DiscoverySource_DISCOVERY_SOURCE_HASHTAG:     "hashtag",
		analysisv1.DiscoverySource_DISCOVERY_SOURCE_RISING:      "rising",
		analysisv1.DiscoverySource_DISCOVERY_SOURCE_PINNED:      "pinned",
		analysisv1.DiscoverySource_DISCOVERY_SOURCE_UNSPECIFIED: "other",
		analysisv1.DiscoverySource(99):                          "other",
	} {
		if got := analysisin.SourceName(s); got != want {
			t.Errorf("SourceName(%v) = %q, want %q", s, got, want)
		}
	}
}
