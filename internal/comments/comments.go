// Package comments keeps every video's comments complete and up to date
// (plan §8.7):
//
//   - the first read (backfill) takes every comment, newest first, up to a
//     cap (default 20,000), and flags capped videos "partial";
//   - new-comment scans read newest first and stop after the first page
//     whose comments are all known, plus one page of overlap;
//   - a thread whose reply count grew has its replies read again;
//   - a changed text is a new version (all versions are kept);
//   - full sweeps at the plan's ages mark a known comment missing when it
//     is not found; a second miss marks it deleted (text and author kept,
//     D18);
//   - completeness = collected ÷ the displayed count.
//
// Comments by erased authors, and erased comments, are dropped before they
// are stored. New commenters are queued for enrichment (P4). Every write
// adds its events (comments, their counts, commenters) to the outbox in the
// same transaction (fix 12).
package comments

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/apiunits"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/fill"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/innertube"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/media"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/metrics"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/outbox"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/policy"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/privacy"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/queue"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/usage"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/worker"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/ytapi"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/ytparse"
)

// DefaultCap is the most comments the first read of a video takes.
const DefaultCap = 20000

// Engine runs the comment jobs.
type Engine struct {
	Pool    *pgxpool.Pool
	Client  *innertube.Client
	Sup     *privacy.Suppressor
	Log     *slog.Logger
	Now     func() time.Time
	Cap     int            // 0 = DefaultCap
	Stretch func() float64 // the capacity planner's stretch for C, D, M
	Fill    *fill.Recorder // nil: fill rates not tracked
	// Media: queue commenters' profile pictures (D-097; when storage is
	// configured).
	Media bool
	// SkipByCount: a hot channel's comment scan stops after its first page
	// when YouTube's comment count is what it was at the last full scan.
	SkipByCount bool
	// FirstComments: the first read of an older video takes this many of the
	// newest comments and no replies; the rest comes later in spare time
	// (first.go). 0: everything at once.
	FirstComments int
	// Light: the tiers whose videos' comment checks may stop at the page
	// that is read first, when its comment count says that nothing is new
	// (light.go). Never on a hot channel.
	Light   map[policy.Tier]bool
	Metrics *metrics.Registry // nil: none

	// LeaveOutFirstCounts: a new comment's first likes and replies go out
	// with the comment alone (content.comment), not again as counts
	// (content.metrics). Changes and the daily repeat go out as always.
	LeaveOutFirstCounts bool
	// Videos also uses the watch pages that comment checks open (nil: no).
	Videos Videos
	// APICounts: the official API's numbers are read before each check of a
	// video's comments, within Units, and only compared (apicounts.go).
	APICounts bool
	API       *ytapi.Client // nil: no key
	Units     apiunits.Budget

	kept  keptPages // for the first checks (KeepPage)
	none  trust     // whether a page without a count is believed (noComments)
	first trust     // whether a section's first answer is (firstHolds)
}

// Videos takes a video's own numbers from the watch page that a check of its
// comments opens (collect.Service). It keeps its failures to itself: they
// never stop a comment check.
type Videos interface {
	// Opened gets the page as soon as it is read.
	Opened(ctx context.Context, videoID string, page ytparse.WatchInfo)
	// ScanDue gets the time of the video's next comment check.
	ScanDue(ctx context.Context, videoID string, due time.Time)
	// Gone says that the page held no video: only the video's own check
	// decides whether it is removed.
	Gone(ctx context.Context, videoID string)
}

func (e *Engine) now() time.Time {
	if e.Now != nil {
		return e.Now()
	}
	return time.Now()
}

func (e *Engine) cap() int {
	if e.Cap <= 0 {
		return DefaultCap
	}
	return e.Cap
}

// Handlers maps the comment job kinds to their handlers.
func (e *Engine) Handlers() map[string]worker.Handler {
	return map[string]worker.Handler{
		queue.KindComments:     e.scan,
		queue.KindSweep:        e.sweep,
		queue.KindPostComments: e.scanPost,
		queue.KindCounts:       e.counts,
	}
}

// known is what is stored about a comment.
type known struct {
	hash       []byte
	version    int
	edited     bool
	replyCount int
	published  bool
	precision  int
	deleted    bool
}

