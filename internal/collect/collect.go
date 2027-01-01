// Package collect holds the job handlers that read YouTube and store what
// they find (plan §8.4): resolving channel inputs, channel pages and
// snapshots, the 365-day backfill, regular tab checks, and video details.
//
// Fetching reuses the client and parsers that Phase 0 measured against the
// real website (phase0.Collector: logged out, through the proxy pool, with
// its pacing, failover and block handling).
package collect

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/apiunits"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/discovery"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/innertube"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/media"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/metrics"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/phase0"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/policy"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/privacy"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/proxypool"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/queue"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/rawstore"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/registry"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/worker"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/writer"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/ytapi"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/ytparse"
)

// Service carries what the handlers need.
type Service struct {
	Pool       *pgxpool.Pool
	Fetch      *phase0.Collector
	Write      *writer.Writer
	Sup        *privacy.Suppressor
	Log        *slog.Logger
	Now        func() time.Time
	WithPlayer bool          // read the player endpoint for tags and category
	Window     time.Duration // backfill depth (default 365 days)
	// AtOnce: of a new channel's past videos, those older than this are read
	// in spare time (P4), the others at P3. 0: all at P3. Not for tiers A and
	// B, nor for a channel that a client watches.
	AtOnce   time.Duration
	MaxPages int             // safety limit per tab (default 400)
	Stretch  func() float64  // the capacity planner's stretch for C, D, M; nil = 1
	Raw      *rawstore.Store // keeps the pages behind a parse failure; nil = off
	// Refresh: tier A's videos read less often for their numbers, except a
	// client's channels and streams about to start. Zero: as ever.
	Refresh policy.Refresh
	// SuggestedDaily caps the new discovery candidates a day from suggested
	// videos (the owner, 14 November); 0 = off, negative = no daily limit.
	SuggestedDaily int
	// Pages: what the watch pages that comment checks open are used for
	// (comments.Engine.Videos passes them on; "" is PagesOff).
	Pages   PageNumbers
	Metrics *metrics.Registry // nil: none
	// Presence: every held video is looked at once a day over the official
	// API, within PresenceUnits ("" is PresenceOff; presence.go).
	Presence      Presence
	API           *ytapi.Client // nil: no key
	PresenceUnits apiunits.Budget
	// Comments gets the page of a video's own reading for the first check of
	// its comments (comments.Engine; nil: that check opens it again).
	Comments interface {
		KeepPage(videoID string, page ytparse.WatchInfo, proxy string)
	}

	recentTabs tabCache // tab parameters for RecentUploads
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Service) stretch(d time.Duration, t policy.Tier) time.Duration {
	if s.Stretch == nil {
		return d
	}
	return policy.Stretch(d, t, s.Stretch())
}

// Handlers maps job kinds to handlers.
func (s *Service) Handlers() map[string]worker.Handler {
	return map[string]worker.Handler{
		queue.KindResolve:   s.resolve,
		queue.KindChannel:   s.channel,
		queue.KindBackfill:  s.backfill,
		queue.KindTabs:      s.tabs,
		queue.KindVideo:     s.video,
		queue.KindPosts:     s.posts,
		queue.KindPlaylists: s.playlists,
		queue.KindPresence:  s.presence,
		queue.KindMissing:   s.missing,
	}
}

// retryable says whether an error is worth retrying: blocks, parked
// requests, network trouble and server errors are; "not found" is not.
func retryable(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, innertube.ErrNotFound) {
		return false
	}
	return errors.Is(err, innertube.ErrBlocked) || errors.Is(err, proxypool.ErrParked) || errors.Is(err, proxypool.ErrNoProxy) ||
		errors.Is(err, context.DeadlineExceeded) || errors.Unwrap(err) != nil || strings.Contains(err.Error(), "HTTP 5")
}

