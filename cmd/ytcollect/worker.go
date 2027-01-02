package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/apiunits"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/capacity"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/collect"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/comments"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/detect"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/discovery"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/enrich"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/erasure"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/feeds"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/fill"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/innertube"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/kwstore"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/media"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/metrics"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/monitor"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/ops"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/phase0"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/policy"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/privacy"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/proxypool"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/queue"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/rawscrub"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/rawstore"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/secrets"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/version"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/websub"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/worker"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/writer"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/ytapi"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/ytparse"
)

// More secret files and folders the worker uses.
const (
	EnvProxiesFile     = "YT_PROXIES_FILE"
	DefaultProxiesFile = "/etc/securebrand-youtube/proxies.txt"
	EnvDebugDir        = "YT_DEBUG_DIR"
	DefaultDebugDir    = "/var/lib/securebrand-youtube/debug"
	EnvAPIKeyFile      = "YT_API_KEY_FILE"
	DefaultAPIKeyFile  = "/etc/securebrand-youtube/youtube_api_key"
	// The raw bucket (REQ-010 fix 8): the same settings format as
	// YT_STORAGE_FILE. No file: raw responses aren't kept.
	EnvRawStorageFile     = "YT_RAW_STORAGE_FILE"
	DefaultRawStorageFile = "/etc/securebrand-youtube/raw_storage.json"
	// Push notifications (off until a public subdomain exists, D23).
	EnvWebSubCallback       = "YT_WEBSUB_CALLBACK" // e.g. https://push.example.com/websub
	EnvWebSubSecretFile     = "YT_WEBSUB_SECRET_FILE"
	DefaultWebSubSecretFile = "/etc/securebrand-youtube/websub_secret"
)

// webSubConfig reads the push settings; Enabled() is false when unset.
func webSubConfig() (websub.Config, error) {
	cb := strings.TrimSpace(os.Getenv(EnvWebSubCallback))
	if cb == "" {
		return websub.Config{}, nil
	}
	if !strings.HasPrefix(cb, "https://") {
		return websub.Config{}, fmt.Errorf("%s must be an https:// URL", EnvWebSubCallback)
	}
	secret, err := secrets.ReadFile(pathFromEnv(EnvWebSubSecretFile, DefaultWebSubSecretFile))
	if err != nil {
		return websub.Config{}, fmt.Errorf("websub secret: %w", err)
	}
	if len(secret) < 32 {
		return websub.Config{}, errors.New("websub secret: at least 32 characters (openssl rand -hex 32)")
	}
	return websub.Config{Callback: cb, Secret: []byte(secret)}, nil
}

