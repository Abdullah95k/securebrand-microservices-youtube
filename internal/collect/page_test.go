package collect_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/collect"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/comments"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/fakeyt"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/metrics"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/policy"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/provenance"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/queue"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/registry"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/worker"
)

const pageVid = "fakePGv1"

// pageRig is one video of a tier A channel, with its two jobs: its own
// readings and its comment checks.
type pageRig struct {
	*rig
	eng *comments.Engine
	reg *metrics.Registry
	ch  fakeyt.FakeChannel
}

func newPageRig(t *testing.T, mode collect.PageNumbers) *pageRig {
	t.Helper()
	c := fakeyt.FakeChannel{ID: chID, Handle: "@fakepages", Title: "قناة تجريبية", Videos: []fakeyt.FakeVideo{{
		ID: pageVid, Title: "أخبار بغداد اليوم", Views: 1200, Likes: 40, LengthSec: 300, CommentsTxt: "2",
		Comments: []fakeyt.FakeComment{
			{ID: "fakePGc1", Text: "one", Author: "UCfakePAGEAUTHOR00000001", Ago: "10 minutes ago", Likes: "1"},
			{ID: "fakePGc2", Text: "two", Author: "UCfakePAGEAUTHOR00000002", Ago: "20 minutes ago", Likes: "1"},
		}}}}
	r := &pageRig{rig: newRig(t, []fakeyt.FakeChannel{c}), reg: metrics.New(), ch: c}
	r.svc.Pages, r.svc.Metrics = mode, r.reg
	r.eng = &comments.Engine{Pool: r.pool, Client: r.svc.Fetch.Client, Sup: r.sup, Log: quiet, Videos: r.svc}
	if err := registry.List(context.Background(), r.pool, nil, chID, registry.Input{Input: chID, Tier: policy.A}); err != nil {
		t.Fatal(err)
	}
	r.exec(t, `DELETE FROM schedule`)
	return r
}

func (r *pageRig) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := r.pool.Exec(context.Background(), sql, args...); err != nil {
		t.Fatal(err)
	}
}

func (r *pageRig) text(t *testing.T, sql string, args ...any) string {
	t.Helper()
	var s string
	if err := r.pool.QueryRow(context.Background(), sql, args...).Scan(&s); err != nil {
		t.Fatal(err)
	}
	return s
}

// show changes what YouTube shows of the video.
func (r *pageRig) show(change func(v *fakeyt.FakeVideo)) {
	change(&r.ch.Videos[0])
	r.yt.ServeChannels([]fakeyt.FakeChannel{r.ch}, 2, 2)
}

// published adds the video, of that age, with its job for a first reading.
func (r *pageRig) published(t *testing.T, age time.Duration) {
	t.Helper()
	at := time.Now().Add(-age)
	r.show(func(v *fakeyt.FakeVideo) { v.PublishDate = at.UTC().Format(time.RFC3339) })
	r.exec(t, `INSERT INTO videos (id, channel_id, kind, title, published_at, published_precision_s, first_seen) VALUES ($1, $2, 'video', 'new', $3, 0, $3)`,
		pageVid, chID, at)
	if err := queue.Put(context.Background(), r.pool, queue.KindVideo, pageVid, chID, queue.P1, time.Now()); err != nil {
		t.Fatal(err)
	}
}

// pass lets time go by: everything stored happened that much earlier.
func (r *pageRig) pass(t *testing.T, d time.Duration) {
	t.Helper()
	s := d.Seconds()
	r.exec(t, `UPDATE schedule SET due_at = due_at - make_interval(secs => $1), last_ok = last_ok - make_interval(secs => $1)`, s)
	r.exec(t, `UPDATE videos SET last_checked = last_checked - make_interval(secs => $1), first_seen = first_seen - make_interval(secs => $1),
		published_at = published_at - make_interval(secs => $1)`, s)
	r.exec(t, `UPDATE video_snapshots SET taken_at = taken_at - make_interval(secs => $1)`, s)
}