// resolve turns a channel input into a channel ID and lists the channel.
func (s *Service) resolve(ctx context.Context, j queue.Job) (time.Time, error) {
	in, err := registry.PendingInput(ctx, s.Pool, j.EntityID)
	if errors.Is(err, pgx.ErrNoRows) {
		return time.Time{}, nil // the input was withdrawn
	}
	if err != nil {
		return time.Time{}, err
	}
	var cost phase0.Cost
	id, err := s.Fetch.Resolve(ctx, j.EntityID, &cost)
	if err != nil {
		if retryable(err) && j.Attempts < 5 {
			return time.Time{}, err
		}
		return time.Time{}, registry.InputResolved(ctx, s.Pool, j.EntityID, "", err)
	}
	if in.Ranked {
		err = discovery.Enlist(ctx, s.Pool, s.Sup, id, in, s.now())
	} else {
		err = registry.List(ctx, s.Pool, s.Sup, id, in)
	}
	if err != nil {
		if errors.Is(err, registry.ErrSuppressed) || errors.Is(err, discovery.ErrUnlisted) {
			return time.Time{}, registry.InputResolved(ctx, s.Pool, j.EntityID, "", err)
		}
		return time.Time{}, err
	}
	return time.Time{}, registry.InputResolved(ctx, s.Pool, j.EntityID, id, nil)
}

type channelInfo struct {
	kind string
	tier policy.Tier
	hot  bool // a client watches it (registry.Hot): never log that
}

func (s *Service) channelInfo(ctx context.Context, id string) (channelInfo, bool, error) {
	var ci channelInfo
	var tier, status string
	err := s.Pool.QueryRow(ctx, `SELECT kind, tier, status, EXISTS (SELECT 1 FROM hot_channels h WHERE h.channel_id = c.id)
		FROM channels c WHERE id = $1`, id).Scan(&ci.kind, &tier, &status, &ci.hot)
	if errors.Is(err, pgx.ErrNoRows) {
		return ci, false, nil
	}
	ci.tier = policy.Tier(tier)
	return ci, err == nil && status == "listed", err
}

// channel reads the channel page and About panel and stores a snapshot.
func (s *Service) channel(ctx context.Context, j queue.Job) (time.Time, error) {
	ci, listed, err := s.channelInfo(ctx, j.EntityID)
	if err != nil || !listed {
		return time.Time{}, err // not listed any more: drop the job
	}
	var before string      // its number of videos, as the last check read it
	var checked *time.Time // when that was
	if err := s.Pool.QueryRow(ctx, `SELECT COALESCE(videos_text, ''), last_checked FROM channels WHERE id = $1`, j.EntityID).Scan(&before, &checked); err != nil {
		return time.Time{}, err
	}
	var cost phase0.Cost
	res, err := s.Fetch.Channel(ctx, j.EntityID, &cost)
	if errors.Is(err, innertube.ErrNotFound) || err == nil && res.Channel.ID == "" && res.Channel.Title == "" {
		removed, merr := s.Write.ChannelMissing(ctx, j.EntityID)
		if merr != nil {
			return time.Time{}, merr
		}
		if removed {
			s.Log.Info("channel gone; marked removed, its data is kept", "channel", j.EntityID)
			_, err := queue.RemoveChannel(ctx, s.Pool, j.EntityID)
			return time.Time{}, err
		}
		return s.now().Add(time.Hour), nil // check once more soon
	}
	if err != nil {
		return time.Time{}, err
	}
	if res.Channel.Title == "" {
		// Kept as a parse failure, with the raw answer, so the page can be
		// looked at; the channel is still stored, and its event is partial.
		msg := "channel page without a title"
		if len(res.Channel.Tabs) == 0 {
			msg += " or tabs"
		}
		s.parseFailure(ctx, "browse:channel", "channel", j.EntityID, msg)
	}
	if res.Channel.ID == "" {
		res.Channel.ID = j.EntityID
	}
	ch := writer.ChannelFrom(res.Channel, res.About, res.HasAbout)
	if _, err := s.Write.Channel(ctx, ch); err != nil {
		if errors.Is(err, writer.ErrSuppressed) {
			return time.Time{}, registry.Unlist(ctx, s.Pool, j.EntityID, "erased")
		}
		return time.Time{}, err
	}
	if err := s.videosFell(ctx, j.EntityID, ytparse.ParseCount(before), ch.Videos, checked); err != nil {
		return time.Time{}, err
	}
	return s.now().Add(s.stretch(policy.ChannelSnapshot(ci.tier), ci.tier)), nil
}

// tabKeys are the tabs that hold uploads (plan: Videos, Shorts, Live).
var tabKeys = []string{"videos", "shorts", "streams"}