// workerCmd runs the collector: it leases jobs and reads YouTube through
// the proxies. Each worker process owns the proxies in its file; two
// processes must not share an IP (their paces would add up).
func workerCmd(ctx context.Context, pool *pgxpool.Pool, log *slog.Logger, args []string) error {
	fs := flag.NewFlagSet("worker", flag.ContinueOnError)
	interval := fs.Duration("interval", 4*time.Second, "minimum gap between requests on one proxy IP (Phase 0 E1 measures the safe value)")
	workers := fs.Int("workers", 10, "jobs at the same time")
	avatarWorkers := fs.Int("avatar-workers", 0, "how many of -workers download commenters' profile pictures while any are waiting, before other work; with none waiting they do other work (0: pictures wait until nothing else is due)")
	channelJobs := fs.Int("channel-jobs", 1, "most jobs at the same time for one channel, each on a video, post or page of its own")
	imagesPerMinute := fs.Int("images-per-minute", 60, "most images (thumbnails, avatars, commenters' and posts' pictures) downloaded a minute, over all proxy IPs together (0: only each IP's own gap)")
	noPlayer := fs.Bool("no-player", false, "skip the player endpoint (tags, category)")
	commentCap := fs.Int("comment-cap", comments.DefaultCap, "most comments the first read of a video takes; capped videos are flagged partial")
	metricsAddr := fs.String("metrics-addr", ":9101", "the ops port: /metrics, /healthz and /readyz (empty: off)")
	drain := fs.Duration("drain", 20*time.Second, "on shutdown, how long running jobs may finish before they are interrupted and handed back (keep it below the pod's termination grace period)")
	firstComments := fs.Int("first-comments", 0, "the first read of comments on a video over 7 days old takes this many of the newest and no replies; a full re-read brings the rest later, in spare time (not tiers A and B, nor clients' channels); 0: everything at once")
	firstLoadDays := fs.Int("first-load-days", 0, "of a new channel's past videos, those older than this many days are read in spare time (not tiers A and B, nor clients' channels); 0: all at once")
	backfillDays := fs.Int("backfill-days", 365, "how many days of each channel's past uploads the backfill reads (the pilot starts with 7)")
	rawSample := fs.Float64("raw-sample", 0.01, "share of ordinary raw responses kept forever under yts/keep/ (failures always are)")
	rawUploads := fs.Int("raw-uploads", 2, "how many raw responses are uploaded at once (1 to 16); more when yt_raw_objects_total counts dropped ones and the bucket has room")
	raw30d := fs.Bool("raw-30d", true, "also write every other raw response under yts/30d/ (the bucket may expire them after 30 days)")
	rankCandidates := fs.Bool("rank-candidates", false, "a candidate check lists nothing: the channels it accepts wait in one ranking, and the scheduler follows the best (scheduler -follow-per-day)")
	apiUnits := fs.Int("api-units-per-day", apiunits.DefaultPerDay, "most units a day of the official API for everything but searches, which Google counts apart (Google's allowance: 10,000)")
	apiLook := fs.Bool("api-first-look", false, "with an API key: a first look over the official API at the channels that wait for their check, 50 a unit, sets the order of the checks (scheduler -candidate-checks-per-day)")
	shareCheck := fs.String("share-check", "off", "how channels from abroad that discovery found move up to full collection: off or count: by their latest 15 uploads; on: by a month of uploads, which the scheduler measures (the same value there)")
	apiReview := fs.String("api-channel-review", "off", "with an API key: compare also reviews over the official API channels that the website's check has just decided, about one unit each, and keeps both outcomes beside each other; the check decides")
	apiCounts := fs.String("api-comment-counts", "off", "with an API key: compare reads the official API's numbers of 50 videos a unit before their comment checks and counts whether they would have told what each check finds; every check still runs")
	videoLooks := fs.String("api-video-looks", string(collect.PresenceOff), "with an API key: every held video is looked at once a day over the official API, 50 a unit: off, compare (kept beside what the videos' own checks find) or on (where the API differs, the video's own check on the website comes at once and decides)")
	videoLookUnits := fs.Int("api-video-look-units-per-day", apiunits.DefaultPerDay, "most units a day of -api-video-looks: Google counts them apart from all others (its allowance: 10,000)")
	suggestedDaily := fs.Int("suggested-daily", discovery.DefaultSuggestedDaily, "most new discovery candidates a day from suggested videos (0: off; -1: no daily limit)")
	skipByCount := fs.Bool("comment-count-skip", false, "stop the comment scan of a client's channel's video after one page when YouTube's comment count has not changed (switch on once yt_comment_count_checks_total shows the count keeps up)")
	lightChecks := fs.String("light-comment-checks", "", "tiers, comma-separated, whose videos' comment checks stop after one page when YouTube's comment count is that of the last full check; a full one still comes at least once a day, once a week for videos over 7 days old, and clients' channels are always checked in full (empty: every check is full)")
	leaveOutFirst := fs.Bool("leave-out-first-comment-counts", false, "don't send a new comment's first likes and replies again as content.metrics when its content.comment carries them; changes and the daily repeat go out as always")
	refreshNew := fs.Duration("refresh-new", 30*time.Minute, "how often a video of tier A under 2 days old is read for its views, likes and comment count, 30m to 2h (clients' channels and streams about to start: always 30m)")
	refreshMonth := fs.Duration("refresh-month", 6*time.Hour, "the same for a video of tier A 7 to 30 days old, 6h to 24h (clients' channels: always 6h)")
	pageNumbers := fs.String("comment-page-numbers", string(collect.PagesOff), "a video's views, likes and comment count from the page its comment check opens: off, compare (only compared with the video's last reading and counted) or on (stored; the video's own refresh then comes an interval later)")
	mediaHold := fs.String("media-hold", "", "image kinds not downloaded for now, comma-separated (thumb, avatar, banner, author_avatar, post_image): their jobs stay queued")
	if err := fs.Parse(args); err != nil {
		return err
	}
	hold, err := media.ParseHold(*mediaHold)
	if err != nil {
		return err
	}
	pages, err := collect.ParsePageNumbers(*pageNumbers)
	if err != nil {
		return fmt.Errorf("-comment-page-numbers: %w", err)
	}
	presence, err := collect.ParsePresence(*videoLooks)
	if err != nil {
		return fmt.Errorf("-api-video-looks: %w", err)
	}
	light, err := parseTiers(*lightChecks)
	if err != nil {
		return fmt.Errorf("-light-comment-checks: %w", err)
	}
	if *firstComments != 0 && *firstComments < 60 { // a later check stops after two pages that are known
		return fmt.Errorf("-first-comments must be 0 or at least 60, not %d", *firstComments)
	}
	if *firstLoadDays < 0 {
		return fmt.Errorf("-first-load-days must be 0 or more, not %d", *firstLoadDays)
	}
	if *refreshNew < 30*time.Minute || *refreshNew > 2*time.Hour {
		return fmt.Errorf("-refresh-new must be 30m to 2h, not %s", *refreshNew)
	}
	if *refreshMonth < 6*time.Hour || *refreshMonth > 24*time.Hour {
		return fmt.Errorf("-refresh-month must be 6h to 24h, not %s", *refreshMonth)
	}
	if *avatarWorkers < 0 || *avatarWorkers > 0 && *avatarWorkers >= *workers {
		return fmt.Errorf("-avatar-workers must be 0 or more and below -workers (%d), not %d", *workers, *avatarWorkers)
	}
	if *channelJobs < 1 {
		return fmt.Errorf("-channel-jobs must be 1 or more, not %d", *channelJobs)
	}
	if *imagesPerMinute < 0 {
		return fmt.Errorf("-images-per-minute must be 0 or more, not %d", *imagesPerMinute)
	}
	if *apiUnits < 0 {
		return fmt.Errorf("-api-units-per-day must be 0 or more, not %d", *apiUnits)
	}
	if *videoLookUnits < 0 {
		return fmt.Errorf("-api-video-look-units-per-day must be 0 or more, not %d", *videoLookUnits)
	}
	if *apiReview != "off" && *apiReview != "compare" {
		return fmt.Errorf("-api-channel-review must be off or compare, not %q", *apiReview)
	}
	if *rawUploads < 1 || *rawUploads > 16 {
		return fmt.Errorf("-raw-uploads must be between 1 and 16, not %d", *rawUploads)
	}
	if *apiCounts != "off" && *apiCounts != "compare" {
		return fmt.Errorf("-api-comment-counts must be off or compare, not %q", *apiCounts)
	}
	if hold[media.AuthorAvatar] {
		*avatarWorkers = 0 // held pictures are not downloaded: nothing to keep jobs for
	}
	lines, err := secrets.ReadLines(pathFromEnv(EnvProxiesFile, DefaultProxiesFile))
	if err != nil {
		return fmt.Errorf("proxy list: %w", err)
	}
	proxies, err := proxypool.ParseList(lines)
	if err != nil {
		return err
	}
	keyer, err := privacy.LoadKeyer(pathFromEnv(EnvPrivacyKeyFile, DefaultPrivacyKeyFile))
	if err != nil {
		return fmt.Errorf("privacy key: %w", err)
	}
	sup := privacy.NewSuppressor(keyer)
	if err := sup.Refresh(ctx, pool); err != nil {
		return fmt.Errorf("suppression list: %w", err)
	}
	live := &kwstore.Live{}
	if _, err := live.Refresh(ctx, pool); err != nil {
		return fmt.Errorf("keywords: %w", err)
	}
	debug, err := phase0.OpenStore(pathFromEnv(EnvDebugDir, DefaultDebugDir))
	if err != nil {
		return err
	}
	if *rawSample < 0 || *rawSample > 1 {
		return fmt.Errorf("-raw-sample must be between 0 and 1, not %v", *rawSample)
	}
	reg := metrics.New()
	raw, rawObjects, err := openRawStore(log, *rawSample, *rawUploads, !*raw30d, monitor.Raw(reg), sup)
	if err != nil {
		return err
	}
	stopRaw := raw.Start(5 * time.Second)
	defer stopRaw()
	poolCfg := proxypool.Config{MinInterval: *interval}
	if *imagesPerMinute > 0 {
		poolCfg.ImageGap = time.Minute / time.Duration(*imagesPerMinute)
	}
	pp := proxypool.New(proxies, poolCfg, time.Now().UnixNano())
	fetch := &phase0.Collector{Client: innertube.New(innertube.Options{Pool: pp, Raw: raw}), Store: debug, Now: time.Now, Log: log}
	rec := &fill.Recorder{}
	store, err := openStorage(log)
	if err != nil {
		return err
	}
	wr := &writer.Writer{Pool: pool, Sup: sup, KW: live, Fill: rec, Media: store != nil}
	stretch := &capacity.Stretcher{Q: pool}
	shares, err := discovery.ParseShareMode(*shareCheck)
	if err != nil {
		return fmt.Errorf("-share-check: %w", err)
	}
	if *backfillDays < 1 || *backfillDays > 3650 {
		return fmt.Errorf("-backfill-days must be between 1 and 3650, not %d", *backfillDays)
	}
	svc := &collect.Service{Pool: pool, Fetch: fetch, Sup: sup, Log: log, WithPlayer: !*noPlayer, Write: wr, Stretch: stretch.Value,
		Window: time.Duration(*backfillDays) * 24 * time.Hour, Raw: raw, SuggestedDaily: *suggestedDaily,
		Pages: pages, Metrics: reg, AtOnce: time.Duration(*firstLoadDays) * 24 * time.Hour,
		Refresh: policy.Refresh{New: *refreshNew, Month: *refreshMonth}}
	handlers := svc.Handlers()
	rss := &detect.RSS{Pool: pool, Feeds: feeds.NewFetcher(fetch.Client), Write: wr, Log: log,
		Recent: svc.RecentUploads,
		// D-076: a mention channel discovery admitted is collected in full
		// once 10% of its latest uploads relate to Iraq (discovery.Shares: of a
		// month of them).
		MentionShare: func(ctx context.Context, channelID string, matching, total int) error {
			moved, err := discovery.MentionToCore(ctx, pool, shares, channelID, matching, total, time.Now())
			if moved {
				log.Info("discovered mention channel made core (D-076)", "channel", channelID, "matching", matching, "of", total)
			}
			return err
		}}
	for k, h := range rss.Handlers() {
		handlers[k] = h
	}
	eng := &comments.Engine{Pool: pool, Client: fetch.Client, Sup: sup, Log: log, Cap: *commentCap, Stretch: stretch.Value, Fill: rec,
		Media: store != nil, SkipByCount: *skipByCount, Light: light, Metrics: reg, Videos: svc, FirstComments: *firstComments, LeaveOutFirstCounts: *leaveOutFirst}
	svc.Comments = eng
	log.Info("comment checks", "light_tiers", *lightChecks)
	for k, h := range eng.Handlers() {
		handlers[k] = h
	}
	// Discovery: website search always; the official API when a key file
	// exists (the quota ceiling is kept in the database).
	var api *ytapi.Client
	if keyPath := pathFromEnv(EnvAPIKeyFile, DefaultAPIKeyFile); fileExists(keyPath) {
		key, err := secrets.ReadFile(keyPath)
		if err != nil {
			return fmt.Errorf("API key: %w", err)
		}
		ledger, _ := ytapi.NewLedger("", 1<<30) // the database ledger is the real ceiling
		api = ytapi.New(key, "", ledger)
	}
	units := apiunits.Budget{Pool: pool, PerDay: *apiUnits}
	disc := &discovery.Runner{Pool: pool, Fetch: fetch, API: api, Write: wr, Sup: sup, Log: log, Ranked: *rankCandidates,
		Look: *apiLook, Units: units, CompareReviews: *apiReview == "compare"}
	eng.API, eng.Units, eng.APICounts = api, units, *apiCounts == "compare"
	if eng.APICounts && api == nil {
		log.Warn("comment counts over the official API are on, but there is no API key: nothing is compared")
	}
	if eng.APICounts && api != nil {
		if _, err := queue.Ensure(ctx, pool, queue.KindCounts, comments.CountsEntity, "", queue.P1, time.Now()); err != nil {
			return err
		}
	}
	svc.API, svc.Presence = api, presence
	svc.PresenceUnits = apiunits.Budget{Pool: pool, PerDay: *videoLookUnits, Of: apiunits.Stats}
	if presence != collect.PresenceOff && api == nil {
		log.Warn("the daily look at every video over the official API is on, but there is no API key: the videos' own checks go on")
	}
	if presence != collect.PresenceOff && api != nil {
		if _, err := queue.Ensure(ctx, pool, queue.KindPresence, collect.PresenceEntity, "", queue.P1, time.Now()); err != nil {
			return err
		}
	}
	if *apiLook && api == nil {
		log.Warn("the first look over the official API is on, but there is no API key: the checks keep their order")
	}
	if *apiLook && api != nil {
		if _, err := queue.Ensure(ctx, pool, queue.KindLook, discovery.LookEntity, "", queue.P1, time.Now()); err != nil {
			return err
		}
	}
	if disc.CompareReviews && api == nil {
		log.Warn("the review of channels over the official API is on, but there is no API key: nothing is compared")
	}
	if disc.CompareReviews && api != nil {
		if _, err := queue.Ensure(ctx, pool, queue.KindReview, discovery.ReviewEntity, "", queue.P1, time.Now()); err != nil {
			return err
		}
	}
	for k, h := range disc.Handlers() {
		handlers[k] = h
	}
	er := &erasure.Service{Pool: pool, Keyer: keyer, Sup: sup, Log: log, Media: store, Webhooks: fileExists(webhooksPath())}
	if rs, ok := rawObjects.(rawscrub.Store); ok {
		er.Raw = rs // an erasure rewrites the raw files naming the account
	}
	for k, h := range er.Handlers() {
		handlers[k] = h
	}
	en := &enrich.Enricher{Pool: pool, Fetch: fetch, Sup: sup, Log: log, Media: store != nil}
	for k, h := range en.Handlers() {
		handlers[k] = h
	}
	if store != nil {
		ms := &media.Service{Pool: pool, Images: fetch.Client, Store: store, Sup: sup, Log: log, Hold: hold}
		if len(hold) > 0 {
			log.Info("image downloads held", "kinds", *mediaHold)
		}
		for k, h := range ms.Handlers() {
			handlers[k] = h
		}
	}
	wsCfg, err := webSubConfig()
	if err != nil {
		return err
	}
	if wsCfg.Enabled() {
		sub := &websub.Subscriber{Pool: pool, Cfg: wsCfg, Log: log}
		for k, h := range sub.Handlers() {
			handlers[k] = h
		}
	}

	// Keep the suppression list and the keywords current.
	go refreshSuppression(ctx, pool, sup, log)
	go live.Run(ctx, pool, time.Minute, func(err error) { log.Warn("refreshing keywords failed", "err", err) })

	host, _ := os.Hostname()
	owner := fmt.Sprintf("%s/%d", host, os.Getpid())
	announce := func() capacity.Worker {
		return announcement(len(proxies), *workers, *avatarWorkers, *interval, *backfillDays, pages, time.Now())
	}

	// At shutdown the planner stops counting this worker at once, so the
	// next pod's capacity isn't counted twice for 15 minutes.
	defer func() {
		wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if err := capacity.Withdraw(wctx, pool, owner, announce(), time.Now()); err != nil {
			log.Warn("withdrawing the capacity announcement failed; it lapses in 15 minutes", "err", err)
		}
	}()
	// Tell the capacity planner what this worker can do.
	go func() {
		t := time.NewTicker(5 * time.Minute)
		defer t.Stop()
		for {
			if err := capacity.Announce(ctx, pool, owner, announce()); err != nil && ctx.Err() == nil {
				log.Warn("announcing capacity failed", "err", err)
			}
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
		}
	}()
	health := &ops.Health{}
	health.Add("database", pool.Ping)
	if n, err := monitor.RestoreQuarantine(ctx, pool, pp); err != nil {
		return fmt.Errorf("restoring proxy quarantines: %w", err)
	} else if n > 0 {
		log.Warn("proxy IPs still in quarantine from before the restart", "ips", n,
			"release", "ytcollect proxies release")
	}
	health.Add("proxies", func(context.Context) error {
		if !pp.Usable() {
			return errors.New("every proxy is quarantined")
		}
		return nil
	})
	serveOps(ctx, *metricsAddr, reg, health, log)
	// Every minute: fill rates and proxy health; every 15 minutes: canaries;
	// daily: the website client version.
	go func() {
		minute := time.NewTicker(time.Minute)
		canary := time.NewTicker(15 * time.Minute)
		daily := time.NewTicker(24 * time.Hour)
		var imageStops int64
		defer minute.Stop()
		defer canary.Stop()
		defer daily.Stop()
		detect := func() {
			if v, err := fetch.Client.DetectClientVersion(ctx); err != nil {
				log.Warn("detecting the website client version failed; the last known one stays", "err", err)
			} else {
				log.Info("website client version", "version", v)
			}
		}
		detect()
		for {
			select {
			case <-ctx.Done():
				return
			case <-minute.C:
				if err := rec.Flush(ctx, pool, time.Now()); err != nil && ctx.Err() == nil {
					log.Warn("saving fill rates failed", "err", err)
				}
				if released, err := monitor.ApplyReleases(ctx, pool, pp); err != nil && ctx.Err() == nil {
					log.Warn("reading proxy releases failed", "err", err)
				} else if len(released) > 0 {
					log.Info("proxy IPs released from quarantine", "ips", released)
				}
				monitor.Database(reg, pool.Stat())
				st := pp.Stats()
				if st.ImageStops > imageStops {
					imageStops = st.ImageStops
					log.Warn("image downloads stopped for a while after several refusals; other work goes on",
						"until", st.ImagesStoppedUntil, "pictures_refused", st.PicturesRefused)
				}
				if err := monitor.Pool(ctx, pool, reg, owner, st, time.Now()); err != nil && ctx.Err() == nil {
					log.Warn("saving proxy health failed", "err", err)
				}
			case <-canary.C:
				monitor.Canary(ctx, pool, fetch, rec, reg, log)
			case <-daily.C:
				detect()
			}
		}
	}()
	w := &worker.Worker{Pool: pool, Owner: owner, Handlers: handlers, OnResult: monitor.Jobs(reg), OnDead: monitor.Dead(reg),
		Concurrency: *workers, AvatarShare: *avatarWorkers, ChannelJobs: *channelJobs, Lease: 15 * time.Minute, Drain: *drain, Log: log,
		// With every IP quarantined, jobs wait in the queue instead of
		// failing (they would be pushed back by up to 6 hours each time).
		Paused: func() string {
			if !pp.Usable() {
				return "every proxy IP is quarantined (ytcollect proxies)"
			}
			return ""
		},
		// Images that stopped after refusals keep their place in the queue;
		// everything else goes on.
		Resting: func(kind string) bool { return kind == queue.KindMedia && pp.ImagesStopped() }}
	log.Info("worker running", "proxies", len(proxies), "interval", interval.String(), "workers", *workers, "avatar_workers", *avatarWorkers,
		"channel_jobs", *channelJobs, "images_per_minute", *imagesPerMinute, "push", wsCfg.Enabled(),
		"raw_responses", raw != nil)
	return w.Run(ctx)
}

