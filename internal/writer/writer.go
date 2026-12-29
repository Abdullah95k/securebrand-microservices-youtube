// Package writer stores what the collectors read (plan §8.2 "writer"):
// upserts keyed by YouTube IDs (re-runs are safe), a snapshot of the
// numbers on every check, a change log of edited fields, and the keyword
// matcher run on all new text. Anything on the suppression list (erased)
// is dropped before it is written. Every write adds its events to the
// outbox in the same transaction (fix 12).
package writer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/fill"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/found"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/kwstore"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/media"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/outbox"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/privacy"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/queue"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/xlinks"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/ytparse"
)

// ErrSuppressed: the item (or its channel) was erased; nothing was written.
var ErrSuppressed = errors.New("writer: erased item, not stored")

// Writer writes to Postgres.
type Writer struct {
	Pool *pgxpool.Pool
	Sup  *privacy.Suppressor // nil: no suppression list (tests only)
	KW   *kwstore.Live       // nil: no keyword matching
	Now  func() time.Time
	Fill *fill.Recorder // nil: fill rates not tracked
	// Media: queue thumbnail, avatar and banner downloads (when storage is
	// configured).
	Media bool
}

func (w *Writer) now() time.Time {
	if w.Now != nil {
		return w.Now()
	}
	return time.Now()
}

func (w *Writer) suppressed(kind, id string) bool {
	return w.Sup != nil && w.Sup.Suppressed(kind, id)
}

// owner is the channel to store content under: the channel itself, or
// for an account erased under D-098 its replacement (its videos, posts and
// playlists are kept without its personal data). ok is false for a
// channel erased before D-098: its content is not stored.
func (w *Writer) owner(channelID string) (id string, ok bool) {
	if !w.suppressed(privacy.Channel, channelID) {
		return channelID, true
	}
	if r := w.Sup.ReplacementOf(privacy.Channel, channelID); r != "" {
		return r, true
	}
	return "", false
}

// Match runs the keyword matcher on texts.
func (w *Writer) Match(texts ...string) (bool, []string) {
	if w.KW == nil {
		return false, nil
	}
	return w.KW.Matcher().Match(strings.Join(texts, "\n"))
}

// ContractIDs gives the contract's keyword IDs for what Match matched in
// text (none without a matcher).
func (w *Writer) ContractIDs(text string, matched []string) []string {
	if w.KW == nil || len(matched) == 0 {
		return nil
	}
	return w.KW.Matcher().ContractIDs(text, matched)
}

func count(c ytparse.Count) (*int64, *string) {
	if !c.OK {
		return nil, nil
	}
	v, t := c.Min, c.Text
	return &v, &t
}

