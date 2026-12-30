package collect_test

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/collect"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/fakeyt"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/queue"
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
	// Page and player for each; the list's header and its page for two, and
	// for the first one without comments, which is read to see that it is so.
	if sent != 4*2+3*2 || fmt.Sprint(opened) != "map[fakePGv1:1 fakePGv2:1 fakePGv3:1 fakePGv4:1]" {
		t.Errorf("%d requests, pages opened %v; want 14, each page once", sent, opened)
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
