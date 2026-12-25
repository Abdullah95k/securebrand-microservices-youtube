package media

import (
	"context"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/db"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/queue"
)

// AuthorAvatarPx is the size of the commenters' profile pictures yts
// downloads (the owner, D-097: the smallest size offered that is at least
// about 100 px; faces need no more): 176 px, the smallest of the sizes
// YouTube offers for a channel's picture (48, 88, 176, 900) that is at
// least 100.
const AuthorAvatarPx = 176

// sizeOption is a profile picture's size option: "=s88" at the start of
// the options after the "=" (yt3.ggpht.com/…=s88-c-k-c0x00ffffff-no-rj), or
// a path segment of its own in older addresses (…/s88-c-k-no-mo-rj/photo.jpg).
var sizeOption = regexp.MustCompile(`([=/])s\d+((?:-[A-Za-z0-9]+)*)($|[/?#])`)

// AvatarKey is a profile picture's identity (D-097: "compare the image path
// without size parameters"): its address's path without the options after
// "=" (size, crop, background) or a size segment, and without the host, so
// the same picture at another size or from another image host has the same
// key. It is "" for an address it can't read.
func AvatarKey(raw string) string {
	if strings.HasPrefix(raw, "//") {
		raw = "https:" + raw
	}
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return ""
	}
	p := u.EscapedPath()
	if i := strings.LastIndex(p, "/"); i >= 0 {
		if j := strings.Index(p[i:], "="); j >= 0 {
			p = p[:i+j]
		}
	}
	p = sizeOption.ReplaceAllString(p, "$3")
	if p == "" || p == "/" {
		return ""
	}
	return p
}

// AvatarSized is a profile picture's address at px pixels: its size option
// set to px (a picture's address without one is returned as it is).
func AvatarSized(raw string, px int) string {
	if strings.HasPrefix(raw, "//") {
		raw = "https:" + raw
	}
	return sizeOption.ReplaceAllString(raw, "${1}s"+strconv.Itoa(px)+"${2}${3}")
}

// QueueAuthorAvatars queues the profile picture of each commenter in ids
// whose picture (by AvatarKey) yts hasn't looked at yet: every commenter's
// once, and again only when it changes (the owner, D-097). The downloads
// are P4, like commenters' profiles, through the same exits and pacing as
// everything else; the worker keeps a share of its jobs for them
// (worker.Worker.AvatarShare). It returns how many it queued.
func QueueAuthorAvatars(ctx context.Context, q db.Querier, ids []string, now time.Time) (int, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	rows, err := q.Query(ctx, `SELECT a.id, a.avatar_url, COALESCE(c.avatar_key, '') FROM authors a
		LEFT JOIN author_avatar_checks c ON c.author_id = a.id
		WHERE a.id = ANY($1) AND a.avatar_url IS NOT NULL`, ids)
	if err != nil {
		return 0, err
	}
	type author struct{ id, avatar, checked string }
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (author, error) {
		var a author
		err := r.Scan(&a.id, &a.avatar, &a.checked)
		return a, err
	})
	if err != nil {
		return 0, err
	}
	n := 0
	for _, a := range list {
		if k := AvatarKey(a.avatar); k == "" || k == a.checked {
			continue
		}
		// A picture already queued keeps its time: one set aside after every
		// address was refused it must not come back with each new comment.
		added, err := queue.Ensure(ctx, q, queue.KindMedia, JobID(AuthorAvatar, a.id), "", queue.P4, now)
		if err != nil {
			return n, err
		}
		if added {
			n++
		}
	}
	return n, nil
}