func (r *pageRig) handler(kind string) worker.Handler {
	if h := r.svc.Handlers()[kind]; h != nil {
		return h
	}
	return r.eng.Handlers()[kind]
}

// next takes the job the queue gives first, runs it as the worker does and
// returns its kind; "" when none is due.
func (r *pageRig) next(t *testing.T) string {
	t.Helper()
	ctx := context.Background()
	js, err := queue.LeasePerChannel(ctx, r.pool, "test", []string{queue.KindVideo, queue.KindComments}, 1, 3, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if len(js) == 0 {
		return ""
	}
	due, err := r.handler(js[0].Kind)(ctx, js[0])
	if err != nil {
		t.Fatalf("%s: %v", js[0].Kind, err)
	}
	if err := queue.Done(ctx, r.pool, js[0], due); err != nil {
		t.Fatal(err)
	}
	return js[0].Kind
}

// check runs one kind's job now, whatever its due time.
func (r *pageRig) check(t *testing.T, kind string) {
	t.Helper()
	ctx, _ := provenance.With(context.Background(), provenance.Job{ID: kind + "/" + pageVid + "/1", Kind: kind})
	j := queue.Job{Kind: kind, EntityID: pageVid, ChannelID: chID, Priority: r.count(t, `SELECT COALESCE(max(priority), 2) FROM schedule WHERE kind = $1`, kind)}
	due, err := r.handler(kind)(ctx, j)
	if err != nil {
		t.Fatalf("%s: %v", kind, err)
	}
	if err := queue.Done(ctx, r.pool, j, due); err != nil {
		t.Fatal(err)
	}
}

func (r *pageRig) metrics(t *testing.T) string {
	t.Helper()
	var b strings.Builder
	if _, err := r.reg.WriteTo(&b); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(b.String(), chID) || strings.Contains(b.String(), pageVid) {
		t.Error("the metrics must not name a channel or a video")
	}
	return b.String()
}

func (r *pageRig) wantMetric(t *testing.T, line string) {
	t.Helper()
	if m := r.metrics(t); !strings.Contains(m, line+"\n") {
		t.Errorf("no %s in the metrics:\n%s", line, m)
	}
}

// stored is all that a reading of the video leaves, its time aside.
func (r *pageRig) stored(t *testing.T) string {
	t.Helper()
	return r.text(t, `SELECT (to_jsonb(v) - 'last_checked' - 'comments_complete_pct' - 'comments_partial')::text || ' ' ||
		(SELECT (to_jsonb(s) - 'taken_at')::text FROM video_snapshots s WHERE s.video_id = v.id ORDER BY s.taken_at DESC LIMIT 1)
		FROM videos v WHERE v.id = $1`, pageVid)
}

// refresh is when the video's own next reading is due.
func (r *pageRig) refresh(t *testing.T) string {
	t.Helper()
	return r.text(t, `SELECT to_jsonb(s)::text FROM schedule s WHERE kind = 'video'`)
}

const readings = `SELECT count(*) FROM video_snapshots`

// noComments: YouTube then shows no count, neither "0".
func noComments(v *fakeyt.FakeVideo) { v.Comments, v.CommentsTxt = nil, "" }

// aday runs the video's two jobs as they come due for d, each 2 seconds
// after it is due, and counts them. Every reading must come within its
// interval and a tenth of the one before.
func (r *pageRig) aday(t *testing.T, d, interval time.Duration) map[string]int {
	t.Helper()
	for r.next(t) != "" { // the first readings
	}
	ran := map[string]int{}
	for left := d; ; {
		var wait float64
		if err := r.pool.QueryRow(context.Background(), `SELECT EXTRACT(EPOCH FROM min(due_at) - now())::float8 + 2 FROM schedule
			WHERE kind IN ('video', 'comments')`).Scan(&wait); err != nil {
			t.Fatal(err)
		}
		step := time.Duration(wait * float64(time.Second))
		if left -= step; left < 0 {
			break
		}
		r.pass(t, step)
		for k := r.next(t); k != ""; k = r.next(t) {
			ran[k]++
		}
	}
	if gap := r.count(t, `SELECT max(EXTRACT(EPOCH FROM taken_at - before))::int FROM (
		SELECT taken_at, lag(taken_at) OVER (ORDER BY taken_at) AS before FROM video_snapshots) s`); float64(gap) > interval.Seconds()*1.1+10 {
		t.Errorf("%d seconds between two readings; its interval is %s", gap, interval)
	}
	return ran
}

// With PagesOn, a video whose comments are checked as often as its numbers
// needs no readings of its own; a new one, read every half hour, needs half.
// The numbers stay as fresh as they were.
func TestCommentPagesReplaceTheVideosOwnReadings(t *testing.T) {
	for _, c := range []struct {
		name          string
		age, run      time.Duration
		interval      time.Duration
		off, on       int // the video's own readings
		commentChecks int
		show          func(v *fakeyt.FakeVideo)
	}{
		{"five days old", 5 * 24 * time.Hour, 25 * time.Hour, 6 * time.Hour, 4, 0, 4, nil},
		{"new", 2 * time.Hour, 10*time.Hour + 20*time.Minute, 30 * time.Minute, 20, 10, 10, nil},
		{"without comments", 5 * 24 * time.Hour, 25 * time.Hour, 6 * time.Hour, 4, 0, 4, noComments},
	} {
		t.Run(c.name, func(t *testing.T) {
			for mode, want := range map[collect.PageNumbers]int{collect.PagesOff: c.off, collect.PagesCompare: c.off, collect.PagesOn: c.on} {
				t.Run(string(mode), func(t *testing.T) {
					t.Parallel()
					r := newPageRig(t, mode)
					if c.show != nil {
						r.show(c.show)
					}
					r.published(t, c.age)
					ran := r.aday(t, c.run, c.interval)
					if ran["video"] != want || ran["comments"] != c.commentChecks {
						t.Errorf("%v; want %d readings of its own and %d comment checks", ran, want, c.commentChecks)
					}
				})
			}
		})
	}
}

// A refresh that has just run comes back right behind a comment check that
// is due at most a tenth of its interval later (a comment check takes
// seconds, so the next one is due seconds after the refresh).
func TestARefreshComesBackBehindTheCommentCheck(t *testing.T) {
	const six = 6 * time.Hour
	for name, c := range map[string]struct {
		mode      collect.PageNumbers
		prio      int
		due, want time.Duration
	}{
		"seconds later":            {collect.PagesOn, queue.P2, six + 6*time.Second, six + 7*time.Second},
		"half an hour later":       {collect.PagesOn, queue.P2, six + 30*time.Minute, six + 30*time.Minute + time.Second},
		"40 minutes later":         {collect.PagesOn, queue.P2, six + 40*time.Minute, six},
		"before it":                {collect.PagesOn, queue.P2, six - time.Minute, six},
		"a first scan, backlog":    {collect.PagesOn, queue.P3, six + 6*time.Second, six},
		"compare mode never waits": {collect.PagesCompare, queue.P2, six + 6*time.Second, six},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newPageRig(t, c.mode)
			r.published(t, 5*24*time.Hour)
			r.check(t, queue.KindVideo)
			clock := time.Now().Truncate(time.Second)
			r.svc.Now = func() time.Time { return clock }
			r.exec(t, `UPDATE schedule SET priority = $1, due_at = $2 WHERE kind = 'comments'`, c.prio, clock.Add(c.due))
			next, err := r.handler(queue.KindVideo)(context.Background(), queue.Job{Kind: queue.KindVideo, EntityID: pageVid, ChannelID: chID, Priority: queue.P2})
			if err != nil {
				t.Fatal(err)
			}
			if got := next.Sub(clock); got != c.want {
				t.Errorf("the refresh comes back in %s, want %s", got, c.want)
			}
		})
	}
}