func listingKind(tab string, it ytparse.VideoItem) ytparse.Kind {
	if it.Kind != "" && it.Kind != ytparse.KindVideo {
		return it.Kind
	}
	switch tab {
	case "shorts":
		return ytparse.KindShort
	case "streams":
		return writer.WasLive // no "live now" badge: a past broadcast
	}
	return ytparse.KindVideo
}

// inSpareTime says whether the first load leaves a video of that upload time
// for spare time (AtOnce).
func (s *Service) inSpareTime(ci channelInfo, published time.Time) bool {
	return s.AtOnce > 0 && !ci.hot && ci.tier != policy.A && ci.tier != policy.B && !published.IsZero() &&
		!published.After(s.now().Add(-s.AtOnce))
}

// backfill reads the last Window of uploads from the channel's tabs and
// queues every video found. It runs once per channel; when a tab's dates
// couldn't be read (phase0.TabResult.NoDate), what was found is queued and
// the whole backfill runs again later.
func (s *Service) backfill(ctx context.Context, j queue.Job) (time.Time, error) {
	ci, listed, err := s.channelInfo(ctx, j.EntityID)
	if err != nil || !listed || ci.kind != registry.Core {
		return time.Time{}, err
	}
	window, maxPages := s.Window, s.MaxPages
	if window <= 0 {
		window = 365 * 24 * time.Hour
	}
	if maxPages <= 0 {
		maxPages = 400
	}
	since := s.now().Add(-window)
	var cost phase0.Cost
	ch, err := s.Fetch.Channel(ctx, j.EntityID, &cost)
	if err != nil {
		return time.Time{}, err
	}
	found, added := 0, 0
	var noDate error
	for _, key := range tabKeys {
		tab, ok := ch.Channel.Tabs[key]
		if !ok {
			continue
		}
		tr, err := s.Fetch.Tab(ctx, j.EntityID, tab.Params, since, maxPages, &cost)
		if err != nil {
			return time.Time{}, fmt.Errorf("backfill %s tab: %w", key, err)
		}
		if tr.NoDate != nil {
			noDate = fmt.Errorf("backfill %s tab stopped at page %d, where the window ends is unknown: %w", key, tr.Pages, tr.NoDate)
		}
		for _, it := range tr.Items {
			if it.Published.OK && it.Published.At.Before(since) {
				continue
			}
			it.Kind = listingKind(key, it)
			isNew, err := s.Write.Listed(ctx, j.EntityID, it)
			if errors.Is(err, writer.ErrSuppressed) {
				continue
			}
			if err != nil {
				return time.Time{}, err
			}
			found++
			if isNew {
				added++
			}
			// Backfilled videos are read at P3; new uploads jump the queue
			// elsewhere. A Short's date isn't known yet: its comments then wait.
			prio, due := queue.P3, s.now()
			if it.Published.OK && s.inSpareTime(ci, it.Published.At) {
				// In the list's order, before most other work in spare time.
				prio, due = queue.P4, since.Add(time.Duration(found)*time.Millisecond)
			}
			if _, err := queue.Ensure(ctx, s.Pool, queue.KindVideo, it.VideoID, j.EntityID, prio, due); err != nil {
				return time.Time{}, err
			}
		}
	}
	if noDate != nil {
		return time.Time{}, noDate // not done: the queue tries again, later each time
	}
	if _, err := s.Pool.Exec(ctx, `UPDATE channels SET backfill_until = $2, backfill_done_at = $3 WHERE id = $1`,
		j.EntityID, since, s.now()); err != nil {
		return time.Time{}, err
	}
	s.Log.Info("backfill done", "channel", j.EntityID, "videos", found, "new", added, "requests", cost.Requests)
	return time.Time{}, nil
}

