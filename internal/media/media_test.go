package media_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/db/dbtest"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/innertube"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/media"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/policy"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/privacy"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/proxypool"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/queue"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/registry"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/worker"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/writer"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/ytparse"
)

const ch = "UCfakeMEDIACHANNEL000001"

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

// images is a fake image CDN.
type images struct {
	files   map[string]string // URL → body ("" with ct "404": not found)
	refused map[string]bool   // URLs that every address is refused
	ct      string
	calls   []string
}

func (f *images) Image(_ context.Context, u string) (*innertube.Response, error) {
	f.calls = append(f.calls, u)
	if f.refused[u] {
		return nil, fmt.Errorf("%w: %w (HTTP 403)", proxypool.ErrPictureRefused, innertube.ErrBlocked)
	}
	body, ok := f.files[u]
	if !ok {
		return nil, innertube.ErrNotFound
	}
	h := http.Header{}
	h.Set("Content-Type", f.ct)
	return &innertube.Response{Status: 200, Header: h, Body: []byte(body)}, nil
}

func count(t *testing.T, pool *pgxpool.Pool, sql string, args ...any) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func files(t *testing.T, dir string) int {
	n := 0
	_ = filepath.Walk(dir, func(_ string, fi os.FileInfo, _ error) error {
		if fi != nil && !fi.IsDir() {
			n++
		}
		return nil
	})
	return n
}

// A held kind (the owner, D-052: "Not now for thumbnails") is kept queued
// and comes back in a week, with no request and nothing stored; other kinds
// download as before.
func TestHeldKindIsNotDownloaded(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	now := time.Date(2026, 11, 12, 1, 0, 0, 0, time.UTC)
	if err := registry.List(ctx, pool, nil, ch, registry.Input{Input: ch, Tier: policy.B}); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	img := &images{ct: "image/jpeg", files: map[string]string{
		"https://i.ytimg.com/vi/fakeMv1/hqdefault.jpg": "thumb-one",
		"https://yt3.ggpht.com/fakeavatar=s900":        "avatar-one",
	}}
	hold, err := media.ParseHold("thumb")
	if err != nil {
		t.Fatal(err)
	}
	svc := &media.Service{Pool: pool, Images: img, Store: media.FileStore{Dir: dir}, Log: quiet, Now: func() time.Time { return now }, Hold: hold}
	wr := &writer.Writer{Pool: pool, Media: true, Now: func() time.Time { return now }}
	if _, err := wr.Listed(ctx, ch, ytparse.VideoItem{VideoID: "fakeMv1", Title: "t"}); err != nil {
		t.Fatal(err)
	}
	if _, err := wr.Channel(ctx, writer.Channel{ID: ch, Title: "c", AvatarURL: "//yt3.ggpht.com/fakeavatar=s900"}); err != nil {
		t.Fatal(err)
	}
	run := func(entity string) time.Time {
		t.Helper()
		next, err := svc.Handlers()[queue.KindMedia](ctx, queue.Job{Kind: queue.KindMedia, EntityID: entity, Attempts: 1})
		if err != nil {
			t.Fatalf("%s: %v", entity, err)
		}
		return next
	}
	if next := run("thumb:fakeMv1"); !next.Equal(now.Add(media.HoldRecheck)) {
		t.Errorf("held thumbnail comes back at %v, want in a week", next)
	}
	if len(img.calls) != 0 || files(t, dir) != 0 || count(t, pool, `SELECT count(*) FROM media WHERE kind = 'thumb'`) != 0 {
		t.Errorf("a held thumbnail must not be downloaded or stored: %d requests, %d files", len(img.calls), files(t, dir))
	}
	run("avatar:" + ch)
	if len(img.calls) != 1 || count(t, pool, `SELECT count(*) FROM media WHERE kind = 'avatar'`) != 1 {
		t.Errorf("avatars are not held: %d requests", len(img.calls))
	}
	if h, err := media.ParseHold(""); err != nil || len(h) != 0 {
		t.Errorf("empty hold: %v %v", h, err)
	}
	if _, err := media.ParseHold("thumb,poster"); err == nil {
		t.Error("an unknown kind must be refused")
	}
}