// What a comment check stores of the video is what its own refresh stores
// from the same page, and the refresh moves on by its interval.
func TestCommentPageIsStoredLikeARefresh(t *testing.T) {
	for typ, setup := range map[string]struct {
		show func(v *fakeyt.FakeVideo)
		sql  string
	}{
		"video":    {nil, ""},
		"short":    {nil, `UPDATE videos SET kind = 'short'`},
		"was_live": {nil, `UPDATE videos SET kind = 'live', live_status = 'was_live'`},
		"comments_off": {func(v *fakeyt.FakeVideo) { v.CommentsOff = true },
			`UPDATE videos SET comments_disabled = true`},
		"video without comments": {nil, ""},
	} {
		t.Run(typ, func(t *testing.T) {
			t.Parallel()
			r := newPageRig(t, collect.PagesOn)
			result := "taken"
			if typ == "video without comments" {
				typ, result = "video", "no_count_either"
				r.show(noComments)
			}
			r.published(t, 5*24*time.Hour)
			r.check(t, queue.KindVideo)
			if setup.sql != "" {
				r.exec(t, setup.sql)
			}
			r.pass(t, 5*time.Hour)
			r.show(func(v *fakeyt.FakeVideo) {
				v.Views, v.Likes, v.Title = 2345, 67, "بغداد: عنوان جديد"
				if setup.show != nil {
					setup.show(v)
				}
			})
			r.check(t, queue.KindComments)
			r.wantMetric(t, fmt.Sprintf(`yt_comment_page_numbers_total{result=%q,type=%q} 1`, result, typ))
			if n := r.count(t, readings); n != 2 {
				t.Fatalf("%d readings; want the first one and the comment check's", n)
			}
			byPage := r.stored(t)
			if !strings.Contains(byPage, `"views": 2345`) || !strings.Contains(byPage, `"likes_min": 67`) || !strings.Contains(byPage, "News & Politics") ||
				!strings.Contains(byPage, `"player_unavailable": false`) {
				t.Errorf("stored: %s", byPage)
			}
			// 6 hours, and at most a tenth more behind the next comment check.
			if n := r.count(t, `SELECT count(*) FROM schedule WHERE kind = 'video' AND priority = 2 AND last_ok > now() - interval '1 minute'
				AND due_at > now() + interval '359 minutes' AND due_at < now() + interval '361 minutes'`); n != 1 {
				t.Errorf("the video's own refresh: %s", r.refresh(t))
			}
			// It goes out like any other reading: the changed title and the
			// counts, from the one page read so far.
			if got := r.text(t, `SELECT string_agg(DISTINCT kind || ' ' || (provenance->>'job_kind') || ' ' || (provenance->>'operations'), ', ')
				FROM event_outbox WHERE kind IN ('video', 'video_metrics') AND payload::text LIKE '%2345%'`); got != `video comments ["next"], video_metrics comments ["next"]` {
				t.Errorf("events: %s", got)
			}
			r.check(t, queue.KindVideo)
			if own := r.stored(t); own != byPage {
				t.Errorf("its own refresh stores\n%s\nthe comment check stored\n%s", own, byPage)
			}
		})
	}
}

