package relay_test

import (
	"context"
	"errors"
	"testing"
	"time"

	contracts "github.com/abdullah95k/securebrand-contracts"
	"github.com/abdullah95k/securebrand-contracts/conformance"
	lifecyclev1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/lifecycle/v1"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kfake"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"
	"google.golang.org/protobuf/proto"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/contract"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/db/dbtest"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/outbox"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/relay"
)

// addAnswer puts the answer to request ref in the outbox.
func addAnswer(t *testing.T, pool *pgxpool.Pool, ref string) {
	t.Helper()
	ctx := context.Background()
	if err := outbox.New(ctx, time.Now()).ErasureOutcome(ctx, pool, ref, outbox.OutcomeDone); err != nil {
		t.Fatal(err)
	}
}

func client(t *testing.T, opts []kgo.Opt, err error) *kgo.Client {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	cl, err := kgo.NewClient(opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cl.Close)
	return cl
}

func newAnswers(t *testing.T, pool *pgxpool.Pool, cfg relay.Config) *relay.Answers {
	t.Helper()
	opts, err := cfg.AnswerOptions()
	return &relay.Answers{Pool: pool, Content: &contract.Mapper{Options: conformance.Options{Production: true}},
		Producer: client(t, opts, err), Log: quiet}
}

func sendAnswers(t *testing.T, a *relay.Answers, want int) {
	t.Helper()
	if n, err := a.Once(context.Background()); err != nil || n != want {
		t.Fatalf("sent %d answers, %v; want %d", n, err, want)
	}
}

