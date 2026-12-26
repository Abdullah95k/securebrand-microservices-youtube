package collect_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/collect"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/comments"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/db/dbtest"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/fakeyt"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/innertube"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/kwstore"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/phase0"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/policy"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/privacy"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/proxypool"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/queue"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/registry"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/worker"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/writer"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/ytparse"
)

const chID = "UCfakeCOLLECT00000000001"

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

type rig struct {
	yt   *fakeyt.Server
	pool *pgxpool.Pool
	svc  *collect.Service
	sup  *privacy.Suppressor
	pp   *proxypool.Pool
}

func newRig(t *testing.T, chans []fakeyt.FakeChannel) *rig {
	t.Helper()
	yt := fakeyt.New()
	t.Cleanup(yt.Close)
	yt.ServeChannels(chans, 2, 2)
	p1, p2 := fakeyt.NewForwardProxy("a"), fakeyt.NewForwardProxy("b")
	t.Cleanup(p1.Close)
	t.Cleanup(p2.Close)
	ps, err := proxypool.ParseList([]string{p1.ProxyLine(), p2.ProxyLine()})
	if err != nil {
		t.Fatal(err)
	}
	pp := proxypool.New(ps, proxypool.Config{MinInterval: time.Millisecond, Jitter: 1e-12, DisableBrake: true,
		FailoverDelayMin: time.Millisecond, FailoverDelayMax: 2 * time.Millisecond, TransientBackoff: time.Millisecond}, 1)
	debug, err := phase0.OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	fetch := &phase0.Collector{Client: innertube.New(innertube.Options{Pool: pp, BaseURL: yt.URL, CDNBase: yt.URL}), Store: debug, Now: time.Now, Log: quiet}
	pool := dbtest.New(t)
	ctx := context.Background()
	if _, err := kwstore.ImportSeed(ctx, pool); err != nil {
		t.Fatal(err)
	}
	live := &kwstore.Live{}
	if _, err := live.Refresh(ctx, pool); err != nil {
		t.Fatal(err)
	}
	k, _ := privacy.NewKeyer([]byte("test-secret-0123456789abcdef-0123456789"))
	sup := privacy.NewSuppressor(k)
	svc := &collect.Service{Pool: pool, Fetch: fetch, Sup: sup, Log: quiet, WithPlayer: true,
		Write: &writer.Writer{Pool: pool, Sup: sup, KW: live}}
	return &rig{yt: yt, pool: pool, svc: svc, sup: sup, pp: pp}
}

func (r *rig) work(t *testing.T, d time.Duration) {
	t.Helper()
	w := &worker.Worker{Pool: r.pool, Owner: "test", Handlers: r.svc.Handlers(), Concurrency: 4, Idle: 10 * time.Millisecond,
		Lease: time.Minute, Log: quiet}
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	_ = w.Run(ctx)
}

