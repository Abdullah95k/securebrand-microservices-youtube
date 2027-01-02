package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/capacity"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/comments"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/db"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/discovery"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/enrich"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/erasure"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/fbdisc"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/kwstore"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/metrics"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/monitor"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/ops"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/outbox"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/policy"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/privacy"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/queue"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/rawscrub"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/registry"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/sched"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/secrets"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/suggest"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/usage"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/worker"
)

const channelsUsage = `Usage:
  ytcollect channels add [-kind core|mention] [-tier A|B|C|D|M] [-added-by admin|seed|discovery] [-ranked] [-reason TEXT] <@handle|URL|UC…>...
  ytcollect channels import [-kind …] [-tier …] [-added-by …] [-ranked] [-reason TEXT] <file>   (one channel per line; # starts a comment)
      A channel already listed as core stays as it is when added or imported as mention (channels set moves it).
      -ranked: not listed at once; they wait in discovery's ranking and are followed best first, in tier C at most (runbook §35).
  ytcollect channels list [-status listed|dormant|candidate|no_match|removed|all]
  ytcollect channels set -kind core|mention -tier A|B|C|D|M <UC…>
  ytcollect channels unlist [-reason TEXT] <UC…>
`

// channelsCmd runs "channels <sub> …".
func channelsCmd(ctx context.Context, pool *pgxpool.Pool, out io.Writer, args []string) error {
	if len(args) == 0 {
		return errors.New(channelsUsage)
	}
	sub, args := args[0], args[1:]
	fs := flag.NewFlagSet("channels "+sub, flag.ContinueOnError)
	kind := fs.String("kind", registry.Core, "core or mention")
	tier := fs.String("tier", "", "A, B, C, D (core) or M (mention); default C for core, M for mention")
	reason := fs.String("reason", "", "why (kept with the channel)")
	addedBy := fs.String("added-by", registry.ByAdmin, "who first found the channel: admin (you), seed or discovery; "+
		"a mention channel discovery found moves to core once 10% of its uploads relate to Iraq")
	ranked := fs.Bool("ranked", false, "import and add: don't list the channels at once; they wait in discovery's ranking and are followed best first, "+
		"with a share of the places of their own (scheduler -follow-owner-share)")
	status := fs.String("status", "listed", "which channels to list (all = every status)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	var t policy.Tier
	if *tier != "" {
		var err error
		if t, err = policy.ParseTier(*tier); err != nil {
			return err
		}
	}
	switch sub {
	case "add", "import":
		var inputs []string
		if sub == "import" {
			if fs.NArg() != 1 {
				return errors.New(channelsUsage)
			}
			var err error
			if inputs, err = readList(fs.Arg(0)); err != nil {
				return err
			}
		} else {
			inputs = fs.Args()
		}
		if len(inputs) == 0 {
			return errors.New(channelsUsage)
		}
		for _, in := range inputs {
			if err := registry.AddInput(ctx, pool, registry.Input{Input: in, Kind: *kind, Tier: t, AddedBy: *addedBy, Reason: *reason, Ranked: *ranked}); err != nil {
				return fmt.Errorf("%s: %w", in, err)
			}
		}
		if *ranked {
			fmt.Fprintf(out, "%d channel(s) queued; a worker resolves them, and they wait in the ranking until they are followed.\n", len(inputs))
			return nil
		}
		fmt.Fprintf(out, "%d channel(s) queued; a worker resolves and lists them (see \"ytcollect health\").\n", len(inputs))
		return nil
	case "list":
		st := *status
		if st == "all" {
			st = ""
		}
		chans, err := registry.Channels(ctx, pool, st)
		if err != nil {
			return err
		}
		tw := tabwriter.NewWriter(out, 0, 2, 2, ' ', 0)
		fmt.Fprintln(tw, "CHANNEL\tHANDLE\tKIND\tTIER\tSCORE\tSTATUS\tADDED BY\tLAST CHECKED")
		for _, c := range chans {
			last := "never"
			if c.LastChecked != nil {
				last = c.LastChecked.UTC().Format(time.RFC3339)
			}
			score := "-"
			if c.Score != nil {
				score = fmt.Sprintf("%.2f", *c.Score)
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", c.ID, c.Handle, c.Kind, c.Tier, score, c.Status, c.AddedBy, last)
		}
		if err := tw.Flush(); err != nil {
			return err
		}
		fmt.Fprintf(out, "%d channel(s)\n", len(chans))
		return nil
	case "set":
		if fs.NArg() != 1 || t == "" {
			return errors.New(channelsUsage)
		}
		return registry.Set(ctx, pool, fs.Arg(0), *kind, t)
	case "unlist":
		if fs.NArg() != 1 {
			return errors.New(channelsUsage)
		}
		return registry.Unlist(ctx, pool, fs.Arg(0), *reason)
	}
	return errors.New(channelsUsage)
}

func readList(path string) ([]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if i := strings.Index(line, "#"); i >= 0 {
			line = strings.TrimSpace(line[:i])
		}
		if line != "" {
			out = append(out, line)
		}
	}
	return out, sc.Err()
}

// healthCmd prints the queue by kind and priority.
func healthCmd(ctx context.Context, pool *pgxpool.Pool, out io.Writer) error {
	st, err := queue.Stats(ctx, pool)
	if err != nil {
		return err
	}
	sw, err := worker.LoadSwitches(ctx, pool)
	if err != nil {
		return err
	}
	tw := tabwriter.NewWriter(out, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "PRIORITY\tKIND\tJOBS\tDUE NOW\tRUNNING\tFAILING\tDEAD\tOLDEST DUE\tSWITCH")
	for _, d := range st {
		state := "on"
		if sw["all"] || sw[d.Kind] {
			state = "OFF"
		}
		fmt.Fprintf(tw, "P%d\t%s\t%d\t%d\t%d\t%d\t%d\t%s\t%s\n", d.Priority, d.Kind, d.Total, d.Due, d.Leased, d.Failing,
			d.Dead, d.Oldest.Round(time.Minute), state)
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	over, conc, err := queue.OverdueWork(ctx, pool)
	if err != nil {
		return err
	}
	if len(over) > 0 {
		fmt.Fprintln(out, "\nOverdue work by tier (\"-\": no listed channel), kind and priority:")
		tw = tabwriter.NewWriter(out, 0, 2, 2, ' ', 0)
		fmt.Fprintln(tw, "TIER\tPRIORITY\tKIND\tOVERDUE JOBS\tDEBT HOURS\tOLDEST")
		for _, o := range over {
			fmt.Fprintf(tw, "%s\tP%d\t%s\t%d\t%.0f\t%s\n", o.Tier, o.Priority, o.Kind, o.Jobs, o.DebtHours, o.Oldest.Round(time.Minute))
		}
		if err := tw.Flush(); err != nil {
			return err
		}
	}
	if len(conc) > 0 {
		fmt.Fprintln(out, "\nOnly a few jobs of one channel run at a time (worker -channel-jobs). Overdue jobs by tier, and how many the 10 busiest channels hold:")
		tw = tabwriter.NewWriter(out, 0, 2, 2, ' ', 0)
		fmt.Fprintln(tw, "TIER\tCHANNELS WITH OVERDUE JOBS\tOVERDUE JOBS\tHELD BY THE 10 BUSIEST\tMOST ON ONE CHANNEL")
		for _, c := range conc {
			pct := 0.0
			if c.Jobs > 0 {
				pct = float64(c.TopJobs) / float64(c.Jobs) * 100
			}
			fmt.Fprintf(tw, "%s\t%d\t%d\t%d (%.0f%%)\t%d\n", c.Tier, c.Channels, c.Jobs, c.TopJobs, pct, c.TopLargest)
		}
		if err := tw.Flush(); err != nil {
			return err
		}
	}
	var listed, inputsFailed int
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM channels WHERE status = 'listed'`).Scan(&listed)
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM channel_inputs WHERE error IS NOT NULL`).Scan(&inputsFailed)
	fmt.Fprintf(out, "\nListed channels: %d. Channel inputs that could not be resolved: %d.\n", listed, inputsFailed)
	if inputsFailed > 0 {
		rows, err := pool.Query(ctx, `SELECT input, error FROM channel_inputs WHERE error IS NOT NULL ORDER BY input LIMIT 20`)
		if err == nil {
			for rows.Next() {
				var in, e string
				if rows.Scan(&in, &e) == nil {
					fmt.Fprintf(out, "  %s: %s\n", in, e)
				}
			}
			rows.Close()
		}
	}
	return nil
}

// switchCmd turns a job kind (or "all") off or on.
func switchCmd(ctx context.Context, pool *pgxpool.Pool, out io.Writer, args []string) error {
	if len(args) != 2 || (args[1] != "on" && args[1] != "off") {
		return errors.New("usage: ytcollect switch <job kind|all> on|off")
	}
	if err := worker.SetSwitch(ctx, pool, args[0], args[1] == "off"); err != nil {
		return err
	}
	fmt.Fprintf(out, "%s is now %s (workers pick it up within 30 seconds)\n", args[0], args[1])
	return nil
}

// schedulerCmd runs the maintenance loop: partitions ahead of time and the
// official-API hit purge (daily), missing recurring jobs, the search
// rotation, the database size and the sent outbox events (hourly), the
// commenter graph (daily) and tier recompute (weekly).
func schedulerCmd(ctx context.Context, pool *pgxpool.Pool, log *slog.Logger, args []string) error {
	fs := flag.NewFlagSet("scheduler", flag.ContinueOnError)
	metricsAddr := fs.String("metrics-addr", ":9102", "the ops port: /metrics, /healthz and /readyz (empty: off)")
	variantsFile := fs.String("variants-file", "/etc/yts-variants/variants.txt", "a plain list of extra keyword spellings, imported when it changes (absent: nothing)")
	keywordList := fs.String("keyword-list", "/etc/yts-keyword-list/keywords.tsv", "the platform's shared keyword list (\"term<TAB>language[<TAB>group]\" per line), imported when it changes (absent: nothing)")
	outboxKeep := fs.Duration("outbox-keep", outbox.Keep, "how long sent outbox events stay before the hourly prune deletes them (unsent ones always stay; the chart sets 6 hours, the owner's choice of 1 January)")
	removeFirstTexts := fs.Bool("remove-first-texts", false, "remove the copies of comments' first texts that comment_versions holds from before January 2027, a part every minute until none is left (the texts stay in comments; only with a worker that stores a first text once)")
	pauseTasks := fs.String("pause-tasks", "", "scheduler tasks not to run for now, comma-separated by name (for an incident; nothing is deleted)")
	minStretch := fs.Float64("min-stretch", 1, "refresh tiers C, D and M at least this many times less often (1: only as the capacity planner needs; at most 8)")
	targetUse := fs.Float64("target-use", usage.TargetUse, "the share (0.5 to 1) of the IPs' limit that the capacity planner may fill before it refreshes tiers C, D and M less often")
	fbURL := fs.String("fb-url", "", "the Facebook collector's API address: send it the Facebook links of listed channels (D-065; empty: off)")
	fbKeyFile := fs.String("fb-key-file", "/etc/yts-fb-discovery/key", "the file holding the Facebook collector's API key (with -fb-url)")
	fbDaily := fs.Int("fb-daily", fbdisc.DefaultDaily, "most new Facebook links sent a day (UTC); -1: no daily limit")
	checksPerDay := fs.Int("candidate-checks-per-day", 0, "candidate checks a day that run ahead of older work, the most promising first (0: they wait for spare time)")
	followPerDay := fs.Int("follow-per-day", 0, "channels a day to follow from the top of the ranking of all accepted ones (worker -rank-candidates); 0: none")
	followMin := fs.Float64("follow-min-score", discovery.DefaultFollowMin, "the least follow score (0 to 1) that -follow-per-day follows")
	ownerShare := fs.Float64("follow-owner-share", discovery.DefaultOwnerShare, "the share (0 to 1) of -follow-per-day for the owner's lists (channels import -ranked) while any of them wait, best first, without the minimum")
	keywordsLast := fs.Bool("follow-keywords-last", false, "new finds that only keywords tie to Iraq are followed after all that the country, an Iraqi phone number, the dialect or Kurdish writing ties to it too")
	shareCheck := fs.String("share-check", "off", "measure daily how much of a month of uploads is about Iraq, for each channel from abroad that discovery found: count: keep and log it; on: channels also move by it, up to full collection at 10%, and back to \"only what matches\" after a week under it (the worker needs the same value); off: no measure")
	rawBudget := fs.Int("raw-scrub-budget", rawscrub.DefaultBudget, "most raw files the raw scrub reads every 10 minutes")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *rawBudget < 1 {
		return fmt.Errorf("scheduler: -raw-scrub-budget must be at least 1")
	}
	shares, err := discovery.ParseShareMode(*shareCheck)
	if err != nil {
		return fmt.Errorf("scheduler: -share-check: %w", err)
	}
	if *checksPerDay < 0 || *checksPerDay > discovery.MaxChecksPerDay {
		return fmt.Errorf("scheduler: -candidate-checks-per-day %d is not between 0 and %d", *checksPerDay, discovery.MaxChecksPerDay)
	}
	if *followPerDay < 0 {
		return fmt.Errorf("scheduler: -follow-per-day must be 0 or more, not %d", *followPerDay)
	}
	if *followMin < 0 || *followMin > 1 {
		return fmt.Errorf("scheduler: -follow-min-score %v is not between 0 and 1", *followMin)
	}
	if *ownerShare < 0 || *ownerShare > 1 {
		return fmt.Errorf("scheduler: -follow-owner-share %v is not between 0 and 1", *ownerShare)
	}
	var fb *fbdisc.Sender
	if *fbURL != "" {
		if *fbDaily == 0 || *fbDaily < -1 {
			return fmt.Errorf("scheduler: -fb-daily must be at least 1, or -1 for no daily limit")
		}
		key, err := secrets.ReadFile(*fbKeyFile)
		if err != nil || key == "" {
			return fmt.Errorf("scheduler: the Facebook collector's key file can't be read (-fb-key-file)")
		}
		fb = &fbdisc.Sender{Pool: pool, URL: *fbURL, Key: key, Daily: *fbDaily, Log: log}
		log.Info("facebook discovery on", "daily", *fbDaily)
	}
	if *outboxKeep < time.Hour {
		return fmt.Errorf("scheduler: -outbox-keep %v is under an hour", *outboxKeep)
	}
	if *minStretch < 1 || *minStretch > capacity.MaxStretch {
		return fmt.Errorf("scheduler: -min-stretch %v is not between 1 and %v", *minStretch, capacity.MaxStretch)
	}
	if !(*targetUse >= 0.5 && *targetUse <= 1) {
		return fmt.Errorf("scheduler: -target-use %v is not between 0.5 and 1", *targetUse)
	}
	reg := metrics.New()
	health := &ops.Health{}
	health.Add("database", pool.Ping)
	serveOps(ctx, *metricsAddr, reg, health, log)
	// Outgoing webhooks: sent from here, every 10 seconds.
	wh, err := dispatcher(pool, log)
	if err != nil {
		return fmt.Errorf("webhooks: %w", err)
	}
	if wh != nil {
		log.Info("webhooks on", "endpoints", len(wh.Cfg.Endpoints))
		go wh.Run(ctx, 10*time.Second)
	}
	tasks := []*sched.Task{
		{Name: "metrics", Every: time.Minute, Run: func() error { return monitor.DB(ctx, pool, reg, time.Now()) }},
		{Name: "candidate checks", Every: time.Minute, Run: func() error {
			_, err := discovery.PaceChecks(ctx, pool, *checksPerDay, time.Now())
			return err
		}},
		{Name: "channel following", Every: time.Minute, Run: func() error {
			return followRanking(ctx, pool, reg, log, discovery.Plan{PerDay: *followPerDay, Least: *followMin, OwnerShare: *ownerShare,
				KeywordsLast: *keywordsLast})
		}},
		{Name: "partitions", Every: 24 * time.Hour, Run: func() error { return db.EnsurePartitions(ctx, pool, time.Now(), 3) }},
		{Name: "rearm", Every: time.Hour, Run: func() error {
			n, err := registry.Rearm(ctx, pool)
			if n > 0 {
				log.Info("missing jobs re-added", "jobs", n)
			}
			return err
		}},
		{Name: "search terms", Every: time.Hour, Run: func() error {
			added, removed, err := discovery.SyncTerms(ctx, pool)
			if added+removed > 0 {
				log.Info("search rotation updated", "added", added, "removed", removed)
			}
			return err
		}},
		{Name: "API data expiry", Every: 24 * time.Hour, Run: func() error {
			e, err := discovery.ExpireAPIData(ctx, pool, time.Now())
			if e != (discovery.APIExpiry{}) {
				log.Info("official-API data past 30 days handled (YouTube's API rule)", "hits_deleted", e.Hits,
					"video_api_fields_cleared", e.Videos, "candidates_removed", e.Candidates, "checks_moved_up", e.Prioritised, "first_looks_cleared", e.Looks, "video_numbers_deleted", e.Counts, "reviews_deleted", e.Reviews)
			}
			return err
		}},
		{Name: "commenter graph", Every: 24 * time.Hour, Run: func() error {
			_, err := discovery.CommenterGraph(ctx, pool)
			return err
		}},
		{Name: "privacy audit", Every: 24 * time.Hour, Run: func() error {
			s, err := privacyService(ctx, pool, log)
			if err != nil {
				return err
			}
			res, err := s.Audit(ctx)
			if err != nil {
				return err
			}
			log.Info("privacy audit done", "suppressed_found_and_erased", res.Total())
			return db.SetSetting(ctx, pool, monitor.AuditKey, monitor.AuditResult{Violations: res.Total(), At: time.Now()})
		}},
		{Name: "suppression list copy", Every: time.Hour, Run: func() error {
			return copySuppressionList(ctx, pool, log)
		}},
		{Name: "archive", Every: 24 * time.Hour, Run: func() error {
			a, err := archiverOrNil(ctx, pool, log)
			if a == nil || err != nil {
				return err
			}
			_, err = a.Run(ctx)
			return err
		}},
		{Name: "archive scrub", Every: time.Hour, Run: func() error {
			a, err := archiverOrNil(ctx, pool, log)
			if a == nil || err != nil {
				return err
			}
			_, err = a.Scrub(ctx)
			return err
		}},
		// D-098 follow-up: raw files naming an erased account are rewritten,
		// whether the daily privacy audit runs or not.
		{Name: "raw scrub", Every: 10 * time.Minute, Run: func() error { return rawScrub(ctx, pool, log, *rawBudget) }},
		// An erasure finished everywhere is answered to the portal.
		{Name: "erasure answers", Every: 5 * time.Minute, Run: func() error {
			raw, err := openRawBucket()
			if err != nil {
				return err
			}
			n, err := erasure.Answer(ctx, pool, raw != nil, time.Now())
			if n > 0 {
				log.Info("erasures finished and answered", "requests", n)
			}
			return err
		}},
		{Name: "retention", Every: 24 * time.Hour, Run: func() error {
			r, err := privacy.LoadRetention(ctx, pool)
			if err != nil || r.Forever() && !r.RedactDeletedComments {
				return err // everything is kept (the default)
			}
			out, err := erasure.ApplyRetention(ctx, pool, r, time.Now())
			log.Info("retention settings applied", "rows", out)
			return err
		}},
		{Name: "database size", Every: time.Hour, Run: func() error { return usage.SampleSize(ctx, pool, time.Now()) }},
		{Name: "coverage roll-up", Every: time.Hour, Run: func() error {
			// One JobCoverage per job kind and finished hour (fix 12), from
			// the usage tables; hours that ended 10 minutes ago or more, so
			// the hour's last jobs are in; two days back, once each.
			now := time.Now()
			n, err := outbox.New(ctx, now).Coverage(ctx, pool, now.Add(-48*time.Hour), now.Add(-10*time.Minute))
			if n > 0 {
				log.Info("coverage roll-ups added to the outbox", "events", n)
			}
			return err
		}},
		{Name: "comment coverage catch-up", Every: 5 * time.Minute, Run: func() error {
			// Once, spread out: the coverage of videos whose comments were
			// read before it was sent after each reading (migration 0038).
			n, err := comments.CatchUp(ctx, pool, comments.CatchUpPerRun)
			if n > 0 {
				log.Info("comment coverage sent for videos read before", "videos", n)
			}
			return err
		}},
		{Name: "first comment texts", Every: time.Minute, Run: func() error {
			// Once, a part at a time (-remove-first-texts).
			if !*removeFirstTexts {
				return nil
			}
			n, done, err := comments.RemoveFirstTexts(ctx, pool, comments.FirstTextsPerRun)
			if n > 0 {
				log.Info("copies of comments' first texts removed", "rows", n, "done", done)
			}
			return err
		}},
		{Name: "outbox prune", Every: time.Hour, Run: func() error {
			// Sent events are copies made for sending: they go after
			// -outbox-keep (6 hours, the owner, 1 January). Unsent ones stay
			// until sent.
			n, err := outbox.Prune(ctx, pool, time.Now().Add(-*outboxKeep))
			if n > 0 {
				log.Info("sent outbox events deleted", "rows", n)
			}
			return err
		}},
		{Name: "capacity", Every: time.Hour, Run: func() error {
			r, err := capacity.PlanWith(ctx, pool, time.Now(), capacity.Options{MinStretch: *minStretch, TargetUse: *targetUse, ChecksPerDay: *checksPerDay})
			if err == nil {
				log.Info("capacity plan", "supply_per_hour", int(r.SupplyPerHour), "ips_per_hour", int(r.IPsPerHour), "jobs_per_hour", int(r.JobsPerHour),
					"per_job_hour", int(r.PerJobHour), "target_use", r.TargetUse, "demand_per_hour", int(r.DemandPerHour),
					"fixed_per_hour", int(r.FixedPerHour), "stretchable_per_hour", int(r.StretchablePerHour),
					"pages_per_hour", int(r.PagesPerHour), "spare_time_per_hour", int(r.SpareTimePerHour), "spare_debt_hours", r.SpareDebtHours, "top_kinds", r.TopKinds(6),
					"stretch", r.Stretch, "min_stretch", *minStretch, "recommended_ips", r.RecommendedIPs, "recommended_jobs", r.RecommendedJobs, "debt_hours", r.DebtHours)
			}
			return err
		}},
		{Name: "keyword variants", Every: time.Hour, Run: func() error {
			// The expanded spellings' list (the owner, 20 December), when
			// mounted: imported when its content changes.
			n, err := importVariantsFile(ctx, pool, *variantsFile)
			if n.Added+n.NewKeywords > 0 {
				log.Info("keyword variants imported", "spellings", n.Added, "new_keywords", n.NewKeywords, "skipped", n.Skipped)
			}
			return err
		}},
		{Name: "keyword list", Every: 10 * time.Minute, Run: func() error {
			// The platform's shared keyword list (the Secret keyword-list,
			// contracts v1.5.0), when mounted: imported when its content
			// changes; terms are added, never removed. Counts only: the
			// list names who is monitored.
			n, err := importKeywordList(ctx, pool, *keywordList)
			if n.Added+n.NewKeywords+n.Skipped > 0 {
				log.Info("shared keyword list imported", "spellings", n.Added, "new_keywords", n.NewKeywords, "skipped", n.Skipped)
			}
			return err
		}},
		{Name: "keyword suggestions", Every: 24 * time.Hour, Run: func() error {
			r, err := suggest.Run(ctx, pool, time.Now())
			if err != nil {
				return err
			}
			ps, err := suggest.MeasurePrecision(ctx, pool, time.Now())
			low := 0
			for _, p := range ps {
				if p.Low {
					low++
				}
			}
			log.Info("keyword suggestions and precision", "suggested", r.Suggested, "activated", r.Activated,
				"general", r.General, "general_discovered", r.GeneralDiscovered, "low_precision_keywords", low)
			return err
		}},
		{Name: "foreign channels", Every: 24 * time.Hour, Run: func() error {
			r, err := discovery.Shares(ctx, pool, shares, time.Now())
			if shares != discovery.ShareOff {
				log.Info("channels from abroad, by a month of uploads", "mode", string(shares), "in_full", r.Full, "under_10", r.Low, "due_back", r.Due,
					"over_10_by_own_words_only", r.OwnWords, "only_what_matches", r.Matching, "ready_to_move_up", r.Ready, "moved_up", r.Up, "moved_back", r.Back,
					"owners_in_full", r.Chosen, "owners_under_10", r.ChosenLow, "owners_over_10_by_own_words_only", r.ChosenOwnWords)
			}
			return err
		}},
		{Name: "facebook discovery", Every: 10 * time.Minute, Run: func() error {
			if fb == nil {
				return nil
			}
			st, err := fb.Run(ctx)
			if st.Found+st.Sent > 0 {
				log.Info("facebook links", "new", st.Found, "sent", st.Sent, "paused", st.Paused)
			}
			return err
		}},
		{Name: "enrichment order", Every: 24 * time.Hour, Run: func() error {
			_, err := enrich.Prioritise(ctx, pool)
			return err
		}},
		{Name: "tiers", Every: 7 * 24 * time.Hour, Run: func() error {
			n, err := discovery.RecomputeTiers(ctx, pool, time.Now())
			if n > 0 {
				log.Info("channel tiers recomputed", "moved", n)
			}
			return err
		}},
	}
	runner := &sched.Runner{Q: pool, Log: log, Tasks: tasks}
	if err := runner.Pause(splitList(*pauseTasks)); err != nil {
		return fmt.Errorf("scheduler: -pause-tasks: %w", err)
	}
	if p := runner.Paused(); len(p) > 0 {
		log.Warn("scheduler tasks paused", "tasks", strings.Join(p, ", "))
	}
	log.Info("scheduler running")
	runner.Run(ctx)
	return nil
}

// followRanking follows the next channels of the ranking and shows, whether
// any are to be followed or not, if the work already taken on leaves room.
func followRanking(ctx context.Context, pool *pgxpool.Pool, reg *metrics.Registry, log *slog.Logger, plan discovery.Plan) error {
	var sup *privacy.Suppressor
	if plan.PerDay > 0 {
		var err error
		if sup, err = suppressor(ctx, pool); err != nil {
			return err
		}
	}
	f, err := discovery.Follow(ctx, pool, sup, plan, time.Now())
	if err != nil {
		return err
	}
	paused := 0.0
	if f.Paused {
		paused = 1
	}
	reg.Set("yt_discovery_late_jobs", "Jobs at P0 to P2 overdue by more than 30 minutes, without images, commenters, discovery's checks and kinds switched off.", nil, float64(f.Late))
	reg.Set("yt_discovery_first_load_jobs", "First readings of past videos and comments that wait, of the channels followed from the ranking; a channel whose backfill waits counts as 600.", nil, float64(f.FirstLoad))
	reg.Set("yt_discovery_follow_paused", "1 while following channels from the ranking pauses: too many jobs are late (yt_discovery_late_jobs), too many first readings wait (yt_discovery_first_load_jobs), or the last two capacity plans slowed refreshes down (yt_capacity_stretch).", nil, paused)
	if f.Followed > 0 {
		log.Info("channels followed from the ranking", "channels", f.Followed, "from_owner_lists", f.FromLists)
	}
	return nil
}

// splitList splits a comma-separated flag into its trimmed, non-empty parts.
func splitList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// importVariantsFile imports the variants list at path when its content
// differs from the last one imported (its SHA-256 is kept in settings). A
// missing file is not an error.
func importVariantsFile(ctx context.Context, pool *pgxpool.Pool, path string) (kwstore.VariantsResult, error) {
	var res kwstore.VariantsResult
	err := importOnChange(ctx, pool, path, "keywords/variants_sha256", func(r io.Reader) (err error) {
		res, err = kwstore.ImportVariants(ctx, pool, r)
		return err
	})
	return res, err
}

// importKeywordList imports the platform's shared keyword list (the Secret
// keyword-list) at path when its content changed, as importVariantsFile
// does. A missing file (no list yet) is not an error.
func importKeywordList(ctx context.Context, pool *pgxpool.Pool, path string) (kwstore.ListResult, error) {
	var res kwstore.ListResult
	err := importOnChange(ctx, pool, path, "keywords/list_sha256", func(r io.Reader) (err error) {
		res, err = kwstore.ImportList(ctx, pool, r)
		return err
	})
	return res, err
}

// importOnChange runs imp on the file at path when its SHA-256 differs from
// the one kept under key, then keeps the new one. Nothing happens for a
// missing or empty path.
func importOnChange(ctx context.Context, pool *pgxpool.Pool, path, key string, imp func(io.Reader) error) error {
	if path == "" {
		return nil
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	sum := sha256.Sum256(data)
	h := hex.EncodeToString(sum[:])
	var last string
	if _, err := db.GetSetting(ctx, pool, key, &last); err != nil {
		return err
	}
	if last == h {
		return nil
	}
	if err := imp(bytes.NewReader(data)); err != nil {
		return err
	}
	return db.SetSetting(ctx, pool, key, h)
}
