package writer_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/db/dbtest"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/fill"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/kwstore"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/outbox"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/policy"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/privacy"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/registry"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/writer"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/ytparse"
)

const ch = "UCfakeWRITER000000000001"

type rig struct {
	pool *pgxpool.Pool
	w    *writer.Writer
	sup  *privacy.Suppressor
	now  time.Time
}

func newRig(t *testing.T) *rig {
	t.Helper()
	pool := dbtest.New(t)
	ctx := context.Background()
	if _, err := kwstore.ImportSeed(ctx, pool); err != nil {
		t.Fatal(err)
	}
	var live kwstore.Live
	if _, err := live.Refresh(ctx, pool); err != nil {
		t.Fatal(err)
	}
	k, _ := privacy.NewKeyer([]byte("test-secret-0123456789abcdef-0123456789"))
	r := &rig{pool: pool, sup: privacy.NewSuppressor(k), now: time.Date(2026, 11, 3, 12, 0, 0, 0, time.UTC)}
	r.w = &writer.Writer{Pool: pool, Sup: r.sup, KW: &live, Now: func() time.Time { return r.now }}
	if err := registry.List(ctx, pool, nil, ch, registry.Input{Input: "@fakewriter", Tier: policy.B}); err != nil {
		t.Fatal(err)
	}
	return r
}

// events lists the kinds of the outbox events about id, oldest first.
func (r *rig) events(t *testing.T, id string) []string {
	t.Helper()
	rows, err := r.pool.Query(context.Background(), `SELECT kind FROM event_outbox WHERE entity_id = $1 ORDER BY id`, id)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			t.Fatal(err)
		}
		out = append(out, k)
	}
	return out
}

func sameEvents(t *testing.T, what string, got []string, want ...string) {
	t.Helper()
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Errorf("%s: outbox events %v, want %v", what, got, want)
	}
}