// tabs reads the first pages of each upload tab until a page holds only
// known videos, and queues the new ones at P0. A hot channel's tabs are
// read every hour: once a day like this, and in between only their first
// pages (RecentUploads, one request per tab).
func (s *Service) tabs(ctx context.Context, j queue.Job) (time.Time, error) {
	ci, listed, err := s.channelInfo(ctx, j.EntityID)
	if err != nil || !listed || ci.kind != registry.Core {
		return time.Time{}, err
	}
	if ci.hot {
		c := s.cachedTabs(j.EntityID)
		if s.now().Sub(c.full) < policy.TabCheck(policy.A) {
			if s.now().Sub(c.read) < policy.RSS(policy.A) {
				// The feed is down and its stand-in has just read them.
				return c.read.Add(policy.HotTabCheck), nil
			}
			n, err := s.RecentUploads(ctx, j.EntityID)
			if err != nil {
				return time.Time{}, err
			}
			if n > 0 {
				s.Log.Info("tab check found new uploads", "channel", j.EntityID, "new", n)
			}
			return s.now().Add(policy.HotTabCheck), nil
		}
	}
	var cost phase0.Cost
	ch, err := s.Fetch.Channel(ctx, j.EntityID, &cost)
	if err != nil {
		return time.Time{}, err
	}
	since := s.now().Add(-policy.TabCheck(ci.tier) - 7*24*time.Hour) // a week of overlap
	added := 0
	for _, key := range tabKeys {
		tab, ok := ch.Channel.Tabs[key]
		if !ok {
			continue
		}
		tr, err := s.Fetch.Tab(ctx, j.EntityID, tab.Params, since, 5, &cost)
		if err != nil {
			return time.Time{}, fmt.Errorf("%s tab: %w", key, err)
		}
		for _, it := range tr.Items {
			it.Kind = listingKind(key, it)
			isNew, err := s.Write.Listed(ctx, j.EntityID, it)
			if errors.Is(err, writer.ErrSuppressed) {
				continue
			}
			if err != nil {
				return time.Time{}, err
			}
			if isNew {
				added++
				if err := queue.Now(ctx, s.Pool, queue.KindVideo, it.VideoID, j.EntityID, queue.P0); err != nil {
					return time.Time{}, err
				}
			}
		}
	}
	if added > 0 {
		s.Log.Info("tab check found new uploads", "channel", j.EntityID, "new", added)
	}
	if ci.hot {
		now := s.now()
		s.cacheTabs(j.EntityID, func(c *cachedTabs) { *c = cachedTabs{tabs: ch.Channel.Tabs, at: now, full: now, read: now} })
		return now.Add(policy.HotTabCheck), nil
	}
	return s.now().Add(policy.TabCheck(ci.tier)), nil // detection is never stretched
}

