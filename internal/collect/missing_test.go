package collect_test

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/collect"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/fakeyt"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/queue"
)

const dueByNow = `SELECT COALESCE(string_agg(entity_id, ' ' ORDER BY entity_id), '') FROM schedule WHERE kind = 'video' AND due_at <= now()`

// listRig is a channel whose lists hold what list and shorts add.
type listRig struct {
	*pageRig
	pageSize int
}

func newListRig(t *testing.T) *listRig {
	r := &listRig{pageRig: newPageRig(t, collect.PagesOn), pageSize: 3}
	r.ch.Videos = nil
	return r
}

// add puts videos into the channel's list, one a day from the given age in
// days on, and holds them: last read two days ago, due in a week.
func (r *listRig) add(t *testing.T, kind, prefix string, from, n int, held bool) {
	t.Helper()
	for i := range n {
		id := fmt.Sprintf("%s%03d", prefix, from+i)
		r.ch.Videos = append(r.ch.Videos, fakeyt.FakeVideo{ID: id, Title: "قديم", Short: kind == "short", LengthSec: 60, Ago: fmt.Sprintf("%d days ago", from+i)})
		if held {
			r.hold(t, kind, id, from+i)
		}
	}
}

func (r *listRig) hold(t *testing.T, kind, id string, days int) {
	t.Helper()
	r.exec(t, `INSERT INTO videos (id, channel_id, kind, title, published_at, published_precision_s, last_checked)
		VALUES ($1, $2, $3, 'old', now() - make_interval(days => $4), 0, now() - interval '2 days')`, id, chID, kind, days)
	r.exec(t, `INSERT INTO schedule (kind, entity_id, channel_id, priority, due_at, last_ok)
		VALUES ('video', $1, $2, 2, now() + interval '5 days', now() - interval '2 days')`, id, chID)
}

// remove takes videos off the channel's lists.
func (r *listRig) remove(ids ...string) {
	r.ch.Videos = slices.DeleteFunc(r.ch.Videos, func(v fakeyt.FakeVideo) bool { return slices.Contains(ids, v.ID) })
}

// look runs the job once and returns how many pages it asked for.
func (r *listRig) look(t *testing.T) int {
	t.Helper()
	r.yt.ServeChannels([]fakeyt.FakeChannel{r.ch}, r.pageSize, 2)
	return r.run(t)
}

func (r *listRig) run(t *testing.T) int {
	t.Helper()
	before := endpointCount(r.yt, "browse")
	next, err := r.svc.Handlers()[queue.KindMissing](context.Background(), queue.Job{Kind: queue.KindMissing, EntityID: chID, ChannelID: chID})
	if err != nil {
		t.Fatal(err)
	}
	if !next.IsZero() {
		t.Error("the look is done once")
	}
	return endpointCount(r.yt, "browse") - before
}

// The videos that a channel's lists no longer show get their own check at
// once, and no other: it decides by two looks an hour apart. The lists are
// read no further than the oldest held video.
func TestVideosMissingFromTheListsAreChecked(t *testing.T) {
	r := newListRig(t)
	r.add(t, "video", "fakeMVa", 10, 12, true)
	r.add(t, "video", "fakeMVb", 100, 30, false) // from before the channel was followed
	r.add(t, "short", "fakeMSa", 10, 6, true)
	r.add(t, "short", "fakeMSb", 100, 30, false)
	r.remove("fakeMVa012", "fakeMVa013", "fakeMSa014")
	// The channel page, its About panel, 4 of 14 pages of videos (the third
	// ends with the oldest held one, 21 days old) and 2 of 12 of Shorts.
	if n := r.look(t); n != 2+4+2 {
		t.Errorf("%d requests; want 8", n)
	}
	r.want(t, "checked now", dueByNow, "fakeMSa014 fakeMVa012 fakeMVa013")
	r.wantMetric(t, `yt_channel_lists_videos_total{result="missing"} 3`)
	r.wantMetric(t, `yt_channel_lists_videos_total{result="there"} 15`)
	const gone = `SELECT COALESCE(string_agg(id, ' ' ORDER BY id), '') FROM videos WHERE removed_at IS NOT NULL`
	r.want(t, "the lists decide nothing", gone, "")
	for r.next(t) != "" {
	}
	r.want(t, "after one look each", gone, "")
	r.exec(t, `UPDATE schedule SET due_at = due_at - interval '61 minutes'`)
	for r.next(t) != "" {
	}
	r.want(t, "after two", gone, "fakeMSa014 fakeMVa012 fakeMVa013")
	if r.look(t); r.text(t, dueByNow) != "" {
		t.Errorf("asked again: %s", r.text(t, dueByNow))
	}
}