// A video that only its tags tie to Iraq stays relevant when it is read
// again without the player, by its own reading or by its comment check's
// page. In a channel collected only for what matches, losing the mark would
// end its readings too.
func TestTagsKeepAVideoRelevant(t *testing.T) {
	for _, kind := range []string{registry.Core, registry.Mention} {
		for _, job := range []string{queue.KindVideo, queue.KindComments} {
			t.Run(kind+" "+job, func(t *testing.T) {
				t.Parallel()
				r := newPageRig(t, collect.PagesOn)
				r.exec(t, `UPDATE channels SET kind = $1, tier = CASE $1 WHEN 'mention' THEN 'M' ELSE 'A' END`, kind)
				r.show(func(v *fakeyt.FakeVideo) { v.Title, v.Tags = "episode 12", []string{"talk", "بغداد"} })
				r.published(t, 5*24*time.Hour)
				r.check(t, queue.KindVideo)
				for i := 1; i <= 3; i++ {
					r.pass(t, 6*time.Hour)
					r.check(t, job)
					if n := r.count(t, `SELECT count(*) FROM videos WHERE relevant AND cardinality(matched_keywords) = 1`); n != 1 {
						t.Fatalf("reading %d without the player took the mark away", i)
					}
					if n := r.count(t, readings); n != i+1 {
						t.Fatalf("%d readings, want %d", n, i+1)
					}
					if n := r.count(t, `SELECT count(*) FROM schedule WHERE kind = 'video' AND due_at > now() + interval '5 hours'`); n != 1 {
						t.Fatalf("reading %d ended the video's readings", i)
					}
				}
				if n := endpointCount(r.yt, "player"); n != 1 {
					t.Errorf("%d player requests, want the first reading's only", n)
				}
			})
		}
	}
}