// video is the parent of a comment section: a video, or a community post
// (kind "post").
type video struct {
	kind          string // "video" or "post"
	id, channelID string
	tier          policy.Tier
	channelKind   string
	relevant      bool
	published     time.Time
	hasPublished  bool
	everRead      bool // a first full read happened
	removed       bool // the video's own checks found it gone, twice
	detailParams  string
	displayed     ytparse.Count
	hot           bool      // a client watches its channel (registry.Hot): never log that
	skipAt        *int64    // stop when the page still shows this comment count
	light         bool      // skipAt is for Engine.Light, not SkipByCount
	newest        int       // read only this many of the newest comments, and no replies (Engine.FirstComments)
	api           *apiCount // what the official API gave for this check
}

func (e *Engine) loadVideo(ctx context.Context, id string) (video, bool, error) {
	v := video{kind: "video", id: id}
	var tier, status string
	var published *time.Time
	var complete *float32
	err := e.Pool.QueryRow(ctx, `SELECT v.channel_id, c.tier, c.kind, c.status, v.relevant, v.published_at, v.comments_complete_pct,
			v.removed_at IS NOT NULL, EXISTS (SELECT 1 FROM hot_channels h WHERE h.channel_id = v.channel_id)
		FROM videos v JOIN channels c ON c.id = v.channel_id WHERE v.id = $1`, id).
		Scan(&v.channelID, &tier, &v.channelKind, &status, &v.relevant, &published, &complete, &v.removed, &v.hot)
	if errors.Is(err, pgx.ErrNoRows) {
		return v, false, nil
	}
	if err != nil {
		return v, false, err
	}
	v.tier = policy.Tier(tier)
	if published != nil {
		v.published, v.hasPublished = *published, true
	}
	v.everRead = complete != nil
	return v, status == "listed", nil
}

func (e *Engine) loadPost(ctx context.Context, id string) (video, bool, error) {
	v := video{kind: "post", id: id}
	var tier, status string
	var published *time.Time
	var params *string
	var comments *int64
	var read bool
	err := e.Pool.QueryRow(ctx, `SELECT p.channel_id, c.tier, c.kind, c.status, p.relevant, p.published_at, p.detail_params,
			p.comments_min, p.comments_read_at IS NOT NULL,
			EXISTS (SELECT 1 FROM hot_channels h WHERE h.channel_id = p.channel_id)
		FROM posts p JOIN channels c ON c.id = p.channel_id WHERE p.id = $1`, id).
		Scan(&v.channelID, &tier, &v.channelKind, &status, &v.relevant, &published, &params, &comments, &read, &v.hot)
	if errors.Is(err, pgx.ErrNoRows) {
		return v, false, nil
	}
	if err != nil {
		return v, false, err
	}
	v.tier = policy.Tier(tier)
	if published != nil {
		v.published, v.hasPublished = *published, true
	}
	if params != nil {
		v.detailParams = *params
	}
	if comments != nil {
		v.displayed = ytparse.Count{Min: *comments, OK: true}
	}
	v.everRead = read
	return v, status == "listed", nil
}

func (e *Engine) loadKnown(ctx context.Context, v video) (map[string]*known, error) {
	rows, err := e.Pool.Query(ctx, `SELECT id, text_hash, version, COALESCE(reply_count, 0), published_at IS NOT NULL,
		COALESCE(published_precision_s, 2147483647), deleted_at IS NOT NULL, edited FROM comments WHERE parent_kind = $1 AND parent_id = $2`, v.kind, v.id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]*known{}
	for rows.Next() {
		var id string
		k := &known{}
		if err := rows.Scan(&id, &k.hash, &k.version, &k.replyCount, &k.published, &k.precision, &k.deleted, &k.edited); err != nil {
			return nil, err
		}
		out[id] = k
	}
	return out, rows.Err()
}

// readResult is what a read of the comment section saw.
type readResult struct {
	displayed ytparse.Count
	onPage    ytparse.Count // the count on the watch page, read first
	skipped   bool          // it was v.skipAt: nothing else was read
	seen      map[string]bool
	capped    bool
	complete  bool // read to the end (no early stop, not capped)
	left      bool // the rest was left for later (video.newest)
	pages     int
	stored    int
	newOnes   int

	// For what a check costs and finds (checks.go).
	noSection    bool  // the page has no comment section: comments are off
	held         int   // comments yts held before, without the deleted ones
	newReplies   int   // the replies in newOnes
	pageRequests int64 // for the page that is read first
	restRequests int64 // for everything after it
}