// A channel often removes its oldest videos. Then nothing held marks the
// place in the list: the dates do, and among Shorts, which have none, a few
// pages without a held one.
func TestTheOldestVideosAreMissing(t *testing.T) {
	r := newListRig(t)
	r.add(t, "video", "fakeMVa", 10, 9, true)
	r.add(t, "video", "fakeMVb", 100, 60, false)
	r.add(t, "short", "fakeMSa", 10, 9, true)
	r.add(t, "short", "fakeMSb", 100, 60, false)
	r.remove("fakeMVa016", "fakeMVa017", "fakeMVa018", "fakeMSa016", "fakeMSa017", "fakeMSa018")
	// 2 pages with held ones and 1 with older dates; 2 and 3 without any.
	if n := r.look(t); n != 2+3+5 {
		t.Errorf("%d requests; want 10", n)
	}
	r.want(t, "checked now", dueByNow, "fakeMSa016 fakeMSa017 fakeMSa018 fakeMVa016 fakeMVa017 fakeMVa018")

	// All of them: the channel page then has no such tab.
	r = newListRig(t)
	r.add(t, "video", "fakeMVa", 10, 3, true)
	r.hold(t, "short", "fakeMSa001", 1)
	r.hold(t, "live", "fakeMLa001", 1)
	r.ch.NoTabs = []string{"shorts"}
	if n := r.look(t); n != 2+1 {
		t.Errorf("%d requests; want 3: there is no list of Shorts or streams", n)
	}
	r.want(t, "checked now", dueByNow, "fakeMLa001 fakeMSa001")
}

// A video that a search found years after its upload stands far down the list,
// behind many that aren't held: the dates tell to read on.
func TestAFarOlderHeldVideoIsReached(t *testing.T) {
	r := newListRig(t)
	r.add(t, "video", "fakeMVa", 10, 1, true)
	r.add(t, "video", "fakeMVb", 20, 30, false)
	r.add(t, "video", "fakeMVc", 300, 1, true)
	r.add(t, "video", "fakeMVd", 310, 30, false)
	if n := r.look(t); n != 2+11 {
		t.Errorf("%d requests; want 13", n)
	}
	r.want(t, "checked now", dueByNow, "")
	r.wantMetric(t, `yt_channel_lists_videos_total{result="there"} 2`)
}