// Commenters' profile pictures (the owner, D-097): every commenter's is
// downloaded once, at AuthorAvatarPx, and again only when the picture
// changes (another size or image host is not a change); a missing one is
// remembered, so the next comment doesn't ask again.
func TestCommenterAvatars(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)
	const (
		one     = "UCfakeMEDIAcommenter0001"
		missing = "UCfakeMEDIAcommenter0002"
		bare    = "UCfakeMEDIAcommenter0003"
	)
	if _, err := pool.Exec(ctx, `INSERT INTO authors (id, last_seen, avatar_url) VALUES
		($1, now(), 'https://yt3.ggpht.com/fakecommenter1=s88-c-k-c0x00ffffff-no-rj'),
		($2, now(), 'https://yt3.ggpht.com/fakecommenter2=s88-c-k-c0x00ffffff-no-rj'), ($3, now(), NULL)`,
		one, missing, bare); err != nil {
		t.Fatal(err)
	}
	img := &images{ct: "image/jpeg", files: map[string]string{
		"https://yt3.ggpht.com/fakecommenter1=s176-c-k-c0x00ffffff-no-rj":    "commenter-one",
		"https://yt3.ggpht.com/fakecommenter1new=s176-c-k-c0x00ffffff-no-rj": "commenter-one-new",
	}}
	clock := now
	svc := &media.Service{Pool: pool, Images: img, Store: media.FileStore{Dir: t.TempDir()}, Log: quiet, Now: func() time.Time { return clock }}
	queued := func() int {
		t.Helper()
		n, err := media.QueueAuthorAvatars(ctx, pool, []string{one, missing, bare, "UCfakeMEDIAnobody000001"}, clock)
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	run := func(id string) {
		t.Helper()
		next, err := svc.Handlers()[queue.KindMedia](ctx, queue.Job{Kind: queue.KindMedia, EntityID: "author_avatar:" + id, Attempts: 1})
		if err != nil || !next.IsZero() {
			t.Fatalf("%s: next %v, err %v", id, next, err)
		}
		if err := queue.Done(ctx, pool, queue.Job{Kind: queue.KindMedia, EntityID: "author_avatar:" + id}, next); err != nil {
			t.Fatal(err)
		}
	}

	if n := queued(); n != 2 {
		t.Fatalf("queued %d, want the two commenters with a picture", n)
	}
	if n := count(t, pool, `SELECT count(*) FROM schedule WHERE kind = 'media' AND entity_id LIKE 'author_avatar:%' AND priority = 4`); n != 2 {
		t.Errorf("%d jobs, want 2 in spare time (P4)", n)
	}
	run(one)
	run(missing)
	if strings.Join(img.calls, " ") != "https://yt3.ggpht.com/fakecommenter1=s176-c-k-c0x00ffffff-no-rj https://yt3.ggpht.com/fakecommenter2=s176-c-k-c0x00ffffff-no-rj" {
		t.Errorf("each picture is asked for once, at %d px: %v", media.AuthorAvatarPx, img.calls)
	}
	if n := count(t, pool, `SELECT count(*) FROM media WHERE kind = 'author_avatar' AND entity_id = $1`, one); n != 1 {
		t.Error("the commenter's picture is stored")
	}
	if n := count(t, pool, `SELECT count(*) FROM event_outbox WHERE kind = 'media' AND entity_id LIKE 'author_avatar:' || $1 || ':%'`, one); n != 1 {
		t.Error("and goes out as media (content.media)")
	}
	if n := count(t, pool, `SELECT count(*) FROM author_avatar_checks WHERE author_id = $1 AND NOT found`, missing); n != 1 {
		t.Error("a missing picture is remembered")
	}

	// Nothing new: nothing queued, even for the missing one.
	if n := queued(); n != 0 {
		t.Errorf("queued %d again", n)
	}
	// The same picture at another size, from another image host (the
	// channel page's), is not a change.
	if _, err := pool.Exec(ctx, `UPDATE authors SET avatar_url = 'https://yt3.googleusercontent.com/fakecommenter1=s900-c-k-c0x00ffffff-no-rj'
		WHERE id = $1`, one); err != nil {
		t.Fatal(err)
	}
	if n := queued(); n != 0 {
		t.Errorf("another size of the same picture queued %d", n)
	}
	// A new picture is.
	if _, err := pool.Exec(ctx, `UPDATE authors SET avatar_url = 'https://yt3.ggpht.com/fakecommenter1new=s88-c-k-c0x00ffffff-no-rj'
		WHERE id = $1`, one); err != nil {
		t.Fatal(err)
	}
	clock = now.Add(time.Hour)
	if n := queued(); n != 1 {
		t.Fatalf("a new picture queued %d, want 1", n)
	}
	run(one)
	if n := count(t, pool, `SELECT count(*) FROM media WHERE kind = 'author_avatar' AND entity_id = $1`, one); n != 2 || len(img.calls) != 3 {
		t.Errorf("the new picture is stored beside the old: %d rows, %d requests", n, len(img.calls))
	}
	// A job for a picture already stored makes no request.
	if _, err := pool.Exec(ctx, `DELETE FROM author_avatar_checks`); err != nil {
		t.Fatal(err)
	}
	run(one)
	if len(img.calls) != 3 || count(t, pool, `SELECT count(*) FROM author_avatar_checks WHERE author_id = $1 AND found`, one) != 1 {
		t.Errorf("an already stored picture is not asked for again: %d requests", len(img.calls))
	}
}

