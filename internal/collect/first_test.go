package collect_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/collect"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/fakeyt"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/policy"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/queue"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/registry"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/ytparse"
)

// The first load of a channel's older videos: each one's comments are read
// right after it, from the page its own reading opened (runbook §38).
func TestAnOlderVideosCommentsAreReadFromItsPage(t *testing.T) {
	r := newPageRig(t, collect.PagesOn)
	r.svc.Comments = r.eng
	comment := []fakeyt.FakeComment{{ID: "fakePGc3", Text: "three", Author: "UCfakePAGEAUTHOR00000003", Ago: "9 days ago", Likes: "1"}}
	r.ch.Videos = append(r.ch.Videos,
		fakeyt.FakeVideo{ID: "fakePGv2", Title: "second", Views: 1, LengthSec: 60, CommentsTxt: "1", Comments: comment},
		fakeyt.FakeVideo{ID: "fakePGv3", Title: "none", Views: 1, LengthSec: 60},
		fakeyt.FakeVideo{ID: "fakePGv4", Title: "none", Views: 1, LengthSec: 60})
	at := time.Now().Add(-10 * 24 * time.Hour)
	for i := range r.ch.Videos {
		r.ch.Videos[i].PublishDate = at.UTC().Format(time.RFC3339)
		r.exec(t, `INSERT INTO videos (id, channel_id, kind, title, published_at, published_precision_s) VALUES ($1, $2, 'video', 'old', $3, 0)`,
			r.ch.Videos[i].ID, chID, at)
		r.exec(t, `INSERT INTO schedule (kind, entity_id, channel_id, priority, due_at) VALUES ('video', $1, $2, 3, now() - make_interval(mins => $3))`,
			r.ch.Videos[i].ID, chID, 60-i)
	}
	r.show(func(*fakeyt.FakeVideo) {})

	var ran []string
	before := len(r.yt.Requests())
	for {
		kind := r.next(t)
		if kind == "" {
			break
		}
		ran = append(ran, kind)
	}
	if got, want := strings.Join(ran, " "), "video comments video comments video comments video comments"; got != want {
		t.Errorf("ran %q; want %q", got, want)
	}
	opened, sent := map[string]int{}, 0
	for _, q := range r.yt.Requests()[before:] {
		if q.Endpoint != "next" && q.Endpoint != "player" {
			continue
		}
		sent++
		if id, _ := q.Body["videoId"].(string); id != "" && q.Endpoint == "next" {
			opened[id]++
		}
	}
	// Page and player for each; the list for two, and for the first one
	// without comments, which is read to see that it is so. The first list
	// is asked for a second time, newest first, to see that once is enough.
	if sent != 4*2+3+1 || fmt.Sprint(opened) != "map[fakePGv1:1 fakePGv2:1 fakePGv3:1 fakePGv4:1]" {
		t.Errorf("%d requests, pages opened %v; want 12, each page once", sent, opened)
	}
	if n := r.count(t, `SELECT count(*) FROM comments`); n != 3 {
		t.Errorf("%d comments; want 3", n)
	}
	// All four count as read, and their next checks come a week on or less.
	if n := r.count(t, `SELECT count(*) FROM videos v JOIN comment_reads r ON r.video_id = v.id WHERE v.comments_complete_pct = 100 AND NOT v.comments_partial`); n != 4 {
		t.Errorf("%d videos with their comments read; want 4", n)
	}
	if n := r.count(t, `SELECT count(*) FROM schedule WHERE kind = 'comments' AND priority = 2 AND due_at > now() + interval '20 hours'`); n != 4 {
		t.Errorf("%d later comment checks; want 4", n)
	}
}

// A new video's first check of its comments is due now, not at the time the
// video itself was.
func TestANewVideosFirstCommentCheckIsDueNow(t *testing.T) {
	r := newPageRig(t, collect.PagesOff)
	r.published(t, time.Hour)
	r.exec(t, `UPDATE schedule SET due_at = now() - interval '30 minutes'`)
	if k := r.next(t); k != queue.KindVideo {
		t.Fatalf("ran %q", k)
	}
	if n := r.count(t, `SELECT count(*) FROM schedule WHERE kind = 'comments' AND priority = 1 AND due_at > now() - interval '1 minute'`); n != 1 {
		t.Error("the first comment check isn't due now at P1")
	}
}

// keeper counts the pages kept for a comment check.
type keeper struct{ n int }