// read opens the comment section newest first and stores what it reads.
// With stopEarly (a new-comment scan), it stops after the first page whose
// top-level comments are all known (pinned ones aside), plus one more
// page, and re-reads replies only where a thread's reply count grew. A
// sweep (stopEarly false) reads every reply again.
func (e *Engine) read(ctx context.Context, v video, stopEarly bool) (readResult, error) {
	res := readResult{seen: map[string]bool{}}
	meter := usage.From(ctx)
	before := meter.Totals().Requests
	sectionToken, displayed, prefer, err := e.open(ctx, v)
	if err != nil {
		return res, err
	}
	res.onPage = displayed
	opened := meter.Totals().Requests
	res.pageRequests = opened - before
	err = e.readSection(ctx, v, stopEarly, &res, sectionToken, prefer)
	res.restRequests = meter.Totals().Requests - opened
	return res, err
}

// readSection is read after the page that holds the comment section.
func (e *Engine) readSection(ctx context.Context, v video, stopEarly bool, res *readResult, sectionToken, prefer string) error {
	displayed := res.onPage
	if v.skipAt != nil {
		if stop, err := e.stopsAtPage(ctx, v, *res, sectionToken); err != nil || stop {
			res.skipped = stop
			return err
		}
	}
	if sectionToken == "" {
		res.complete, res.noSection = true, true // comments off, or none
		res.displayed = displayed
		return nil
	}
	if !stopEarly {
		none, err := e.noComments(ctx, v, *res)
		if err != nil {
			return err
		}
		if none && e.none.believe(e.now()) {
			res.complete = true
			return nil
		}
		if none { // read all the same, to see that it is so
			defer func() { e.foundAfterAll(res.newOnes) }()
		}
	}
	first, err := e.Client.CallPrefer(ctx, innertube.Next, map[string]any{"continuation": sectionToken}, prefer)
	if err != nil {
		return err
	}
	prefer = first.Proxy
	head := ytparse.ParseComments(first.Data, e.now())
	res.displayed = head.Total
	if !res.displayed.OK {
		res.displayed = displayed
	}
	knownIDs, err := e.loadKnown(ctx, v)
	if err != nil {
		return err
	}
	for _, k := range knownIDs {
		if !k.deleted {
			res.held++
		}
	}
	token := head.NewestFirstToken
	pages := []ytparse.CommentsPage{}
	checkFirst := false // newest first is read only to see that it holds no more
	if token != "" {
		holds := firstHolds(head, displayed)
		if holds == firstAll && !e.first.believe(e.now()) {
			checkFirst = true
		} else {
			e.countFirst(v, holds)
		}
		if holds == firstAll && !checkFirst {
			token = ""
		}
	}
	if token == "" {
		pages = append(pages, head) // everything, or no sort menu: YouTube's own order
		token = head.NextToken
	}
	allKnownPages := 0
	limit := e.cap()
	for {
		for _, p := range pages {
			if v.newest > 0 && withoutReplies(p) {
				res.left = true
			}
			n, fresh, replies, err := e.storePage(ctx, v, p, knownIDs, res.seen, prefer, !stopEarly)
			if err != nil {
				return err
			}
			res.stored += n
			res.newOnes += fresh
			res.newReplies += replies
			if stopEarly {
				if allTopKnown(p, knownIDs, fresh) {
					allKnownPages++
				} else {
					allKnownPages = 0
				}
				if allKnownPages >= 2 { // the first all-known page plus one page of overlap
					return nil
				}
			}
			if len(res.seen) >= limit {
				res.capped = true
				return nil
			}
		}
		if v.newest > 0 && token != "" && len(res.seen) >= v.newest {
			res.left = true
			return nil
		}
		pages = pages[:0]
		if token == "" {
			res.complete = !res.left
			return nil
		}
		r, err := e.Client.CallPrefer(ctx, innertube.Next, map[string]any{"continuation": token}, prefer)
		if err != nil {
			return err
		}
		prefer = r.Proxy
		res.pages++
		p := ytparse.ParseComments(r.Data, e.now())
		if checkFirst {
			e.checkFirst(v, head, p)
			checkFirst = false
		}
		pages = append(pages, p)
		token = p.NextToken
	}
}