func str(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// Channel is what a channel check read.
type Channel struct {
	ID          string
	Handle      string
	Title       string
	Description string
	Keywords    string
	Country     string
	JoinedText  string
	AvatarURL   string
	BannerURL   string
	FamilySafe  bool
	Links       []ytparse.Link
	Subscribers ytparse.Count
	Videos      ytparse.Count
	Views       ytparse.Count
}

// ChannelFrom combines a channel page and its About panel.
func ChannelFrom(ch ytparse.Channel, about ytparse.About, hasAbout bool) Channel {
	c := Channel{ID: ch.ID, Handle: ch.Handle, Title: ch.Title, Description: ch.Description, Keywords: ch.Keywords,
		AvatarURL: ch.AvatarURL, BannerURL: ch.BannerURL, FamilySafe: ch.FamilySafe,
		Subscribers: ch.Subscribers, Videos: ch.VideoCount}
	if hasAbout {
		if about.Description != "" {
			c.Description = about.Description
		}
		c.Country, c.JoinedText, c.Links, c.Views = about.Country, about.JoinedText, about.Links, about.Views
		if about.Subscribers.OK {
			c.Subscribers = about.Subscribers
		}
		if about.Videos.OK {
			c.Videos = about.Videos
		}
	}
	return c
}

// Channel updates a listed channel, logs changed fields and takes a
// snapshot. It returns the names of the fields that changed.
func (w *Writer) Channel(ctx context.Context, c Channel) ([]string, error) {
	if w.suppressed(privacy.Channel, c.ID) {
		return nil, ErrSuppressed
	}
	w.Fill.Observe("channel", "title", c.Title != "")
	w.Fill.Observe("channel", "handle", c.Handle != "")
	w.Fill.Observe("channel", "subscribers", c.Subscribers.OK)
	w.Fill.Observe("channel", "videos", c.Videos.OK)
	now := w.now()
	links, _ := json.Marshal(c.Links)
	if c.Links == nil {
		links = []byte("[]")
	}
	subs, subsText := count(c.Subscribers)
	vids, vidsText := count(c.Videos)
	views, _ := count(c.Views)
	var changed []string
	ev := outbox.New(ctx, now)
	err := pgx.BeginFunc(ctx, w.Pool, func(tx pgx.Tx) error {
		var old struct{ handle, title, desc, kw, country, avatar, banner *string }
		err := tx.QueryRow(ctx, `SELECT handle, title, description, keywords, country, avatar_url, banner_url
			FROM channels WHERE id = $1 FOR UPDATE`, c.ID).
			Scan(&old.handle, &old.title, &old.desc, &old.kw, &old.country, &old.avatar, &old.banner)
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("writer: channel %s is not in the database", c.ID)
		}
		if err != nil {
			return err
		}
		for _, f := range []struct {
			name     string
			old, new *string
		}{
			{"handle", old.handle, str(c.Handle)}, {"title", old.title, str(c.Title)}, {"description", old.desc, str(c.Description)},
			{"keywords", old.kw, str(c.Keywords)}, {"country", old.country, str(c.Country)},
			{"avatar_url", old.avatar, str(c.AvatarURL)}, {"banner_url", old.banner, str(c.BannerURL)},
		} {
			if f.new == nil || f.old == nil || *f.old == *f.new {
				continue // first fill, or a field this page did not show
			}
			changed = append(changed, f.name)
			if _, err := tx.Exec(ctx, `INSERT INTO channel_changes (channel_id, changed_at, field, old_value, new_value)
				VALUES ($1, $2, $3, $4, $5)`, c.ID, now, f.name, *f.old, *f.new); err != nil {
				return err
			}
		}
		if w.Media {
			for _, m := range []struct {
				kind     string
				old, new *string
			}{{media.Avatar, old.avatar, str(c.AvatarURL)}, {media.Banner, old.banner, str(c.BannerURL)}} {
				if m.new != nil && (m.old == nil || *m.old != *m.new) {
					// New or changed: P2, with the channel (D-061).
					if err := media.QueueFor(ctx, tx, m.kind, c.ID, c.ID, queue.P2, now); err != nil {
						return err
					}
				}
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE channels SET
				handle = COALESCE($2, handle), title = COALESCE($3, title), description = COALESCE($4, description),
				keywords = COALESCE($5, keywords), country = COALESCE($6, country), joined_text = COALESCE($7, joined_text),
				avatar_url = COALESCE($8, avatar_url), banner_url = COALESCE($9, banner_url), family_safe = $10,
				links = CASE WHEN $11::jsonb = '[]'::jsonb THEN links ELSE $11::jsonb END,
				subscribers_min = COALESCE($12, subscribers_min), subscribers_text = COALESCE($13, subscribers_text),
				videos_min = COALESCE($14, videos_min), views_min = COALESCE($15, views_min),
				videos_text = CASE WHEN $14::bigint IS NULL THEN videos_text ELSE $17 END, last_checked = $16, missed_checks = 0
			WHERE id = $1`,
			c.ID, str(c.Handle), str(c.Title), str(c.Description), str(c.Keywords), str(c.Country), str(c.JoinedText),
			str(c.AvatarURL), str(c.BannerURL), c.FamilySafe, links, subs, subsText, vids, views, now, vidsText); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO channel_snapshots (channel_id, taken_at, subscribers_min, subscribers_text, videos_min, videos_text, views_min)
			VALUES ($1, $2, $3, $4, $5, $6, $7) ON CONFLICT DO NOTHING`, c.ID, now, subs, subsText, vids, vidsText, views); err != nil {
			return err
		}
		// Accounts on the other collectors' platforms in its About links
		// and description go to them as candidates (owner, 20 December).
		urls := make([]string, 0, len(c.Links))
		for _, l := range c.Links {
			urls = append(urls, l.URL)
		}
		if _, err := xlinks.Record(ctx, tx, ev, c.ID, xlinks.InAbout, xlinks.Find(urls, ""), now); err != nil {
			return err
		}
		if _, err := xlinks.Record(ctx, tx, ev, c.ID, xlinks.InDescription, xlinks.Find(nil, c.Description), now); err != nil {
			return err
		}
		return ev.Write(ctx, tx, outbox.Channels, c.ID)
	})
	if err == nil {
		// YouTube channels its About links and description point to become
		// candidates (the owner, 20 December).
		urls := make([]string, 0, len(c.Links))
		for _, l := range c.Links {
			urls = append(urls, l.URL)
		}
		ids, inputs := xlinks.YouTube(urls, c.Description, c.ID, false)
		err = w.found(ctx, ids, inputs, found.SourceLink)
	}
	return changed, err
}

// ChannelMissing counts a check that found the channel gone. The second
// miss in a row marks it removed (its stored content is kept, D18) and
// returns true.
func (w *Writer) ChannelMissing(ctx context.Context, id string) (removed bool, err error) {
	var misses int
	now := w.now()
	ev := outbox.New(ctx, now)
	err = pgx.BeginFunc(ctx, w.Pool, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `UPDATE channels SET missed_checks = missed_checks + 1, last_checked = $2,
				removed_at = CASE WHEN missed_checks + 1 >= 2 THEN COALESCE(removed_at, $2) ELSE removed_at END,
				status = CASE WHEN missed_checks + 1 >= 2 THEN 'removed' ELSE status END
			WHERE id = $1 RETURNING missed_checks`, id, now).Scan(&misses); err != nil {
			return err
		}
		_, err := ev.Content(ctx, tx, outbox.Channels, id) // the removal, on the second miss
		return err
	})
	return misses >= 2, err
}