// A picture that YouTube refuses to every address (the owner, 25 December:
// "refused pictures are set aside") waits a day, then a week, and is then
// given up like one that doesn't exist, until it changes. A new comment
// doesn't bring it forward.
func TestRefusedPictureIsSetAside(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	now := time.Now()
	const id = "UCfakeMEDIArefused000001"
	if _, err := pool.Exec(ctx, `INSERT INTO authors (id, last_seen, avatar_url)
		VALUES ($1, now(), 'https://yt3.ggpht.com/fakerefused=s88-c-k-c0x00ffffff-no-rj')`, id); err != nil {
		t.Fatal(err)
	}
	img := &images{ct: "image/jpeg", files: map[string]string{"https://yt3.ggpht.com/fakechanged=s176-c-k-c0x00ffffff-no-rj": "new"},
		refused: map[string]bool{"https://yt3.ggpht.com/fakerefused=s176-c-k-c0x00ffffff-no-rj": true}}
	svc := &media.Service{Pool: pool, Images: img, Store: media.FileStore{Dir: t.TempDir()}, Log: quiet}
	comment := func() int { // a new comment by the same account
		t.Helper()
		n, err := media.QueueAuthorAvatars(ctx, pool, []string{id}, now)
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	try := func(failures int) (time.Time, error) {
		return svc.Handlers()[queue.KindMedia](ctx, queue.Job{Kind: queue.KindMedia, EntityID: "author_avatar:" + id, Attempts: failures + 1, Failures: failures})
	}
	if n := comment(); n != 1 {
		t.Fatalf("queued %d, want 1", n)
	}
	for failures, want := range []time.Duration{24 * time.Hour, 7 * 24 * time.Hour} {
		_, err := try(failures)
		var later *worker.Later
		if !errors.As(err, &later) || later.Wait != want || !strings.Contains(err.Error(), "HTTP 403") {
			t.Fatalf("try %d: %v; want a wait of %v and the status", failures+1, err, want)
		}
		if _, err := queue.FailFor(ctx, pool, queue.Job{Kind: queue.KindMedia, EntityID: "author_avatar:" + id}, err, true, later.Wait); err != nil {
			t.Fatal(err)
		}
		comment()
		if n := count(t, pool, `SELECT count(*) FROM schedule WHERE entity_id = 'author_avatar:' || $1 AND failures = $2
			AND due_at BETWEEN $3::timestamptz - interval '1 hour' AND $3::timestamptz + interval '1 hour'`, id, failures+1, now.Add(want)); n != 1 {
			t.Errorf("try %d: a new comment must not bring the picture forward", failures+1)
		}
	}
	next, err := try(2)
	if err != nil || !next.IsZero() {
		t.Fatalf("third refusal: next %v, err %v; want the job done", next, err)
	}
	if err := queue.Done(ctx, pool, queue.Job{Kind: queue.KindMedia, EntityID: "author_avatar:" + id}, next); err != nil {
		t.Fatal(err)
	}
	if n := count(t, pool, `SELECT count(*) FROM author_avatar_checks WHERE author_id = $1 AND NOT found`, id); n != 1 || comment() != 0 {
		t.Error("a picture given up is remembered, and not asked for again")
	}
	if _, err := pool.Exec(ctx, `UPDATE authors SET avatar_url = 'https://yt3.ggpht.com/fakechanged=s88-c-k-c0x00ffffff-no-rj' WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	if n := comment(); n != 1 {
		t.Errorf("a changed picture queued %d, want 1", n)
	}
	if _, err := try(0); err != nil || count(t, pool, `SELECT count(*) FROM media WHERE entity_id = $1`, id) != 1 {
		t.Errorf("the changed picture is stored: %v", err)
	}
}

func TestAvatarKeyAndSize(t *testing.T) {
	for _, c := range []struct{ in, key, sized string }{
		{"https://yt3.ggpht.com/ytc/AIdro_fake1=s88-c-k-c0x00ffffff-no-rj", "/ytc/AIdro_fake1",
			"https://yt3.ggpht.com/ytc/AIdro_fake1=s176-c-k-c0x00ffffff-no-rj"},
		{"https://yt3.googleusercontent.com/ytc/AIdro_fake1=s900-c-k-c0x00ffffff-no-rj", "/ytc/AIdro_fake1",
			"https://yt3.googleusercontent.com/ytc/AIdro_fake1=s176-c-k-c0x00ffffff-no-rj"},
		{"//yt3.ggpht.com/fake-Pic_2=s48", "/fake-Pic_2", "https://yt3.ggpht.com/fake-Pic_2=s176"},
		{"https://yt3.ggpht.com/-fakeA/AAAAAAAAAAI/AAAAAAAAAAA/fakeB/s88-c-k-no-mo-rj-c0xffffff/photo.jpg",
			"/-fakeA/AAAAAAAAAAI/AAAAAAAAAAA/fakeB/photo.jpg",
			"https://yt3.ggpht.com/-fakeA/AAAAAAAAAAI/AAAAAAAAAAA/fakeB/s176-c-k-no-mo-rj-c0xffffff/photo.jpg"},
		{"https://yt3.ggpht.com/fakeplain", "/fakeplain", "https://yt3.ggpht.com/fakeplain"},
		{"", "", ""},
		{"not a url", "", "not a url"},
	} {
		if got := media.AvatarKey(c.in); got != c.key {
			t.Errorf("AvatarKey(%q) = %q, want %q", c.in, got, c.key)
		}
		if got := media.AvatarSized(c.in, media.AuthorAvatarPx); got != c.sized {
			t.Errorf("AvatarSized(%q) = %q, want %q", c.in, got, c.sized)
		}
	}
	if !slices.Contains(media.HandoffKinds, media.AuthorAvatar) {
		t.Error("commenters' pictures are handed to analysis like channels' (D-097)")
	}
}

func TestMediaJobs(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	now := time.Date(2026, 11, 3, 12, 0, 0, 0, time.UTC)
	if err := registry.List(ctx, pool, nil, ch, registry.Input{Input: ch, Tier: policy.B}); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	img := &images{ct: "image/jpeg", files: map[string]string{
		"https://i.ytimg.com/vi/fakeMv1/hqdefault.jpg": "thumb-one",
		"https://yt3.ggpht.com/fakeavatar=s900":        "avatar-one",
	}}
	k, _ := privacy.NewKeyer([]byte("test-secret-0123456789abcdef-0123456789"))
	sup := privacy.NewSuppressor(k)
	svc := &media.Service{Pool: pool, Images: img, Store: media.FileStore{Dir: dir}, Sup: sup, Log: quiet, Now: func() time.Time { return now }}
	run := func(entity string) time.Time {
		t.Helper()
		next, err := svc.Handlers()[queue.KindMedia](ctx, queue.Job{Kind: queue.KindMedia, EntityID: entity, Attempts: 1})
		if err != nil {
			t.Fatalf("%s: %v", entity, err)
		}
		return next
	}

	// The writer queues a thumbnail for a new video (at P4 until the
	// video's first reading moves it up), and the avatar when the channel's
	// picture is first seen or changes: at P2, with its channel (D-061).
	wr := &writer.Writer{Pool: pool, Media: true, Now: func() time.Time { return now }}
	if isNew, err := wr.Listed(ctx, ch, ytparse.VideoItem{VideoID: "fakeMv1", Title: "t"}); err != nil || !isNew {
		t.Fatalf("listed: %v %v", isNew, err)
	}
	if _, err := wr.Channel(ctx, writer.Channel{ID: ch, Title: "c", AvatarURL: "//yt3.ggpht.com/fakeavatar=s900"}); err != nil {
		t.Fatal(err)
	}
	if n := count(t, pool, `SELECT count(*) FROM schedule WHERE kind = 'media' AND entity_id = 'thumb:fakeMv1' AND priority = 4`); n != 1 {
		t.Fatal("a new video's thumbnail is queued at first sight")
	}
	if n := count(t, pool, `SELECT count(*) FROM schedule WHERE kind = 'media' AND entity_id = 'avatar:`+ch+`' AND priority = 2
		AND channel_id = $1 AND tier_rank = 1`, ch); n != 1 {
		t.Fatal("a listed channel's new avatar is queued at P2 with its channel (tier B's rank)")
	}

	// Thumbnail: stored by content, read again after a week.
	if next := run("thumb:fakeMv1"); !next.Equal(now.Add(media.ThumbRecheck)) {
		t.Errorf("thumbnail recheck at %v, want a week after first seen", next)
	}
	var key, chID string
	if err := pool.QueryRow(ctx, `SELECT object_key, channel_id FROM media WHERE kind = 'thumb' AND entity_id = 'fakeMv1'`).Scan(&key, &chID); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(key, "media/thumb/fakeMv1/") || !strings.HasSuffix(key, ".jpg") || chID != ch {
		t.Errorf("key %q channel %q", key, chID)
	}
	if b, err := (media.FileStore{Dir: dir}).Get(ctx, key); err != nil || string(b) != "thumb-one" {
		t.Errorf("stored %q %v", b, err)
	}
	run("thumb:fakeMv1") // same picture: nothing new stored
	if n := files(t, dir); n != 1 {
		t.Errorf("%d files; an unchanged picture is stored once", n)
	}
	img.files["https://i.ytimg.com/vi/fakeMv1/hqdefault.jpg"] = "thumb-two"
	run("thumb:fakeMv1")
	if n := count(t, pool, `SELECT count(*) FROM media WHERE kind = 'thumb'`); n != 2 || files(t, dir) != 2 {
		t.Errorf("a changed thumbnail is kept as a new version (D26): %d rows", n)
	}

	// Avatar: a protocol-relative URL is read over https; once stored, the
	// same URL is not downloaded again.
	if next := run("avatar:" + ch); !next.IsZero() {
		t.Errorf("an avatar job ends once stored: %v", next)
	}
	calls := len(img.calls)
	run("avatar:" + ch)
	if len(img.calls) != calls {
		t.Error("an avatar already stored from the same URL must not be fetched again")
	}
	if n := count(t, pool, `SELECT count(*) FROM media WHERE kind = 'avatar' AND source_url = 'https://yt3.ggpht.com/fakeavatar=s900'`); n != 1 {
		t.Errorf("avatar rows %d", n)
	}

	// A brand-new video whose thumbnail is not there yet: try again in an hour.
	if _, err := wr.Listed(ctx, ch, ytparse.VideoItem{VideoID: "fakeMv2", Title: "t"}); err != nil {
		t.Fatal(err)
	}
	if next := run("thumb:fakeMv2"); !next.Equal(now.Add(time.Hour)) {
		t.Errorf("missing new thumbnail: next %v", next)
	}

	// Not an image: an error, nothing stored.
	img.ct = "text/html"
	img.files["https://i.ytimg.com/vi/fakeMv2/hqdefault.jpg"] = "<html>"
	if _, err := svc.Handlers()[queue.KindMedia](ctx, queue.Job{Kind: queue.KindMedia, EntityID: "thumb:fakeMv2"}); err == nil {
		t.Error("an HTML answer must not be stored as an image")
	}
	img.ct = "image/jpeg"

	// Junk and erased items are dropped without a request.
	calls = len(img.calls)
	if next := run("thumb:../../etc"); !next.IsZero() {
		t.Error("a bad ID is dropped")
	}
	if err := sup.Add(ctx, pool, privacy.Video, "fakeMv2", "test", nil); err != nil {
		t.Fatal(err)
	}
	if next := run("thumb:fakeMv2"); !next.IsZero() || len(img.calls) != calls {
		t.Error("an erased video's thumbnail must not be fetched")
	}

	keys, err := media.Keys(ctx, pool, privacy.Channel, ch)
	if err != nil || len(keys) != 3 {
		t.Errorf("a channel's images (avatar and thumbnails): %v %v", keys, err)
	}
}

// D-061: a new video's first thumbnail runs at P1 and its recheck a week
// on at P3; a thumbnail first read in spare time keeps P4 for its recheck.
func TestThumbnailRecheckPriority(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	now := time.Date(2026, 11, 13, 12, 0, 0, 0, time.UTC)
	if err := registry.List(ctx, pool, nil, ch, registry.Input{Input: ch, Tier: policy.A}); err != nil {
		t.Fatal(err)
	}
	img := &images{ct: "image/jpeg", files: map[string]string{
		"https://i.ytimg.com/vi/fakeMnew/hqdefault.jpg": "new", "https://i.ytimg.com/vi/fakeMold/hqdefault.jpg": "old"}}
	svc := &media.Service{Pool: pool, Images: img, Store: media.FileStore{Dir: t.TempDir()}, Log: quiet, Now: func() time.Time { return now }}
	for _, v := range []string{"fakeMnew", "fakeMold"} {
		if _, err := pool.Exec(ctx, `INSERT INTO videos (id, channel_id, kind, first_seen) VALUES ($1, $2, 'video', $3)`, v, ch, now); err != nil {
			t.Fatal(err)
		}
	}
	if err := media.QueueFor(ctx, pool, media.Thumb, "fakeMnew", ch, media.FirstThumbPriority(time.Hour), now); err != nil {
		t.Fatal(err)
	}
	if err := media.Queue(ctx, pool, media.Thumb, "fakeMold", now); err != nil {
		t.Fatal(err)
	}
	if n := count(t, pool, `SELECT count(*) FROM schedule WHERE entity_id = 'thumb:fakeMnew' AND priority = 1 AND tier_rank = 0`); n != 1 {
		t.Fatal("a new video's first thumbnail runs at P1, tier A first")
	}
	for _, c := range []struct {
		video string
		prio  int
		want  int
	}{{"fakeMnew", queue.P1, queue.P3}, {"fakeMold", queue.P4, queue.P4}} {
		j := queue.Job{Kind: queue.KindMedia, EntityID: "thumb:" + c.video, ChannelID: ch, Priority: c.prio, Attempts: 1}
		next, err := svc.Handlers()[queue.KindMedia](ctx, j)
		if err != nil || !next.Equal(now.Add(media.ThumbRecheck)) {
			t.Fatalf("%s: next %v, %v", c.video, next, err)
		}
		if n := count(t, pool, `SELECT count(*) FROM schedule WHERE entity_id = $1 AND priority = $2`, "thumb:"+c.video, c.want); n != 1 {
			t.Errorf("%s: the recheck should be at P%d", c.video, c.want)
		}
	}
	if media.FirstThumbPriority(0) != queue.P1 || media.FirstThumbPriority(3*24*time.Hour) != queue.P3 {
		t.Error("first thumbnails: P1 while new (an unknown age counts as new), P3 for backfilled videos")
	}
}

// Community post images (fix 21): the writer stores a post's image
// addresses and queues one job, which downloads each image not stored yet;
// a page that shows no images keeps the stored ones.
func TestPostImages(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	now := time.Date(2026, 11, 13, 12, 0, 0, 0, time.UTC)
	if err := registry.List(ctx, pool, nil, ch, registry.Input{Input: ch, Tier: policy.B}); err != nil {
		t.Fatal(err)
	}
	const post = "UgkxFAKEMEDIAPOST01"
	a, b, c := "https://yt3.ggpht.com/fakepostA=s1080", "https://yt3.ggpht.com/fakepostB=s1080", "https://yt3.ggpht.com/fakepostC=s1080"
	dir := t.TempDir()
	img := &images{ct: "image/jpeg", files: map[string]string{a: "post-a", b: "post-b", c: "post-c"}}
	svc := &media.Service{Pool: pool, Images: img, Store: media.FileStore{Dir: dir}, Log: quiet, Now: func() time.Time { return now }}
	run := func() time.Time {
		t.Helper()
		next, err := svc.Handlers()[queue.KindMedia](ctx, queue.Job{Kind: queue.KindMedia, EntityID: media.JobID(media.PostImage, post), Attempts: 1})
		if err != nil {
			t.Fatal(err)
		}
		return next
	}
	wr := &writer.Writer{Pool: pool, Media: true, Now: func() time.Time { return now }}
	write := func(images ...string) {
		t.Helper()
		if _, err := wr.Post(ctx, ch, ytparse.Post{ID: post, ChannelID: ch, Text: "fake post", HasImage: len(images) > 0, Images: images}); err != nil {
			t.Fatal(err)
		}
	}

	write(a, b)
	if n := count(t, pool, `SELECT count(*) FROM posts WHERE id = $1 AND image_urls = $2`, post, []string{a, b}); n != 1 {
		t.Fatal("the post's image addresses are stored, in order")
	}
	if n := count(t, pool, `SELECT count(*) FROM schedule WHERE kind = 'media' AND entity_id = $1 AND priority = 4`, "post_image:"+post); n != 1 {
		t.Fatalf("post image jobs queued: %d, want 1 at P4", n)
	}
	if next := run(); !next.IsZero() {
		t.Errorf("a post image job ends once its images are stored: %v", next)
	}
	if n := count(t, pool, `SELECT count(*) FROM media WHERE kind = 'post_image' AND entity_id = $1 AND channel_id = $2
		AND object_key LIKE 'media/post_image/' || $1 || '/%'`, post, ch); n != 2 || files(t, dir) != 2 || len(img.calls) != 2 {
		t.Fatalf("%d rows, %d files, %d requests; want each of the 2 images once", n, files(t, dir), len(img.calls))
	}
	run()
	if len(img.calls) != 2 {
		t.Error("images already stored from the same address must not be fetched again")
	}

	write() // a page that shows no images
	if n := count(t, pool, `SELECT count(*) FROM posts WHERE id = $1 AND image_urls = $2`, post, []string{a, b}); n != 1 {
		t.Error("a page without images keeps the stored addresses")
	}
	write(a, b, c) // an image added
	run()
	if len(img.calls) != 3 || count(t, pool, `SELECT count(*) FROM media WHERE kind = 'post_image'`) != 3 {
		t.Errorf("only the new image is fetched: %d requests", len(img.calls))
	}
	// A refused image is set aside; the post's other new images still come.
	refused, d := "https://yt3.ggpht.com/fakepostR=s1080", "https://yt3.ggpht.com/fakepostD=s1080"
	img.refused, img.files[d] = map[string]bool{refused: true}, "post-d"
	write(refused, d)
	var later *worker.Later
	if _, err := svc.Handlers()[queue.KindMedia](ctx, queue.Job{Kind: queue.KindMedia, EntityID: media.JobID(media.PostImage, post), Attempts: 1}); !errors.As(err, &later) {
		t.Errorf("a post with a refused image: %v, want it set aside", err)
	}
	if n := count(t, pool, `SELECT count(*) FROM media WHERE kind = 'post_image' AND source_url = $1`, d); n != 1 {
		t.Error("a refused image must not hold up the others")
	}
	if kinds, err := media.ParseKinds("thumb,post_image"); err != nil || len(kinds) != 2 {
		t.Errorf("post_image is an image kind: %v %v", kinds, err)
	}
}

func TestLoadConfig(t *testing.T) {
	dir := t.TempDir()
	if _, err := media.Load(filepath.Join(dir, "missing.json")); err != media.ErrNotConfigured {
		t.Errorf("no settings file: %v", err)
	}
	write := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	s, err := media.Load(write("dir.json", `{"type": "dir", "dir": "`+filepath.Join(dir, "objects")+`"}`))
	if _, ok := s.(media.FileStore); err != nil || !ok {
		t.Errorf("dir store: %T %v", s, err)
	}
	ak, sk := write("ak", "testkey\n"), write("sk", "testsecret\n")
	s, err = media.Load(write("s3.json", `{"type": "s3", "endpoint": "https://objects.example", "region": "r1", "bucket": "b",
		"access_key_file": "`+ak+`", "secret_key_file": "`+sk+`"}`))
	if s3, ok := s.(*media.S3Store); err != nil || !ok || s3.AccessKey != "testkey" || s3.SecretKey != "testsecret" {
		t.Errorf("s3 store: %T %v", s, err)
	}
	if _, err := media.Load(write("plain.json", `{"type": "s3", "endpoint": "http://objects.example", "region": "r1", "bucket": "b",
		"access_key_file": "`+ak+`", "secret_key_file": "`+sk+`"}`)); err == nil {
		t.Error("a plain-http endpoint would send the keys' signatures and data unencrypted")
	}
	// The platform's keys as files (REQ-010 fix 14): endpoint (a bare
	// host gets https://), region and bucket; a file wins over a value.
	ep, rg, bk := write("S3_ENDPOINT", "objects.fake.internal\n"), write("S3_REGION", "r9\n"), write("S3_BUCKET_MEDIA", "fake-media\n")
	s, err = media.Load(write("platform.json", `{"type": "s3", "endpoint_file": "`+ep+`", "region_file": "`+rg+`", "bucket_file": "`+bk+`",
		"bucket": "ignored", "prefix": "yts/", "access_key_file": "`+ak+`", "secret_key_file": "`+sk+`"}`))
	s3, ok := s.(*media.S3Store)
	if err != nil || !ok || s3.Endpoint != "https://objects.fake.internal" || s3.Region != "r9" || s3.Bucket != "fake-media" || s3.Prefix != "yts/" {
		t.Errorf("from files: %+v %v", s, err)
	}
	if _, err := media.Load(write("missing-file.json", `{"type": "s3", "endpoint_file": "`+filepath.Join(dir, "nope")+`", "region": "r1",
		"bucket": "b", "access_key_file": "`+ak+`", "secret_key_file": "`+sk+`"}`)); err == nil {
		t.Error("a missing endpoint file must be an error")
	}
}

// Plain http is accepted only to this machine or a service inside the
// cluster (the platform's Garage, D-090), judged by the host itself, never
// by how the address starts or ends.
func TestEndpointRule(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	ak, sk := write("ak", "testkey"), write("sk", "testsecret")
	open := func(endpoint string) (media.Store, error) {
		// As the platform gives it: a file (S3_ENDPOINT).
		return media.Open(media.Config{Type: "s3", EndpointFile: write("S3_ENDPOINT", endpoint+"\n"), Region: "fra1", Bucket: "b",
			AccessKeyFile: ak, SecretKeyFile: sk})
	}
	for endpoint, want := range map[string]string{
		"http://s3.data.svc:3900":               "http://s3.data.svc:3900",
		"http://s3.data.svc":                    "http://s3.data.svc",
		"http://s3.data.svc.cluster.local:3900": "http://s3.data.svc.cluster.local:3900",
		"http://S3.Data.SVC:3900/":              "http://S3.Data.SVC:3900/",
		"http://localhost:9000":                 "http://localhost:9000",
		"http://127.0.0.1:9000":                 "http://127.0.0.1:9000",
		"https://objects.example":               "https://objects.example",
		"objects.example":                       "https://objects.example",
		"s3.data.svc:3900":                      "https://s3.data.svc:3900", // no scheme: https, as for any bare host
	} {
		s, err := open(endpoint)
		if s3, ok := s.(*media.S3Store); err != nil || !ok || s3.Endpoint != want {
			t.Errorf("%s: %+v, %v; want it accepted as %s", endpoint, s, err, want)
		}
	}
	for _, endpoint := range []string{
		"http://objects.example",
		"http://objects.example:3900",
		"http://10.43.0.12:3900",
		"http://s3.data:3900",
		"http://s3.data.svc.example",
		"http://s3.data.svc.cluster.local.example:3900",
		"http://fakesvc:3900",
		"http://objects.example/s3.data.svc",
		"http://objects.example?x=.svc",
		"http://s3.data.svc@objects.example",
		"http://localhost.example",
		"http://127.0.0.1.example",
		"http://localhost@objects.example",
		"ftp://s3.data.svc:3900",
		"http://:3900",
	} {
		if s, err := open(endpoint); err == nil {
			t.Errorf("%s was accepted: %+v", endpoint, s)
		}
	}
}

// The queue and the worker know a commenter's picture by its job's ID.
func TestAuthorAvatarJobsAreTheShares(t *testing.T) {
	for _, kind := range []string{media.Thumb, media.Avatar, media.Banner, media.AuthorAvatar, media.PostImage} {
		j := queue.Job{Kind: queue.KindMedia, EntityID: media.JobID(kind, "UCfakeCommenter")}
		if got, want := queue.IsAuthorAvatar(j), kind == media.AuthorAvatar; got != want {
			t.Errorf("%s: a commenter's picture %v, want %v", j, got, want)
		}
	}
}
