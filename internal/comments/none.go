package comments

import (
	"context"
	"sync"
	"time"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/queue"
)

// noComments says, before a video's comments are read in full, that it has
// none: the page shows no count, and yts holds none. Then the list needn't be
// opened, 1 request instead of 3 (runbook §38). Only from NewFor on, as a new
// video's count can lag behind its first comments. Of 26,837 older videos
// without a count that were read for the first time on 28 December, not one
// had a comment. Later checks look again, so one that gets some is read then.
func (e *Engine) noComments(ctx context.Context, v video, res readResult) (bool, error) {
	if v.kind != "video" || res.onPage.OK || e.age(v) < queue.NewFor {
		return false, nil
	}
	held, err := e.holds(ctx, v)
	return !held, err
}

// holds says whether yts has comments of it that aren't deleted.
func (e *Engine) holds(ctx context.Context, v video) (held bool, err error) {
	err = e.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM comments WHERE parent_kind = $1 AND parent_id = $2 AND deleted_at IS NULL)`,
		v.kind, v.id).Scan(&held)
	return held, err
}

// trust guards a shortcut against a change on YouTube's side, such as a page
// that shows its count in a new way: every video would then look as if it had
// no comments. So one in trustProbe, and the first after a start, is read all
// the same, and a comment found there ends the shortcut for trustOff.
type trust struct {
	mu  sync.Mutex
	n   int
	off time.Time // not believed before
}

const (
	trustProbe = 20
	trustOff   = 24 * time.Hour
)

// believe says whether the shortcut is taken this time.
func (t *trust) believe(now time.Time) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if now.Before(t.off) {
		return false
	}
	t.n++
	return t.n%trustProbe != 1
}

// doubt ends the shortcut for trustOff from now, and says whether it was
// still believed.
func (t *trust) doubt(now time.Time) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	believed := !now.Before(t.off)
	t.off, t.n = now.Add(trustOff), 0
	return believed
}

// foundAfterAll takes how many comments a video had that was read although
// its page showed no count.
func (e *Engine) foundAfterAll(n int) {
	if n > 0 && e.none.doubt(e.now()) && e.Log != nil {
		e.Log.Warn("a video whose page shows no comment count has comments: older videos without a count are read in full again", "for", trustOff.String())
	}
}
