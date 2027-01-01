package collect

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/policy"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/queue"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/registry"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/writer"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/ytparse"
)

// A comment check opens the video's watch page first: the same request that
// a refresh of the video's numbers makes. So one request can do for both
// (the owner, 26 December: "take a video's numbers from the page the comment
// check already opens, in compare mode first").

// PageNumbers says what the watch page a comment check opens is used for,
// beside the comments.
type PageNumbers string

const (
	PagesOff     PageNumbers = "off"     // nothing
	PagesCompare PageNumbers = "compare" // compared with the video's last reading and counted; nothing is stored
	PagesOn      PageNumbers = "on"      // stored as a reading of the video, whose own refresh then comes an interval later
)

// ParsePageNumbers reads the setting.
func ParsePageNumbers(s string) (PageNumbers, error) {
	switch p := PageNumbers(s); p {
	case PagesOff, PagesCompare, PagesOn:
		return p, nil
	}
	return "", fmt.Errorf("%q is not off, compare or on", s)
}

// playerRetry is how long after a video was first seen the player is asked
// again for a category it has not given yet.
const playerRetry = 7 * 24 * time.Hour

// storedVideo is a video as its last reading left it.
type storedVideo struct {
	id, channelID string
	kind, live    string // videos.kind and live_status
	commentsOff   bool
	published     *time.Time
	precision     *int
	lastChecked   *time.Time
	category      *string
	firstSeen     time.Time
	channelKind   string
	tier          policy.Tier
	hot           bool       // a client watches the channel
	refreshDue    *time.Time // when its waiting refresh is due; nil: none waits
	noCount       bool       // no reading ever showed a comment count, and no comment of it is stored
}

// written is what a reading of the video gives the writer: the page, and
// what only earlier readings know.
func (v storedVideo) written(page ytparse.WatchInfo) writer.Video {
	w := writer.Video{ID: v.id, ChannelID: v.channelID, Watch: page, ListingKind: ytparse.KindVideo}
	switch {
	case v.kind == "short":
		w.ListingKind = ytparse.KindShort
	case v.kind == "live" && v.live == "upcoming":
		w.ListingKind = ytparse.KindUpcoming
	case v.kind == "live":
		// Live at the last check, or a past stream: the watch page's
		// "watching now" or the player says whether it is live now.
		w.ListingKind = writer.WasLive
	}
	if v.published != nil {
		p := time.Duration(0)
		if v.precision != nil {
			p = time.Duration(*v.precision) * time.Second
		}
		w.PublishedEst = ytparse.TimeEstimate{At: *v.published, Precision: p, OK: true}
	}
	return w
}

// refreshIn is how long after a reading a video of that age is read again.
// Refresh doesn't hold for the videos of a channel that a client watches
// (hot).
func (s *Service) refreshIn(tier policy.Tier, hot bool, published time.Time) time.Duration {
	age := time.Duration(0)
	if !published.IsZero() {
		age = s.now().Sub(published)
	}
	r := s.Refresh
	if hot {
		r = policy.Refresh{}
	}
	return s.stretch(r.VideoStats(tier, age), tier)
}

// Opened gets the watch page that a comment check has just opened
// (comments.Videos). A failure here never fails the comment check: it is
// logged and counted, and the video keeps its own refresh.
func (s *Service) Opened(ctx context.Context, videoID string, page ytparse.WatchInfo) {
	if s.Pages != PagesCompare && s.Pages != PagesOn {
		return
	}
	v, err := s.loadStored(ctx, videoID)
	if errors.Is(err, pgx.ErrNoRows) {
		return
	}
	result := "error"
	if err == nil {
		if result = s.pageResult(v, page); s.Pages == PagesCompare {
			err = s.comparePage(ctx, v, page)
		} else if result == "usable" || result == "no_count_either" {
			var stored bool
			switch stored, err = s.takePage(ctx, v, page); {
			case !stored:
				result = "suppressed"
			case result == "usable":
				result = "taken"
			}
		}
	}
	if err != nil {
		result = "error"
		if s.Log != nil {
			s.Log.Warn("a video's numbers from its comment check's page: failed; its own refresh stays", "video", videoID, "err", err)
		}
	}
	if s.Metrics != nil {
		s.Metrics.Add("yt_comment_page_numbers_total",
			"Watch pages opened by comment checks, by whether they give the video's numbers too: usable (compare mode), taken (on), no_count_either (the same, for a video that never had a comment count), or why not",
			map[string]string{"type": v.pageType(page), "result": result}, 1)
	}
}