// open loads the page that holds the comment section (the watch page, or
// the post's own page) and returns the token that opens it.
func (e *Engine) open(ctx context.Context, v video) (token string, displayed ytparse.Count, prefer string, err error) {
	if v.kind == "post" {
		if v.detailParams == "" {
			return "", v.displayed, "", nil
		}
		r, err := e.Client.Call(ctx, innertube.Browse, map[string]any{"browseId": "FEpost_detail", "params": v.detailParams})
		if err != nil {
			return "", v.displayed, "", err
		}
		return ytparse.CommentSectionToken(r.Data), v.displayed, r.Proxy, nil
	}
	if p, ok := e.takePage(v.id); ok && !v.everRead {
		return p.token, p.count, p.proxy, nil
	}
	w, err := e.Client.Call(ctx, innertube.Next, map[string]any{"videoId": v.id})
	if errors.Is(err, innertube.ErrNotFound) {
		return "", displayed, "", errGone
	}
	if err != nil {
		return "", displayed, "", err
	}
	watch := ytparse.ParseWatch(w.Data)
	e.countNewestLink(watch)
	if e.Videos != nil {
		e.Videos.Opened(ctx, v.id, watch)
	}
	if watch.Title == "" && watch.CommentsToken == "" {
		return "", displayed, "", errGone
	}
	e.compareAPI(v.api, watch)
	return watch.CommentsToken, watch.CommentCount, w.Proxy, nil
}

// countNewestLink counts whether the page would already lead to the newest
// comments, without the section's first answer. Nothing uses it yet.
func (e *Engine) countNewestLink(w ytparse.WatchInfo) {
	if e.Metrics == nil || w.CommentsToken == "" {
		return
	}
	on := "no"
	if w.NewestToken != "" {
		on = "yes"
	}
	e.Metrics.Add("yt_comment_newest_link_total",
		"Watch pages with a comment section that comment checks opened, by whether the page itself carries the link to the newest comments",
		map[string]string{"on_page": on}, 1)
}

// allTopKnown: every top-level comment on the page was known before this
// read (pinned comments sit on top whatever their age, so they don't count).
func allTopKnown(p ytparse.CommentsPage, knownBefore map[string]*known, fresh int) bool {
	if fresh > 0 {
		return false
	}
	any := false
	for _, c := range p.Comments {
		if c.IsReply || c.Pinned {
			continue
		}
		any = true
		if knownBefore[c.ID] == nil {
			return false
		}
	}
	return any
}

func textHash(s string) []byte {
	h := sha256.Sum256([]byte(s))
	return h[:]
}

// storePage stores one page and, for threads whose reply count grew, their
// replies. It returns how many comments it stored, how many were new, and
// how many of the new ones were replies.
func (e *Engine) storePage(ctx context.Context, v video, p ytparse.CommentsPage, knownIDs map[string]*known,
	seen map[string]bool, prefer string, allReplies bool) (stored, fresh, freshReplies int, err error) {
	var all []ytparse.Comment
	for _, c := range p.Comments {
		if c.ID == "" {
			continue
		}
		all = append(all, c)
		if c.IsReply {
			continue
		}
		k := knownIDs[c.ID]
		tok := p.ReplyTokens[c.ID]
		if tok != "" && c.ReplyCount > 0 && (allReplies || k == nil || int(c.ReplyCount) > k.replyCount) {
			replies, err := e.readReplies(ctx, tok, prefer)
			if err != nil {
				return 0, 0, 0, err
			}
			for i := range replies {
				if replies[i].ParentID == "" {
					replies[i].ParentID = c.ID
				}
				replies[i].IsReply = true
			}
			all = append(all, replies...)
		} else if k != nil && k.replyCount > 0 {
			// Replies not re-read (a scan, and the count did not grow):
			// they count as seen.
			e.markRepliesSeen(ctx, c.ID, seen)
		}
	}
	return e.store(ctx, v, all, knownIDs, seen)
}

func (e *Engine) markRepliesSeen(ctx context.Context, threadID string, seen map[string]bool) {
	rows, err := e.Pool.Query(ctx, `SELECT id FROM comments WHERE thread_id = $1 AND deleted_at IS NULL`, threadID)
	if err != nil {
		return
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil {
			seen[id] = true
		}
	}
}

func (e *Engine) readReplies(ctx context.Context, token, prefer string) ([]ytparse.Comment, error) {
	var out []ytparse.Comment
	for token != "" {
		r, err := e.Client.CallPrefer(ctx, innertube.Next, map[string]any{"continuation": token}, prefer)
		if err != nil {
			return out, err
		}
		p := ytparse.ParseComments(r.Data, e.now())
		out = append(out, p.Comments...)
		token = p.NextToken
	}
	return out, nil
}

// accountWrite is a statement of store about one commenter's account.
type accountWrite struct {
	id   string
	sql  string
	args []any
}

