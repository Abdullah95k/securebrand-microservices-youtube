package analysisin_test

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	contracts "github.com/abdullah95k/securebrand-contracts"
	analysisv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/analysis/v1"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/twmb/franz-go/pkg/kfake"
	"github.com/twmb/franz-go/pkg/kgo"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/analysisin"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/db/dbtest"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/relay"
)

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

func count(t *testing.T, pool *pgxpool.Pool, sql string, args ...any) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// set is a synthetic KeywordVariants message, shaped like the contract's
// sample.
func set(version uint32, spellings ...string) *analysisv1.KeywordVariants {
	m := &analysisv1.KeywordVariants{
		EventId: "evt-fake-kwv", KeywordId: contracts.KeywordID("fakeplace", "en", "Fakeplace"),
		Spelling: "Fakeplace", Group: "fakeplace", Language: "en", InputHash: "sha256:fake", Version: version,
		GeneratedAt: timestamppb.New(time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)),
	}
	for _, s := range spellings {
		m.Variants = append(m.Variants, &analysisv1.KeywordVariant{
			KeywordId: contracts.KeywordID("fakeplace", "ar-Latn", s), Spelling: s, Language: "ar-Latn",
			Kind: analysisv1.VariantKind_VARIANT_KIND_ARABIZI, Script: "latin", Confidence: 0.9,
		})
	}
	return m
}

func record(t *testing.T, m *analysisv1.KeywordVariants) *kgo.Record {
	t.Helper()
	v, err := proto.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return &kgo.Record{Topic: analysisin.TopicKeywordVariants, Key: []byte(m.GetKeywordId()), Value: v}
}

func TestProcess(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	c := &analysisin.Consumer{Pool: pool, Log: quiet}
	key := contracts.KeywordID("fakeplace", "en", "Fakeplace")
	for _, tc := range []struct {
		name string
		r    *kgo.Record
		want analysisin.Result
	}{
		{"a set", record(t, set(2, "fakeblace", "faykplace")), analysisin.Applied},
		{"an older one", record(t, set(1, "fakeold")), analysisin.Older},
		{"not a message", &kgo.Record{Topic: analysisin.TopicKeywordVariants, Key: []byte(key), Value: []byte{0xff, 0x01}}, analysisin.Invalid},
		{"a bad keyword ID", record(t, &analysisv1.KeywordVariants{KeywordId: "nope"}), analysisin.Invalid},
		{"another topic", &kgo.Record{Topic: "analysis.other.v1", Value: []byte{1}}, analysisin.Invalid},
	} {
		got, err := c.Process(ctx, tc.r)
		if err != nil || got != tc.want {
			t.Errorf("%s: %q (%v), want %q", tc.name, got, err, tc.want)
		}
	}
	if n := count(t, pool, `SELECT count(*) FROM analysis_variants WHERE from_keyword_id = $1 AND kind = 'arabizi' AND lang = 'ar-Latn'`, key); n != 2 {
		t.Errorf("2 Arabizi spellings kept, got %d", n)
	}
	if n := count(t, pool, `SELECT count(*) FROM analysis_variant_sets WHERE keyword_id = $1 AND version = 2 AND event_id = 'evt-fake-kwv'`, key); n != 1 {
		t.Error("the set's version 2 is kept")
	}
	// A tombstone (no value) drops them.
	if got, err := c.Process(ctx, &kgo.Record{Topic: analysisin.TopicKeywordVariants, Key: []byte(key)}); err != nil || got != analysisin.Dropped {
		t.Errorf("tombstone: %q (%v)", got, err)
	}
	if n := count(t, pool, `SELECT count(*) FROM analysis_variants`); n != 0 {
		t.Errorf("a tombstone drops the spellings: %d left", n)
	}
	if got, _ := c.Process(ctx, &kgo.Record{Topic: analysisin.TopicKeywordVariants, Key: []byte("nope")}); got != analysisin.Invalid {
		t.Errorf("a tombstone without a keyword ID: %q", got)
	}
}

func TestKindName(t *testing.T) {
	for k, want := range map[analysisv1.VariantKind]string{
		analysisv1.VariantKind_VARIANT_KIND_DIALECT:     "dialect",
		analysisv1.VariantKind_VARIANT_KIND_HASHTAG:     "hashtag",
		analysisv1.VariantKind_VARIANT_KIND_OTHER:       "other",
		analysisv1.VariantKind_VARIANT_KIND_UNSPECIFIED: "other",
		analysisv1.VariantKind(99):                      "other",
	} {
		if got := analysisin.KindName(k); got != want {
			t.Errorf("KindName(%v) = %q, want %q", k, got, want)
		}
	}
}

// Read from Kafka, compacted topic from the start, offsets committed.
func TestConsume(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	cl, err := kfake.NewCluster(kfake.NumBrokers(1), kfake.SeedTopics(3, analysisin.TopicKeywordVariants))
	if err != nil {
		t.Fatal(err)
	}
	defer cl.Close()
	prod, err := kgo.NewClient(kgo.SeedBrokers(cl.ListenAddrs()...))
	if err != nil {
		t.Fatal(err)
	}
	defer prod.Close()
	if err := prod.ProduceSync(ctx, record(t, set(1, "fakeblace"))).FirstErr(); err != nil {
		t.Fatal(err)
	}
	opts, err := relay.Config{Brokers: cl.ListenAddrs()}.ConsumerOptions(analysisin.DefaultGroup, analysisin.Topics()...)
	if err != nil {
		t.Fatal(err)
	}
	c := &analysisin.Consumer{Pool: pool, Log: quiet}
	consume := func() {
		t.Helper()
		k, err := kgo.NewClient(opts...)
		if err != nil {
			t.Fatal(err)
		}
		defer k.Close()
		cctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		if err := c.Consume(cctx, k); err != nil {
			t.Fatal(err)
		}
	}
	consume()
	if n := count(t, pool, `SELECT count(*) FROM analysis_variants WHERE variant = 'fakeblace'`); n != 1 {
		t.Fatal("the variant is read")
	}
	// A second reader in the group starts after the committed offsets.
	if _, err := pool.Exec(ctx, `DELETE FROM analysis_variant_sets`); err != nil {
		t.Fatal(err)
	}
	consume()
	if n := count(t, pool, `SELECT count(*) FROM analysis_variants`); n != 0 {
		t.Error("committed records are not read again")
	}
}
