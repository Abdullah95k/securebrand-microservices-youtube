package requests_test

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	contentv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/content/v1"
	registryv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/registry/v1"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/twmb/franz-go/pkg/kfake"
	"github.com/twmb/franz-go/pkg/kgo"
	"google.golang.org/protobuf/proto"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/db/dbtest"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/metrics"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/policy"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/registry"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/relay"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/requests"
)

const (
	chOne     = "UCfakeREQUESTS0000000001"
	chTwo     = "UCfakeREQUESTS0000000002"
	chUnknown = "UCfakeREQUESTS0000000009"

	update  = registryv1.Action_ACTION_UPDATE
	hot     = registryv1.Tier_TIER_HOT
	release = registryv1.Tier_TIER_UNSPECIFIED
)

func record(t *testing.T, platform, id, native string, a registryv1.Action, tier registryv1.Tier) *kgo.Record {
	t.Helper()
	v, err := proto.Marshal(&registryv1.AccountRequest{EventId: "evt-fake-request", Platform: platform, Action: a, Tier: tier,
		Account: &contentv1.AccountRef{Id: id, NativeId: native}, RequestedBy: "client"})
	if err != nil {
		t.Fatal(err)
	}
	return &kgo.Record{Topic: requests.Topic, Key: []byte("fake"), Value: v}
}

func tierOf(t *testing.T, pool *pgxpool.Pool, id string) policy.Tier {
	t.Helper()
	c, err := registry.Get(context.Background(), pool, id)
	if err != nil {
		t.Fatal(err)
	}
	return c.Tier
}

func list(t *testing.T, pool *pgxpool.Pool, ids ...string) {
	t.Helper()
	for _, id := range ids {
		if err := registry.List(context.Background(), pool, nil, id, registry.Input{Input: id, Tier: policy.C}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestProcess(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	list(t, pool, chOne, chTwo)
	c := &requests.Consumer{Pool: pool, MaxHot: 1, Log: slog.New(slog.DiscardHandler)}
	const p = "yt:account:"
	for _, tc := range []struct {
		name string
		r    *kgo.Record
		want registry.HotResult
	}{
		{"another platform's", record(t, "ig", "ig:account:1", "1", update, hot), requests.OtherPlatform},
		{"hot", record(t, "yt", p+chOne, chOne, update, hot), registry.HotSet},
		{"the same the next day", record(t, "yt", p+chOne, chOne, update, hot), registry.HotUnchanged},
		{"one more than the cap", record(t, "yt", p+chTwo, chTwo, update, hot), registry.HotOverCap},
		{"a channel yts doesn't collect", record(t, "yt", p+chUnknown, chUnknown, update, hot), registry.HotUnlisted},
		{"its release", record(t, "yt", p+chUnknown, chUnknown, update, release), registry.HotUnlisted},
		{"another tier", record(t, "yt", p+chOne, chOne, update, registryv1.Tier_TIER_WARM), requests.Ignored},
		{"add", record(t, "yt", p+chUnknown, chUnknown, registryv1.Action_ACTION_ADD, hot), requests.Ignored},
		{"pause", record(t, "yt", p+chOne, chOne, registryv1.Action_ACTION_PAUSE, release), requests.Ignored},
		{"no channel ID", record(t, "yt", "", "@fakehandle", update, hot), requests.Invalid},
		{"another platform's ID", record(t, "yt", "ig:account:1", chOne, update, hot), requests.Invalid},
		{"not a message", &kgo.Record{Value: []byte{0xff, 0x01}}, requests.Invalid},
		{"empty", &kgo.Record{}, requests.Invalid},
		{"release", record(t, "yt", p+chOne, chOne, update, release), registry.HotReleased},
		{"released again", record(t, "yt", p+chOne, chOne, update, release), registry.HotUnchanged},
		{"room under the cap again, by native ID", record(t, "yt", "", chTwo, update, hot), registry.HotSet},
	} {
		got, err := c.Process(ctx, tc.r)
		if err != nil || got != tc.want {
			t.Errorf("%s: %q (%v), want %q", tc.name, got, err, tc.want)
		}
	}
	if a, b := tierOf(t, pool, chOne), tierOf(t, pool, chTwo); a != policy.C || b != policy.A {
		t.Errorf("tiers %s and %s; want C (released) and A (hot)", a, b)
	}
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM channels`).Scan(&n); err != nil || n != 2 {
		t.Errorf("%d channels (%v): a request must add none", n, err)
	}
}

// Read from Kafka, offsets committed; the log and the metrics hold counts
// only.
func TestConsume(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	list(t, pool, chOne, chTwo)
	cl, err := kfake.NewCluster(kfake.NumBrokers(1), kfake.SeedTopics(1, requests.Topic))
	if err != nil {
		t.Fatal(err)
	}
	defer cl.Close()
	prod, err := kgo.NewClient(kgo.SeedBrokers(cl.ListenAddrs()...))
	if err != nil {
		t.Fatal(err)
	}
	defer prod.Close()
	send := func(rs ...*kgo.Record) {
		t.Helper()
		if err := prod.ProduceSync(ctx, rs...).FirstErr(); err != nil {
			t.Fatal(err)
		}
	}
	opts, err := relay.Config{Brokers: cl.ListenAddrs()}.ConsumerOptions(requests.DefaultGroup, requests.Topic)
	if err != nil {
		t.Fatal(err)
	}
	var log bytes.Buffer
	reg := metrics.New()
	c := &requests.Consumer{Pool: pool, MaxHot: 5, Log: slog.New(slog.NewTextHandler(&log, nil)), Metrics: reg}
	run := func(done func() bool) {
		t.Helper()
		rctx, cancel := context.WithCancel(ctx)
		stopped := make(chan struct{})
		go func() {
			defer close(stopped)
			c.Run(rctx, func() (*kgo.Client, error) { return kgo.NewClient(opts...) })
		}()
		for end := time.Now().Add(20 * time.Second); !done() && time.Now().Before(end); {
			time.Sleep(20 * time.Millisecond)
		}
		if !done() {
			t.Error("the requests were not taken in time")
		}
		time.Sleep(200 * time.Millisecond) // the commit after the batch
		cancel()
		<-stopped
	}
	send(record(t, "yt", "yt:account:"+chOne, chOne, update, hot), record(t, "yt", "yt:account:"+chUnknown, chUnknown, update, hot),
		record(t, "yt", "yt:account:"+chTwo, chTwo, update, hot))
	run(func() bool { return tierOf(t, pool, chTwo) == policy.A })
	send(record(t, "yt", "yt:account:"+chTwo, chTwo, update, release))
	run(func() bool { return tierOf(t, pool, chTwo) == policy.C })
	if tierOf(t, pool, chOne) != policy.A {
		t.Error("the hot channel stays in tier A")
	}
	var m bytes.Buffer
	if _, err := reg.WriteTo(&m); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`yt_account_requests_total{result="hot"} 2`, `yt_account_requests_total{result="unlisted"} 1`,
		`yt_account_requests_total{result="released"} 1`, `yt_hot_channels_cap 5`} {
		if !strings.Contains(m.String(), want) {
			t.Errorf("metrics without %s:\n%s", want, m.String())
		}
	}
	if out := log.String() + m.String(); strings.Contains(out, "UCfake") || !strings.Contains(out, "account requests read") {
		t.Errorf("the log must hold counts and no channel:\n%s", out)
	}
}