// store writes comments, their versions and their authors, and their
// events, in one transaction.
func (e *Engine) store(ctx context.Context, v video, cs []ytparse.Comment, knownIDs map[string]*known, seen map[string]bool) (stored, fresh, freshReplies int, err error) {
	now := e.now()
	b := &pgx.Batch{}
	newAuthors := map[string]bool{}
	var ids []string
	authors := map[string]bool{}
	var accounts []accountWrite
	for _, c := range cs {
		if seen[c.ID] {
			continue
		}
		seen[c.ID] = true
		e.Fill.Observe("comments", "author_id", c.AuthorChannelID != "")
		e.Fill.Observe("comments", "text", c.Text != "")
		e.Fill.Observe("comments", "published", c.Published.OK)
		if e.Sup != nil && e.Sup.Suppressed(privacy.Comment, c.ID) {
			continue
		}
		erased := false
		if e.Sup != nil && e.Sup.Suppressed(privacy.Author, c.AuthorChannelID) {
			// An account erased under D-098: its comment is kept with the
			// text as written, under its replacement, without its name,
			// picture or badges; nothing about the account is stored. One
			// erased before D-098 has its comments dropped.
			r := e.Sup.ReplacementOf(privacy.Author, c.AuthorChannelID)
			if r == "" {
				continue
			}
			erased = true
			c.AuthorIsCreator = c.AuthorIsCreator || c.AuthorChannelID == v.channelID
			c.AuthorChannelID, c.AuthorName, c.AuthorAvatar, c.AuthorVerified, c.AuthorBadge = r, "", "", false, ""
		}
		stored++
		ids = append(ids, c.ID)
		h := textHash(c.Text)
		var thread *string
		if c.IsReply && c.ParentID != "" {
			thread = &c.ParentID
		}
		var published *time.Time
		var precision *int
		if c.Published.OK {
			published = &c.Published.At
			s := int(c.Published.Precision / time.Second)
			precision = &s
		}
		likes, likesText := countOf(c.Likes)
		badges := badgesJSON(c)
		k := knownIDs[c.ID]
		if k == nil {
			fresh++
			if c.IsReply {
				freshReplies++
			}
			knownIDs[c.ID] = &known{hash: h, version: 1, edited: c.Edited, replyCount: int(c.ReplyCount)}
			b.Queue(`INSERT INTO comments (id, parent_kind, parent_id, channel_id, thread_id, author_id, author_handle, author_name,
					author_avatar_url, author_is_creator, author_badges, text, text_hash, published_at, published_precision_s,
					likes_min, likes_text, reply_count, pinned, hearted, edited, version, first_seen, last_seen)
				VALUES ($1, $21, $2, $3, $4, $5, $6, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, 1, $20, $20)
				ON CONFLICT (id) DO NOTHING`,
				c.ID, v.id, v.channelID, thread, nz(c.AuthorChannelID), nz(c.AuthorName), nz(c.AuthorAvatar),
				c.AuthorIsCreator || c.AuthorChannelID != "" && c.AuthorChannelID == v.channelID, badges, c.Text, h,
				published, precision, likes, likesText, c.ReplyCount, c.Pinned, c.Hearted, c.Edited, now, v.kind)
		} else {
			version := k.version
			if version == 1 && (string(k.hash) != string(h) || c.Edited && !k.edited) {
				b.Queue(keepFirstText, c.ID, now)
			}
			k.edited = k.edited || c.Edited
			if string(k.hash) != string(h) {
				version++
				k.version, k.hash = version, h
				b.Queue(`INSERT INTO comment_versions (comment_id, version, seen_at, text, edited) VALUES ($1, $2, $3, $4, $5)
					ON CONFLICT DO NOTHING`, c.ID, version, now, c.Text, c.Edited)
			}
			k.replyCount = int(c.ReplyCount)
			// A more precise publish time replaces a coarser one (a
			// backfilled "2 months ago" never overwrites "25 minutes ago").
			b.Queue(`UPDATE comments SET text = $2, text_hash = $3, version = $4, edited = edited OR $5,
					likes_min = COALESCE($6, likes_min), likes_text = COALESCE($7, likes_text), reply_count = $8,
					pinned = $9, hearted = $10, author_badges = COALESCE($11, author_badges), last_seen = $12, missed_sweeps = 0,
					published_at = CASE WHEN $13::timestamptz IS NOT NULL AND COALESCE(published_precision_s, 2147483647) > $14
						THEN $13 ELSE published_at END,
					published_precision_s = CASE WHEN $13::timestamptz IS NOT NULL AND COALESCE(published_precision_s, 2147483647) > $14
						THEN $14 ELSE published_precision_s END
				WHERE id = $1`,
				c.ID, c.Text, h, version, c.Edited, likes, likesText, c.ReplyCount, c.Pinned, c.Hearted, badges, now,
				published, precision)
		}
		if c.AuthorChannelID != "" && !erased {
			authors[c.AuthorChannelID] = true
			rel := 0
			if v.relevant {
				rel = 1
			}
			account := func(sql string, args ...any) {
				accounts = append(accounts, accountWrite{c.AuthorChannelID, sql, args})
			}
			account(`INSERT INTO authors (id, handle, display_name, avatar_url, first_seen, last_seen, comments_seen, relevant_comments)
				VALUES ($1, $2, $2, $3, $4, $4, 1, $5)
				ON CONFLICT (id) DO UPDATE SET handle = COALESCE(EXCLUDED.handle, authors.handle),
					display_name = COALESCE(EXCLUDED.display_name, authors.display_name),
					avatar_url = COALESCE(EXCLUDED.avatar_url, authors.avatar_url), last_seen = EXCLUDED.last_seen,
					comments_seen = authors.comments_seen + CASE WHEN $6 THEN 1 ELSE 0 END,
					relevant_comments = authors.relevant_comments + CASE WHEN $6 THEN $5 ELSE 0 END`,
				c.AuthorChannelID, nz(c.AuthorName), nz(c.AuthorAvatar), now, rel, k == nil)
			if c.AuthorVerified {
				account(`INSERT INTO author_badges (author_id, badge, first_seen, last_seen) VALUES ($1, 'verified', $2, $2)
					ON CONFLICT (author_id, badge, channel_id) DO UPDATE SET last_seen = EXCLUDED.last_seen`, c.AuthorChannelID, now)
			}
			if c.AuthorBadge != "" {
				account(`INSERT INTO author_badges (author_id, badge, detail, channel_id, first_seen, last_seen) VALUES ($1, 'member', $2, $3, $4, $4)
					ON CONFLICT (author_id, badge, channel_id) DO UPDATE SET detail = EXCLUDED.detail, last_seen = EXCLUDED.last_seen`,
					c.AuthorChannelID, c.AuthorBadge, v.channelID, now)
			}
			if k == nil {
				newAuthors[c.AuthorChannelID] = true
			}
		}
	}
	// The accounts by ID, whatever the comments' order: jobs that store the
	// same people at the same time then wait for each other. In different
	// orders each could wait for the other (a deadlock).
	slices.SortStableFunc(accounts, func(x, y accountWrite) int { return strings.Compare(x.id, y.id) })
	for _, a := range accounts {
		b.Queue(a.sql, a.args...)
	}
	if b.Len() == 0 {
		return stored, fresh, freshReplies, nil
	}
	ev := outbox.New(ctx, now)
	var counts outbox.Counts
	err = pgx.BeginFunc(ctx, e.Pool, func(tx pgx.Tx) error {
		if err := tx.SendBatch(ctx, b).Close(); err != nil {
			return err
		}
		var err error
		if counts, err = ev.SaveComments(ctx, tx, e.LeaveOutFirstCounts, ids...); err != nil {
			return err
		}
		_, err = ev.Content(ctx, tx, outbox.Authors, slices.Collect(maps.Keys(authors))...)
		return err
	})
	if err != nil {
		return stored, fresh, freshReplies, fmt.Errorf("storing comments: %w", err)
	}
	e.countEvents(counts)
	for a := range newAuthors {
		// Enrichment uses spare capacity only (P4); the job waits until then.
		if _, err := queue.Ensure(ctx, e.Pool, queue.KindEnrich, a, "", queue.P4, now); err != nil {
			return stored, fresh, freshReplies, err
		}
	}
	// Every commenter's profile picture, once and again when it changes
	// (the owner, D-097), also in spare time.
	if e.Media {
		if _, err := media.QueueAuthorAvatars(ctx, e.Pool, slices.Collect(maps.Keys(authors)), now); err != nil {
			return stored, fresh, freshReplies, err
		}
	}
	return stored, fresh, freshReplies, nil
}