// Where the page can't stand for the video's own refresh, nothing is stored
// from it (never a 0 for a number it lacks) and the refresh stays as it is.
func TestCommentPageFallsBackToTheRefresh(t *testing.T) {
	for name, c := range map[string]struct {
		show         func(v *fakeyt.FakeVideo)
		sql          string
		typ, result  string
		noVideoJob   bool
		noOwnReading bool
	}{
		"live now":             {show: func(v *fakeyt.FakeVideo) { v.Watching = "12 watching now" }, typ: "live", result: "live"},
		"about to start":       {sql: `UPDATE videos SET kind = 'live', live_status = 'upcoming'`, typ: "live", result: "live"},
		"live at its reading":  {sql: `UPDATE videos SET kind = 'live', live_status = 'live'`, typ: "live", result: "live"},
		"no category yet":      {sql: `UPDATE videos SET category = NULL, first_seen = now() - interval '6 days'`, typ: "video", result: "player"},
		"a partial page":       {show: func(v *fakeyt.FakeVideo) { v.Partial = true }, typ: "video", result: "partial"},
		"no title":             {show: func(v *fakeyt.FakeVideo) { v.Title = "" }, typ: "video", result: "partial"},
		"views missing":        {show: func(v *fakeyt.FakeVideo) { v.ViewsTxt = "none" }, typ: "video", result: "views_missing"},
		"views rounded":        {show: func(v *fakeyt.FakeVideo) { v.ViewsTxt = "1.2M views" }, typ: "video", result: "views_rounded"},
		"likes missing":        {show: func(v *fakeyt.FakeVideo) { v.LikesTxt = "none" }, typ: "video", result: "likes_missing"},
		"likes rounded":        {show: func(v *fakeyt.FakeVideo) { v.LikesTxt = "1.2K" }, typ: "video", result: "likes_rounded"},
		"comments missing":     {show: func(v *fakeyt.FakeVideo) { v.CommentsTxt = "" }, typ: "video", result: "comments_missing"},
		"comments rounded":     {show: func(v *fakeyt.FakeVideo) { v.CommentsTxt = "1.2K" }, typ: "video", result: "comments_rounded"},
		"comments now off":     {show: func(v *fakeyt.FakeVideo) { v.CommentsOff = true }, typ: "comments_off", result: "comments_switched"},
		"comments on again":    {sql: `UPDATE videos SET comments_disabled = true`, typ: "comments_off", result: "comments_switched"},
		"a check-now waits":    {sql: `UPDATE schedule SET priority = 0, due_at = now() WHERE kind = 'video'`, typ: "video", result: "no_refresh"},
		"its refresh runs":     {sql: `UPDATE schedule SET lease_until = now() + interval '1 minute' WHERE kind = 'video'`, typ: "video", result: "no_refresh"},
		"its refresh is dead":  {sql: `UPDATE schedule SET dead_at = now() WHERE kind = 'video'`, typ: "video", result: "no_refresh"},
		"no more readings":     {sql: `DELETE FROM schedule WHERE kind = 'video'`, typ: "video", result: "no_refresh", noVideoJob: true},
		"never read":           {sql: `UPDATE videos SET last_checked = NULL`, typ: "video", result: "no_refresh"},
		"read a moment before": {sql: `UPDATE videos SET last_checked = now() - interval '35 minutes'`, typ: "video", result: "just_read"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newPageRig(t, collect.PagesOn)
			r.published(t, 5*24*time.Hour)
			r.check(t, queue.KindVideo)
			r.pass(t, 3*time.Hour)
			if c.sql != "" {
				r.exec(t, c.sql)
			}
			r.show(func(v *fakeyt.FakeVideo) {
				v.Views, v.Likes = 2345, 67
				if c.show != nil {
					c.show(v)
				}
			})
			before, job := r.stored(t), ""
			if !c.noVideoJob {
				job = r.refresh(t)
			}
			r.check(t, queue.KindComments)
			r.wantMetric(t, fmt.Sprintf(`yt_comment_page_numbers_total{result=%q,type=%q} 1`, c.result, c.typ))
			if after := r.stored(t); after != before || r.count(t, readings) != 1 {
				t.Errorf("stored\n%s\nbefore\n%s", after, before)
			}
			if !c.noVideoJob && r.refresh(t) != job {
				t.Errorf("the video's own refresh changed: %s\nbefore: %s", r.refresh(t), job)
			}
			if n := r.count(t, `SELECT count(*) FROM comments`); n != 2 && !r.ch.Videos[0].CommentsOff {
				t.Errorf("%d comments; the comment check goes on", n)
			}
		})
	}
}

