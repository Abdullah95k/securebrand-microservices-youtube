package rawscrub_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/db"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/db/dbtest"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/media"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/privacy"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/rawscrub"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/rawstore"
)

// Synthetic accounts only (fixturescan: "UCfake").
const (
	erasedCh = "UCfakeSCRUBerased0000001"
	otherCh  = "UCfakeSCRUBother00000002"
	rep      = "erased:7c1d5e9afake4b2a8d0e3f6c1a9b7e25"
	name     = "Fake Scrubbed Name"
	handle   = "fakescrubbed"
)

// Bodies as YouTube answers, cut down.
var (
	// A video by the erased account, with a comment by another.
	videoPage = `{"contents":{"twoColumnWatchNextResults":{"results":{"results":{"contents":[
 {"videoPrimaryInfoRenderer":{"title":{"runs":[{"text":"Their video title"}]}}},
 {"videoSecondaryInfoRenderer":{"owner":{"videoOwnerRenderer":{"title":{"runs":[{"text":"` + name + `","navigationEndpoint":{"browseEndpoint":{"browseId":"` + erasedCh + `","canonicalBaseUrl":"/@` + handle + `"}}}]},
   "subscriberCountText":{"simpleText":"9K subscribers"}}}}}]}}}},
 "frameworkUpdates":{"entityBatchUpdate":{"mutations":[
  {"payload":{"commentEntityPayload":{"properties":{"content":{"content":"a comment by someone else"}},
   "author":{"channelId":"` + otherCh + `","displayName":"@fakeother"}}}}]}}}`
	// The erased account's About panel: nothing but the profile.
	aboutPanel = `{"onResponseReceivedEndpoints":[{"appendContinuationItemsAction":{"continuationItems":[{"aboutChannelRenderer":{"metadata":{
 "aboutChannelViewModel":{"channelId":"` + erasedCh + `","description":"fake bio","canonicalChannelUrl":"http://www.youtube.com/@` + handle + `",
 "subscriberCountText":"9K subscribers"}}}}]}}]}`
	// Another account's video, nothing about the erased one.
	otherPage = `{"contents":{"twoColumnWatchNextResults":{"results":{"results":{"contents":[
 {"videoSecondaryInfoRenderer":{"owner":{"videoOwnerRenderer":{"title":{"runs":[{"text":"Other Name","navigationEndpoint":{"browseEndpoint":{"browseId":"` + otherCh + `"}}}]}}}}}]}}}}}`
	// A comment by the erased account under another's video.
	commentPage = `{"frameworkUpdates":{"entityBatchUpdate":{"mutations":[
  {"payload":{"commentEntityPayload":{"properties":{"content":{"content":"the erased account's comment, kept as written"}},
   "author":{"channelId":"` + erasedCh + `","displayName":"@` + handle + `","avatarThumbnailUrl":"https://yt3.ggpht.com/fakeSCRUBavatar=s48"}}}},
  {"payload":{"commentEntityPayload":{"properties":{"content":{"content":"a reply"}},
   "author":{"channelId":"` + otherCh + `","displayName":"@fakeother"}}}}]}}}`
)

type fixture struct {
	t     *testing.T
	ctx   context.Context
	store media.FileStore
	s     *rawscrub.Scrubber
}

func setup(t *testing.T) *fixture {
	pool := dbtest.New(t)
	k, _ := privacy.NewKeyer([]byte("test-secret-0123456789abcdef-0123456789"))
	store := media.FileStore{Dir: t.TempDir()}
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	return &fixture{t: t, ctx: context.Background(), store: store, s: &rawscrub.Scrubber{Pool: pool, Store: store, Keyer: k,
		Sup: privacy.NewSuppressor(k), Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Now: func() time.Time { return now }}}
}

func (f *fixture) put(key, body string) {
	f.t.Helper()
	data, err := rawstore.Encode(rawstore.Record{V: 1, At: time.Date(2026, 12, 18, 9, 0, 0, 0, time.UTC), Collector: "yts", Endpoint: "next",
		Method: "POST", URL: "https://www.youtube.com/youtubei/v1/next?prettyPrint=false", Status: 200, ContentType: "application/json", Body: body})
	if err != nil {
		f.t.Fatal(err)
	}
	if err := f.store.Put(f.ctx, key, "application/gzip", data); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) get(key string) (rawstore.Record, []byte, bool) {
	f.t.Helper()
	data, err := f.store.Get(f.ctx, key)
	if errors.Is(err, media.ErrNotFound) {
		return rawstore.Record{}, nil, false
	}
	if err != nil {
		f.t.Fatal(err)
	}
	rec, err := rawstore.Decode(data)
	if err != nil {
		f.t.Fatal(err)
	}
	return rec, data, true
}

func (f *fixture) run(budget int, want rawscrub.Result) {
	f.t.Helper()
	f.s.Budget = budget
	got, err := f.s.Run(f.ctx)
	if err != nil || got != want {
		f.t.Fatalf("Run: %+v, %v; want %+v", got, err, want)
	}
}