// openRawStore opens the raw bucket from YT_RAW_STORAGE_FILE; nil (off)
// when there is no settings file. It returns the bucket too. Responses
// naming an account erased under D-098 are stored rewritten (sup).
func openRawStore(log *slog.Logger, sample float64, uploads int, skipExpiring bool, onResult func(class, result string, n int),
	sup *privacy.Suppressor) (*rawstore.Store, media.Store, error) {
	path := pathFromEnv(EnvRawStorageFile, DefaultRawStorageFile)
	objects, err := media.Load(path)
	if errors.Is(err, media.ErrNotConfigured) {
		log.Info("no raw bucket configured: raw responses are not kept", "settings", path)
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("raw bucket: %w", err)
	}
	base := "file:"
	switch o := objects.(type) {
	case *media.S3Store:
		base = "s3://" + o.Bucket + "/" + o.Prefix
	case media.FileStore:
		base += o.Prefix
	}
	log.Info("raw responses kept", "bucket", base, "sample", sample, "uploads", uploads, "expiring_rest", !skipExpiring)
	return rawstore.New(objects, rawstore.Options{Sample: sample, Workers: uploads, SkipExpiring: skipExpiring, RefBase: base,
		ParserVersion: ytparse.Version, Log: log, OnResult: onResult,
		Erased: func(id string) string { return rawscrub.Replacement(sup, id) }, Erasing: sup.Erasing}), objects, nil
}

