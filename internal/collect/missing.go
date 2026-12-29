package collect

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/innertube"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/phase0"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/queue"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/registry"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/ytparse"
)

// An old video's own check comes once a week to once in three months, so a
// channel that removes many of them at once looked as if it did so over
// weeks (D-168). But a channel's own number of videos falls at once. Then
// its lists on the website say which of the held videos are gone (job
// "missing"), at 30 videos a request where a video's own check needs one
// each. The lists never decide: a video that isn't in them gets its own
// check at once, and that one decides by two looks an hour apart, as ever.

const (
	// videosFall is how many videos a channel must have removed between two
	// checks of its number of videos, uploads in between counted.
	videosFall = 10
	// missingPages is the most pages read of one list: about 6,000 videos.
	missingPages = 200
	// missingBlank is how many pages in a row without a held video end a
	// list that shows no dates (Shorts).
	missingBlank = 3
	// missingHourly is how many own checks a look brings forward to each hour:
	// the first ones come at once.
	missingHourly = 1000
)

// videosFell starts a look at the channel's lists when its number of videos
// fell from the check at last to this one. Uploads in between hide removals
// of as many, so they count on top. A number that didn't fall says nothing:
// a busy channel's can lag behind its uploads. "1.2K videos" after "1,225
// videos" is no fall; after "1.2K videos", at least 1,200, "1,190 videos" is
// one of 10.
func (s *Service) videosFell(ctx context.Context, channelID string, was, is ytparse.Count, last *time.Time) error {
	if !was.OK || !is.OK || !is.Exact || is.Min >= was.Min || last == nil {
		return nil
	}
	var uploads int64
	if err := s.Pool.QueryRow(ctx, `SELECT count(*) FROM videos WHERE channel_id = $1 AND published_at > $2
		AND removed_at IS NULL AND COALESCE(live_status, '') <> 'upcoming'`, channelID, *last).Scan(&uploads); err != nil {
		return err
	}
	if was.Min+uploads-is.Min < videosFall {
		return nil
	}
	s.count("yt_channel_videos_fell_total", "Checks at which a channel's own number of videos, read in full, was lower than at the check before, by at least 10 with the uploads in between", nil, 1)
	_, err := queue.Ensure(ctx, s.Pool, queue.KindMissing, channelID, channelID, queue.P1, s.now())
	return err
}

func (s *Service) count(name, help string, labels map[string]string, n int) {
	if s.Metrics != nil && n > 0 {
		s.Metrics.Add(name, help, labels, float64(n))
	}
}

// listedVideo is a held video that one of its channel's lists should show.
type listedVideo struct {
	ID        string
	Tab       string
	Published time.Time
	seen      bool
}