func nz(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func countOf(c ytparse.Count) (*int64, *string) {
	if !c.OK {
		return nil, nil
	}
	v, t := c.Min, c.Text
	return &v, &t
}

func badgesJSON(c ytparse.Comment) []byte {
	if !c.AuthorVerified && c.AuthorBadge == "" {
		return nil
	}
	b, _ := json.Marshal(map[string]any{"verified": c.AuthorVerified, "member": c.AuthorBadge})
	return b
}

func (e *Engine) age(v video) time.Duration {
	if !v.hasPublished {
		return 0
	}
	return e.now().Sub(v.published)
}

// scan is the newest-first scan; the first one reads everything.
func (e *Engine) scan(ctx context.Context, j queue.Job) (time.Time, error) {
	v, listed, err := e.loadVideo(ctx, j.EntityID)
	if err != nil || !listed {
		return time.Time{}, err
	}
	if e.Sup != nil && (e.Sup.Suppressed(privacy.Video, v.id) || e.Sup.Suppressed(privacy.Channel, v.channelID)) {
		return time.Time{}, nil
	}
	if v.removed {
		return time.Time{}, nil // should it come back, its own check starts them again
	}
	first := !v.everRead
	age := e.age(v)
	var last *lastCount
	if first && e.restLater(v) {
		v.newest = e.FirstComments
	}
	if !first {
		if last, err = e.lastCount(ctx, v.id); err != nil {
			return time.Time{}, err
		}
		if last != nil && e.SkipByCount && v.hot && e.counted(v) && e.now().Sub(last.at) < countTrust {
			v.skipAt = &last.count
		} else if e.lightNow(v, last) {
			v.skipAt, v.light = &last.count, true
		}
		if v.api, err = e.apiCount(ctx, v.id); err != nil {
			return time.Time{}, err
		}
	}
	res, err := e.read(ctx, v, !first)
	if errors.Is(err, errGone) {
		next, err := e.nextScan(ctx, j, v, age)
		if err == nil {
			e.gone(ctx, j, v) // after nextScan, which may put the video's own check later
		}
		return next, err
	}
	if err != nil {
		return time.Time{}, err
	}
	if res.skipped {
		if v.light {
			e.countStopped(v, last, res)
		} else if e.Metrics != nil {
			e.Metrics.Add("yt_comment_scans_skipped_total", "Comment scans that stopped after one page: YouTube's comment count had not changed", nil, 1)
		}
		return e.nextScan(ctx, j, v, age)
	}
	if res.left {
		// Before the reading is recorded, so that the rest can't be forgotten.
		if err := e.readRestLater(ctx, v); err != nil {
			return time.Time{}, err
		}
	}
	pct, err := e.finish(ctx, v, res, first)
	if err != nil {
		return time.Time{}, err
	}
	if err := e.keepCount(ctx, v, first, last, res); err != nil {
		return time.Time{}, err
	}
	if !first {
		if err := e.checkedAPI(ctx, v, v.api, res); err != nil {
			return time.Time{}, err
		}
	}
	if first {
		// The first full sweep at the plan's age (7 or 30 days).
		if s := policy.NextSweep(v.tier, age); s > 0 {
			due := e.now()
			if v.hasPublished {
				due = v.published.Add(s)
			}
			if _, err := queue.Ensure(ctx, e.Pool, queue.KindSweep, v.id, v.channelID, queue.P2, due); err != nil {
				return time.Time{}, err
			}
		}
	}
	if res.complete && pct < 90 && res.displayed.Min >= 20 {
		e.Log.Warn("comments below 90% complete; a full sweep is queued", "video", v.id, "complete_pct", int(pct))
		if err := queue.Put(ctx, e.Pool, queue.KindSweep, v.id, v.channelID, queue.P2, e.now().Add(time.Hour)); err != nil {
			return time.Time{}, err
		}
	}
	return e.nextScan(ctx, j, v, age)
}

// interval is how long after a scan a video's or post's comments are scanned
// again, by its age. 0: never.
func (e *Engine) interval(v video, age time.Duration) time.Duration {
	d := policy.CommentScan(v.tier, age)
	if v.hot {
		d = policy.HotCommentScan(age)
	}
	if e.Stretch != nil {
		d = policy.Stretch(d, v.tier, e.Stretch())
	}
	return d
}

// nextScan is when a video's or post's comments are scanned again, by its
// age.
func (e *Engine) nextScan(ctx context.Context, j queue.Job, v video, age time.Duration) (time.Time, error) {
	d := e.interval(v, age)
	if d == 0 {
		return time.Time{}, nil // past the plan's last late-comment scan
	}
	// New comments (P1) while it is new, refreshes (P2) after (D-052).
	prio := queue.ScanPriority(age)
	if v.hot && age < policy.HotCommentsFor {
		prio = queue.P1
	}
	if err := queue.Reprioritize(ctx, e.Pool, j, prio); err != nil {
		return time.Time{}, err
	}
	next := e.now().Add(d)
	if e.Videos != nil && v.kind == "video" {
		e.Videos.ScanDue(ctx, v.id, next)
	}
	return next, nil
}

// countTrust is how long after a full scan an unchanged comment count may
// stand for "nothing new": a comment deleted and one added leave the count
// as it was, so a full scan still comes at least this often.
const countTrust = 4 * time.Hour

// errGone: the page a check of a video's comments opened holds no video. It
// says nothing about the comments: they are neither read nor missed.
var errGone = errors.New("comments: the page holds no video")

// goneSweep is how long after such a page a full re-read is tried again. By
// then the video's own two checks, an hour apart, have decided.
const goneSweep = 24 * time.Hour

// gone counts a check that met errGone, and has the video's own check look.
func (e *Engine) gone(ctx context.Context, j queue.Job, v video) {
	if e.Metrics != nil {
		e.Metrics.Add("yt_comment_checks_gone_total",
			"Checks (comments) and full re-reads (sweep) of videos' comments whose page held no video: the video's own check is brought forward, and the comments stay as they are",
			map[string]string{"kind": j.Kind}, 1)
	}
	if e.Videos != nil {
		e.Videos.Gone(ctx, v.id)
	}
}

// sweep reads everything and counts known comments that were not found: not
// those of a video that is gone or has its comments switched off, which
// YouTube shows none of.
func (e *Engine) sweep(ctx context.Context, j queue.Job) (time.Time, error) {
	v, listed, err := e.loadVideo(ctx, j.EntityID)
	if err != nil || !listed {
		return time.Time{}, err
	}
	if e.Sup != nil && (e.Sup.Suppressed(privacy.Video, v.id) || e.Sup.Suppressed(privacy.Channel, v.channelID)) {
		return time.Time{}, nil
	}
	if v.removed {
		return e.nextSweep(v), nil // the later one stays, should the video come back
	}
	res, err := e.read(ctx, v, false)
	if errors.Is(err, errGone) {
		e.gone(ctx, j, v)
		return e.now().Add(goneSweep), nil
	}
	if err != nil {
		return time.Time{}, err
	}
	if res.complete && !res.capped && !res.noSection {
		if err := e.markMissing(ctx, v.id, res.seen); err != nil {
			return time.Time{}, err
		}
	}
	if _, err := e.finish(ctx, v, res, true); err != nil {
		return time.Time{}, err
	}
	return e.nextSweep(v), nil
}

// nextSweep is when a video's comments are read again in full. Zero: never.
func (e *Engine) nextSweep(v video) time.Time {
	if s := policy.NextSweep(v.tier, e.age(v)); s > 0 && v.hasPublished {
		return v.published.Add(s)
	}
	return time.Time{}
}

// markMissing: a known comment not found in a complete sweep is missed;
// the second miss in a row marks it deleted (kept, D18).
func (e *Engine) markMissing(ctx context.Context, videoID string, seen map[string]bool) error {
	rows, err := e.Pool.Query(ctx, `SELECT id FROM comments WHERE parent_kind = 'video' AND parent_id = $1 AND deleted_at IS NULL`, videoID)
	if err != nil {
		return err
	}
	var missing []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		if !seen[id] {
			missing = append(missing, id)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil || len(missing) == 0 {
		return err
	}
	now := e.now()
	ev := outbox.New(ctx, now)
	return pgx.BeginFunc(ctx, e.Pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE comments SET missed_sweeps = missed_sweeps + 1,
			deleted_at = CASE WHEN missed_sweeps + 1 >= 2 THEN $2::timestamptz ELSE NULL END
			WHERE id = ANY($1)`, missing, now); err != nil {
			return err
		}
		_, err := ev.Content(ctx, tx, outbox.Comments, missing...) // deletions, on the second miss
		return err
	})
}

// scanPost reads a community post's comments: everything the first time,
// then newest-first scans at the post's age interval (posts get no sweeps).
func (e *Engine) scanPost(ctx context.Context, j queue.Job) (time.Time, error) {
	v, listed, err := e.loadPost(ctx, j.EntityID)
	if err != nil || !listed {
		return time.Time{}, err
	}
	if e.Sup != nil && (e.Sup.Suppressed(privacy.Post, v.id) || e.Sup.Suppressed(privacy.Channel, v.channelID)) {
		return time.Time{}, nil
	}
	if _, err := e.read(ctx, v, v.everRead); err != nil {
		return time.Time{}, err
	}
	if _, err := e.Pool.Exec(ctx, `UPDATE posts SET comments_read_at = $2 WHERE id = $1`, v.id, e.now()); err != nil {
		return time.Time{}, err
	}
	return e.nextScan(ctx, j, v, e.age(v))
}
