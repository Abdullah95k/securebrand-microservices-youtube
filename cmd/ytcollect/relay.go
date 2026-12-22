package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/abdullah95k/securebrand-contracts/conformance"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/twmb/franz-go/pkg/kgo"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/analysisin"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/contract"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/erasure"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/handin"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/handoff"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/kwstore"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/media"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/metrics"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/ops"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/privacy"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/relay"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/requests"
)

// EnvKafkaDir names the folder with the platform's Kafka files (KAFKA_*);
// without it, the platform's credentials folder (YT_POSTGRES_DIR).
const EnvKafkaDir = "YT_KAFKA_DIR"

// relayCmd publishes the outbox to Kafka: the content.* messages, checked
// against the contract, and the yt.* messages (REQ-010 fix 12). With
// object storage it also runs the media hand-off: stored images are
// announced to analysis and deleted once acknowledged or at their deadline
// (internal/handoff). A long-running service; one sends at a time.
func relayCmd(ctx context.Context, pool *pgxpool.Pool, log *slog.Logger, args []string) error {
	fs := flag.NewFlagSet("relay", flag.ContinueOnError)
	batch := fs.Int("batch", 500, "events per Kafka transaction")
	idle := fs.Duration("idle", 30*time.Second, "the longest wait when nothing is waiting to be sent (waits start at 1s and double)")
	canary := fs.Bool("canary", false, "check messages as the canary does (the contract allows test-only values; owner D-012)")
	metricsAddr := fs.String("metrics-addr", ":9103", "the ops port: /metrics, /healthz and /readyz (empty: off)")
	transactions := fs.Bool("transactions", true, "send each batch in one Kafka transaction (false: idempotent sends without transactions, for a Kafka that can't grant the transactional ID)")
	handOff := fs.Bool("media-handoff", true, "hand stored images to analysis and delete them once analysed (needs object storage)")
	mediaKeep := fs.Duration("media-keep", handoff.DefaultKeep, "an announced image's deadline: deleted then even without every acknowledgement (at least 24h)")
	mediaGroup := fs.String("media-group", "yts-media", "the Kafka consumer group that reads the acknowledgements")
	mediaConsumers := fs.String("media-consumers", strings.Join(contract.DefaultConsumers, ","), "the consumers that must acknowledge each image, comma-separated")
	handIn := fs.Bool("discovery-handin", true, "take the candidates the other collectors found on YouTube (discovery.candidate.v1 aimed at yt) into the candidate check")
	handInGroup := fs.String("discovery-group", handin.DefaultGroup, "the Kafka consumer group that reads the other collectors' candidates")
	analysisIn := fs.Bool("analysis-in", true, "take analysis's keyword variants (analysis.keyword_variants.v1) and discovered keywords (analysis.discovered_keywords.v1) into the keywords, and order candidate checks by its scores (analysis.candidate_score.v1)")
	analysisGroup := fs.String("analysis-group", analysisin.DefaultGroup, "the Kafka consumer group that reads analysis's topics")
	erasureMode := fs.String("erasure-mode", erasure.ModeRecord, "erasure requests from the client service (lifecycle.erasure.v1, the owner's D-098): off, record (keep and count what each would change, erase nothing) or apply (erase the account's personal data)")
	erasureGroup := fs.String("erasure-group", erasure.DefaultGroup, "the Kafka consumer group that reads the erasure requests")
	accountRequests := fs.Bool("account-requests", false, "keep the channels clients watch in tier A, as the platform's account registry asks (registry.account_request.v1, D-088)")
	accountRequestsGroup := fs.String("account-requests-group", requests.DefaultGroup, "the Kafka consumer group that reads the account requests")
	hotMax := fs.Int("hot-max", requests.DefaultMaxHot, "the most channels kept in tier A for clients at once (with -account-requests)")
	mediaKinds := fs.String("media-kinds", strings.Join(media.HandoffKinds, ","), "the images handed off and deleted once analysed, comma-separated: thumb, avatar, banner, post_image, author_avatar")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *batch < 1 || *batch > 5000 {
		return fmt.Errorf("-batch must be between 1 and 5000, not %d", *batch)
	}
	if *mediaKeep < handoff.MinKeep {
		return fmt.Errorf("-media-keep must be at least %s (the contract), not %s", handoff.MinKeep, *mediaKeep)
	}
	if *accountRequests && *hotMax < 1 {
		return fmt.Errorf("-hot-max must be at least 1, not %d", *hotMax)
	}
	kinds, err := media.ParseKinds(*mediaKinds)
	if err != nil {
		return err
	}
	var consumers []string
	for _, c := range strings.Split(*mediaConsumers, ",") {
		if c = strings.TrimSpace(c); c != "" {
			consumers = append(consumers, c)
		}
	}
	if *handOff && len(consumers) == 0 {
		return errors.New("-media-consumers is empty")
	}
	dir := strings.TrimSpace(os.Getenv(EnvKafkaDir))
	if dir == "" {
		dir = strings.TrimSpace(os.Getenv(EnvPostgresDir))
	}
	if dir == "" {
		return fmt.Errorf("relay: set %s (or %s) to the folder with the KAFKA_* files", EnvKafkaDir, EnvPostgresDir)
	}
	cfg, err := relay.LoadConfig(dir)
	if err != nil {
		return err
	}
	opts, err := cfg.ProducerOptions(*transactions)
	if err != nil {
		return err
	}
	client, err := kgo.NewClient(opts...)
	if err != nil {
		return fmt.Errorf("relay: Kafka client: %w", err)
	}
	defer client.Close()
	live := &kwstore.Live{}
	if _, err := live.Refresh(ctx, pool); err != nil {
		return fmt.Errorf("keywords: %w", err)
	}
	go live.Run(ctx, pool, time.Minute, func(err error) { log.Warn("refreshing keywords failed", "err", err) })

	reg := metrics.New()
	health := &ops.Health{}
	health.Add("database", pool.Ping)
	health.Add("kafka", func(ctx context.Context) error { return client.Ping(ctx) })
	serveOps(ctx, *metricsAddr, reg, health, log)

	mapper := &contract.Mapper{Options: conformance.Options{Production: true, Canary: *canary},
		Keywords: func() contract.KeywordIDs { return live.Matcher() }, MediaConsumers: consumers}
	r := &relay.Relay{Pool: pool, Producer: client, Batch: *batch, Idle: *idle, Log: log, Metrics: reg, Content: mapper,
		NoTransactions: !*transactions}
	// What only the relay holding the lease runs, side by side.
	var leads []func(context.Context)
	// The answers to erasure requests, with a producer of their own: a
	// missing topic or write permission then holds back nothing else.
	aopts, err := cfg.AnswerOptions()
	if err != nil {
		return err
	}
	answers, err := kgo.NewClient(aopts...)
	if err != nil {
		return fmt.Errorf("relay: Kafka client: %w", err)
	}
	defer answers.Close()
	leads = append(leads, (&relay.Answers{Pool: pool, Content: mapper, Producer: answers, Log: log, Metrics: reg}).Run)
	var store media.Store
	if *handOff {
		if store, err = openStorage(log); err != nil {
			return err
		}
		if store == nil {
			log.Info("no object storage: images are not handed to analysis")
		}
	}
	if store != nil {
		mapper.MediaBucket, mapper.MediaPrefix = media.Location(store)
		h := &handoff.Handoff{Pool: pool, Store: store, Kinds: kinds, Consumers: consumers, Keep: *mediaKeep,
			Log: log, Metrics: reg}
		copts, err := cfg.ConsumerOptions(*mediaGroup, handoff.TopicProcessed)
		if err != nil {
			return err
		}
		// Only the relay holding the lease hands images off.
		leads = append(leads, func(ctx context.Context) { h.Run(ctx, func() (*kgo.Client, error) { return kgo.NewClient(copts...) }) })
		log.Info("media hand-off on", "kinds", kinds, "consumers", consumers, "keep", *mediaKeep, "group", *mediaGroup)
	}

	// Candidates the other collectors found on YouTube (the owner, 20
	// December: discovery made more complete) and the client service's
	// erasure requests (D-098), read while this relay holds the lease,
	// beside the media hand-off. Both need the suppression list, so both
	// stay off without the privacy key (an erasure request then waits in
	// Kafka); sending events never depends on it.
	if !erasure.ValidMode(*erasureMode) {
		return fmt.Errorf("-erasure-mode %q: want off, record or apply", *erasureMode)
	}
	erasureOn := *erasureMode != erasure.ModeOff
	var keyer *privacy.Keyer
	if *handIn || erasureOn {
		keyer, err = privacy.LoadKeyer(pathFromEnv(EnvPrivacyKeyFile, DefaultPrivacyKeyFile))
		if err != nil {
			log.Error("candidates from the other collectors and erasure requests are off: the privacy key can't be read (the suppression list needs it)", "err", err)
		}
	}
	if keyer != nil {
		sup := privacy.NewSuppressor(keyer)
		if err := sup.Refresh(ctx, pool); err != nil {
			return fmt.Errorf("suppression list: %w", err)
		}
		leads = append(leads, func(ctx context.Context) { refreshSuppression(ctx, pool, sup, log) })
		if *handIn {
			copts, err := cfg.ConsumerOptions(*handInGroup, handin.Topic)
			if err != nil {
				return err
			}
			c := &handin.Consumer{Pool: pool, Sup: sup, Log: log}
			leads = append(leads, func(ctx context.Context) {
				c.Run(ctx, func() (*kgo.Client, error) { return kgo.NewClient(copts...) })
			})
			log.Info("candidates from the other collectors on", "group", *handInGroup)
		}
		if erasureOn {
			copts, err := cfg.ConsumerOptions(*erasureGroup, erasure.Topic)
			if err != nil {
				return err
			}
			// The raw bucket, to count in record mode the raw files a request
			// would rewrite (the worker rewrites them).
			raw, err := openRawBucket()
			if err != nil {
				log.Warn("raw files are not counted for erasure requests", "err", err)
			}
			c := &erasure.Consumer{Service: &erasure.Service{Pool: pool, Keyer: keyer, Sup: sup, Log: log, Raw: raw}, Mode: *erasureMode,
				Options: conformance.Options{Production: true, Canary: *canary}, Log: log, Metrics: reg}
			leads = append(leads, func(ctx context.Context) {
				c.Run(ctx, func() (*kgo.Client, error) { return kgo.NewClient(copts...) })
			})
			log.Info("erasure requests on", "mode", *erasureMode, "group", *erasureGroup)
		}
	}

	// Analysis's keyword variants (the owner, 20 December: expanded
	// variants), candidate scores and discovered keywords (D-094; contracts
	// v1.3.0 to v1.7.0), read while this relay holds the lease.
	if *analysisIn {
		copts, err := cfg.ConsumerOptions(*analysisGroup, analysisin.Topics()...)
		if err != nil {
			return err
		}
		c := &analysisin.Consumer{Pool: pool, Log: log}
		leads = append(leads, func(ctx context.Context) {
			c.Run(ctx, func() (*kgo.Client, error) { return kgo.NewClient(copts...) })
		})
		log.Info("analysis's keyword variants, candidate scores and discovered keywords on", "group", *analysisGroup)
	}

	// The channels clients watch (D-088): kept in tier A as the platform's
	// account registry asks, read while this relay holds the lease.
	if *accountRequests {
		copts, err := cfg.ConsumerOptions(*accountRequestsGroup, requests.Topic)
		if err != nil {
			return err
		}
		c := &requests.Consumer{Pool: pool, MaxHot: *hotMax, Log: log, Metrics: reg}
		leads = append(leads, func(ctx context.Context) {
			c.Run(ctx, func() (*kgo.Client, error) { return kgo.NewClient(copts...) })
		})
		log.Info("account requests on", "group", *accountRequestsGroup, "hot_max", *hotMax)
	}
	r.Lead = runAll(leads)

	log.Info("relay starting", "brokers", len(cfg.Brokers), "tls", cfg.TLS, "batch", *batch, "canary", *canary, "transactions", *transactions)
	return r.Run(ctx)
}

// runAll runs every function side by side until all return; nil when there
// are none (the relay then only sends).
func runAll(fns []func(context.Context)) func(context.Context) {
	if len(fns) == 0 {
		return nil
	}
	return func(ctx context.Context) {
		var wg sync.WaitGroup
		for _, f := range fns {
			wg.Add(1)
			go func() { defer wg.Done(); f(ctx) }()
		}
		wg.Wait()
	}
}