// WasLive is the listing kind of a past live stream (the Live tab lists
// them without a "live now" badge).
const WasLive ytparse.Kind = "was_live"

// Kind and live status from a listing or the player.
func kindOf(k ytparse.Kind) (kind, live string) {
	switch k {
	case ytparse.KindShort:
		return "short", "none"
	case ytparse.KindLive:
		return "live", "live"
	case ytparse.KindUpcoming:
		return "live", "upcoming"
	case WasLive:
		return "live", "was_live"
	default:
		return "video", "none"
	}
}

// Listed stores a video seen in a channel tab, if it is new. Existing
// videos are left to their own checks. It reports whether it was new.
func (w *Writer) Listed(ctx context.Context, channelID string, it ytparse.VideoItem) (bool, error) {
	return w.ListedVia(ctx, channelID, it, "web")
}

// ListedVia is Listed with the source that saw the video first (web, rss,
// websub); detection delay is measured per source.
func (w *Writer) ListedVia(ctx context.Context, channelID string, it ytparse.VideoItem, source string) (bool, error) {
	if it.VideoID == "" {
		return false, errors.New("writer: video without an ID")
	}
	channelID, ok := w.owner(channelID)
	if !ok || w.suppressed(privacy.Video, it.VideoID) {
		return false, ErrSuppressed
	}
	kind, live := kindOf(it.Kind)
	if source == "web" {
		w.Fill.Observe("list", "title", it.Title != "")
		w.Fill.Observe("list", "published", it.Published.OK || it.Kind == ytparse.KindShort)
	}
	relevant, kws := w.Match(it.Title)
	var published *time.Time
	var precision *int
	if it.Published.OK {
		published = &it.Published.At
		p := int(it.Published.Precision / time.Second)
		precision = &p
	}
	var dur *int
	if it.DurationSec > 0 {
		dur = &it.DurationSec
	}
	now := w.now()
	ev := outbox.New(ctx, now)
	var isNew bool
	err := pgx.BeginFunc(ctx, w.Pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `INSERT INTO videos (id, channel_id, kind, title, published_at, published_precision_s, published_text,
				duration_s, views, live_status, relevant, matched_keywords, first_seen, source)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14)
			ON CONFLICT (id) DO NOTHING`,
			it.VideoID, channelID, kind, str(it.Title), published, precision, str(it.PublishedText), dur,
			nullCount(it.Views), live, relevant, nonNil(kws), now, source)
		if err != nil {
			return err
		}
		isNew = tag.RowsAffected() == 1
		if !isNew {
			return nil
		}
		if w.Media {
			if err := media.QueueNew(ctx, tx, media.Thumb, it.VideoID, now); err != nil {
				return err
			}
		}
		// A new upload goes out at once, before its first full check;
		// except one first seen through the official API, whose title and
		// time are the API's: its first website read sends it (the API's
		// data never reaches the platform's events).
		if source == "api_search" {
			return nil
		}
		return ev.Write(ctx, tx, outbox.Videos, it.VideoID)
	})
	if err != nil {
		return false, err
	}
	return isNew, nil
}