// A video without comments shows no count, to its own refresh neither: the
// page stands for it. Not once a reading showed a count or a comment is
// stored: then the count is missing.
func TestCommentPageOfAVideoWithoutComments(t *testing.T) {
	for name, c := range map[string]struct{ sql, result string }{
		"never a count":       {"", "no_count_either"},
		"a count before":      {`UPDATE videos SET comments_min = 3`, "comments_missing"},
		"a stored comment":    {`UPDATE comments SET parent_id = '` + pageVid + `', deleted_at = NULL`, "comments_missing"},
		"a deleted comment":   {`UPDATE comments SET parent_id = '` + pageVid + `', deleted_at = now()`, "no_count_either"},
		"another's comment":   {`UPDATE comments SET deleted_at = NULL`, "no_count_either"},
		"comments were off":   {`UPDATE videos SET comments_disabled = true`, "comments_switched"},
		"read a moment ago":   {`UPDATE videos SET last_checked = now() - interval '35 minutes'`, "just_read"},
		"its refresh is dead": {`UPDATE schedule SET dead_at = now() WHERE kind = 'video'`, "no_refresh"},
	} {
		for _, mode := range []collect.PageNumbers{collect.PagesCompare, collect.PagesOn} {
			t.Run(name+" "+string(mode), func(t *testing.T) {
				t.Parallel()
				r := newPageRig(t, mode)
				r.show(noComments)
				r.published(t, 5*24*time.Hour)
				r.exec(t, `INSERT INTO comments (id, parent_kind, parent_id, channel_id, text, text_hash, first_seen, last_seen)
					VALUES ('fakePGc9', 'video', 'fakeOTHER', $1, 'x', 'x', now(), now())`, chID)
				r.check(t, queue.KindVideo)
				r.pass(t, 3*time.Hour)
				if c.sql != "" {
					r.exec(t, c.sql)
				}
				r.check(t, queue.KindComments)
				typ, want := "video", 1
				if name == "comments were off" {
					typ = "comments_off"
				}
				if c.result == "no_count_either" && mode == collect.PagesOn {
					want = 2
				}
				r.wantMetric(t, fmt.Sprintf(`yt_comment_page_numbers_total{result=%q,type=%q} 1`, c.result, typ))
				if n := r.count(t, readings); n != want {
					t.Errorf("%d readings, want %d", n, want)
				}
				if n := r.count(t, `SELECT count(*) FROM video_snapshots WHERE comments_min IS NOT NULL`); n != 0 {
					t.Error("a comment count was stored that YouTube never showed")
				}
			})
		}
	}
}