// What the lists don't show is no removal when they were not read that far.
func TestVideosOlderThanThePagesReadAreLeftAlone(t *testing.T) {
	r := newListRig(t)
	r.pageSize = 1
	r.add(t, "video", "fakeMVa", 10, 210, false)
	r.hold(t, "video", "fakeMVa010", 10)
	r.hold(t, "video", "fakeMVx011", 11) // not in the list
	r.hold(t, "video", "fakeMVx500", 500)
	if n := r.look(t); n != 2+200 {
		t.Errorf("%d requests; want 202: 200 pages of a list at most", n)
	}
	r.want(t, "checked now", dueByNow, "fakeMVx011")
	r.wantMetric(t, `yt_channel_lists_videos_total{result="not_reached"} 1`)

	// A page that holds nothing is no end of the list.
	r = newListRig(t)
	r.add(t, "video", "fakeMVa", 10, 9, true)
	r.yt.ServeChannels([]fakeyt.FakeChannel{r.ch}, 3, 2)
	r.yt.Handle("browse", func(body map[string]any) (int, any) {
		switch params, _ := body["params"].(string); {
		case body["continuation"] != nil:
			return 200, fakeyt.M{}
		case params == "TAB_videos":
			return 200, fakeyt.Tab(r.ch, false, 0, 3)
		}
		return 200, fakeyt.ChannelBrowse(r.ch)
	})
	r.run(t)
	r.want(t, "checked now", dueByNow, "")
	r.wantMetric(t, `yt_channel_lists_videos_total{result="not_reached"} 6`)

	// A page without tabs says nothing: the queue tries again.
	r.ch.NoTabs = []string{"videos", "shorts", "posts", "playlists"}
	r.yt.ServeChannels([]fakeyt.FakeChannel{r.ch}, 3, 2)
	if _, err := r.svc.Handlers()[queue.KindMissing](context.Background(), queue.Job{Kind: queue.KindMissing, EntityID: chID}); err == nil {
		t.Error("a channel page without tabs was taken as a channel without videos")
	}
	r.want(t, "checked now", dueByNow, "")
}

// Only held videos with checks of their own count: a stream that has not
// begun, one never read and one removed before are left out, and so are a
// mention channel's videos that aren't about Iraq. One that is in another
// list than its kind says is there. One read within the hour isn't read
// again.
func TestWhichVideosAreLookedFor(t *testing.T) {
	r := newListRig(t)
	r.add(t, "video", "fakeMVa", 10, 3, true)
	for i, id := range []string{"fakeMVupcoming", "fakeMVunread", "fakeMVremoved", "fakeMVnodate", "fakeMVrecent", "fakeMVgone"} {
		r.hold(t, "video", id, 11+i%2)
	}
	r.exec(t, `UPDATE videos SET live_status = 'upcoming' WHERE id = 'fakeMVupcoming'`)
	r.exec(t, `UPDATE videos SET last_checked = NULL WHERE id = 'fakeMVunread'`)
	r.exec(t, `UPDATE videos SET removed_at = now() WHERE id = 'fakeMVremoved'`)
	r.exec(t, `UPDATE videos SET published_at = NULL WHERE id = 'fakeMVnodate'`)
	r.exec(t, `UPDATE videos SET last_checked = now() - interval '30 minutes' WHERE id = 'fakeMVrecent'`)
	r.exec(t, `UPDATE videos SET kind = 'live' WHERE id = 'fakeMVa011'`)
	r.look(t)
	r.want(t, "checked now", dueByNow, "fakeMVgone")
	r.wantMetric(t, `yt_channel_lists_videos_total{result="missing"} 2`)

	r.exec(t, `UPDATE schedule SET due_at = now() + interval '5 days'`)
	r.exec(t, `UPDATE channels SET kind = 'mention'`)
	r.look(t)
	r.want(t, "a mention channel's, not about Iraq", dueByNow, "")
	r.exec(t, `UPDATE videos SET relevant = true WHERE id = 'fakeMVgone'`)
	r.look(t)
	r.want(t, "a mention channel's, about Iraq", dueByNow, "fakeMVgone")

	r.exec(t, `UPDATE channels SET status = 'removed'`)
	if n := r.look(t); n != 0 {
		t.Errorf("%d requests for a channel no longer followed", n)
	}
}

// The checks of more than 1,000 missing videos are spread over hours.
func TestManyMissingVideosAreSpread(t *testing.T) {
	r := newListRig(t)
	r.add(t, "video", "fakeMVa", 1, 1, true)
	r.exec(t, `INSERT INTO videos (id, channel_id, kind, title, published_at, published_precision_s, last_checked)
		SELECT 'fakeMVn' || lpad(g::text, 4, '0'), $1, 'video', 'old', now() - interval '10 days' - make_interval(mins => g), 0, now() - interval '2 days' FROM generate_series(1, 2100) g`, chID)
	r.look(t)
	r.want(t, "by hour", `SELECT string_agg(h || ': ' || n || ' from ' || first, ', ' ORDER BY h) FROM
		(SELECT round(EXTRACT(EPOCH FROM due_at - now()) / 3600) AS h, count(*) AS n, min(entity_id) AS first FROM schedule
			WHERE kind = 'video' AND due_at < now() + interval '4 days' GROUP BY 1) x`,
		"0: 1000 from fakeMVn0001, 1: 1000 from fakeMVn1001, 2: 100 from fakeMVn2001")
}

