package comments

import (
	"context"
	"time"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/policy"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/queue"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/ytparse"
)

// The first load of a new channel (the owner, 30 December: "i think we can
// cut it down significantly"; runbook §38). Most of it was the further
// comment pages and the reply threads of older videos. With FirstComments
// their first read takes the newest comments only, and a full re-read brings
// the rest later: the one at 30 days that every video has, or for older
// videos one in spare time (P4). Until then the video is marked partial.

// restFrom is the age from which a first read may leave the rest for later.
const restFrom = 7 * 24 * time.Hour

// restAge is when a video's last full re-read is due (policy.Sweeps). For an
// older one that time has passed, which puts it before most other work in
// spare time.
const restAge = 30 * 24 * time.Hour

// restLater says whether the first read of the video's comments may leave
// the rest for later: not in tiers A and B, nor for a channel that a client
// watches.
func (e *Engine) restLater(v video) bool {
	return e.FirstComments > 0 && v.kind == "video" && !v.hot && v.tier != policy.A && v.tier != policy.B && e.age(v) >= restFrom
}

// readRestLater queues the full re-read that brings the rest.
func (e *Engine) readRestLater(ctx context.Context, v video) error {
	prio, due := queue.P4, v.published.Add(restAge)
	if s := policy.NextSweep(v.tier, e.age(v)); s > 0 {
		prio, due = queue.P2, v.published.Add(s)
	}
	_, err := queue.Ensure(ctx, e.Pool, queue.KindSweep, v.id, v.channelID, prio, due)
	return err
}

// withoutReplies takes the page's reply threads out, so that they aren't
// read, and says whether there were any.
func withoutReplies(p ytparse.CommentsPage) (some bool) {
	for _, c := range p.Comments {
		if !c.IsReply && c.ReplyCount > 0 && p.ReplyTokens[c.ID] != "" {
			some = true
			delete(p.ReplyTokens, c.ID)
		}
	}
	return some
}