// PagesCompare only counts: how the page's numbers compare with the video's
// last reading, when that is minutes old and not its first.
func TestCommentPageCompare(t *testing.T) {
	r := newPageRig(t, collect.PagesCompare)
	r.published(t, 5*24*time.Hour)
	r.check(t, queue.KindVideo)
	r.check(t, queue.KindComments)
	if strings.Contains(r.metrics(t), "yt_comment_page_compare_total") {
		t.Error("a first reading's views come from the player: not compared")
	}
	compare := func(show func(v *fakeyt.FakeVideo), wait time.Duration) {
		t.Helper()
		r.check(t, queue.KindVideo)
		r.pass(t, wait)
		r.show(show)
		before, job, n := r.stored(t), r.refresh(t), r.count(t, readings)
		r.check(t, queue.KindComments)
		if r.stored(t) != before || r.refresh(t) != job || r.count(t, readings) != n {
			t.Error("comparing must change nothing")
		}
	}
	line := func(typ, field, gap, result string, n int) {
		t.Helper()
		r.wantMetric(t, fmt.Sprintf(`yt_comment_page_compare_total{field=%q,gap=%q,result=%q,type=%q} %d`, field, gap, result, typ, n))
	}
	compare(func(*fakeyt.FakeVideo) {}, time.Minute)
	for _, f := range []string{"views", "likes", "comments"} {
		line("video", f, "0-2m", "same", 1)
	}
	compare(func(v *fakeyt.FakeVideo) { v.Views, v.Likes, v.CommentsTxt = 1224, 46, "1.2K" }, 5*time.Minute)
	line("video", "views", "2-10m", "close", 1)   // 2% of 1,200
	line("video", "likes", "2-10m", "differs", 1) // 6 more than 40
	line("video", "comments", "2-10m", "rounded", 1)
	compare(func(v *fakeyt.FakeVideo) { v.Views, v.LikesTxt = 1100, "none" }, time.Minute)
	line("video", "views", "0-2m", "differs", 1)
	line("video", "likes", "0-2m", "missing", 1)
	before := r.metrics(t)
	compare(func(v *fakeyt.FakeVideo) { v.LikesTxt = "" }, 11*time.Minute)
	if a, b := compared(before), compared(r.metrics(t)); a != b {
		t.Errorf("a reading 11 minutes old was compared:\n%s\nbefore:\n%s", b, a)
	}
	compare(func(v *fakeyt.FakeVideo) { v.CommentsOff = true }, time.Minute)
	line("comments_off", "comments", "0-2m", "differs", 1)
	compare(func(v *fakeyt.FakeVideo) {}, time.Minute)
	line("comments_off", "comments", "0-2m", "same", 1)
	r.wantMetric(t, `yt_comment_page_numbers_total{result="just_read",type="video"} 2`)
	r.pass(t, 3*time.Hour)
	r.check(t, queue.KindComments)
	r.wantMetric(t, `yt_comment_page_numbers_total{result="usable",type="comments_off"} 1`)
}

