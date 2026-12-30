package comments

import (
	"sync"
	"time"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/ytparse"
)

// A video's first reading opens the same watch page as the first check of
// its comments, which comes right after it. So the page is kept for that
// check, 1 request less for each video (runbook §38). Only in memory: after a
// restart the check opens the page itself.

const (
	// keepFor is how old a kept page may be. The check is next in line
	// (queue: the same place as the video), so this is for one that isn't.
	keepFor = 10 * time.Minute
	// keepMost bounds the memory: about 2 KB a page.
	keepMost = 2000
)

type keptPage struct {
	token string // opens the comment section
	count ytparse.Count
	proxy string // the page came through it; the rest should too
	at    time.Time
}

type keptPages struct {
	mu sync.Mutex
	m  map[string]keptPage
}

// KeepPage keeps the page that a video's own reading has just opened for the
// first check of its comments (collect.Service.Comments).
func (e *Engine) KeepPage(videoID string, page ytparse.WatchInfo, proxy string) {
	if page.CommentsToken == "" {
		return // no comment section: the check opens the page itself and says so
	}
	now := e.now()
	e.kept.mu.Lock()
	defer e.kept.mu.Unlock()
	for id, p := range e.kept.m {
		if now.Sub(p.at) > keepFor {
			delete(e.kept.m, id)
		}
	}
	if len(e.kept.m) >= keepMost {
		return
	}
	if e.kept.m == nil {
		e.kept.m = map[string]keptPage{}
	}
	e.kept.m[videoID] = keptPage{token: page.CommentsToken, count: page.CommentCount, proxy: proxy, at: now}
}

// takePage gives a kept page out once, so that a check that failed with it
// opens the page itself the next time.
func (e *Engine) takePage(videoID string) (keptPage, bool) {
	e.kept.mu.Lock()
	defer e.kept.mu.Unlock()
	p, ok := e.kept.m[videoID]
	delete(e.kept.m, videoID)
	return p, ok && e.now().Sub(p.at) <= keepFor
}