func (f *fixture) count(sql string) int {
	f.t.Helper()
	var n int
	if err := f.s.Pool.QueryRow(f.ctx, sql).Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	return n
}

const (
	video   = "yts/keep/2026/12/18/next/090000-aaaa.json.gz"
	about   = "yts/keep/2026/12/18/browse/090100-bbbb.json.gz"
	junk    = "yts/keep/2026/12/18/next/090200-cccc.json.gz"
	other   = "yts/keep/2026/12/19/next/090000-dddd.json.gz"
	comment = "yts/keep/2026/12/20/next/090000-eeee.json.gz"
	later   = "yts/keep/2026/12/20/next/110000-ffff.json.gz"
	expires = "yts/30d/2026/12/18/next/090000-gggg.json.gz"
)

func TestScrub(t *testing.T) {
	f := setup(t)
	f.put(video, videoPage)
	f.put(about, aboutPanel)
	if err := f.store.Put(f.ctx, junk, "application/gzip", []byte("not a raw file")); err != nil {
		t.Fatal(err)
	}
	f.put(other, otherPage)
	f.put(comment, commentPage)
	f.put(expires, commentPage)

	// Nothing erased yet: the files are read and indexed, a few a run, and
	// left as they are.
	allRead := func() time.Time {
		t.Helper()
		at, err := rawscrub.AllRead(f.ctx, f.s.Pool)
		if err != nil {
			t.Fatal(err)
		}
		return at
	}
	f.run(2, rawscrub.Result{Read: 2}) // in key order: about, video
	if !allRead().IsZero() {
		t.Error("files are left: not all read")
	}
	f.run(100, rawscrub.Result{Read: 2, Unreadable: 1})
	first := allRead()
	if first.IsZero() {
		t.Error("no file is left: all read")
	}
	f.run(100, rawscrub.Result{})
	if n := f.count(`SELECT count(*) FROM raw_files`); n != 5 {
		t.Errorf("%d files indexed; want the 5 under keep/ (not the expiring one)", n)
	}
	var st struct{ Cursor string }
	if _, err := db.GetSetting(f.ctx, f.s.Pool, "raw_scrub", &st); err != nil || st.Cursor != junk {
		t.Errorf("cursor %q, %v; want the last file of the last day that is over (%s)", st.Cursor, err, junk)
	}
	if r, err := f.s.Account(f.ctx, erasedCh, true); err != nil || r != (rawscrub.Result{Named: 3}) {
		t.Errorf("a dry run for the account: %+v, %v; want 3 files named", r, err)
	}
	_, before, _ := f.get(other)

	// The account is erased: the files naming it are rewritten, the profile
	// alone is deleted, the rest are left alone.
	var req int64
	if err := f.s.Pool.QueryRow(f.ctx, `INSERT INTO erasure_requests (kind, target_key, source) VALUES ('account', '\x01', 'contract') RETURNING id`).Scan(&req); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.Sup.AddAccount(f.ctx, f.s.Pool, erasedCh, rep, &req); err != nil {
		t.Fatal(err)
	}
	before2 := allRead()
	f.run(1, rawscrub.Result{Read: 1, Dropped: 1})
	if !allRead().Equal(before2) {
		t.Error("files naming the account are left: not all read since")
	}
	if n := f.count(`SELECT count(*) FROM erasure_requests WHERE held`); n != 1 {
		t.Error("a raw file named the account: its request must say something was held")
	}
	f.run(100, rawscrub.Result{Read: 2, Rewritten: 2})
	if !allRead().After(first) {
		t.Error("every file is read again: a newer time")
	}
	if _, _, ok := f.get(about); ok {
		t.Error("the About panel holds nothing but the profile: it must go")
	}
	rec, _, _ := f.get(video)
	for _, gone := range []string{erasedCh, name, handle, "9K subscribers"} {
		if strings.Contains(rec.Body, gone) {
			t.Errorf("%q is still in the video page:\n%s", gone, rec.Body)
		}
	}
	for _, kept := range []string{"Their video title", rep, "a comment by someone else", otherCh} {
		if !strings.Contains(rec.Body, kept) {
			t.Errorf("%q is gone from the video page:\n%s", kept, rec.Body)
		}
	}
	rec, _, _ = f.get(comment)
	if strings.Contains(rec.Body, erasedCh) || strings.Contains(rec.Body, "fakeSCRUBavatar") ||
		!strings.Contains(rec.Body, "the erased account's comment, kept as written") || !strings.Contains(rec.Body, rep) {
		t.Errorf("the comment stays as written, under the replacement, without the profile:\n%s", rec.Body)
	}
	if _, after, _ := f.get(other); !bytes.Equal(before, after) {
		t.Error("a file not naming the account was rewritten")
	}
	if rec, _, _ := f.get(expires); !strings.Contains(rec.Body, erasedCh) {
		t.Error("files under yts/30d/ expire on their own: not read")
	}
	if r, err := f.s.Account(f.ctx, erasedCh, true); err != nil || r.Named != 0 {
		t.Errorf("no file is indexed under the account any more: %+v, %v", r, err)
	}
	if n := f.count(`SELECT count(*) FROM raw_files`); n != 4 {
		t.Errorf("%d files indexed; the deleted one goes from the index", n)
	}

	// A replay changes nothing.
	_, videoBytes, _ := f.get(video)
	f.run(100, rawscrub.Result{})
	if r, err := f.s.Account(f.ctx, erasedCh, false); err != nil || r != (rawscrub.Result{}) {
		t.Errorf("the erasure again: %+v, %v; want nothing", r, err)
	}
	if _, again, _ := f.get(video); !bytes.Equal(videoBytes, again) {
		t.Error("a replay rewrote a file again")
	}

	// A file stored before the capture knew of the erasure (another
	// replica) is rewritten when it is first read.
	f.put(later, commentPage)
	f.run(100, rawscrub.Result{Read: 1, Rewritten: 1})
	if rec, _, _ := f.get(later); strings.Contains(rec.Body, erasedCh) {
		t.Errorf("a new file naming the account is rewritten:\n%s", rec.Body)
	}
}