func (k *keeper) KeepPage(string, ytparse.WatchInfo, string) { k.n++ }

// With AtOnce the first load reads a channel's older videos in spare time, in
// the order of its lists. A Short's date isn't in the list: it is read at
// once, and its comments wait when it turns out older.
func TestTheFirstLoadLeavesOlderVideosForSpareTime(t *testing.T) {
	ago := func(days int) (string, string) {
		return fmt.Sprintf("%d days ago", days), time.Now().Add(-time.Duration(days)*24*time.Hour - time.Hour).UTC().Format(time.RFC3339)
	}
	ch := fakeyt.FakeChannel{ID: chID, Handle: "@fakecollect", Title: "c", Subscribers: "25K subscribers"}
	for _, v := range []struct {
		id    string
		days  int
		short bool
	}{{"new", 3, false}, {"13d", 13, false}, {"14d", 14, false}, {"20d", 20, false}, {"30d", 30, false}, {"s3", 3, true}, {"s20", 20, true}} {
		f := fakeyt.FakeVideo{ID: "fakeAO" + v.id, Title: "v", LengthSec: 60, Short: v.short, CommentsTxt: "0"}
		f.Ago, f.PublishDate = ago(v.days)
		ch.Videos = append(ch.Videos, f)
	}
	order := `SELECT string_agg(replace(entity_id, 'fakeAO', '') || ':P' || priority, ' ' ORDER BY priority, tier_rank, due_at) FROM schedule WHERE kind = `
	for _, c := range []struct {
		name, sql, videos, short string
		tier                     policy.Tier
		atOnce                   time.Duration
		kept                     int
	}{
		{"tier C", "", "new:P3 13d:P3 s3:P3 s20:P3 14d:P4 20d:P4 30d:P4", "s20:P4", policy.C, 14 * 24 * time.Hour, 0},
		{"switched off", "", "new:P3 13d:P3 14d:P3 20d:P3 30d:P3 s3:P3 s20:P3", "s20:P3", policy.C, 0, 1},
		{"tier B", "", "new:P3 13d:P3 14d:P3 20d:P3 30d:P3 s3:P3 s20:P3", "s20:P3", policy.B, 14 * 24 * time.Hour, 1},
		{"a client watches it", "hot", "new:P3 13d:P3 14d:P3 20d:P3 30d:P3 s3:P3 s20:P3", "s20:P3", policy.C, 14 * 24 * time.Hour, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			r := newRig(t, []fakeyt.FakeChannel{ch})
			var pages keeper
			r.svc.Window, r.svc.AtOnce, r.svc.Comments = 45*24*time.Hour, c.atOnce, &pages
			if err := registry.List(ctx, r.pool, r.sup, chID, registry.Input{Input: chID, Tier: c.tier}); err != nil {
				t.Fatal(err)
			}
			if c.sql == "hot" { // in tier A as a rule, and told apart here
				if _, err := registry.Hot(ctx, r.pool, chID, 1); err != nil {
					t.Fatal(err)
				}
				if _, err := r.pool.Exec(ctx, `UPDATE channels SET tier = 'C'`); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := r.svc.Handlers()[queue.KindBackfill](ctx, queue.Job{Kind: queue.KindBackfill, EntityID: chID, ChannelID: chID}); err != nil {
				t.Fatal(err)
			}
			var got string
			if err := r.pool.QueryRow(ctx, order+`'video'`).Scan(&got); err != nil {
				t.Fatal(err)
			}
			if got != c.videos {
				t.Errorf("videos %q; want %q", got, c.videos)
			}
			if n := r.count(t, `SELECT count(*) FROM schedule WHERE kind = 'video' AND due_at > now()`); n != 0 {
				t.Errorf("%d of them aren't due yet", n)
			}
			if _, err := r.svc.Handlers()[queue.KindVideo](ctx, queue.Job{Kind: queue.KindVideo, EntityID: "fakeAOs20", ChannelID: chID, Priority: queue.P3}); err != nil {
				t.Fatal(err)
			}
			if err := r.pool.QueryRow(ctx, order+`'comments'`).Scan(&got); err != nil {
				t.Fatal(err)
			}
			if got != c.short {
				t.Errorf("the older Short's comments %q; want %q", got, c.short)
			}
			if pages.n != c.kept {
				t.Errorf("%d pages kept for a comment check; want %d", pages.n, c.kept)
			}
		})
	}
}