// missing reads a channel's lists of videos back to the oldest held one and
// brings the own checks of those that aren't in them forward.
func (s *Service) missing(ctx context.Context, j queue.Job) (time.Time, error) {
	_, listed, err := s.channelInfo(ctx, j.EntityID)
	if err != nil || !listed {
		return time.Time{}, err
	}
	held, err := s.heldInLists(ctx, j.EntityID)
	if err != nil || len(held) == 0 {
		return time.Time{}, err
	}
	var cost phase0.Cost
	ch, err := s.Fetch.Channel(ctx, j.EntityID, &cost)
	if errors.Is(err, innertube.ErrNotFound) {
		return time.Time{}, nil // the whole channel: its own check decides
	}
	if err != nil {
		return time.Time{}, err
	}
	if len(ch.Channel.Tabs) == 0 {
		return time.Time{}, errors.New("a channel page without tabs says nothing about its videos")
	}
	byID := make(map[string]*listedVideo, len(held))
	for i := range held {
		byID[held[i].ID] = &held[i]
	}
	// How far back each list went: a held video newer than that is in it or
	// gone. A channel without videos of a kind has no such tab.
	reached := map[string]time.Time{}
	for _, key := range tabKeys {
		mine := slices.DeleteFunc(slices.Clone(held), func(v listedVideo) bool { return v.Tab != key })
		tab, ok := ch.Channel.Tabs[key]
		if !ok || len(mine) == 0 {
			continue
		}
		l := listLook{tab: key, held: byID, mine: mine, reached: s.now().Add(24 * time.Hour)}
		ended, err := s.Fetch.TabPages(ctx, j.EntityID, tab.Params, missingPages, &cost, l.page)
		if err != nil {
			return time.Time{}, fmt.Errorf("%s tab: %w", key, err)
		}
		if ended {
			l.reached = time.Time{}
		}
		reached[key] = l.reached
	}
	there, gone, unknown, asked := 0, 0, 0, 0
	for _, v := range held { // newest first
		switch to := reached[v.Tab]; {
		case v.seen:
			there++
		case !to.IsZero() && !v.Published.After(to):
			unknown++
		default:
			gone++
			ok, err := s.lookBy(ctx, v.ID, s.now().Add(time.Duration(asked/missingHourly)*time.Hour))
			if err != nil {
				return time.Time{}, err
			}
			if ok {
				asked++
			}
		}
	}
	for result, n := range map[string]int{"there": there, "missing": gone, "not_reached": unknown} {
		s.count("yt_channel_lists_videos_total", "Held videos looked for in their channel's lists on the website after its number of videos fell: there, missing (their own check then decides), or older than the pages read",
			map[string]string{"result": result}, n)
	}
	if s.Log != nil {
		s.Log.Info("a channel's number of videos fell; its lists were read", "channel", j.EntityID, "there", there, "missing", gone,
			"not_reached", unknown, "own_checks", asked, "requests", cost.Requests)
	}
	return time.Time{}, nil
}

// heldInLists are the channel's held videos that have checks of their own
// and aren't gone, newest first. A stream that has not begun is left out, and
// so is a video without a date, whose place in a list is unknown.
func (s *Service) heldInLists(ctx context.Context, channelID string) ([]listedVideo, error) {
	rows, err := s.Pool.Query(ctx, `SELECT v.id, CASE v.kind WHEN 'short' THEN 'shorts' WHEN 'live' THEN 'streams' ELSE 'videos' END, v.published_at
		FROM videos v JOIN channels c ON c.id = v.channel_id
		WHERE v.channel_id = $1 AND (c.kind = $2 OR v.relevant) AND v.last_checked IS NOT NULL AND v.removed_at IS NULL
			AND v.published_at IS NOT NULL AND COALESCE(v.live_status, '') <> 'upcoming'
		ORDER BY v.published_at DESC, v.id`, channelID, registry.Core)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (v listedVideo, err error) {
		return v, row.Scan(&v.ID, &v.Tab, &v.Published)
	})
}

// listLook follows one list, newest first, until it has gone back far
// enough.
type listLook struct {
	tab     string
	held    map[string]*listedVideo // the channel's, of all tabs
	mine    []listedVideo           // those that belong in this list, newest first
	reached time.Time               // zero: all of it
	blank   int
}

// page takes in one page and says whether the list has gone back far
// enough: to a held video or a date older than every held one not seen yet.
// Shorts show no dates. When the oldest held ones are gone, their list ends
// after a few pages without a held one.
func (l *listLook) page(items []ytparse.VideoItem) bool {
	dated := false
	l.blank++
	for _, it := range items {
		if it.Published.OK {
			dated = true
			l.back(it.Published.At.Add(it.Published.Precision))
		}
		v := l.held[it.VideoID]
		if v == nil {
			continue
		}
		v.seen, l.blank = true, 0
		if v.Tab == l.tab {
			l.back(v.Published)
		}
	}
	if !dated && l.blank >= missingBlank {
		l.reached = time.Time{}
		return true
	}
	for _, v := range slices.Backward(l.mine) {
		if !l.held[v.ID].seen {
			return v.Published.After(l.reached)
		}
	}
	return true
}

func (l *listLook) back(to time.Time) {
	if to.Before(l.reached) {
		l.reached = to
	}
}