func nullCount(c ytparse.Count) *int64 {
	if !c.OK {
		return nil
	}
	v := c.Min
	return &v
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// Video is what a video check read.
type Video struct {
	ID        string
	ChannelID string
	Watch     ytparse.WatchInfo
	Player    ytparse.PlayerInfo
	HasPlayer bool
	// SkippedPlayer: the player was not asked this time (it is used
	// sparingly, Phase 0 E1); what it reported before is kept.
	SkippedPlayer bool
	ListingKind   ytparse.Kind // from the tab, when known
	PublishedEst  ytparse.TimeEstimate
}

// VideoOutcome says what the check found.
type VideoOutcome struct {
	Relevant    bool
	Keywords    []string
	Changed     []string
	Published   time.Time // best known; zero if unknown
	LiveStatus  string
	CommentsOff bool
}

// parsePublish reads the player's publish date (a date-time, or a date).
func parsePublish(s string) (time.Time, time.Duration, bool) {
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t, 0, true
	}
	if t, err := time.Parse("2006-01-02", s); err == nil {
		return t.Add(12 * time.Hour), 12 * time.Hour, true
	}
	return time.Time{}, 0, false
}

// Video stores a video's details and a snapshot of its numbers, logs
// edited fields, and flags it relevant when its text or tags, as stored
// after this reading, match the keywords.
func (w *Writer) Video(ctx context.Context, v Video) (VideoOutcome, error) {
	var out VideoOutcome
	owner, ok := w.owner(v.ChannelID)
	if !ok || w.suppressed(privacy.Video, v.ID) {
		return out, ErrSuppressed
	}
	v.ChannelID = owner
	now := w.now()
	w.Fill.Observe("watch", "title", v.Watch.Title != "")
	w.Fill.Observe("watch", "views", v.Watch.Views.OK)
	w.Fill.Observe("watch", "likes", v.Watch.Likes.OK)
	w.Fill.Observe("watch", "comment_count", v.Watch.CommentCount.OK || v.Watch.CommentsToken == "")
	w.Fill.Observe("watch", "date_text", v.Watch.DateText != "")
	w.Fill.Observe("watch", "suggestions", len(v.Watch.Suggested) > 0)
	if v.HasPlayer {
		w.Fill.Observe("player", "publish_date", v.Player.PublishDate != "")
		w.Fill.Observe("player", "category", v.Player.Category != "")
	}
	title, desc := v.Watch.Title, v.Watch.Description
	if title == "" {
		title = v.Player.Title
	}
	if desc == "" {
		desc = v.Player.Description
	}
	kind, live := kindOf(v.ListingKind)
	if v.HasPlayer {
		switch {
		case v.Player.IsLive:
			kind, live = "live", "live"
		case v.Player.WasLive:
			kind, live = "live", "was_live"
		}
	}
	if v.Watch.LiveViewers.OK {
		kind, live = "live", "live" // "… watching now"
	}
	out.LiveStatus = live
	// A stream that is live or about to start has no length yet, and its
	// player is read at every live check: counted, the length's fill rate
	// would follow the evening's live streams instead of the page
	// (FillRateDrop on player.length, 13 November).
	if v.HasPlayer && live != "live" && live != "upcoming" {
		w.Fill.Observe("player", "length", v.Player.LengthSec > 0)
	}
	var dateLine ytparse.TimeEstimate
	if v.Watch.DateText != "" && live != "upcoming" { // that line says when it will start
		dateLine = ytparse.ParseDate(v.Watch.DateText, now)
		w.Fill.Observe("watch", "date", dateLine.OK)
	}
	var published *time.Time
	var precision *int
	if t, p, ok := parsePublish(v.Player.PublishDate); ok {
		published = &t
		s := int(p / time.Second)
		precision = &s
	} else if v.PublishedEst.OK && !(dateLine.OK && dateLine.Precision < v.PublishedEst.Precision) {
		published = &v.PublishedEst.At
		s := int(v.PublishedEst.Precision / time.Second)
		precision = &s
	} else if dateLine.OK {
		// A Short has no date in its channel's list. Without the player's,
		// it had none at all, and counted as new at every reading. And a
		// date from "1 year ago" can be months off: the page's date is
		// better.
		published = &dateLine.At
		s := int(dateLine.Precision / time.Second)
		precision = &s
	}
	if published != nil {
		out.Published = *published
	}
	var views *int64
	if v.HasPlayer && v.Player.Views > 0 {
		views = &v.Player.Views
	} else {
		views = nullCount(v.Watch.Views)
	}
	likes, likesText := count(v.Watch.Likes)
	comments, commentsText := count(v.Watch.CommentCount)
	out.CommentsOff = v.Watch.CommentsToken == "" && !v.Watch.CommentCount.OK
	var tags []string
	var category *string
	var dur *int
	var captions []string
	if v.HasPlayer {
		tags, category, captions = v.Player.Keywords, str(v.Player.Category), v.Player.CaptionLangs
		if v.Player.LengthSec > 0 {
			dur = &v.Player.LengthSec
		}
	}
	chapters, _ := json.Marshal(v.Watch.Chapters)
	if v.Watch.Chapters == nil {
		chapters = nil
	}
	var liveViewers *int64
	if live == "live" {
		liveViewers = nullCount(v.Watch.LiveViewers)
	}
	ev := outbox.New(ctx, now)
	textNew := false // the title or description is new or changed: its mentions are read
	err := pgx.BeginFunc(ctx, w.Pool, func(tx pgx.Tx) error {
		var old struct {
			title, desc, cat *string
			tags             []string
			exists           bool
		}
		err := tx.QueryRow(ctx, `SELECT title, description, category, tags FROM videos WHERE id = $1 FOR UPDATE`, v.ID).
			Scan(&old.title, &old.desc, &old.cat, &old.tags)
		defer func() {
			textNew = !old.exists || old.title == nil && title != "" || old.desc == nil && desc != "" ||
				old.title != nil && *old.title != title && title != "" || old.desc != nil && *old.desc != desc && desc != ""
		}()
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			if w.Media {
				if err := media.QueueNew(ctx, tx, media.Thumb, v.ID, now); err != nil {
					return err
				}
			}
		case err != nil:
			return err
		default:
			old.exists = true
		}
		// Matched on what the row keeps, not on this reading alone: tags come
		// only from the player, which is asked at the first reading, and a
		// page may lack its description.
		kept := func(read string, stored *string) string {
			if read == "" && stored != nil {
				return *stored
			}
			return read
		}
		matchTags := tags
		if !v.HasPlayer {
			matchTags = old.tags
		}
		out.Relevant, out.Keywords = w.Match(kept(title, old.title), kept(desc, old.desc), strings.Join(matchTags, " "))
		if old.exists {
			for _, f := range []struct {
				name     string
				old, new *string
			}{
				{"title", old.title, str(title)}, {"description", old.desc, str(desc)}, {"category", old.cat, category},
			} {
				if f.new == nil || f.old == nil || *f.old == *f.new {
					continue
				}
				out.Changed = append(out.Changed, f.name)
				if _, err := tx.Exec(ctx, `INSERT INTO video_changes (video_id, changed_at, field, old_value, new_value)
					VALUES ($1, $2, $3, $4, $5)`, v.ID, now, f.name, *f.old, *f.new); err != nil {
					return err
				}
			}
			if v.HasPlayer && old.tags != nil && strings.Join(old.tags, "\x00") != strings.Join(tags, "\x00") {
				out.Changed = append(out.Changed, "tags")
				if _, err := tx.Exec(ctx, `INSERT INTO video_changes (video_id, changed_at, field, old_value, new_value)
					VALUES ($1, $2, 'tags', $3, $4)`, v.ID, now, strings.Join(old.tags, ", "), strings.Join(tags, ", ")); err != nil {
					return err
				}
			}
		}
		if _, err := tx.Exec(ctx, `INSERT INTO videos (id, channel_id, kind, title, description, published_at, published_precision_s,
				published_text, duration_s, views, likes_min, likes_text, comments_min, comments_text, comments_disabled,
				tags, category, player_unavailable, live_status, relevant, matched_keywords, family_safe, caption_langs, chapters,
				first_seen, last_checked, missed_checks, source)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20, $21, $22, $23, $24,
				$25, $25, 0, 'web')
			ON CONFLICT (id) DO UPDATE SET
				kind = EXCLUDED.kind, title = COALESCE(EXCLUDED.title, videos.title),
				description = COALESCE(EXCLUDED.description, videos.description),
				published_at = CASE WHEN videos.published_precision_s IS NULL OR
					COALESCE(EXCLUDED.published_precision_s, 2147483647) < videos.published_precision_s
					THEN COALESCE(EXCLUDED.published_at, videos.published_at) ELSE videos.published_at END,
				published_precision_s = LEAST(COALESCE(EXCLUDED.published_precision_s, videos.published_precision_s),
					COALESCE(videos.published_precision_s, EXCLUDED.published_precision_s)),
				published_text = COALESCE(EXCLUDED.published_text, videos.published_text),
				duration_s = COALESCE(EXCLUDED.duration_s, videos.duration_s),
				views = COALESCE(EXCLUDED.views, videos.views),
				likes_min = COALESCE(EXCLUDED.likes_min, videos.likes_min), likes_text = COALESCE(EXCLUDED.likes_text, videos.likes_text),
				comments_min = COALESCE(EXCLUDED.comments_min, videos.comments_min),
				comments_text = COALESCE(EXCLUDED.comments_text, videos.comments_text),
				comments_disabled = EXCLUDED.comments_disabled,
				tags = COALESCE(EXCLUDED.tags, videos.tags), category = COALESCE(EXCLUDED.category, videos.category),
				player_unavailable = CASE WHEN $26 THEN videos.player_unavailable ELSE EXCLUDED.player_unavailable END,
				live_status = EXCLUDED.live_status,
				relevant = EXCLUDED.relevant, matched_keywords = EXCLUDED.matched_keywords,
				family_safe = COALESCE(EXCLUDED.family_safe, videos.family_safe),
				caption_langs = COALESCE(EXCLUDED.caption_langs, videos.caption_langs),
				chapters = COALESCE(EXCLUDED.chapters, videos.chapters),
				last_checked = EXCLUDED.last_checked, missed_checks = 0, removed_at = NULL`,
			v.ID, v.ChannelID, kind, str(title), str(desc), published, precision, str(v.Watch.DateText), dur, views,
			likes, likesText, comments, commentsText, out.CommentsOff, tagsOrNil(v.HasPlayer, tags), category, !v.HasPlayer,
			live, out.Relevant, nonNil(out.Keywords), familySafe(v), captionsOrNil(v.HasPlayer, captions), chapters, now,
			v.SkippedPlayer); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO video_snapshots (video_id, taken_at, views, likes_min, comments_min, live_viewers)
			VALUES ($1, $2, $3, $4, $5, $6) ON CONFLICT DO NOTHING`, v.ID, now, views, likes, comments, liveViewers); err != nil {
			return err
		}
		return ev.Write(ctx, tx, outbox.Videos, v.ID)
	})
	if err == nil && textNew {
		// Channels mentioned in it become candidates (the owner, 20
		// December: discovery made more complete).
		ids, inputs := xlinks.YouTube(nil, title+"\n"+desc, v.ChannelID, true)
		err = w.found(ctx, ids, inputs, found.SourceMention)
	}
	return out, err
}

// found hands channels that a page links to or mentions to discovery's
// candidate check: IDs at once, handles and addresses once resolved.
func (w *Writer) found(ctx context.Context, ids, inputs []string, source string) error {
	now := w.now()
	for _, id := range ids {
		if _, err := found.Channel(ctx, w.Pool, w.Sup, id, source, nil, now); err != nil {
			return err
		}
	}
	for _, in := range inputs {
		if err := found.Input(ctx, w.Pool, in, found.Own, "", source, now); err != nil {
			return err
		}
	}
	return nil
}

func tagsOrNil(has bool, t []string) []string {
	if !has {
		return nil
	}
	return nonNil(t)
}

func captionsOrNil(has bool, c []string) []string {
	if !has {
		return nil
	}
	return nonNil(c)
}

func familySafe(v Video) *bool {
	if !v.HasPlayer {
		return nil
	}
	b := v.Player.FamilySafe
	return &b
}

// VideoMissing counts a check that found the video gone; the second miss
// marks it removed (its stored content is kept, D18).
func (w *Writer) VideoMissing(ctx context.Context, id string) (removed bool, err error) {
	var misses int
	now := w.now()
	ev := outbox.New(ctx, now)
	err = pgx.BeginFunc(ctx, w.Pool, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `UPDATE videos SET missed_checks = missed_checks + 1, last_checked = $2,
				removed_at = CASE WHEN missed_checks + 1 >= 2 THEN COALESCE(removed_at, $2) ELSE removed_at END
			WHERE id = $1 RETURNING missed_checks`, id, now).Scan(&misses); err != nil {
			return err
		}
		_, err := ev.Content(ctx, tx, outbox.Videos, id) // the removal, on the second miss
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return misses >= 2, err
}
