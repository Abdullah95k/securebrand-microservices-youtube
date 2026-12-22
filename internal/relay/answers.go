package relay

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	contracts "github.com/abdullah95k/securebrand-contracts"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/twmb/franz-go/pkg/kgo"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/contract"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/metrics"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/outbox"
)

// Answers sends the answers to erasure requests
// (lifecycle.erasure_outcomes.v1), apart from the other events and with a
// producer of its own: a topic that is missing, or that yts may not write
// to, fails a whole transaction, and a refused write ends a transactional
// producer for good. Only the answers wait then; everything else goes on.
//
// An answer may be sent twice (the topic is compacted, and both have the
// same event ID).
type Answers struct {
	Pool    *pgxpool.Pool
	Content *contract.Mapper
	// Producer: a client made with Config.AnswerOptions.
	Producer interface {
		ProduceSync(ctx context.Context, rs ...*kgo.Record) kgo.ProduceResults
	}
	Log     *slog.Logger
	Metrics *metrics.Registry // nil: none
}

// How often the answers are looked for, and how long they wait after
// Kafka didn't take one.
const (
	answersEvery = 30 * time.Second
	answersRetry = 10 * time.Minute
)

// AnswerOptions are the options of the client that sends the answers:
// neither transactional nor idempotent, so a refused write leaves nothing
// behind and the next try starts clean.
func (c Config) AnswerOptions() ([]kgo.Opt, error) {
	return c.options(
		kgo.RequiredAcks(kgo.AllISRAcks()),
		kgo.DisableIdempotentWrite(),
		kgo.MaxProduceRequestsInflightPerBroker(1),
		kgo.RecordPartitioner(kgo.StickyKeyPartitioner(nil)),
		kgo.RecordDeliveryTimeout(30*time.Second),
		kgo.ClientID("yts-relay-answers"),
	)
}

// Run sends the answers until ctx ends. It runs while the relay holds the
// lease (Relay.Lead).
func (a *Answers) Run(ctx context.Context) {
	for {
		wait := answersEvery
		if _, err := a.Once(ctx); err != nil && ctx.Err() == nil {
			wait = answersRetry
			a.Log.Warn("answers to erasure requests not sent; the other events are not affected", "topic", contract.TopicErasureOutcome,
				"err", err, "again_in", wait)
		}
		if !sleep(ctx, wait) {
			return
		}
	}
}

// Once sends the answers waiting, in order, up to the first Kafka doesn't
// take. It returns how many it sent.
func (a *Answers) Once(ctx context.Context) (int, error) {
	rows, err := outbox.PendingAnswers(ctx, a.Pool, 100)
	if err != nil {
		return 0, err
	}
	sent := 0
	for _, row := range rows {
		msgs, err := a.Content.Map(row)
		if err != nil {
			a.Log.Warn("event not sent", "event", row.ID, "kind", row.Kind, "err", err)
			if err := outbox.MarkFailed(ctx, a.Pool, row.ID, err.Error()); err != nil {
				return sent, err
			}
			a.add("yt_relay_refused_total", "Outbox events not sent: refused by the contract or not mappable, by kind.", "kind", row.Kind)
			continue
		}
		for _, m := range msgs {
			rec, err := record(m.Topic, m.Key, m.Msg, kgo.RecordHeader{Key: "sb-contract", Value: []byte(contracts.Version)})
			if err != nil {
				return sent, err
			}
			if err := a.Producer.ProduceSync(ctx, rec).FirstErr(); err != nil {
				return sent, fmt.Errorf("relay: %s: %w", m.Topic, err)
			}
			a.add("yt_relay_published_total", "Messages published, by topic.", "topic", m.Topic)
		}
		if err := outbox.MarkSent(context.WithoutCancel(ctx), a.Pool, []int64{row.ID}, time.Now()); err != nil {
			return sent, fmt.Errorf("relay: marking a sent answer: %w", err)
		}
		sent++
	}
	return sent, nil
}

func (a *Answers) add(name, help, label, value string) {
	if a.Metrics != nil {
		a.Metrics.Add(name, help, map[string]string{label: value}, 1)
	}
}