func (s *Service) loadStored(ctx context.Context, id string) (storedVideo, error) {
	v := storedVideo{id: id}
	var tier string
	err := s.Pool.QueryRow(ctx, `SELECT v.channel_id, v.kind, COALESCE(v.live_status, 'none'), COALESCE(v.comments_disabled, false),
			v.published_at, v.published_precision_s, v.last_checked, v.category, v.first_seen, c.kind, c.tier, s.due_at,
			EXISTS (SELECT 1 FROM hot_channels h WHERE h.channel_id = c.id),
			v.comments_min IS NULL AND NOT EXISTS (SELECT 1 FROM comments m
				WHERE m.parent_kind = 'video' AND m.parent_id = v.id AND m.deleted_at IS NULL)
		FROM videos v JOIN channels c ON c.id = v.channel_id
			LEFT JOIN schedule s ON s.kind = $2 AND s.entity_id = v.id AND s.priority = $3 AND s.dead_at IS NULL
				AND (s.lease_until IS NULL OR s.lease_until < now())
		WHERE v.id = $1`, id, queue.KindVideo, queue.P2).
		Scan(&v.channelID, &v.kind, &v.live, &v.commentsOff, &v.published, &v.precision, &v.lastChecked, &v.category, &v.firstSeen,
			&v.channelKind, &tier, &v.refreshDue, &v.hot, &v.noCount)
	v.tier = policy.Tier(tier)
	return v, err
}

// commentsOff is the writer's rule: no comment section and no count.
func commentsOff(page ytparse.WatchInfo) bool {
	return page.CommentsToken == "" && !page.CommentCount.OK
}

// pageType sorts the counts: live (or about to start), comments_off,
// was_live, short, video.
func (v storedVideo) pageType(page ytparse.WatchInfo) string {
	switch {
	case v.live == "live" || v.live == "upcoming" || page.LiveViewers.OK:
		return "live"
	case v.commentsOff || commentsOff(page):
		return "comments_off"
	case v.kind == "live":
		return "was_live"
	case v.kind == "short":
		return "short"
	}
	return "video"
}

// pageResult is "usable" when the page can stand for the video's own
// refresh, or why it can't: then the refresh stays as it is. A number that
// is missing or rounded on the page is a reason, so nothing is ever stored
// from it.
//
// YouTube shows no comment count on a video without comments, and its own
// refresh, which opens the same page, finds none either. So that is no
// reason when no reading ever showed a count and no comment of the video is
// stored: "no_count_either" is as good as "usable". (26 December: 6,551 of
// 17,806 videos had no count. No comment was stored of 6,524 of them.)
func (s *Service) pageResult(v storedVideo, page ytparse.WatchInfo) string {
	number := func(name string, c ytparse.Count) string {
		switch {
		case !c.OK:
			return name + "_missing"
		case !c.Exact:
			return name + "_rounded"
		}
		return ""
	}
	views, likes, comments := number("views", page.Views), number("likes", page.Likes), number("comments", page.CommentCount)
	noCount := v.noCount && !v.commentsOff && !page.CommentCount.OK
	switch {
	case v.refreshDue == nil || v.lastChecked == nil:
		return "no_refresh" // not read yet, a check-now, or no more checks
	case v.pageType(page) == "live":
		return "live" // the viewers and the end of a stream need the player
	case s.WithPlayer && v.category == nil && s.now().Sub(v.firstSeen) < playerRetry:
		return "player"
	case page.VideoID != v.id || page.Title == "" || page.ChannelID == "":
		return "partial"
	case views != "":
		return views
	case likes != "":
		return likes
	case commentsOff(page) != v.commentsOff:
		return "comments_switched"
	case !v.commentsOff && comments != "" && !noCount:
		return comments
	}
	var published time.Time
	if v.published != nil {
		published = *v.published
	}
	if s.now().Sub(*v.lastChecked) < s.refreshIn(v.tier, v.hot, published)/10 {
		return "just_read" // the same numbers again, a moment later
	}
	if noCount {
		return "no_count_either"
	}
	return "usable"
}

// takePage stores the page as a reading of the video, the way its own
// refresh does, and moves that refresh on by its interval. It reports
// whether it was stored: not when the video is suppressed.
func (s *Service) takePage(ctx context.Context, v storedVideo, page ytparse.WatchInfo) (bool, error) {
	w := v.written(page)
	w.SkippedPlayer = true
	out, err := s.Write.Video(ctx, w)
	if errors.Is(err, writer.ErrSuppressed) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if v.channelKind == registry.Mention && !out.Relevant {
		return true, nil // no longer about Iraq: its own refresh ends its checks
	}
	return true, queue.Postpone(ctx, s.Pool, queue.KindVideo, v.id, *v.refreshDue, s.now().Add(s.refreshIn(v.tier, v.hot, out.Published)))
}

