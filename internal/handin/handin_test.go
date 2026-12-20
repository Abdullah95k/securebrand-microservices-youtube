package handin_test

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	contentv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/content/v1"
	discoveryv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/discovery/v1"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/twmb/franz-go/pkg/kfake"
	"github.com/twmb/franz-go/pkg/kgo"
	"google.golang.org/protobuf/proto"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/db/dbtest"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/handin"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/relay"
)

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

func cand(target, by string, ref *contentv1.AccountRef) *discoveryv1.Candidate {
	return &discoveryv1.Candidate{EventId: "fake-" + by + ref.GetHandle() + ref.GetNativeId(), TargetPlatform: target, FoundBy: by,
		SourcePlatform: "ig", Source: discoveryv1.Source_SOURCE_PROFILE_LINK, Account: ref}
}

func count(t *testing.T, pool *pgxpool.Pool, sql string, args ...any) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// Only candidates aimed at YouTube from another collector are handed in: a
// channel ID straight to the candidate check, a handle to resolve first.
func TestProcess(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	c := &handin.Consumer{Pool: pool, Log: quiet, Now: func() time.Time { return time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC) }}
	for _, tc := range []struct {
		name string
		m    *discoveryv1.Candidate
		want handin.Result
	}{
		{"a channel from igs", cand("yt", "igs", &contentv1.AccountRef{NativeId: "UCfakeHANDINCONSUMER0001"}), handin.HandedIn},
		{"the same again", cand("yt", "tks", &contentv1.AccountRef{Id: "yt:account:UCfakeHANDINCONSUMER0001"}), handin.NotChanged},
		{"a handle from fbs", cand("yt", "fbs", &contentv1.AccountRef{Handle: "@fakeconsumer"}), handin.ToResolve},
		{"yts's own", cand("yt", "yts", &contentv1.AccountRef{NativeId: "UCfakeHANDINCONSUMER0002"}), handin.Skipped},
		{"for Instagram", cand("ig", "fbs", &contentv1.AccountRef{Handle: "fakeig"}), handin.Skipped},
		{"nothing usable", cand("yt", "igs", &contentv1.AccountRef{Url: "https://example.org/"}), handin.Skipped},
	} {
		got, err := c.Process(ctx, tc.m)
		if err != nil || got != tc.want {
			t.Errorf("%s: %q (%v), want %q", tc.name, got, err, tc.want)
		}
	}
	if n := count(t, pool, `SELECT count(*) FROM candidates WHERE handoff_by = 'igs' AND hits = 2`); n != 1 {
		t.Error("one candidate, found by igs, seen twice")
	}
	if n := count(t, pool, `SELECT count(*) FROM candidate_inputs WHERE input = '@fakeconsumer' AND found_by = 'fbs'`); n != 1 {
		t.Error("the handle waits to be resolved")
	}
	if n := count(t, pool, `SELECT count(*) FROM candidates WHERE channel_id = 'UCfakeHANDINCONSUMER0002'`); n != 0 {
		t.Error("yts's own candidates are not read back")
	}
}

// Read from Kafka, with the offsets committed.
func TestConsume(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	cl, err := kfake.NewCluster(kfake.NumBrokers(1), kfake.SeedTopics(3, handin.Topic))
	if err != nil {
		t.Fatal(err)
	}
	defer cl.Close()
	prod, err := kgo.NewClient(kgo.SeedBrokers(cl.ListenAddrs()...))
	if err != nil {
		t.Fatal(err)
	}
	defer prod.Close()
	for _, m := range []*discoveryv1.Candidate{
		cand("yt", "igs", &contentv1.AccountRef{NativeId: "UCfakeHANDINKAFKA0000001"}),
		cand("tt", "igs", &contentv1.AccountRef{Handle: "faketiktok"}),
	} {
		v, _ := proto.Marshal(m)
		if err := prod.ProduceSync(ctx, &kgo.Record{Topic: handin.Topic, Value: v}).FirstErr(); err != nil {
			t.Fatal(err)
		}
	}
	if err := prod.ProduceSync(ctx, &kgo.Record{Topic: handin.Topic, Value: []byte("not a message")}).FirstErr(); err != nil {
		t.Fatal(err)
	}
	opts, err := relay.Config{Brokers: cl.ListenAddrs()}.ConsumerOptions(handin.DefaultGroup, handin.Topic)
	if err != nil {
		t.Fatal(err)
	}
	c := &handin.Consumer{Pool: pool, Log: quiet}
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
	if n := count(t, pool, `SELECT count(*) FROM candidates WHERE channel_id = 'UCfakeHANDINKAFKA0000001' AND handoff_by = 'igs'`); n != 1 {
		t.Fatal("the channel aimed at YouTube is a candidate")
	}
	// A second reader in the group starts after the committed offsets.
	if _, err := pool.Exec(ctx, `DELETE FROM candidates`); err != nil {
		t.Fatal(err)
	}
	consume()
	if n := count(t, pool, `SELECT count(*) FROM candidates`); n != 0 {
		t.Error("committed candidates are not read again")
	}
}