func (r *rig) count(t *testing.T, sql string, args ...any) int {
	t.Helper()
	var n int
	if err := r.pool.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func fakeChannel() fakeyt.FakeChannel {
	return fakeyt.FakeChannel{ID: chID, Handle: "@fakecollect", Title: "قناة تجريبية", Country: "Iraq", Subscribers: "25K subscribers",
		Videos: []fakeyt.FakeVideo{
			{ID: "fakeCV1", Title: "أخبار بغداد اليوم", Views: 1200, Likes: 40, Ago: "2 hours ago", LengthSec: 300, CommentsTxt: "3",
				PublishDate: time.Now().Add(-2 * time.Hour).UTC().Format(time.RFC3339)},
			{ID: "fakeCV2", Title: "recipe of the day", Views: 50, Likes: 2, Ago: "3 days ago", LengthSec: 120, CommentsTxt: "0"},
			{ID: "fakeCV3", Title: "short from Basra", Views: 999, Ago: "5 days ago", LengthSec: 30, Short: true, CommentsTxt: "1"},
			{ID: "fakeCVold", Title: "two years old", Views: 5, Ago: "2 years ago", LengthSec: 60, CommentsTxt: "0"},
		}}
}

func TestAddByHandleBackfillsAndCollectsVideos(t *testing.T) {
	r := newRig(t, []fakeyt.FakeChannel{fakeChannel()})
	ctx := context.Background()
	if err := registry.AddInput(ctx, r.pool, registry.Input{Input: "@fakecollect", Tier: policy.A}); err != nil {
		t.Fatal(err)
	}
	r.work(t, 3*time.Second)

	if n := r.count(t, `SELECT count(*) FROM channels WHERE id = $1 AND status = 'listed' AND country = 'Iraq' AND subscribers_min = 25000
		AND backfill_done_at IS NOT NULL`, chID); n != 1 {
		t.Fatal("the channel should be listed, read and backfilled")
	}
	if n := r.count(t, `SELECT count(*) FROM channel_snapshots WHERE channel_id = $1`, chID); n != 1 {
		t.Errorf("channel snapshots: %d", n)
	}
	if n := r.count(t, `SELECT count(*) FROM videos WHERE channel_id = $1`, chID); n != 3 {
		t.Errorf("videos stored: %d; want the 3 inside the 365-day window", n)
	}
	if n := r.count(t, `SELECT count(*) FROM videos WHERE id = 'fakeCV3' AND kind = 'short'`); n != 1 {
		t.Error("the Short must be stored as a short")
	}
	if n := r.count(t, `SELECT count(*) FROM videos WHERE id = 'fakeCV1' AND relevant AND views = 1200 AND published_precision_s = 0
		AND last_checked IS NOT NULL AND NOT player_unavailable`); n != 1 {
		t.Error("the Baghdad video should be read in full, relevant, with the exact date")
	}
	if n := r.count(t, `SELECT count(*) FROM videos WHERE id = 'fakeCV2' AND NOT relevant`); n != 1 {
		t.Error("the recipe is not relevant")
	}
	if n := r.count(t, `SELECT count(*) FROM video_snapshots`); n != 3 {
		t.Errorf("video snapshots: %d; want one per video check", n)
	}
	// Next checks: the new video at A's 30-minute pace with a P1 comment scan;
	// older ones later, with comment scans at P3. The input is done.
	var due time.Time
	_ = r.pool.QueryRow(ctx, `SELECT due_at FROM schedule WHERE kind = 'video' AND entity_id = 'fakeCV1'`).Scan(&due)
	if d := time.Until(due); d < 25*time.Minute || d > 31*time.Minute {
		t.Errorf("the 2-hour-old video's next check is in %v; want about 30 minutes", d)
	}
	if n := r.count(t, `SELECT count(*) FROM schedule WHERE kind = 'comments' AND entity_id = 'fakeCV1' AND priority = 1`); n != 1 {
		t.Error("the new video needs a P1 comment scan")
	}
	if n := r.count(t, `SELECT count(*) FROM schedule WHERE kind = 'comments' AND priority = 3`); n < 1 {
		t.Error("backfilled videos get P3 comment scans")
	}
	if n := r.count(t, `SELECT count(*) FROM schedule WHERE kind IN ('resolve', 'backfill')`); n != 0 {
		t.Error("one-off jobs must be gone")
	}
	// Each video was read once, so its later readings are refreshes: P2,
	// whatever it was queued at (D-052).
	if n := r.count(t, `SELECT count(*) FROM schedule WHERE kind = 'video' AND priority <> 2`); n != 0 {
		t.Errorf("%d videos read once are not at P2", n)
	}
	if n := r.count(t, `SELECT count(*) FROM channel_inputs WHERE input = '@fakecollect' AND channel_id = $1`, chID); n != 1 {
		t.Error("the input should record what it resolved to")
	}
}

// The backfill of a channel whose Shorts can't be dated is not done: what it
// read is kept and queued, the other tabs are read, and the job waits for
// another try, without counting a block against the channel. Before, it took
// every Short the channel has. With the dates back it ends at the window.
func TestBackfillWaitsForTheShortsDates(t *testing.T) {
	ch := fakeyt.FakeChannel{ID: chID, Handle: "@fakecollect", Title: "c", Subscribers: "25K subscribers"}
	ch.Videos = append(ch.Videos, fakeyt.FakeVideo{ID: "fakeBFvid", Title: "v", Ago: "2 days ago", LengthSec: 60, CommentsTxt: "0"})
	for i := 0; i < 20; i++ { // one every 10 days
		ch.Videos = append(ch.Videos, fakeyt.FakeVideo{ID: fmt.Sprintf("fakeBFs%02d", i), Title: "s", Short: true, LengthSec: 30, CommentsTxt: "0",
			PublishDate: time.Now().Add(-time.Duration(i*10+1) * 24 * time.Hour).Format(time.RFC3339)})
	}
	r := newRig(t, []fakeyt.FakeChannel{ch})
	r.svc.Window = 45 * 24 * time.Hour
	ctx := context.Background()
	if err := registry.List(ctx, r.pool, r.sup, chID, registry.Input{Input: chID, Tier: policy.A}); err != nil {
		t.Fatal(err)
	}
	blocked := func(map[string]any) (int, any) { return 429, map[string]any{} }
	r.yt.Handle("player", blocked)
	r.yt.Handle("next", blocked)
	run := r.svc.Handlers()[queue.KindBackfill]
	job := queue.Job{Kind: queue.KindBackfill, EntityID: chID, ChannelID: chID}
	_, err := run(ctx, job)
	if err == nil || !errors.Is(err, proxypool.ErrParked) || !worker.Systemic(err) {
		t.Fatalf("err %v; want the block, which doesn't count against the channel", err)
	}
	if n := r.count(t, `SELECT count(*) FROM channels WHERE id = $1 AND backfill_done_at IS NOT NULL`, chID); n != 0 {
		t.Error("the backfill must not be done")
	}
	if n := r.count(t, `SELECT count(*) FROM schedule WHERE kind = 'video' AND priority = 3`); n != 3 {
		t.Errorf("%d videos queued; want the video and the first page's 2 Shorts", n)
	}
	// The exits rest after the block, so the second try has its own.
	r2 := newRig(t, []fakeyt.FakeChannel{ch})
	r2.yt.Handle("player", blocked)
	r2.svc.Pool, r2.svc.Write.Pool, r2.svc.Window = r.pool, r.pool, r.svc.Window
	if _, err := r2.svc.Handlers()[queue.KindBackfill](ctx, job); err != nil {
		t.Fatal(err)
	}
	// Days 1, 11, 21, 31, 41 are inside; the page that crosses is kept whole.
	if n := r.count(t, `SELECT count(*) FROM videos WHERE kind = 'short'`); n != 6 {
		t.Errorf("%d Shorts stored; want the 5 inside the window and the rest of the last page", n)
	}
	if n := r.count(t, `SELECT count(*) FROM channels WHERE id = $1 AND backfill_done_at IS NOT NULL`, chID); n != 1 {
		t.Error("the backfill should be done")
	}
}

// A Short's list has no date. When the player gives none either, the watch
// page's date line does, so an old Short isn't read again as a new one.
func TestShortDatedByTheWatchPage(t *testing.T) {
	ch := fakeyt.FakeChannel{ID: chID, Handle: "@fakecollect", Title: "c", Subscribers: "25K subscribers", Videos: []fakeyt.FakeVideo{
		{ID: "fakeWDs1", Title: "s", Short: true, LengthSec: 30, CommentsTxt: "1", PublishDate: time.Now().Add(-100 * 24 * time.Hour).Format(time.RFC3339)}}}
	r := newRig(t, []fakeyt.FakeChannel{ch})
	ctx := context.Background()
	if err := registry.List(ctx, r.pool, r.sup, chID, registry.Input{Input: chID, Tier: policy.A}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.svc.Write.Listed(ctx, chID, ytparse.VideoItem{VideoID: "fakeWDs1", Title: "s", Kind: ytparse.KindShort}); err != nil {
		t.Fatal(err)
	}
	r.yt.Handle("player", func(map[string]any) (int, any) { return 429, map[string]any{} })
	next, err := r.svc.Handlers()[queue.KindVideo](ctx, queue.Job{Kind: queue.KindVideo, EntityID: "fakeWDs1", ChannelID: chID, Priority: queue.P3})
	if err != nil {
		t.Fatal(err)
	}
	if n := r.count(t, `SELECT count(*) FROM videos WHERE id = 'fakeWDs1' AND kind = 'short' AND published_precision_s = 86400
		AND published_at BETWEEN now() - interval '102 days' AND now() - interval '98 days'`); n != 1 {
		t.Error("the Short should have the watch page's date, give or take a day")
	}
	if d := time.Until(next); d < 6*24*time.Hour {
		t.Errorf("next reading in %v; want a 100-day-old video's pace (a week)", d)
	}
	if n := r.count(t, `SELECT count(*) FROM schedule WHERE kind = 'comments' AND entity_id = 'fakeWDs1' AND priority = 3`); n != 1 {
		t.Error("its comments are an old video's (P3), not a new one's")
	}
}

// D-061: the first reading moves a video's thumbnail up: a new upload's to
// P1, a backfilled video's to P3, with the channel for the tier order; the
// channel's avatar is queued at P2 when first seen.
func TestThumbnailsQueuedByAge(t *testing.T) {
	r := newRig(t, []fakeyt.FakeChannel{fakeChannel()})
	r.svc.Write.Media = true // no media handler here: the image jobs stay queued
	ctx := context.Background()
	if err := registry.AddInput(ctx, r.pool, registry.Input{Input: "@fakecollect", Tier: policy.A}); err != nil {
		t.Fatal(err)
	}
	r.work(t, 3*time.Second)
	for video, prio := range map[string]int{"fakeCV1": queue.P1, "fakeCV2": queue.P3} {
		if n := r.count(t, `SELECT count(*) FROM schedule WHERE kind = 'media' AND entity_id = $1 AND priority = $2
			AND channel_id = $3 AND tier_rank = 0`, "thumb:"+video, prio, chID); n != 1 {
			var got int
			_ = r.pool.QueryRow(ctx, `SELECT priority FROM schedule WHERE kind = 'media' AND entity_id = $1`, "thumb:"+video).Scan(&got)
			t.Errorf("%s's thumbnail at P%d, want P%d with its channel", video, got, prio)
		}
	}
	if n := r.count(t, `SELECT count(*) FROM schedule WHERE kind = 'media' AND entity_id = $1 AND priority = 2`, "avatar:"+chID); n != 1 {
		t.Error("the channel's avatar is queued at P2 when first seen")
	}
}

// The owner, 14 November: suggested videos feed discovery. On a video's
// first reading, a suggestion whose title matches the Iraq keywords, from a
// channel yts does not know, becomes a candidate with a check queued; an
// unrelated suggestion, a known channel and the day's limit hold it back.
func TestSuggestedVideosFeedDiscovery(t *testing.T) {
	ch := fakeChannel()
	ch.Videos[0].Suggested = []fakeyt.FakeSuggestion{
		{VideoID: "fakeSG1", Title: "أخبار بغداد العاجلة", ChannelID: "UCfakeSUGGESTED000000001", ChannelName: "a"},
		{VideoID: "fakeSG2", Title: "cooking show", ChannelID: "UCfakeSUGGESTED000000002", ChannelName: "b"},
		{VideoID: "fakeSG3", Title: "بغداد اليوم", ChannelID: chID, ChannelName: "listed"},
		{VideoID: "fakeSG4", Title: "أخبار البصرة", ChannelID: "UCfakeSUGGESTED000000004", ChannelName: "d"},
	}
	r := newRig(t, []fakeyt.FakeChannel{ch})
	r.svc.SuggestedDaily = 1
	ctx := context.Background()
	if err := registry.AddInput(ctx, r.pool, registry.Input{Input: "@fakecollect", Tier: policy.A}); err != nil {
		t.Fatal(err)
	}
	r.work(t, 3*time.Second)
	if n := r.count(t, `SELECT count(*) FROM candidates WHERE 'suggested' = ANY(sources)`); n != 1 {
		t.Fatalf("%d candidates from suggestions; want 1 (the day's limit of 1)", n)
	}
	if n := r.count(t, `SELECT count(*) FROM candidates WHERE channel_id = 'UCfakeSUGGESTED000000001'`); n != 1 {
		t.Error("the first Iraq-relevant suggestion from an unknown channel becomes a candidate")
	}
	if n := r.count(t, `SELECT count(*) FROM candidates WHERE channel_id IN ('UCfakeSUGGESTED000000002', $1)`, chID); n != 0 {
		t.Error("an unrelated suggestion, or a channel yts knows, is not a candidate")
	}
	if n := r.count(t, `SELECT count(*) FROM schedule WHERE kind = 'candidate' AND entity_id = 'UCfakeSUGGESTED000000001' AND priority = 3`); n != 1 {
		t.Error("the new candidate gets the usual check at P3")
	}
}

// No daily limit (-1, the owner's "no caps in production", 20 December):
// every Iraq-relevant suggestion from an unknown channel becomes a candidate.
func TestSuggestedVideosWithoutDailyLimit(t *testing.T) {
	ch := fakeChannel()
	ch.Videos[0].Suggested = []fakeyt.FakeSuggestion{
		{VideoID: "fakeSG1", Title: "أخبار بغداد العاجلة", ChannelID: "UCfakeSUGGESTED000000001", ChannelName: "a"},
		{VideoID: "fakeSG2", Title: "cooking show", ChannelID: "UCfakeSUGGESTED000000002", ChannelName: "b"},
		{VideoID: "fakeSG4", Title: "أخبار البصرة", ChannelID: "UCfakeSUGGESTED000000004", ChannelName: "d"},
	}
	r := newRig(t, []fakeyt.FakeChannel{ch})
	r.svc.SuggestedDaily = -1
	ctx := context.Background()
	if err := registry.AddInput(ctx, r.pool, registry.Input{Input: "@fakecollect", Tier: policy.A}); err != nil {
		t.Fatal(err)
	}
	r.work(t, 3*time.Second)
	if n := r.count(t, `SELECT count(*) FROM candidates WHERE 'suggested' = ANY(sources)`); n != 2 {
		t.Fatalf("%d candidates from suggestions; want 2 (both relevant ones)", n)
	}
}

func TestUnknownHandleAndErasedChannel(t *testing.T) {
	r := newRig(t, []fakeyt.FakeChannel{fakeChannel()})
	ctx := context.Background()
	if err := r.sup.Add(ctx, r.pool, privacy.Channel, chID, "erasure request", nil); err != nil {
		t.Fatal(err)
	}
	_ = registry.AddInput(ctx, r.pool, registry.Input{Input: "@fakecollect"})
	_ = registry.AddInput(ctx, r.pool, registry.Input{Input: "@nosuchfake"})
	r.work(t, 2*time.Second)
	if n := r.count(t, `SELECT count(*) FROM channels`); n != 0 {
		t.Error("an erased channel must not be listed again")
	}
	if n := r.count(t, `SELECT count(*) FROM channel_inputs WHERE error IS NOT NULL`); n != 2 {
		t.Errorf("both inputs should record why they failed (%d do)", n)
	}
	if n := r.count(t, `SELECT count(*) FROM schedule`); n != 0 {
		t.Errorf("%d jobs left; failed inputs must not retry forever", n)
	}
}

// A list imported with -ranked: its channels are resolved, but wait in the
// ranking instead of being listed.
func TestRankedInputWaits(t *testing.T) {
	r := newRig(t, []fakeyt.FakeChannel{fakeChannel()})
	ctx := context.Background()
	if err := registry.AddInput(ctx, r.pool, registry.Input{Input: "@fakecollect", Kind: registry.Mention, AddedBy: registry.ByDiscovery, Reason: "example", Ranked: true}); err != nil {
		t.Fatal(err)
	}
	r.work(t, 2*time.Second)
	if n := r.count(t, `SELECT count(*) FROM channels`); n != 0 {
		t.Error("the channel was listed at once")
	}
	if n := r.count(t, `SELECT count(*) FROM candidates WHERE channel_id = $1 AND list_kind = 'mention' AND list_added_by = 'discovery'
		AND list_reason = 'example'`, chID); n != 1 {
		t.Error("the channel waits, as the list has it")
	}
	if n := r.count(t, `SELECT count(*) FROM channel_inputs WHERE channel_id = $1 AND error IS NULL AND resolved_at IS NOT NULL`, chID); n != 1 {
		t.Error("the input is resolved")
	}
}

func TestTabCheckQueuesOnlyNewUploads(t *testing.T) {
	c := fakeChannel()
	r := newRig(t, []fakeyt.FakeChannel{c})
	ctx := context.Background()
	if err := registry.List(ctx, r.pool, nil, chID, registry.Input{Input: chID, Tier: policy.B}); err != nil {
		t.Fatal(err)
	}
	_, _ = r.pool.Exec(ctx, `UPDATE channels SET backfill_done_at = now() WHERE id = $1`, chID)
	_, _ = r.pool.Exec(ctx, `DELETE FROM schedule WHERE kind <> 'tabs'`)
	_, _ = r.pool.Exec(ctx, `UPDATE schedule SET due_at = now() - interval '1 minute'`)
	// fakeCV2 is already known; the tab check must queue the others at P0.
	_, _ = r.pool.Exec(ctx, `INSERT INTO videos (id, channel_id, kind, title) VALUES ('fakeCV2', $1, 'video', 'recipe of the day')`, chID)
	w := &worker.Worker{Pool: r.pool, Owner: "t", Handlers: map[string]worker.Handler{queue.KindTabs: r.svc.Handlers()[queue.KindTabs]},
		Concurrency: 1, Idle: 10 * time.Millisecond, Log: quiet}
	wctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	_ = w.Run(wctx)
	if n := r.count(t, `SELECT count(*) FROM schedule WHERE kind = 'video' AND priority = 0`); n != 2 {
		t.Errorf("%d new uploads queued at P0; want fakeCV1 and the Short", n)
	}
	if n := r.count(t, `SELECT count(*) FROM schedule WHERE kind = 'video' AND entity_id = 'fakeCV2'`); n != 0 {
		t.Error("a known video must not be queued again by the tab check")
	}
}

// New-upload detection is never slowed: a tier C channel's tab check comes
// back in a week (policy.TabCheck) even under a stretch of 4.
func TestTabCheckIsNeverStretched(t *testing.T) {
	c := fakeChannel()
	r := newRig(t, []fakeyt.FakeChannel{c})
	r.svc.Stretch = func() float64 { return 4 }
	ctx := context.Background()
	if err := registry.List(ctx, r.pool, nil, chID, registry.Input{Input: chID, Tier: policy.C}); err != nil {
		t.Fatal(err)
	}
	_, _ = r.pool.Exec(ctx, `UPDATE channels SET backfill_done_at = now() WHERE id = $1`, chID)
	_, _ = r.pool.Exec(ctx, `DELETE FROM schedule WHERE kind <> 'tabs'`)
	_, _ = r.pool.Exec(ctx, `UPDATE schedule SET due_at = now() - interval '1 minute'`)
	w := &worker.Worker{Pool: r.pool, Owner: "t", Handlers: map[string]worker.Handler{queue.KindTabs: r.svc.Handlers()[queue.KindTabs]},
		Concurrency: 1, Idle: 10 * time.Millisecond, Log: quiet}
	wctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	_ = w.Run(wctx)
	var days float64
	if err := r.pool.QueryRow(ctx, `SELECT EXTRACT(EPOCH FROM due_at - now()) / 86400 FROM schedule WHERE kind = 'tabs'`).Scan(&days); err != nil {
		t.Fatal(err)
	}
	if days < 6.9 || days > 7.1 {
		t.Errorf("the next tab check is in %.1f days; want 7, unstretched", days)
	}
}

func TestPostsAndPlaylists(t *testing.T) {
	c := fakeChannel()
	c.Posts = []fakeyt.FakePost{
		{ID: "UgkxFAKEPOST1", Text: "منشور عن بغداد", Ago: "1 day ago", Likes: "1.2K", CommentsTxt: "2",
			Comments: []fakeyt.FakeComment{{ID: "fakePC1", Text: "first", Author: "UCfakePOSTAUTHOR00000001", Ago: "5 hours ago", Likes: "1"},
				{ID: "fakePC2", Text: "second", Author: "UCfakePOSTAUTHOR00000002", Ago: "6 hours ago", Likes: "0"}}},
		{ID: "UgkxFAKEPOST2", Text: "unrelated post", Ago: "3 days ago", Likes: "4", CommentsTxt: "0"},
	}
	c.Playlists = []fakeyt.FakePlaylist{{ID: "PLfakeLIST01", Title: "تقارير بغداد", VideoIDs: []string{"fakeCV1", "fakeCV2"}}}
	r := newRig(t, []fakeyt.FakeChannel{c})
	ctx := context.Background()
	if err := registry.List(ctx, r.pool, nil, chID, registry.Input{Input: chID, Tier: policy.B}); err != nil {
		t.Fatal(err)
	}
	_, _ = r.pool.Exec(ctx, `DELETE FROM schedule WHERE kind NOT IN ('posts', 'playlists')`)
	eng := &comments.Engine{Pool: r.pool, Client: r.svc.Fetch.Client, Sup: r.sup, Log: quiet}
	h := r.svc.Handlers()
	for k, v := range eng.Handlers() {
		h[k] = v
	}
	w := &worker.Worker{Pool: r.pool, Owner: "t", Handlers: h, Concurrency: 2, Idle: 10 * time.Millisecond, Log: quiet}
	wctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	_ = w.Run(wctx)

	if n := r.count(t, `SELECT count(*) FROM posts WHERE channel_id = $1`, chID); n != 2 {
		t.Fatalf("posts stored: %d", n)
	}
	if n := r.count(t, `SELECT count(*) FROM posts WHERE id = 'UgkxFAKEPOST1' AND relevant AND likes_min = 1200 AND comments_min = 2
		AND detail_params IS NOT NULL AND comments_read_at IS NOT NULL`); n != 1 {
		t.Error("the Baghdad post should be relevant, with numbers, and its comments read")
	}
	if n := r.count(t, `SELECT count(*) FROM comments WHERE parent_kind = 'post' AND parent_id = 'UgkxFAKEPOST1'`); n != 2 {
		t.Errorf("post comments stored: %d", n)
	}
	if n := r.count(t, `SELECT count(*) FROM post_snapshots`); n != 2 {
		t.Error("each post gets a snapshot")
	}
	if n := r.count(t, `SELECT count(*) FROM playlists WHERE id = 'PLfakeLIST01' AND video_count = 2 AND relevant`); n != 1 {
		t.Error("the playlist should be stored with its count")
	}
	if n := r.count(t, `SELECT count(*) FROM playlist_items WHERE playlist_id = 'PLfakeLIST01' AND removed_at IS NULL`); n != 2 {
		t.Error("the playlist's videos should be stored")
	}
	// A video leaves the playlist: marked removed on the next complete read.
	c.Playlists[0].VideoIDs = []string{"fakeCV1"}
	r.yt.ServeChannels([]fakeyt.FakeChannel{c}, 2, 2)
	if _, err := h[queue.KindPlaylists](ctx, queue.Job{Kind: queue.KindPlaylists, EntityID: chID}); err != nil {
		t.Fatal(err)
	}
	if n := r.count(t, `SELECT count(*) FROM playlist_items WHERE video_id = 'fakeCV2' AND removed_at IS NOT NULL`); n != 1 {
		t.Error("a video that left the playlist is marked removed")
	}
}

func endpointCount(yt *fakeyt.Server, endpoint string) int {
	n := 0
	for _, r := range yt.Requests() {
		if r.Endpoint == endpoint {
			n++
		}
	}
	return n
}

// While the feed service is down, a channel's new uploads come from its
// tabs: new ones are queued at P0, known ones are left alone, and the
// channel page is read only once a day for the tab parameters.
func TestRecentUploadsStandInForTheFeed(t *testing.T) {
	r := newRig(t, []fakeyt.FakeChannel{fakeChannel()})
	ctx := context.Background()
	if err := registry.List(ctx, r.pool, nil, chID, registry.Input{Input: chID, Tier: policy.A}); err != nil {
		t.Fatal(err)
	}
	_, _ = r.pool.Exec(ctx, `DELETE FROM schedule`)
	n, err := r.svc.RecentUploads(ctx, chID)
	if err != nil {
		t.Fatal(err)
	}
	// fakeCV1 is 2 hours old; Shorts show no date, so the Short counts too.
	if n != 2 || r.count(t, `SELECT count(*) FROM schedule WHERE kind = 'video' AND priority = 0`) != 2 {
		t.Errorf("%d new uploads; want the recent ones (fakeCV1, the Short)", n)
	}
	if r.count(t, `SELECT count(*) FROM videos WHERE id = 'fakeCV2'`) != 0 {
		t.Error("an upload 3 days old is outside the 48-hour window")
	}
	if endpointCount(r.yt, "player") != 0 {
		t.Error("reading the tabs must not ask the player")
	}
	if r.count(t, `SELECT count(*) FROM videos WHERE id = 'fakeCV3' AND kind = 'short' AND source = 'tab'`) != 1 {
		t.Error("an upload from the Shorts tab is stored as a Short, with source 'tab'")
	}
	if r.count(t, `SELECT count(*) FROM videos WHERE id = 'fakeCVold'`) != 0 {
		t.Error("only recent uploads are looked at")
	}
	pages := endpointCount(r.yt, "browse")
	if n, err := r.svc.RecentUploads(ctx, chID); err != nil || n != 0 {
		t.Fatalf("second read: %d %v", n, err)
	}
	if extra := endpointCount(r.yt, "browse") - pages; extra > 3 {
		t.Errorf("second read sent %d requests; the channel page comes from the cache, so at most one per tab", extra)
	}
}

// The player is asked on a video's first check and not on later ones.
func TestPlayerOnlyOnFirstCheck(t *testing.T) {
	r := newRig(t, []fakeyt.FakeChannel{fakeChannel()})
	ctx := context.Background()
	if err := registry.List(ctx, r.pool, nil, chID, registry.Input{Input: chID, Tier: policy.A}); err != nil {
		t.Fatal(err)
	}
	_, _ = r.pool.Exec(ctx, `DELETE FROM schedule`)
	_, _ = r.pool.Exec(ctx, `INSERT INTO videos (id, channel_id, kind, title) VALUES ('fakeCV1', $1, 'video', 'new')`, chID)
	check := func() {
		t.Helper()
		if _, err := r.svc.Handlers()[queue.KindVideo](ctx, queue.Job{Kind: queue.KindVideo, EntityID: "fakeCV1", ChannelID: chID}); err != nil {
			t.Fatal(err)
		}
	}
	check()
	if endpointCount(r.yt, "player") != 1 {
		t.Fatalf("first check: %d player requests, want 1", endpointCount(r.yt, "player"))
	}
	if r.count(t, `SELECT count(*) FROM videos WHERE id = 'fakeCV1' AND published_precision_s = 0 AND NOT player_unavailable`) != 1 {
		t.Error("the first check takes the exact publish time from the player")
	}
	check()
	if endpointCount(r.yt, "player") != 1 {
		t.Errorf("a later check must not ask the player (%d requests)", endpointCount(r.yt, "player"))
	}
	if r.count(t, `SELECT count(*) FROM videos WHERE id = 'fakeCV1' AND NOT player_unavailable AND category IS NOT NULL`) != 1 {
		t.Error("a check without the player keeps what the player reported before")
	}
	if r.count(t, `SELECT count(*) FROM video_snapshots WHERE video_id = 'fakeCV1'`) != 2 {
		t.Error("each check still takes a snapshot of the numbers")
	}
}

// hotRig is a rig whose channel a client watches, with a clock to move.
func hotRig(t *testing.T, c fakeyt.FakeChannel) (*rig, *time.Time, func(kind string) time.Time) {
	t.Helper()
	r := newRig(t, []fakeyt.FakeChannel{c})
	ctx := context.Background()
	if err := registry.List(ctx, r.pool, nil, chID, registry.Input{Input: chID, Tier: policy.B}); err != nil {
		t.Fatal(err)
	}
	if res, err := registry.Hot(ctx, r.pool, chID, 1); err != nil || res != registry.HotSet {
		t.Fatalf("%q (%v)", res, err)
	}
	clock := time.Now()
	r.svc.Now = func() time.Time { return clock }
	return r, &clock, func(kind string) time.Time {
		t.Helper()
		next, err := r.svc.Handlers()[kind](ctx, queue.Job{Kind: kind, EntityID: chID, ChannelID: chID,
			Priority: r.count(t, `SELECT priority FROM schedule WHERE kind = $1 AND entity_id = $2`, kind, chID)})
		if err != nil {
			t.Fatal(err)
		}
		return next
	}
}

// A hot channel's tabs are read every hour: in full once a day, their first
// pages in between, and not again when the feed's stand-in just read them.
func TestHotChannelsTabsAreReadHourly(t *testing.T) {
	c := fakeChannel()
	r, clock, run := hotRig(t, c)
	requests := func(kind string, wantNext time.Duration) int {
		t.Helper()
		before := len(r.yt.Requests())
		if d := run(kind).Sub(*clock); d != wantNext {
			t.Errorf("next tab check in %v, want %v", d, wantNext)
		}
		return len(r.yt.Requests()) - before
	}
	full := requests(queue.KindTabs, time.Hour)
	*clock = clock.Add(time.Hour)
	c.Videos = append([]fakeyt.FakeVideo{{ID: "fakeCVnew", Title: "عاجل من بغداد", Ago: "20 minutes ago", LengthSec: 60, CommentsTxt: "0"}}, c.Videos...)
	r.yt.ServeChannels([]fakeyt.FakeChannel{c}, 2, 2)
	hourly := requests(queue.KindTabs, time.Hour)
	if hourly < 1 || hourly > 3 || hourly >= full {
		t.Errorf("%d requests in the hourly check (%d in the daily one); want one per tab, no channel page", hourly, full)
	}
	if r.count(t, `SELECT count(*) FROM schedule WHERE kind = 'video' AND entity_id = 'fakeCVnew' AND priority = 0`) != 1 {
		t.Error("the new upload is queued at P0")
	}
	// The feed is down: its stand-in read the tabs 10 minutes ago.
	*clock = clock.Add(50 * time.Minute)
	if _, err := r.svc.RecentUploads(context.Background(), chID); err != nil {
		t.Fatal(err)
	}
	*clock = clock.Add(10 * time.Minute)
	if n := requests(queue.KindTabs, 50*time.Minute); n != 0 {
		t.Errorf("%d requests just after the stand-in read the tabs; want none", n)
	}
	*clock = clock.Add(24 * time.Hour)
	if n := requests(queue.KindTabs, time.Hour); n <= hourly {
		t.Errorf("%d requests a day later; want the daily check again, more than the hourly one's %d", n, hourly)
	}
	// Released, it goes back to its own tier's interval.
	if _, err := registry.Release(context.Background(), r.pool, chID); err != nil {
		t.Fatal(err)
	}
	requests(queue.KindTabs, policy.TabCheck(policy.B))
}

// A hot channel's Posts tab is read every hour, at P0, for one request; the
// channel page only once a day. Released, it is a refresh again.
func TestHotChannelsPostsAreReadHourly(t *testing.T) {
	c := fakeChannel()
	c.Posts = []fakeyt.FakePost{{ID: "UgkxFAKEPOST1", Text: "منشور عن بغداد", Ago: "1 day ago", Likes: "4", CommentsTxt: "0"}}
	r, clock, run := hotRig(t, c)
	prio := func() int {
		return r.count(t, `SELECT priority FROM schedule WHERE kind = 'posts' AND entity_id = $1`, chID)
	}
	if d := run(queue.KindPosts).Sub(*clock); d != time.Hour || prio() != queue.P0 {
		t.Errorf("next posts check in %v at P%d; want 1 hour at P0", d, prio())
	}
	*clock = clock.Add(time.Hour)
	c.Posts = append([]fakeyt.FakePost{{ID: "UgkxFAKEPOST2", Text: "منشور جديد", Ago: "5 minutes ago", Likes: "0", CommentsTxt: "0"}}, c.Posts...)
	r.yt.ServeChannels([]fakeyt.FakeChannel{c}, 2, 2)
	before := len(r.yt.Requests())
	run(queue.KindPosts)
	if n := len(r.yt.Requests()) - before; n != 1 {
		t.Errorf("%d requests in the hourly posts check; want 1", n)
	}
	if r.count(t, `SELECT count(*) FROM schedule WHERE kind = 'post_comments' AND entity_id = 'UgkxFAKEPOST2' AND priority = 1`) != 1 {
		t.Error("the new post is stored and its comments queued at P1")
	}
	if _, err := registry.Release(context.Background(), r.pool, chID); err != nil {
		t.Fatal(err)
	}
	if d := run(queue.KindPosts).Sub(*clock); d != policy.Posts(policy.B) || prio() != queue.P2 {
		t.Errorf("released: next posts check in %v at P%d; want tier B's, at P2", d, prio())
	}
}