// ScanDue gets the time of a video's next comment check (comments.Videos).
// With PagesOn, a refresh that would come just before it waits for it: with
// equal intervals the refresh would otherwise always come first, by seconds.
func (s *Service) ScanDue(ctx context.Context, videoID string, due time.Time) {
	if s.Pages != PagesOn {
		return
	}
	if err := queue.Behind(ctx, s.Pool, queue.KindVideo, videoID, due); err != nil && s.Log != nil {
		s.Log.Warn("a video's refresh was not put behind its comment check", "video", videoID, "err", err)
	}
}

// goneAgain is how long after a video's own check the next one may be brought
// forward: the two looks that decide are an hour apart.
const goneAgain = time.Hour

// Gone has a video's own check look now (comments.Videos): the page that a
// check of its comments opened holds no video. Videos over a month old are
// read once a week or less, so their removal was noticed that much later. It
// decides as ever, by two looks an hour apart.
func (s *Service) Gone(ctx context.Context, videoID string) {
	if _, err := s.lookNow(ctx, videoID); err != nil && s.Log != nil {
		s.Log.Warn("a video that its comment check didn't find: its own check was not brought forward", "video", videoID, "err", err)
	}
}

// lookNow brings a video's own check forward to now, unless it has looked
// within goneAgain: then it reports false.
func (s *Service) lookNow(ctx context.Context, videoID string) (bool, error) {
	return s.lookBy(ctx, videoID, time.Now())
}

// lookBy is lookNow with a later time for the check.
func (s *Service) lookBy(ctx context.Context, videoID string, by time.Time) (bool, error) {
	var channelID string
	err := s.Pool.QueryRow(ctx, `SELECT channel_id FROM videos
		WHERE id = $1 AND (last_checked IS NULL OR last_checked < $2)`, videoID, s.now().Add(-goneAgain)).Scan(&channelID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, queue.Hurry(ctx, s.Pool, queue.KindVideo, videoID, channelID, by)
}

// behindScan is ScanDue from the other side: a refresh that has just run
// comes back at next, or right after a comment check that is due at most a
// tenth of its interval later.
func (s *Service) behindScan(ctx context.Context, videoID string, next time.Time, interval time.Duration) (time.Time, error) {
	if s.Pages != PagesOn {
		return next, nil
	}
	var due time.Time
	err := s.Pool.QueryRow(ctx, `SELECT due_at FROM schedule WHERE kind = $1 AND entity_id = $2 AND priority <= $3 AND dead_at IS NULL`,
		queue.KindComments, videoID, queue.P2).Scan(&due)
	if errors.Is(err, pgx.ErrNoRows) {
		return next, nil
	}
	if err != nil {
		return time.Time{}, err
	}
	if wait := due.Sub(next); wait >= 0 && wait <= interval/10 {
		return due.Add(time.Second), nil
	}
	return next, nil
}

// compareWithin is how old a video's last reading may be to compare a page
// with it.
const compareWithin = 10 * time.Minute

// comparePage counts how the page's numbers differ from the video's own last
// reading, when that is minutes old: the snapshot taken at last_checked. (The
// channel's feed leaves snapshots too, of numbers that can be hours old.) A
// video's first reading is left out, as its views come from the player: the
// first comment check follows it, before the video's comments were ever read.
func (s *Service) comparePage(ctx context.Context, v storedVideo, page ytparse.WatchInfo) error {
	if s.Metrics == nil {
		return nil
	}
	now := s.now()
	var at time.Time
	var views, likes, comments *int64
	err := s.Pool.QueryRow(ctx, `SELECT s.taken_at, s.views, s.likes_min, s.comments_min
		FROM videos v JOIN video_snapshots s ON s.video_id = v.id AND s.taken_at = v.last_checked
		WHERE v.id = $1 AND s.taken_at > $2 AND s.taken_at <= $3 AND v.comments_complete_pct IS NOT NULL`,
		v.id, now.Add(-compareWithin), now).Scan(&at, &views, &likes, &comments)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	gap := "2-10m"
	if now.Sub(at) < 2*time.Minute {
		gap = "0-2m"
	}
	count := func(field, result string) {
		s.Metrics.Add("yt_comment_page_compare_total",
			"Numbers on the watch page a comment check opened, beside those of the video's own reading at most 10 minutes before (compare mode)",
			map[string]string{"type": v.pageType(page), "field": field, "gap": gap, "result": result}, 1)
	}
	count("views", ytparse.CompareCount(page.Views, views))
	count("likes", ytparse.CompareCount(page.Likes, likes))
	switch off := commentsOff(page); {
	case off && v.commentsOff:
		count("comments", "same")
	case off != v.commentsOff:
		count("comments", "differs")
	default:
		count("comments", ytparse.CompareCount(page.CommentCount, comments))
	}
	return nil
}