// An erasure rewrites the files already read straight away (Account).
func TestAccount(t *testing.T) {
	f := setup(t)
	f.put(video, videoPage)
	f.put(other, otherPage)
	f.run(100, rawscrub.Result{Read: 2})
	if _, err := f.s.Sup.AddAccount(f.ctx, f.s.Pool, erasedCh, rep, nil); err != nil {
		t.Fatal(err)
	}
	if r, err := f.s.Account(f.ctx, erasedCh, false); err != nil || r != (rawscrub.Result{Named: 1, Read: 1, Rewritten: 1}) {
		t.Fatalf("Account: %+v, %v", r, err)
	}
	if rec, _, _ := f.get(video); strings.Contains(rec.Body, erasedCh) {
		t.Errorf("rewritten:\n%s", rec.Body)
	}
	// A file deleted from the bucket by hand is dropped from the index.
	if err := f.store.Delete(f.ctx, other); err != nil {
		t.Fatal(err)
	}
	if r, err := f.s.Account(f.ctx, otherCh, false); err != nil || r != (rawscrub.Result{Named: 2, Read: 1}) {
		t.Fatalf("Account (one file gone): %+v, %v", r, err)
	}
	if n := f.count(`SELECT count(*) FROM raw_files`); n != 1 {
		t.Errorf("%d files indexed; want 1", n)
	}
}

// listing calls hook before every listing of the bucket.
type listing struct {
	rawscrub.Store
	hook func()
}

func (l listing) List(ctx context.Context, prefix, after string, limit int) ([]string, error) {
	l.hook()
	return l.Store.List(ctx, prefix, after, limit)
}

// Older files copied in from another bucket lie behind the place the
// reading has reached. The runbook (§8) has it start again: it reads what it
// hasn't read, and a run under way at that moment doesn't undo it.
func TestReadingStartsAgain(t *testing.T) {
	f := setup(t)
	const copied = "yts/keep/2026/12/10/next/090000-hhhh.json.gz"
	state := func() (cursor string, allRead bool) {
		t.Helper()
		var st struct{ Cursor string }
		if _, err := db.GetSetting(f.ctx, f.s.Pool, "raw_scrub", &st); err != nil {
			t.Fatal(err)
		}
		at, err := rawscrub.AllRead(f.ctx, f.s.Pool)
		if err != nil {
			t.Fatal(err)
		}
		return st.Cursor, !at.IsZero()
	}
	restart := func() {
		t.Helper()
		if _, err := f.s.Pool.Exec(f.ctx, `UPDATE settings SET value = '{"cursor": ""}', updated_at = now() WHERE key = 'raw_scrub'`); err != nil {
			t.Fatal(err)
		}
	}
	f.put(video, videoPage)
	f.run(100, rawscrub.Result{Read: 1})
	f.put(copied, commentPage)
	f.run(100, rawscrub.Result{}) // behind the cursor: never seen

	// Started again while a run that finds a newer file is under way.
	f.put(other, otherPage)
	f.put(junk, otherPage)
	f.s.Store = listing{Store: f.store, hook: restart}
	f.run(100, rawscrub.Result{Read: 2})
	f.s.Store = f.store
	if cursor, all := state(); cursor != "" || all {
		t.Fatalf("after the run under way: cursor %q, all read %v; want the fresh start kept", cursor, all)
	}
	f.run(100, rawscrub.Result{Read: 1}) // the copied one; the others are on record
	if cursor, all := state(); cursor != junk || !all {
		t.Errorf("cursor %q, all read %v; want %s, and every file read", cursor, all, junk)
	}
	if n := f.count(`SELECT count(*) FROM raw_files WHERE key = '` + copied + `'`); n != 1 {
		t.Error("the copied file isn't on record")
	}
}