// A channel's feed leaves readings too, of its latest videos: YouTube's feed
// numbers, which can be hours old. The page is compared with the video's
// own last reading, and not at all when only the feed's is recent. And one
// from the feed doesn't make the video's first reading a later one.
func TestCommentPageIsNotComparedWithTheFeed(t *testing.T) {
	r := newPageRig(t, collect.PagesCompare)
	r.published(t, 5*24*time.Hour)
	feed := func(ago time.Duration) {
		t.Helper()
		r.exec(t, `INSERT INTO video_snapshots (video_id, taken_at, views, likes_min) VALUES ($1, now() - make_interval(secs => $2), 300, 9)`,
			pageVid, ago.Seconds())
	}
	feed(time.Hour)
	r.check(t, queue.KindVideo)
	r.check(t, queue.KindComments)
	if c := compared(r.metrics(t)); c != "" {
		t.Errorf("a first reading was compared:\n%s", c)
	}
	r.check(t, queue.KindVideo)
	r.pass(t, time.Minute)
	feed(10 * time.Second)
	r.check(t, queue.KindComments)
	want := ""
	for _, f := range []string{"comments", "likes", "views"} {
		want += fmt.Sprintf("yt_comment_page_compare_total{field=%q,gap=\"0-2m\",result=\"same\",type=\"video\"} 1\n", f)
	}
	if c := compared(r.metrics(t)); c != strings.TrimSpace(want) {
		t.Errorf("counted\n%s\nwant\n%s", c, want)
	}
	r.pass(t, 30*time.Minute)
	feed(time.Minute)
	r.check(t, queue.KindComments)
	if c := compared(r.metrics(t)); c != strings.TrimSpace(want) {
		t.Errorf("compared with the feed's numbers:\n%s", c)
	}
}

func compared(metrics string) string {
	var out []string
	for _, l := range strings.Split(metrics, "\n") {
		if strings.HasPrefix(l, "yt_comment_page_compare_total") {
			out = append(out, l)
		}
	}
	return strings.Join(out, "\n")
}

// Off, the page is used for the comments only.
func TestCommentPageOff(t *testing.T) {
	r := newPageRig(t, collect.PagesOff)
	r.published(t, 5*24*time.Hour)
	r.check(t, queue.KindVideo)
	r.pass(t, 3*time.Hour)
	before, job := r.stored(t), r.refresh(t)
	r.show(func(v *fakeyt.FakeVideo) { v.Views = 2345 })
	r.check(t, queue.KindComments)
	if r.stored(t) != before || r.refresh(t) != job || strings.Contains(r.metrics(t), "yt_comment_page") {
		t.Error("off must do nothing")
	}
	for _, s := range []string{"off", "compare", "on"} {
		if p, err := collect.ParsePageNumbers(s); err != nil || string(p) != s {
			t.Errorf("%q: %q, %v", s, p, err)
		}
	}
	for _, s := range []string{"", "true", "On"} {
		if _, err := collect.ParsePageNumbers(s); err == nil {
			t.Errorf("%q must be refused", s)
		}
	}
}

// A failure to store the video's numbers never stops the comment check.
func TestCommentPageFailureLeavesTheCommentCheck(t *testing.T) {
	r := newPageRig(t, collect.PagesOn)
	r.published(t, 5*24*time.Hour)
	r.check(t, queue.KindVideo)
	r.pass(t, 3*time.Hour)
	closed, err := pgxpool.New(context.Background(), r.pool.Config().ConnString())
	if err != nil {
		t.Fatal(err)
	}
	closed.Close()
	broken := *r.svc.Write
	broken.Pool = closed
	r.svc.Write = &broken
	job := r.refresh(t)
	r.check(t, queue.KindComments)
	r.wantMetric(t, `yt_comment_page_numbers_total{result="error",type="video"} 1`)
	if r.count(t, `SELECT count(*) FROM comments`) != 2 || r.refresh(t) != job {
		t.Error("the comments are read, and the video's own refresh stays")
	}
}