// A topic that doesn't exist yet, or that yts may not write to, holds back
// the answers only: the other events go, and the answers follow once it is
// put right, without a restart.
func TestAnswersHoldBackNothingElse(t *testing.T) {
	const user, pass = "yts", "password"
	allow := func(typ kmsg.ACLResourceType, name string, op kmsg.ACLOperation) kfake.ACL {
		return kfake.ACL{Resource: typ, Name: name, Pattern: kmsg.ACLResourcePatternTypeLiteral, Operation: op, Allow: true}
	}
	acls := []kfake.ACL{allow(kmsg.ACLResourceTypeTransactionalId, relay.TransactionalID, kmsg.ACLOperationWrite),
		allow(kmsg.ACLResourceTypeTransactionalId, relay.TransactionalID, kmsg.ACLOperationDescribe),
		allow(kmsg.ACLResourceTypeTopic, contract.TopicErasureOutcome, kmsg.ACLOperationDescribe)}
	var others []string
	for _, tp := range relay.Topics() {
		if tp != contract.TopicErasureOutcome {
			others = append(others, tp)
			acls = append(acls, allow(kmsg.ACLResourceTypeTopic, tp, kmsg.ACLOperationWrite),
				allow(kmsg.ACLResourceTypeTopic, tp, kmsg.ACLOperationDescribe))
		}
	}
	for name, tc := range map[string]struct {
		opts []kfake.Opt
		cfg  relay.Config
		want error
		fix  kmsg.Request
	}{
		"no topic": {
			opts: []kfake.Opt{kfake.SeedTopics(3, others...)},
			want: kerr.UnknownTopicOrPartition,
			fix: func() kmsg.Request {
				r, tp := kmsg.NewPtrCreateTopicsRequest(), kmsg.NewCreateTopicsRequestTopic()
				tp.Topic, tp.NumPartitions, tp.ReplicationFactor = contract.TopicErasureOutcome, 3, 1
				r.Topics = append(r.Topics, tp)
				return r
			}(),
		},
		"no permission": {
			opts: []kfake.Opt{kfake.SeedTopics(3, relay.Topics()...), kfake.EnableSASL(), kfake.EnableACLs(),
				kfake.Superuser("PLAIN", "admin", pass), kfake.User("PLAIN", user, pass, acls...)},
			cfg:  relay.Config{User: user, Password: pass, Mechanism: "PLAIN"},
			want: kerr.TopicAuthorizationFailed,
			fix: func() kmsg.Request {
				r, c := kmsg.NewPtrCreateACLsRequest(), kmsg.NewCreateACLsRequestCreation()
				c.ResourceType, c.ResourceName, c.ResourcePatternType = kmsg.ACLResourceTypeTopic, contract.TopicErasureOutcome, kmsg.ACLResourcePatternTypeLiteral
				c.Principal, c.Host, c.Operation, c.PermissionType = "User:"+user, "*", kmsg.ACLOperationWrite, kmsg.ACLPermissionTypeAllow
				r.Creations = append(r.Creations, c)
				return r
			}(),
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			pool := dbtest.New(t)
			ctx := context.Background()
			c, err := kfake.NewCluster(append(tc.opts, kfake.NumBrokers(1))...)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(c.Close)
			cfg := tc.cfg
			cfg.Brokers = c.ListenAddrs()
			opts, err := cfg.Options()
			r := newRelay(pool, client(t, opts, err), nil)
			a := newAnswers(t, pool, cfg)

			addAnswer(t, pool, "er-fake-0001")
			addVideo := func(id string) {
				t.Helper()
				if _, err := pool.Exec(ctx, `INSERT INTO videos (id, channel_id, kind, title, live_status, published_at, published_precision_s)
					VALUES ($1, 'UCfakeANSWERS00000000001', 'video', 'fine', 'none', '2026-11-07 08:00:00+00', 0)`, id); err != nil {
					t.Fatal(err)
				}
				if _, err := outbox.New(ctx, time.Now()).Content(ctx, pool, outbox.Videos, id); err != nil {
					t.Fatal(err)
				}
				if sent, _, refused := drain(t, r); sent != 1 || refused != 0 {
					t.Fatalf("%d other events sent, %d refused; want the video", sent, refused)
				}
			}
			addVideo("fakeANSv1")
			if n, err := a.Once(ctx); n != 0 || !errors.Is(err, tc.want) {
				t.Fatalf("sent %d answers, %v; want %v", n, err, tc.want)
			}
			addVideo("fakeANSv2")

			admin := cfg
			if admin.User != "" {
				admin.User = "admin"
			}
			opts, err = admin.AnswerOptions()
			resp, err := client(t, opts, err).Request(ctx, tc.fix)
			if err != nil {
				t.Fatal(err)
			}
			switch resp := resp.(type) {
			case *kmsg.CreateTopicsResponse:
				err = kerr.ErrorForCode(resp.Topics[0].ErrorCode)
			case *kmsg.CreateACLsResponse:
				err = kerr.ErrorForCode(resp.Results[0].ErrorCode)
			}
			if err != nil {
				t.Fatal(err)
			}
			sendAnswers(t, a, 1)
			sendAnswers(t, a, 0)
		})
	}
}

// An answer's record: its key, headers and content.
func TestAnswerRecord(t *testing.T) {
	pool := dbtest.New(t)
	c, _ := kafka(t)
	addAnswer(t, pool, "er-fake-0001")
	sendAnswers(t, newAnswers(t, pool, relay.Config{Brokers: c.ListenAddrs()}), 1)
	recs := consume(t, c, 1)
	if len(recs) != 1 {
		t.Fatalf("%d records", len(recs))
	}
	var m lifecyclev1.ErasureOutcome
	if err := proto.Unmarshal(recs[0].Value, &m); err != nil {
		t.Fatal(err)
	}
	if recs[0].Topic != "lifecycle.erasure_outcomes.v1" || string(recs[0].Key) != "er-fake-0001:yts" ||
		header(recs[0], "sb-type") != "securebrand.lifecycle.v1.ErasureOutcome" || header(recs[0], "sb-contract") != contracts.Version {
		t.Errorf("record on %s keyed %q, headers %v", recs[0].Topic, recs[0].Key, recs[0].Headers)
	}
	if m.GetRequestId() != "er-fake-0001" || m.GetService() != "yts" || m.GetPlatform() != "yt" || m.GetEventId() == "" ||
		m.GetResult() != lifecyclev1.ErasureResult_ERASURE_RESULT_DONE || m.GetFinishedAt() == nil {
		t.Errorf("answer %v", &m)
	}
}