// video reads a video's watch page (and player), stores it with a
// snapshot, and schedules its next check and its comments.
func (s *Service) video(ctx context.Context, j queue.Job) (time.Time, error) {
	old := storedVideo{id: j.EntityID, firstSeen: s.now()}
	err := s.Pool.QueryRow(ctx, `SELECT channel_id, kind, COALESCE(live_status, 'none'), published_at, published_precision_s,
			last_checked, category, first_seen
		FROM videos WHERE id = $1`, j.EntityID).Scan(&old.channelID, &old.kind, &old.live, &old.published, &old.precision,
		&old.lastChecked, &old.category, &old.firstSeen)
	if errors.Is(err, pgx.ErrNoRows) {
		old.channelID = j.ChannelID // first seen in a feed: the job names the channel
	} else if err != nil {
		return time.Time{}, err
	}
	ci, listed, err := s.channelInfo(ctx, old.channelID)
	if err != nil {
		return time.Time{}, err
	}
	if !listed {
		return time.Time{}, nil
	}
	// The player is guarded hardest (Phase 0 E1: blocked even at one
	// request per 10 s, IPs back after ~2 hours), and the watch page has
	// the numbers. Ask it only when it adds something: a video's first
	// check (exact publish time, category, tags), a stream that is or may
	// be live, and a first week's retry when it has not answered yet.
	usePlayer := s.WithPlayer && (old.lastChecked == nil || old.kind == "live" && (old.live == "live" || old.live == "upcoming") ||
		old.category == nil && s.now().Sub(old.firstSeen) < playerRetry)
	var cost phase0.Cost
	res, err := s.Fetch.Video(ctx, j.EntityID, usePlayer, &cost)
	if err != nil && !errors.Is(err, innertube.ErrNotFound) {
		return time.Time{}, err
	}
	if err == nil && res.Watch.Title == "" && res.Player.Playability == "OK" {
		s.parseFailure(ctx, "next:watch", "video", j.EntityID, "watch page without a title while the player plays")
	}
	if err != nil || res.Watch.Title == "" && res.Player.Title == "" {
		removed, merr := s.Write.VideoMissing(ctx, j.EntityID)
		if merr != nil {
			return time.Time{}, merr
		}
		if removed {
			return time.Time{}, nil // gone: no more checks; its data is kept
		}
		return s.now().Add(time.Hour), nil
	}
	v := old.written(res.Watch)
	v.Player, v.HasPlayer, v.SkippedPlayer = res.Player, res.PlayerErr == "" && res.Player.VideoID != "", !usePlayer
	out, err := s.Write.Video(ctx, v)
	if errors.Is(err, writer.ErrSuppressed) {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, err
	}
	// Mention channels: only Iraq-relevant items are collected in full.
	if ci.kind == registry.Mention && !out.Relevant {
		return time.Time{}, nil
	}
	age := time.Duration(0)
	if !out.Published.IsZero() {
		age = s.now().Sub(out.Published)
	}
	// A video's first full reading: its suggested videos' channels feed
	// discovery (the owner, 14 November), from the page already read.
	if old.lastChecked == nil && s.SuggestedDaily != 0 && len(res.Watch.Suggested) > 0 {
		n, err := discovery.Suggested(ctx, s.Pool, s.Write.Match, res.Watch.Suggested, s.SuggestedDaily, s.now())
		if err != nil {
			return time.Time{}, err
		}
		if n > 0 && s.Log != nil {
			s.Log.Debug("candidates from suggested videos", "video", j.EntityID, "new", n)
		}
	}
	// The first reading moves the thumbnail queued at first sight up: a new
	// video's at P1, a backfilled one's at P3, with the channel for the
	// tier order (the owner, D-061: "youtube thumbnails turned on").
	if s.Write.Media && old.lastChecked == nil {
		if err := media.QueueFor(ctx, s.Pool, media.Thumb, j.EntityID, old.channelID, media.FirstThumbPriority(age), s.now()); err != nil {
			return time.Time{}, err
		}
	}
	if !out.CommentsOff && policy.CommentScan(ci.tier, age) > 0 {
		prio, due := queue.P1, s.now()
		if age > queue.NewFor {
			prio = queue.P3 // backfilled videos: comments after the new ones
			if s.inSpareTime(ci, out.Published) {
				prio = queue.P4
			}
			if !j.DueAt.IsZero() && j.DueAt.Before(due) {
				due = j.DueAt // the video's own place: next in line, while its page is kept
			}
		}
		added, err := queue.Ensure(ctx, s.Pool, queue.KindComments, j.EntityID, old.channelID, prio, due)
		if err != nil {
			return time.Time{}, err
		}
		// Not for a check that waits for spare time: the page would be too old.
		if added && s.Comments != nil && (prio != queue.P4 || j.Priority == queue.P4) {
			s.Comments.KeepPage(j.EntityID, res.Watch, res.Proxy)
		}
	}
	if out.LiveStatus == "live" {
		return s.now().Add(policy.LiveViewers(ci.tier)), nil
	}
	// Read once: its later readings are refreshes (P2), not new-video reads
	// (D-052). A stream about to start keeps its priority until it starts.
	if out.LiveStatus == "upcoming" {
		return s.now().Add(s.stretch(policy.VideoStats(ci.tier, age), ci.tier)), nil // whatever Refresh says: to see it start
	}
	d := s.refreshIn(ci.tier, ci.hot, out.Published)
	next := s.now().Add(d)
	if err := queue.Reprioritize(ctx, s.Pool, j, queue.P2); err != nil {
		return time.Time{}, err
	}
	return s.behindScan(ctx, j.EntityID, next, d)
}

// parseFailure records a page the parsers could not read (its scrubbed
// skeleton is in the debug folder); a rising rate raises an alert. The
// job's latest raw answers are kept forever, and raw_ref points to them.
func (s *Service) parseFailure(ctx context.Context, endpoint, kind, id, msg string) {
	refs := s.Raw.KeepRecent(ctx, "parse failure: "+endpoint+": "+msg)
	if _, err := s.Pool.Exec(ctx, `INSERT INTO parse_failures (endpoint, entity_kind, entity_id, error, raw_ref) VALUES ($1, $2, $3, $4, NULLIF($5, ''))`,
		endpoint, kind, id, msg, strings.Join(refs, " ")); err != nil && s.Log != nil {
		s.Log.Warn("recording a parse failure failed", "err", err)
	}
}
