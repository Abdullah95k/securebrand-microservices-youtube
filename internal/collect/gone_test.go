package collect_test

import (
	"testing"
	"time"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/collect"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/fakeyt"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/queue"
)

// takenDown: YouTube answers with a page that holds no video.
func takenDown(v *fakeyt.FakeVideo) { *v = fakeyt.FakeVideo{ID: pageVid, CommentsOff: true} }

const (
	due     = `SELECT CASE WHEN due_at <= now() THEN 'now' ELSE round(EXTRACT(EPOCH FROM due_at - now()) / 3600)::text || ' h' END FROM schedule WHERE kind = 'video'`
	removed = `SELECT missed_checks || ' ' || (removed_at IS NOT NULL) FROM videos`
)

func (r *pageRig) want(t *testing.T, what, sql, want string) {
	t.Helper()
	if got := r.text(t, sql); got != want {
		t.Errorf("%s: %s; want %s", what, got, want)
	}
}

// A video over a month old is read once a week. When its comment check finds
// it gone, its own check comes at once and again an hour later, and not
// sooner, whatever other comment checks find. Then it is removed, and its
// comment checks end. Its comments stay, and start again when it is back.
func TestACommentCheckBringsAGoneVideosOwnCheckForward(t *testing.T) {
	for _, mode := range []collect.PageNumbers{collect.PagesOff, collect.PagesOn} {
		t.Run(string(mode), func(t *testing.T) {
			r := newPageRig(t, mode)
			r.published(t, 40*24*time.Hour)
			for r.next(t) != "" { // the first readings
			}
			r.pass(t, 5*time.Hour)
			r.want(t, "before", due, "163 h")
			there := r.ch.Videos[0]
			r.show(takenDown)
			r.check(t, queue.KindComments)
			r.want(t, "after the comment check", due, "now")
			r.want(t, "only the video's own check decides", removed, "0 false")

			if k := r.next(t); k != queue.KindVideo {
				t.Fatalf("ran %q; want the video's own check", k)
			}
			r.want(t, "after the first look", removed, "1 false")
			r.want(t, "the second look", due, "1 h")
			r.check(t, queue.KindComments)
			r.want(t, "the second look, after another comment check", due, "1 h")

			r.pass(t, time.Hour+time.Second)
			r.next(t)
			r.want(t, "after the second look", removed, "2 true")
			r.check(t, queue.KindComments)
			if n := r.count(t, `SELECT count(*) FROM schedule WHERE kind IN ('video', 'comments')`); n != 0 {
				t.Errorf("%d jobs left of a removed video", n)
			}
			if n := r.count(t, `SELECT count(*) FROM comments WHERE deleted_at IS NULL AND missed_sweeps = 0`); n != 2 {
				t.Errorf("%d of 2 comments kept as they were", n)
			}

			// It is back, and something reads it again.
			r.show(func(v *fakeyt.FakeVideo) { *v = there })
			r.check(t, queue.KindVideo)
			r.want(t, "back", removed, "0 false")
			if n := r.count(t, `SELECT count(*) FROM schedule WHERE kind = 'comments'`); n != 1 {
				t.Error("its comment checks must start again")
			}
		})
	}
}

// Its own check is not brought forward again within an hour of the last one,
// nor when it runs right now or has been given up, and one that ended is
// added.
func TestAGoneVideosOwnCheckIsBroughtForwardOnlyWhenItWaits(t *testing.T) {
	r := newPageRig(t, collect.PagesOn)
	r.published(t, 40*24*time.Hour)
	for r.next(t) != "" {
	}
	r.show(takenDown)
	r.check(t, queue.KindComments)
	r.want(t, "it has just looked", due, "168 h")
	r.pass(t, 2*time.Hour)
	for what, set := range map[string]string{
		"it runs now":       `lease_until = now() + interval '1 minute'`,
		"it was given up":   `dead_at = now()`,
		"it is a check-now": `priority = 0`,
	} {
		r.exec(t, `UPDATE schedule SET lease_until = NULL, dead_at = NULL, priority = 2 WHERE kind = 'video'`)
		r.exec(t, `UPDATE schedule SET `+set+` WHERE kind = 'video'`)
		job := r.refresh(t)
		r.check(t, queue.KindComments)
		if r.refresh(t) != job {
			t.Errorf("%s: its job must stay as it was", what)
		}
	}
	r.exec(t, `DELETE FROM schedule WHERE kind = 'video'`)
	r.check(t, queue.KindComments)
	r.want(t, "it had no own check any more", due, "now")
	r.want(t, "its priority", `SELECT priority::text FROM schedule WHERE kind = 'video'`, "2")
}