// A look starts when a channel's own number of videos falls by 10 or more
// between two checks, uploads in between counted. A shortened number says
// nothing.
func TestAFallOfTheNumberOfVideosStartsALook(t *testing.T) {
	r := newListRig(t)
	const looks = `SELECT count(*)::text FROM schedule WHERE kind = 'missing' AND entity_id = channel_id AND channel_id = $1 AND priority = 1`
	check := func(shown, wantLooks string) {
		t.Helper()
		r.exec(t, `DELETE FROM schedule WHERE kind = 'missing'`)
		r.ch.VideosTxt = shown
		r.yt.ServeChannels([]fakeyt.FakeChannel{r.ch}, 2, 2)
		if _, err := r.svc.Handlers()[queue.KindChannel](context.Background(), queue.Job{Kind: queue.KindChannel, EntityID: chID, ChannelID: chID}); err != nil {
			t.Fatal(err)
		}
		if n := r.text(t, looks, chID); n != wantLooks {
			t.Errorf("after %s: %s looks planned, want %s", shown, n, wantLooks)
		}
	}
	check("1,325 videos", "0") // the first number with its text
	r.want(t, "stored with its text", `SELECT (SELECT videos_min || ' ' || videos_text FROM channels WHERE videos_text IS NOT NULL) || '; ' ||
		(SELECT videos_min || ' ' || videos_text FROM channel_snapshots)`, "1325 1,325 videos; 1325 1,325 videos")
	check("1.3K videos", "0")
	check("1,300 videos", "0")
	check("1,291 videos", "0")
	check("1,281 videos", "1")
	check("1.2K videos", "0")
	check("1,190 videos", "1") // at least 1,200 before
	r.wantMetric(t, `yt_channel_videos_fell_total 2`)

	// 6 uploads since the last check hide the removal of as many. One before
	// it, one not begun, one gone again and another channel's don't count.
	upload := func(id, channel, at, more string) {
		t.Helper()
		r.exec(t, `INSERT INTO videos (id, channel_id, kind, published_at, live_status, removed_at) VALUES ($1, $2, 'video', `+at+`, `+more+`)`, id, channel)
	}
	r.exec(t, `INSERT INTO channels (id, tier, kind, status) VALUES ('UCfakeOTHER000000000001', 'A', 'core', 'listed')`)
	uploads := func(n int) {
		t.Helper()
		r.exec(t, `DELETE FROM videos`)
		r.exec(t, `UPDATE channels SET last_checked = now() - interval '1 day'`)
		for i := range n {
			upload(fmt.Sprintf("fakeMU%d", i), chID, `now() - interval '1 hour'`, `NULL, NULL`)
		}
		upload("fakeMUold", chID, `now() - interval '25 hours'`, `NULL, NULL`)
		upload("fakeMUsoon", chID, `now() + interval '1 hour'`, `'upcoming', NULL`)
		upload("fakeMUgone", chID, `now() - interval '1 hour'`, `NULL, now()`)
		upload("fakeMUother", "UCfakeOTHER000000000001", `now() - interval '1 hour'`, `NULL, NULL`)
	}
	uploads(5)
	check("1,186 videos", "0") // 9 removed
	uploads(6)
	check("1,182 videos", "1") // 10 removed
	uploads(12)
	check("1,182 videos", "0") // as many as before: it may only lag behind
	r.wantMetric(t, `yt_channel_videos_fell_total 3`)
	if strings.Contains(r.metrics(t), "yt_api_") {
		t.Error("the official API has no part in it")
	}
}