// websubCmd runs the push receiver (behind your HTTPS reverse proxy) and
// keeps every listed channel subscribed.
func websubCmd(ctx context.Context, pool *pgxpool.Pool, log *slog.Logger, args []string) error {
	fs := flag.NewFlagSet("websub", flag.ContinueOnError)
	addr := fs.String("addr", ":8080", "address the receiver listens on (put HTTPS in front of it)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfg, err := webSubConfig()
	if err != nil {
		return err
	}
	if !cfg.Enabled() {
		return fmt.Errorf("push is off: set %s (and the secret file) once the subdomain exists (D23)", EnvWebSubCallback)
	}
	keyer, err := privacy.LoadKeyer(pathFromEnv(EnvPrivacyKeyFile, DefaultPrivacyKeyFile))
	if err != nil {
		return fmt.Errorf("privacy key: %w", err)
	}
	sup := privacy.NewSuppressor(keyer)
	if err := sup.Refresh(ctx, pool); err != nil {
		return err
	}
	live := &kwstore.Live{}
	if _, err := live.Refresh(ctx, pool); err != nil {
		return err
	}
	go live.Run(ctx, pool, time.Minute, func(err error) { log.Warn("refreshing keywords failed", "err", err) })
	rc := &websub.Receiver{Pool: pool, Cfg: cfg, Log: log,
		RSS: &detect.RSS{Pool: pool, Write: &writer.Writer{Pool: pool, Sup: sup, KW: live, Media: fileExists(storagePath())}, Log: log}}
	sub := &websub.Subscriber{Pool: pool, Cfg: cfg, Log: log}
	go func() {
		t := time.NewTicker(time.Hour)
		defer t.Stop()
		for {
			if n, err := sub.Ensure(ctx); err != nil && ctx.Err() == nil {
				log.Warn("adding push subscriptions failed", "err", err)
			} else if n > 0 {
				log.Info("push subscriptions queued", "channels", n)
			}
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
		}
	}()
	// Every minute: an erasure's second pass, 10 minutes after the first,
	// relies on every replica's list being at most that old.
	go refreshSuppression(ctx, pool, sup, log)
	health := &ops.Health{}
	health.Add("database", pool.Ping)
	mux := ops.Mux(health, nil)
	mux.Handle("/", rc)
	srv := &http.Server{Addr: *addr, Handler: mux, ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 30 * time.Second}
	go func() {
		<-ctx.Done()
		health.Drain()
		sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	}()
	log.Info("push receiver listening", "addr", *addr)
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// serveOps serves /metrics, /healthz and /readyz on addr ("" = off), for
// as long as the process runs: it outlives ctx, the shutdown signal, so
// /healthz keeps answering while the process drains. From the signal on,
// /readyz answers "draining".
func serveOps(ctx context.Context, addr string, reg *metrics.Registry, health *ops.Health, log *slog.Logger) {
	// Which build is running (REQ-010 fix 16).
	reg.Set("yt_build_info", "The running build: release and commit.",
		map[string]string{"version": version.Version, "revision": version.Revision}, 1)
	go func() {
		<-ctx.Done()
		health.Drain()
	}()
	ops.Serve(context.WithoutCancel(ctx), addr, ops.Mux(health, reg.Handler()), log)
}

// announcement is what the worker tells the capacity planner about itself.
func announcement(proxies, workers, avatarWorkers int, interval time.Duration, backfillDays int, pages collect.PageNumbers, now time.Time) capacity.Worker {
	return capacity.Worker{Proxies: proxies, IntervalS: interval.Seconds(), BackfillDays: backfillDays,
		Jobs: workers - avatarWorkers, PictureJobs: avatarWorkers,
		PageNumbers: pages == collect.PagesOn, At: now}
}

// parseTiers reads a comma-separated list of tiers.
func parseTiers(s string) (map[policy.Tier]bool, error) {
	out := map[policy.Tier]bool{}
	for _, p := range splitList(s) {
		t, err := policy.ParseTier(p)
		if err != nil {
			return nil, err
		}
		out[t] = true
	}
	return out, nil
}