func (r *rig) count(t *testing.T, sql string, args ...any) int {
	t.Helper()
	var n int
	if err := r.pool.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestChannelChangesAndSnapshots(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	c := writer.ChannelFrom(ytparse.Channel{ID: ch, Title: "Old title", Handle: "@fakewriter", Subscribers: ytparse.ParseCount("1.2K subscribers")},
		ytparse.About{Country: "Iraq", Links: []ytparse.Link{{Title: "site", URL: "example.org"}}, Views: ytparse.ParseCount("1,000 views")}, true)
	changed, err := r.w.Channel(ctx, c)
	if err != nil || len(changed) != 0 {
		t.Fatalf("first fill: changed %v, err %v", changed, err)
	}
	r.now = r.now.Add(time.Hour)
	c.Title = "New title"
	changed, err = r.w.Channel(ctx, c)
	if err != nil || len(changed) != 1 || changed[0] != "title" {
		t.Fatalf("changed %v, err %v", changed, err)
	}
	if n := r.count(t, `SELECT count(*) FROM channel_changes WHERE field = 'title' AND old_value = 'Old title'`); n != 1 {
		t.Error("the title change must be logged")
	}
	if n := r.count(t, `SELECT count(*) FROM channel_snapshots WHERE channel_id = $1 AND subscribers_min = 1200`, ch); n != 2 {
		t.Errorf("want a snapshot per check, got %d", n)
	}
	// The number of videos and its text go together: a check that didn't
	// read the number keeps both. A new number alone is no news of the
	// channel, only of its counts.
	for _, shown := range []string{"1,225 videos", "", "1.2K videos"} {
		r.now = r.now.Add(time.Hour)
		c.Videos = ytparse.ParseCount(shown)
		if _, err := r.w.Channel(ctx, c); err != nil {
			t.Fatal(err)
		}
		want := map[string]int{"1,225 videos": 1225, "1.2K videos": 1200}[shown]
		text := shown
		if shown == "" {
			want, text = 1225, "1,225 videos"
		}
		if n := r.count(t, `SELECT count(*) FROM channels WHERE id = $1 AND videos_min = $2 AND videos_text = $3`, ch, want, text); n != 1 {
			t.Errorf("after %q the channel must have %d, %q", shown, want, text)
		}
	}
	if n := r.count(t, `SELECT count(*) FROM channel_snapshots WHERE videos_min IS NULL AND videos_text IS NULL`); n != 3 {
		t.Errorf("%d checks without the number; want 3, without its text too", n)
	}
	// Two misses mark it removed; the row stays.
	if removed, _ := r.w.ChannelMissing(ctx, ch); removed {
		t.Error("one miss is not enough")
	}
	if removed, _ := r.w.ChannelMissing(ctx, ch); !removed {
		t.Error("the second miss marks it removed")
	}
	if n := r.count(t, `SELECT count(*) FROM channels WHERE id = $1 AND status = 'removed' AND removed_at IS NOT NULL AND title = 'New title'`, ch); n != 1 {
		t.Error("a removed channel keeps its data")
	}
	// Events: the first read (content and counts), the new title (the
	// counts did not change), the two numbers of videos (counts), nothing for
	// the first miss, the removal.
	sameEvents(t, "channel", r.events(t, ch), "channel", "channel_snapshot", "channel", "channel_snapshot", "channel_snapshot", "channel")
}

// A live stream's player has no length: its readings don't count towards
// the length's fill rate, so the evening's live streams don't look like a
// page change (FillRateDrop, 13 November). Its other player fields count.
func TestLiveStreamsLeaveTheLengthFillRateAlone(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	r.w.Fill = &fill.Recorder{}
	for _, v := range []writer.Video{
		{ID: "fakeVIDlen1", ChannelID: ch, HasPlayer: true, Watch: ytparse.WatchInfo{Title: "t"},
			Player: ytparse.PlayerInfo{PublishDate: "2026-11-13T08:00:00Z", Category: "News", LengthSec: 90}},
		{ID: "fakeVIDlive", ChannelID: ch, HasPlayer: true, Watch: ytparse.WatchInfo{Title: "t"},
			Player: ytparse.PlayerInfo{PublishDate: "2026-11-13T08:00:00Z", Category: "News", IsLive: true, WasLive: true}},
	} {
		if _, err := r.w.Video(ctx, v); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.w.Fill.Flush(ctx, r.pool, r.now); err != nil {
		t.Fatal(err)
	}
	for field, want := range map[string][2]int{"length": {1, 1}, "category": {2, 2}} {
		var seen, present int
		if err := r.pool.QueryRow(ctx, `SELECT seen, present FROM field_fill_rates WHERE endpoint = 'player' AND field = $1`, field).
			Scan(&seen, &present); err != nil {
			t.Fatal(err)
		}
		if seen != want[0] || present != want[1] {
			t.Errorf("player.%s: seen %d, present %d; want %v", field, seen, present, want)
		}
	}
}

func TestVideosRelevancePrecisionAndSuppression(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	item := ytparse.VideoItem{VideoID: "fakeVIDw01", Title: "أخبار بغداد", Kind: ytparse.KindVideo, DurationSec: 90,
		Published: ytparse.TimeEstimate{At: r.now.Add(-3 * 24 * time.Hour), Precision: 12 * time.Hour, OK: true}, PublishedText: "3 days ago"}
	if isNew, err := r.w.Listed(ctx, ch, item); err != nil || !isNew {
		t.Fatalf("listed: new %v, err %v", isNew, err)
	}
	if isNew, _ := r.w.Listed(ctx, ch, item); isNew {
		t.Error("a known video is not new")
	}
	if n := r.count(t, `SELECT count(*) FROM videos WHERE id = 'fakeVIDw01' AND relevant AND published_precision_s = 43200`); n != 1 {
		t.Error("the listing must store the relevance and the date estimate")
	}
	// A video first seen through the official API is stored, but its
	// events wait for its website read (the API's title never goes out).
	if isNew, err := r.w.ListedVia(ctx, ch, ytparse.VideoItem{VideoID: "fakeVIDapi", Title: "an API title"}, "api_search"); err != nil || !isNew {
		t.Fatalf("API listing: new %v, err %v", isNew, err)
	}
	sameEvents(t, "API-sourced listing", r.events(t, "fakeVIDapi"))
	// The video check: exact publish date from the player wins; numbers snapshot.
	v := writer.Video{ID: "fakeVIDw01", ChannelID: ch, HasPlayer: true,
		Watch:  ytparse.WatchInfo{Title: "أخبار بغداد", Description: "d", Likes: ytparse.ParseCount("1.5K"), CommentCount: ytparse.ParseCount("12"), CommentsToken: "tok"},
		Player: ytparse.PlayerInfo{Views: 4321, PublishDate: "2026-10-31T08:00:00-07:00", Keywords: []string{"a"}, Category: "News", LengthSec: 90, FamilySafe: true}}
	out, err := r.w.Video(ctx, v)
	if err != nil || !out.Relevant || out.Published.IsZero() || out.CommentsOff {
		t.Fatalf("video: %+v, err %v", out, err)
	}
	var prec int
	var views int64
	_ = r.pool.QueryRow(ctx, `SELECT published_precision_s, views FROM videos WHERE id = 'fakeVIDw01'`).Scan(&prec, &views)
	if prec != 0 || views != 4321 {
		t.Errorf("precision %d, views %d; want the exact player values", prec, views)
	}
	// A later check that only has an estimate keeps the exact date; a title edit is logged.
	r.now = r.now.Add(6 * time.Hour)
	v.Player, v.HasPlayer = ytparse.PlayerInfo{}, false
	v.Watch.Title = "أخبار بغداد (محدث)"
	v.PublishedEst = ytparse.TimeEstimate{At: r.now, Precision: time.Hour, OK: true}
	out, err = r.w.Video(ctx, v)
	if err != nil || len(out.Changed) != 1 || out.Changed[0] != "title" {
		t.Fatalf("second check: %+v, err %v", out, err)
	}
	_ = r.pool.QueryRow(ctx, `SELECT published_precision_s FROM videos WHERE id = 'fakeVIDw01'`).Scan(&prec)
	if prec != 0 {
		t.Error("an estimate must not replace an exact date")
	}
	if n := r.count(t, `SELECT count(*) FROM videos WHERE id = 'fakeVIDw01' AND tags = '{a}' AND category = 'News'`); n != 1 {
		t.Error("tags and category stay when the player was not read")
	}
	if n := r.count(t, `SELECT count(*) FROM video_snapshots WHERE video_id = 'fakeVIDw01'`); n != 2 {
		t.Errorf("want 2 snapshots, got %d", n)
	}
	// Without the player's date, the watch page's date line is used when it
	// is more precise than the date known so far, and never for a stream
	// that hasn't started.
	line := r.now.Add(-20 * 24 * time.Hour)
	est := func(days, precision time.Duration) ytparse.TimeEstimate {
		return ytparse.TimeEstimate{At: r.now.Add(-days * 24 * time.Hour), Precision: precision, OK: true}
	}
	const day = 24 * time.Hour
	for _, tc := range []struct {
		id   string
		kind ytparse.Kind
		est  ytparse.TimeEstimate
		prec int // -1: no date
		days int // how many days ago it is then
	}{{"fakeVIDd1", ytparse.KindShort, ytparse.TimeEstimate{}, 86400, 20}, {"fakeVIDd2", ytparse.KindVideo, est(14, 7*day), 86400, 20},
		{"fakeVIDd3", ytparse.KindUpcoming, ytparse.TimeEstimate{}, -1, 0}, {"fakeVIDd4", ytparse.KindVideo, est(18, day), 86400, 18},
		{"fakeVIDd5", ytparse.KindVideo, est(18, time.Hour), 3600, 18}, {"fakeVIDd6", ytparse.KindUpcoming, est(14, 7*day), 7 * 86400, 14}} {
		if _, err := r.w.Video(ctx, writer.Video{ID: tc.id, ChannelID: ch, ListingKind: tc.kind, PublishedEst: tc.est,
			Watch: ytparse.WatchInfo{Title: "t", DateText: line.Format("Jan 2, 2006")}}); err != nil {
			t.Fatal(err)
		}
		if n := r.count(t, `SELECT count(*) FROM videos WHERE id = $1 AND COALESCE(published_precision_s, -1) = $2
			AND (published_at IS NULL) = ($2 = -1)
			AND COALESCE(abs(extract(epoch FROM $3::timestamptz - published_at) / 86400 - $4) < 0.6, $2 = -1)`,
			tc.id, tc.prec, r.now, tc.days); n != 1 {
			t.Errorf("%s (%s): want precision %d (-1: no date), %d days ago", tc.id, tc.kind, tc.prec, tc.days)
		}
	}
	// A video that a search found "1 year ago" gets its page's date, also
	// when the player gives none.
	if _, err := r.w.ListedVia(ctx, ch, ytparse.VideoItem{VideoID: "fakeVIDd7", Title: "t", Published: est(365, 365*day)}, "web_search"); err != nil {
		t.Fatal(err)
	}
	out, err = r.w.Video(ctx, writer.Video{ID: "fakeVIDd7", ChannelID: ch, ListingKind: ytparse.KindVideo, PublishedEst: est(365, 365*day),
		Watch: ytparse.WatchInfo{Title: "t", DateText: r.now.Add(-600 * day).Format("Jan 2, 2006")}})
	if err != nil {
		t.Fatal(err)
	}
	if n := r.count(t, `SELECT count(*) FROM videos WHERE id = 'fakeVIDd7' AND published_precision_s = 86400
		AND abs(extract(epoch FROM $1::timestamptz - published_at) / 86400 - 600) < 0.6`, r.now); n != 1 || r.now.Sub(out.Published) < 599*day {
		t.Errorf("the page's date must replace a date that can be a year off (%v)", out.Published)
	}
	// Erased videos are never written.
	if err := r.sup.Add(ctx, r.pool, privacy.Video, "fakeVIDw02", "erasure request", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := r.w.Listed(ctx, ch, ytparse.VideoItem{VideoID: "fakeVIDw02", Title: "x"}); !errors.Is(err, writer.ErrSuppressed) {
		t.Errorf("err %v; want ErrSuppressed", err)
	}
	if _, err := r.w.Video(ctx, writer.Video{ID: "fakeVIDw02", ChannelID: ch}); !errors.Is(err, writer.ErrSuppressed) {
		t.Errorf("err %v; want ErrSuppressed", err)
	}
	if n := r.count(t, `SELECT count(*) FROM videos WHERE id = 'fakeVIDw02'`); n != 0 {
		t.Error("an erased video was stored")
	}
	// Missing twice → removed, content kept.
	_, _ = r.w.VideoMissing(ctx, "fakeVIDw01")
	if removed, _ := r.w.VideoMissing(ctx, "fakeVIDw01"); !removed {
		t.Error("the second miss marks the video removed")
	}
	if n := r.count(t, `SELECT count(*) FROM videos WHERE id = 'fakeVIDw01' AND removed_at IS NOT NULL AND title IS NOT NULL`); n != 1 {
		t.Error("a removed video keeps its data")
	}
	// Events: the new listing (at once, before its check), not the known
	// one; the first check (details and views); the edited title (same
	// counts); the removal. Nothing for the erased video.
	sameEvents(t, "video", r.events(t, "fakeVIDw01"), "video", "video_metrics", "video", "video_metrics", "video", "video")
	sameEvents(t, "erased video", r.events(t, "fakeVIDw02"))
}

// Tags come only from the player, which is asked at a video's first reading:
// the readings after it match on the stored ones. The same for a
// description that a page lacks.
func TestVideoRelevantByItsTagsStaysSo(t *testing.T) {
	const id = "fakeVIDtag"
	r := newRig(t)
	ctx := context.Background()
	read := func(page ytparse.WatchInfo, tags []string) writer.VideoOutcome {
		t.Helper()
		r.now = r.now.Add(6 * time.Hour)
		v := writer.Video{ID: id, ChannelID: ch, Watch: page, SkippedPlayer: tags == nil}
		if tags != nil {
			v.HasPlayer, v.Player = true, ytparse.PlayerInfo{Views: 10, Category: "News", Keywords: tags}
		}
		out, err := r.w.Video(ctx, v)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	want := func(what string, out writer.VideoOutcome, relevant bool, keywords int) {
		t.Helper()
		if out.Relevant != relevant || len(out.Keywords) != keywords {
			t.Errorf("%s: relevant %v with %d keywords; want %v with %d", what, out.Relevant, len(out.Keywords), relevant, keywords)
		}
		if n := r.count(t, `SELECT count(*) FROM videos WHERE id = $1 AND relevant = $2 AND cardinality(matched_keywords) = $3`, id, relevant, keywords); n != 1 {
			t.Errorf("%s: the stored mark is not what the reading found", what)
		}
	}
	page := ytparse.WatchInfo{Title: "episode 12", Description: "a talk", Views: ytparse.ParseCount("10"), Likes: ytparse.ParseCount("1"),
		CommentCount: ytparse.ParseCount("0"), CommentsToken: "tok"}

	want("first reading", read(page, []string{"talk", "بغداد"}), true, 1)
	sent := r.events(t, id)
	want("second reading, without the player", read(page, nil), true, 1)
	sameEvents(t, "a second reading with nothing new", r.events(t, id), sent...)

	// The mark an earlier version took away comes back, and is sent again.
	if _, err := r.pool.Exec(ctx, `UPDATE videos SET relevant = false, matched_keywords = '{}' WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	if err := outbox.New(ctx, r.now).Write(ctx, r.pool, outbox.Videos, id); err != nil {
		t.Fatal(err)
	}
	sent = r.events(t, id)
	want("reading after a lost mark", read(page, nil), true, 1)
	sameEvents(t, "a mark that came back", r.events(t, id), append(sent, "video")...)

	// A keyword of the title counts beside the one of the tags.
	titled := page
	titled.Title = "البصرة"
	want("title and tags", read(titled, nil), true, 2)
	untitled := page
	untitled.Title = ""
	want("a page without its title", read(untitled, nil), true, 2)
	want("the title changed back", read(page, nil), true, 1)

	// The player says the tags are gone: so is the mark.
	want("without the tag", read(page, []string{"talk"}), false, 0)
	want("a reading after that", read(page, nil), false, 0)

	described := page
	described.Description = "من بغداد"
	want("by its description", read(described, nil), true, 1)
	short := described
	short.Description = ""
	want("a page without its description", read(short, nil), true, 1)
	want("a description that changed", read(page, nil), false, 0)
}

func TestPostsAndPlaylistsAddEvents(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	p := ytparse.Post{ID: "UgkxFakePost01", Text: "A post", Likes: ytparse.ParseCount("12"), Comments: ytparse.ParseCount("3")}
	if _, err := r.w.Post(ctx, ch, p); err != nil {
		t.Fatal(err)
	}
	r.now = r.now.Add(time.Hour)
	if _, err := r.w.Post(ctx, ch, p); err != nil { // read again, unchanged
		t.Fatal(err)
	}
	r.now = r.now.Add(time.Hour)
	p.Likes = ytparse.ParseCount("15")
	if _, err := r.w.Post(ctx, ch, p); err != nil {
		t.Fatal(err)
	}
	sameEvents(t, "post", r.events(t, p.ID), "post", "post_metrics", "post_metrics")

	pl := ytparse.Playlist{ID: "PLfakeWRITER01", Title: "Episodes", VideoCount: ytparse.ParseCount("2 videos")}
	if _, err := r.w.Playlist(ctx, ch, pl); err != nil {
		t.Fatal(err)
	}
	items := []ytparse.PlaylistEntry{{VideoID: "fakeVIDw01"}, {VideoID: "fakeVIDw03"}}
	if err := r.w.PlaylistItems(ctx, pl.ID, items, true); err != nil {
		t.Fatal(err)
	}
	r.now = r.now.Add(time.Hour)
	if err := r.w.PlaylistItems(ctx, pl.ID, items, true); err != nil { // the same list
		t.Fatal(err)
	}
	if err := r.w.PlaylistItems(ctx, pl.ID, items[:1], true); err != nil { // one removed
		t.Fatal(err)
	}
	sameEvents(t, "playlist", r.events(t, pl.ID), "playlist", "playlist", "playlist")
}

// Accounts on the other collectors' platforms in a channel's About links and
// description are recorded once each, with one candidate event each, keyed
// by the channel (the owner, 20 December).
func TestChannelCrossPlatformLinks(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	c := writer.ChannelFrom(ytparse.Channel{ID: ch, Title: "Fake title", Handle: "@fakewriter",
		Description: "Instagram: @fakewriterig"},
		ytparse.About{Links: []ytparse.Link{{Title: "TikTok", URL: "tiktok.com/@fakewritertt"}, {Title: "site", URL: "example.org"}}}, true)
	if _, err := r.w.Channel(ctx, c); err != nil {
		t.Fatal(err)
	}
	r.now = r.now.Add(time.Hour)
	if _, err := r.w.Channel(ctx, c); err != nil { // the same links again: no new events
		t.Fatal(err)
	}
	if n := r.count(t, `SELECT count(*) FROM platform_links WHERE channel_id = $1`, ch); n != 2 {
		t.Errorf("%d accounts recorded, want 2", n)
	}
	if n := r.count(t, `SELECT count(*) FROM platform_links WHERE ref = 'tt:fakewritertt' AND found_in = 'about'`); n != 1 {
		t.Error("the TikTok account from the About links")
	}
	if n := r.count(t, `SELECT count(*) FROM platform_links WHERE ref = 'ig:fakewriterig' AND found_in = 'description'`); n != 1 {
		t.Error("the Instagram account from the description")
	}
	if n := r.count(t, `SELECT count(*) FROM event_outbox WHERE kind = 'xcandidate' AND partition_key = $1`, ch); n != 2 {
		t.Errorf("%d candidate events, want one per account", n)
	}
}

// YouTube channels a channel links to become candidates found by link, and
// channels a video mentions become candidates found by mention, read only
// when the video's text is new or changed (the owner, 20 December).
func TestLinksAndMentionsFeedDiscovery(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	c := writer.ChannelFrom(ytparse.Channel{ID: ch, Title: "Fake title", Handle: "@fakewriter",
		Description: "Our second channel: youtube.com/@fakesecondchannel"},
		ytparse.About{Links: []ytparse.Link{{Title: "Partner", URL: "https://www.youtube.com/channel/UCfakeWRITERLINKED000001"}}}, true)
	if _, err := r.w.Channel(ctx, c); err != nil {
		t.Fatal(err)
	}
	if n := r.count(t, `SELECT count(*) FROM candidates WHERE channel_id = 'UCfakeWRITERLINKED000001' AND sources = ARRAY['link']`); n != 1 {
		t.Error("the linked channel is a candidate found by link")
	}
	if n := r.count(t, `SELECT count(*) FROM candidate_inputs WHERE input = '@fakesecondchannel' AND found_by = 'yts' AND source = 'link'`) +
		r.count(t, `SELECT count(*) FROM schedule WHERE kind = 'handin' AND entity_id = '@fakesecondchannel'`); n != 2 {
		t.Error("the linked handle waits to be resolved")
	}
	v := writer.Video{ID: "fakeVIDment", ChannelID: ch, Watch: ytparse.WatchInfo{Title: "With @fakeguest", Description: "Instagram: @fakeinsta"}}
	for i := 0; i < 2; i++ {
		if _, err := r.w.Video(ctx, v); err != nil {
			t.Fatal(err)
		}
	}
	if n := r.count(t, `SELECT count(*) FROM candidate_inputs WHERE source = 'mention'`); n != 1 {
		t.Errorf("%d mentions, want only the YouTube one", n)
	}
	// Seen again unchanged: not read again. Changed: the new mention counts.
	if _, err := r.pool.Exec(ctx, `DELETE FROM candidate_inputs WHERE input = '@fakeguest'`); err != nil {
		t.Fatal(err)
	}
	if _, err := r.w.Video(ctx, v); err != nil {
		t.Fatal(err)
	}
	if n := r.count(t, `SELECT count(*) FROM candidate_inputs WHERE input = '@fakeguest'`); n != 0 {
		t.Error("an unchanged description is not read again")
	}
	v.Watch.Description = "Thanks to @fakesponsor"
	if _, err := r.w.Video(ctx, v); err != nil {
		t.Fatal(err)
	}
	if n := r.count(t, `SELECT count(*) FROM candidate_inputs WHERE input IN ('@fakeguest', '@fakesponsor') AND source = 'mention'`); n != 2 {
		t.Error("a changed description is read again")
	}
}

// A channel erased under D-098: what it publishes later is stored under its
// replacement (its videos, posts and playlists are kept without its
// personal data), and its channel details are not. A channel erased before
// D-098 has nothing stored.
func TestErasedChannelsContentIsKeptUnderItsReplacement(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	const gone, rep, old = "UCfakeWRITERERASED000001", "erased:fakeWr1t3r", "UCfakeWRITEROLDERASE0001"
	if _, err := r.sup.AddAccount(ctx, r.pool, gone, rep, nil); err != nil {
		t.Fatal(err)
	}
	if err := r.sup.Add(ctx, r.pool, privacy.Channel, old, privacy.ErasureReason, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := r.w.Listed(ctx, gone, ytparse.VideoItem{VideoID: "fakeVIDe01", Title: "x"}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.w.Video(ctx, writer.Video{ID: "fakeVIDe02", ChannelID: gone}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.w.Post(ctx, gone, ytparse.Post{ID: "UgkxFakeErased01", Text: "A post"}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.w.Playlist(ctx, gone, ytparse.Playlist{ID: "PLfakeERASED01", Title: "Episodes"}); err != nil {
		t.Fatal(err)
	}
	if n := r.count(t, `SELECT (SELECT count(*) FROM videos WHERE channel_id = $1) + (SELECT count(*) FROM posts WHERE channel_id = $1)
		+ (SELECT count(*) FROM playlists WHERE channel_id = $1)`, rep); n != 4 {
		t.Errorf("%d of 4 items stored under the replacement", n)
	}
	if _, err := r.w.Channel(ctx, writer.Channel{ID: gone, Title: "x"}); !errors.Is(err, writer.ErrSuppressed) {
		t.Errorf("the erased channel's details: err %v; want ErrSuppressed", err)
	}
	if n := r.count(t, `SELECT (SELECT count(*) FROM channels WHERE id = $1) + (SELECT count(*) FROM videos WHERE channel_id = $1)
		+ (SELECT count(*) FROM event_outbox WHERE strpos(payload::text, $1) > 0)`, gone); n != 0 {
		t.Errorf("%d rows name the erased channel", n)
	}
	if _, err := r.w.Listed(ctx, old, ytparse.VideoItem{VideoID: "fakeVIDe03", Title: "x"}); !errors.Is(err, writer.ErrSuppressed) {
		t.Errorf("a channel erased before D-098: err %v; want ErrSuppressed", err)
	}
	if _, err := r.w.Post(ctx, old, ytparse.Post{ID: "UgkxFakeErased02", Text: "A post"}); !errors.Is(err, writer.ErrSuppressed) {
		t.Errorf("a channel erased before D-098: err %v; want ErrSuppressed", err)
	}
}
