package erasure_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/abdullah95k/securebrand-contracts/conformance"
	lifecyclev1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/lifecycle/v1"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/twmb/franz-go/pkg/kgo"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/db/dbtest"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/erasure"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/media"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/metrics"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/outbox"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/privacy"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/queue"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/rawscrub"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/rawstore"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/registry"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/xlinks"
)

// rep is the request's replacement: "yt:account:" + rep is its
// replacement_id.
const rep = "erased:0d9f4c2afake4e51a3c6f1d2e5b7a904"

// request is a valid request to erase account (a synthetic one).
func request(account string) *lifecyclev1.Erasure {
	return &lifecyclev1.Erasure{EventId: "evt-fake-er-0001", RequestId: "er-fake-0001", Platform: "yt",
		SubjectType: lifecyclev1.SubjectType_SUBJECT_TYPE_ACCOUNT, SubjectId: "yt:account:" + account,
		OwnerOrderRef: "D-098/er-fake-0001", RequestedAt: timestamppb.New(time.Date(2026, 12, 20, 15, 0, 0, 0, time.UTC)),
		Scope: lifecyclev1.ErasureScope_ERASURE_SCOPE_PERSONAL_DATA, ReplacementId: "yt:account:" + rep}
}

func record(t *testing.T, m proto.Message) *kgo.Record {
	t.Helper()
	b, err := proto.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return &kgo.Record{Topic: erasure.Topic, Value: b}
}

func consumer(s *erasure.Service, mode string) *erasure.Consumer {
	return &erasure.Consumer{Service: s, Mode: mode, Options: conformance.Options{Production: true}, Log: quiet, Metrics: metrics.New()}
}

func process(t *testing.T, c *erasure.Consumer, r *kgo.Record, want erasure.Result) {
	t.Helper()
	got, err := c.Process(context.Background(), r)
	if err != nil || got != want {
		t.Fatalf("Process: %q, %v; want %q", got, err, want)
	}
}

func requestID(t *testing.T, pool *pgxpool.Pool) int64 {
	t.Helper()
	var id int64
	if err := pool.QueryRow(context.Background(), `SELECT id FROM erasure_requests WHERE source = 'contract'`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

// personal adds what describes the channel's owner, and the owner's own
// comment, to seed's data; it returns the storage with the pictures.
func personal(t *testing.T, pool *pgxpool.Pool) media.FileStore {
	t.Helper()
	ctx := context.Background()
	for _, sql := range []string{
		`INSERT INTO channel_snapshots (channel_id, taken_at, subscribers_min) VALUES ($1, now(), 5)`,
		`INSERT INTO channel_changes (channel_id, changed_at, field, old_value, new_value) VALUES ($1, now(), 'title', 'a', 'b')`,
		`INSERT INTO authors (id, handle, display_name, avatar_url) VALUES ($1, '@fakeowner', 'Fake Owner', 'https://yt3.ggpht.com/fakeavatar-o')`,
		`INSERT INTO author_profiles (author_id, fetched_at, description) VALUES ($1, now(), 'About me')`,
		`INSERT INTO author_badges (author_id, badge) VALUES ($1, 'verified')`,
		`INSERT INTO author_badges (author_id, badge, detail, channel_id) VALUES ('` + authorY + `', 'member', 'member for 2 years', $1)`,
		`INSERT INTO author_avatar_checks (author_id, avatar_key, found, checked_at) VALUES ($1, 'fakeavatar-o', true, now())`,
		`INSERT INTO comments (id, parent_kind, parent_id, channel_id, author_id, author_handle, author_name, author_avatar_url,
			author_is_creator, author_badges, text, text_hash, first_seen, last_seen)
			VALUES ('fakeEc4', 'video', 'fakeEv1', $1, $1, '@fakeowner', 'Fake Owner', 'https://yt3.ggpht.com/fakeavatar-o', true,
			'{"verified": true}', 'thanks all', '\x00', now(), now())`,
		`INSERT INTO candidates (channel_id) VALUES ($1)`,
		`INSERT INTO fb_candidates (ref, channel_id, evidence_url, first_seen) VALUES ('facebook.com/fakeErasePage', $1, 'x', now())`,
		`INSERT INTO channel_links_graph (from_channel, to_channel, relation) VALUES ($1, '` + authorY + `', 'featured'),
			('` + authorX + `', $1, 'commenter')`,
		`INSERT INTO schedule (kind, entity_id, channel_id, priority, due_at) VALUES ('rss', $1, $1, 2, now()),
			('video', 'fakeEv1', $1, 3, now()), ('media', 'avatar:' || $1, NULL, 4, now())
			ON CONFLICT (kind, entity_id) DO UPDATE SET channel_id = EXCLUDED.channel_id`,
		`INSERT INTO search_hits (engine, video_id, channel_id, title) VALUES ('web', 'fakeEv1', $1, 't')`,
		`INSERT INTO usage_channel_daily (day, channel_id, jobs) VALUES (current_date, $1, 3)`,
		`INSERT INTO webhook_events (type, entity_id, channel_id, payload) VALUES ('channel.listed', $1, $1, '{}')`,
		`INSERT INTO parse_failures (endpoint, entity_kind, entity_id, error) VALUES ('browse', 'channel', $1, 'x')`,
	} {
		if _, err := pool.Exec(ctx, sql, ch); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	if _, err := xlinks.Record(ctx, pool, outbox.New(ctx, time.Now()), ch, xlinks.InAbout,
		xlinks.Find([]string{"instagram.com/fakeeraseig"}, ""), time.Now()); err != nil {
		t.Fatal(err)
	}
	store := media.FileStore{Dir: t.TempDir()}
	for _, m := range []struct{ kind, entity, channel, key string }{
		{"avatar", ch, ch, "media/avatar/" + ch + "/aaaa.jpg"},
		{"banner", ch, ch, "media/banner/" + ch + "/bbbb.jpg"},
		{"author_avatar", ch, "", "media/author_avatar/" + ch + "/cccc.jpg"},
		{"thumb", "fakeEv1", ch, "media/thumb/fakeEv1/dddd.jpg"},
		{"author_avatar", authorY, "", "media/author_avatar/" + authorY + "/eeee.jpg"},
	} {
		if err := store.Put(ctx, m.key, "image/jpeg", []byte("img")); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO media (kind, entity_id, channel_id, sha256, object_key, source_url, content_type, bytes, first_seen, last_seen)
			VALUES ($1, $2, NULLIF($3, ''), $4, $4, 'https://i.ytimg.com/x', 'image/jpeg', 3, now(), now())`, m.kind, m.entity, m.channel, m.key); err != nil {
			t.Fatal(err)
		}
	}
	return store
}

// left lists every place the account's ID is still stored: each text
// column of every table, and event payloads. The tombstone is the one
// expected (it names the account until the relay sends it).
func left(t *testing.T, pool *pgxpool.Pool, id string) []string {
	t.Helper()
	ctx := context.Background()
	rows, err := pool.Query(ctx, `SELECT c.table_name, c.column_name FROM information_schema.columns c
		JOIN information_schema.tables t ON t.table_schema = c.table_schema AND t.table_name = c.table_name AND t.table_type = 'BASE TABLE'
		WHERE c.table_schema = current_schema() AND c.data_type IN ('text', 'jsonb')
			AND NOT (c.table_name = ANY ('{channel_snapshots_default,author_profiles_default}'))`)
	if err != nil {
		t.Fatal(err)
	}
	type col struct{ table, column string }
	var cols []col
	for rows.Next() {
		var c col
		if err := rows.Scan(&c.table, &c.column); err != nil {
			t.Fatal(err)
		}
		cols = append(cols, c)
	}
	rows.Close()
	var out []string
	for _, c := range cols {
		q := fmt.Sprintf(`SELECT count(*) FROM %q WHERE strpos(%q::text, $1) > 0`, c.table, c.column)
		if c.table == "event_outbox" {
			q += ` AND kind <> 'tombstone'`
		}
		var n int
		if err := pool.QueryRow(ctx, q, id).Scan(&n); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		if n > 0 {
			out = append(out, fmt.Sprintf("%s.%s (%d)", c.table, c.column, n))
		}
	}
	return out
}

// The owner's D-098: "not delete the posts and their data just delete the
// personal information". An account that is a channel and a commenter.
func TestPersonalErasure(t *testing.T) {
	pool := dbtest.New(t)
	seed(t, pool)
	store := personal(t, pool)
	ctx := context.Background()
	// What went out already; the owner's comment is new (its event unsent).
	if _, err := pool.Exec(ctx, `UPDATE event_outbox SET published_at = now()`); err != nil {
		t.Fatal(err)
	}
	if _, err := outbox.New(ctx, time.Now()).Content(ctx, pool, outbox.Comments, "fakeEc4"); err != nil {
		t.Fatal(err)
	}
	if l := left(t, pool, ch); len(l) < 20 {
		t.Fatalf("before the erasure the check must find the account's ID in many places, found %v", l)
	}
	s := service(t, pool)
	s.Media = store
	c := consumer(s, erasure.ModeApply)
	process(t, c, record(t, request(ch)), erasure.Accepted)
	// Suppressed at once, as author and channel, with the replacement.
	if s.Sup.ReplacementOf(privacy.Channel, ch) != rep || s.Sup.ReplacementOf(privacy.Author, ch) != rep {
		t.Fatal("the account must be suppressed with its replacement as soon as the request is read")
	}
	id := requestID(t, pool)
	runJob(t, s, id)

	// What described the person is gone.
	for table, where := range map[string]string{
		"channels": "id = $1", "channel_snapshots": "channel_id = $1", "channel_changes": "channel_id = $1",
		"authors": "id = $1", "author_profiles": "author_id = $1", "author_badges": "author_id = $1",
		"author_avatar_checks": "author_id = $1", "candidates": "channel_id = $1", "fb_candidates": "channel_id = $1",
		"platform_links": "channel_id = $1", "channel_links_graph": "from_channel = $1 OR to_channel = $1",
		"webhook_events": "channel_id = $1", "parse_failures": "entity_id = $1",
		"media":    "kind IN ('avatar', 'banner', 'author_avatar') AND entity_id = $1",
		"schedule": "entity_id IN ($1, 'avatar:' || $1)",
	} {
		if n := count(t, pool, `SELECT count(*) FROM `+table+` WHERE `+where, ch); n != 0 {
			t.Errorf("%s: %d row(s) left", table, n)
		}
	}
	for _, k := range []string{"media/avatar/" + ch + "/aaaa.jpg", "media/banner/" + ch + "/bbbb.jpg", "media/author_avatar/" + ch + "/cccc.jpg"} {
		if _, err := store.Get(ctx, k); !errors.Is(err, media.ErrNotFound) {
			t.Errorf("%s must be deleted: %v", k, err)
		}
	}

	// The content stays, as written, under the replacement.
	for _, chk := range []struct{ what, sql string }{
		{"the video", `SELECT count(*) FROM videos WHERE id = 'fakeEv1' AND channel_id = $1`},
		{"its numbers", `SELECT count(*) FROM video_snapshots WHERE video_id = 'fakeEv1' AND $1 <> ''`},
		{"the post", `SELECT count(*) FROM posts WHERE id = 'UgkxFAKEERASE' AND channel_id = $1 AND text = 'p'`},
		{"the comments on them", `SELECT count(*) / 4 FROM comments WHERE channel_id = $1`},
		{"the owner's own comment", `SELECT count(*) FROM comments WHERE id = 'fakeEc4' AND author_id = $1 AND text = 'thanks all'
			AND author_handle IS NULL AND author_name IS NULL AND author_avatar_url IS NULL AND author_badges IS NULL AND author_is_creator`},
		{"its versions", `SELECT count(*) / 2 FROM comment_versions WHERE $1 <> ''`},
		{"the thumbnail", `SELECT count(*) FROM media WHERE kind = 'thumb' AND channel_id = $1`},
		{"a member's badge on the channel", `SELECT count(*) FROM author_badges WHERE channel_id = $1 AND author_id = '` + authorY + `'`},
		{"the video's job", `SELECT count(*) FROM schedule WHERE kind = 'video' AND channel_id = $1`},
		{"the search hit", `SELECT count(*) FROM search_hits WHERE channel_id = $1`},
		{"the usage", `SELECT count(*) FROM usage_channel_daily WHERE channel_id = $1 AND jobs = 3`},
	} {
		if n := count(t, pool, chk.sql, rep); n != 1 {
			t.Errorf("%s: %d, want it kept under the replacement", chk.what, n)
		}
	}
	if _, err := store.Get(ctx, "media/thumb/fakeEv1/dddd.jpg"); err != nil {
		t.Error("the video's thumbnail stays")
	}
	if n := count(t, pool, `SELECT count(*) FROM comments WHERE author_id = $1`, authorX); n != 2 {
		t.Error("other people's comments keep their author")
	}
	if _, err := store.Get(ctx, "media/author_avatar/"+authorY+"/eeee.jpg"); err != nil {
		t.Error("another commenter's picture stays")
	}

	// Published again with the replacement and a newer version; a
	// tombstone for the account. The account's ID is stored nowhere else.
	for _, chk := range []struct{ what, sql string }{
		{"the video", `SELECT count(*) FROM event_outbox WHERE kind = 'video' AND published_at IS NULL AND payload->>'channel_id' = $1`},
		{"the post", `SELECT count(*) FROM event_outbox WHERE kind = 'post' AND published_at IS NULL AND payload->>'channel_id' = $1`},
		{"the owner's comment", `SELECT count(*) FROM event_outbox WHERE kind = 'comment' AND entity_id = 'fakeEc4' AND published_at IS NULL
			AND payload->>'author_id' = $1 AND payload->>'author_name' IS NULL GROUP BY entity_id`},
		{"the thumbnail", `SELECT count(*) FROM event_outbox WHERE kind = 'media' AND published_at IS NULL AND payload->>'channel_id' = $1`},
	} {
		if n := count(t, pool, `SELECT COALESCE((`+chk.sql+`), 0)`, rep); n < 1 {
			t.Errorf("%s: not published again with the replacement", chk.what)
		}
	}
	if n := count(t, pool, `SELECT count(*) FROM event_outbox WHERE kind = 'tombstone' AND entity_id = $1`, ch); n != 1 {
		t.Errorf("%d tombstones for the account, want 1", n)
	}
	if l := left(t, pool, ch); len(l) != 0 {
		t.Errorf("the account's ID is still stored in %v", l)
	}
	if n := count(t, pool, `SELECT count(*) FROM erasure_requests WHERE id = $1 AND status = 'done' AND target IS NULL`, id); n != 1 {
		t.Error("a finished request keeps no raw target")
	}
	if n := count(t, pool, `SELECT count(*) FROM erasure_audit WHERE request_id = $1 AND step = 'channel snapshots' AND rows = 1`, id); n != 1 {
		t.Error("the audit log records row counts per step")
	}
	if err := registry.List(ctx, pool, s.Sup, ch, registry.Input{Input: ch, AddedBy: "discovery"}); !errors.Is(err, registry.ErrSuppressed) {
		t.Errorf("an erased channel must not be listed again: %v", err)
	}

	// A replay of the topic (after a restore, say) changes nothing more:
	// only another tombstone.
	before := count(t, pool, `SELECT count(*) FROM event_outbox WHERE kind <> 'tombstone'`)
	process(t, c, record(t, request(ch)), erasure.Accepted)
	if n := count(t, pool, `SELECT count(*) FROM erasure_requests`); n != 1 {
		t.Fatalf("%d requests, want the one updated", n)
	}
	runJob(t, s, id)
	if n := count(t, pool, `SELECT count(*) FROM event_outbox WHERE kind <> 'tombstone'`); n != before {
		t.Errorf("a replay added %d events", n-before)
	}
	if n := count(t, pool, `SELECT count(*) FROM erasure_audit WHERE request_id = $1 AND step = 'videos' AND rows > 0`, id); n != 1 {
		t.Error("only the first pass changes the videos: the second pass and a replay find nothing more")
	}
	if n := count(t, pool, `SELECT count(*) FROM comments WHERE channel_id = $1`, rep); n != 4 {
		t.Error("a replay keeps the content")
	}

	// A restored backup brings a profile row and a named comment back: the
	// daily audit erases the personal data again, the comment stays.
	if _, err := pool.Exec(ctx, `INSERT INTO channel_snapshots (channel_id, taken_at, subscribers_min) VALUES ($1, now(), 6)`, ch); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO comments (id, parent_kind, parent_id, channel_id, author_id, author_name, text, text_hash, first_seen, last_seen)
		VALUES ('fakeEc5', 'video', 'fakeEv1', $2, $1, 'Fake Owner', 'back from a backup', '\x00', now(), now())`, ch, rep); err != nil {
		t.Fatal(err)
	}
	s2 := service(t, pool) // a new process: the list comes from the database
	s2.Media = store
	res, err := s2.Audit(ctx)
	if err != nil || res.Total() == 0 {
		t.Fatalf("audit: %+v, err %v", res, err)
	}
	if n := count(t, pool, `SELECT count(*) FROM comments WHERE id = 'fakeEc5' AND author_id = $1 AND author_name IS NULL`, rep); n != 1 {
		t.Error("the audit keeps the comment under the replacement, without the name")
	}
	if l := left(t, pool, ch); len(l) != 0 {
		t.Errorf("after the audit the account's ID is still stored in %v", l)
	}
	if res, _ := s2.Audit(ctx); res.Total() != 0 {
		t.Error("a second audit finds nothing")
	}
}

// In record mode a request is kept and counted, and nothing changes until
// the mode is apply.
func TestRecordMode(t *testing.T) {
	pool := dbtest.New(t)
	seed(t, pool)
	ctx := context.Background()
	s := service(t, pool)
	c := consumer(s, erasure.ModeRecord)
	process(t, c, record(t, request(ch)), erasure.Recorded)
	process(t, c, record(t, request(ch)), erasure.Recorded) // a replay
	id := requestID(t, pool)
	if n := count(t, pool, `SELECT count(*) FROM erasure_requests WHERE status = 'recorded' AND order_ref = 'D-098/er-fake-0001'`); n != 1 {
		t.Fatalf("%d recorded requests, want 1", n)
	}
	if n := count(t, pool, `SELECT count(*) FROM channels`) + count(t, pool, `SELECT count(*) FROM videos WHERE channel_id = $1`, ch); n != 2 {
		t.Error("record mode must change nothing")
	}
	if n := count(t, pool, `SELECT count(*) FROM suppression_list`) + count(t, pool, `SELECT count(*) FROM event_outbox WHERE kind = 'tombstone'`) +
		count(t, pool, `SELECT count(*) FROM schedule WHERE kind = $1`, erasure.KindErasure); n != 0 {
		t.Error("record mode suppresses, publishes and queues nothing")
	}
	if s.Sup.Suppressed(privacy.Channel, ch) {
		t.Error("record mode suppresses nothing")
	}
	for step, want := range map[string]int{"would: channel": 1, "would: videos": 1, "would: comments on the account's posts": 3} {
		if n := count(t, pool, `SELECT count(*) FROM erasure_audit WHERE request_id = $1 AND step = $2 AND rows = $3`, id, step, want); n != 1 {
			t.Errorf("%q counted %d time(s) with %d rows, want once", step, n, want)
		}
	}

	// Switched to apply: the request kept while recording is carried out.
	n, err := s.AcceptRecorded(ctx)
	if err != nil || n != 1 {
		t.Fatalf("AcceptRecorded: %d, %v", n, err)
	}
	if s.Sup.ReplacementOf(privacy.Author, ch) != rep {
		t.Error("an accepted request suppresses the account")
	}
	runJob(t, s, id)
	if n := count(t, pool, `SELECT count(*) FROM channels`) + count(t, pool, `SELECT count(*) FROM videos WHERE channel_id = $1`, rep); n != 1 {
		t.Error("once applied, the channel goes and its video stays under the replacement")
	}
	if n, _ := s.AcceptRecorded(ctx); n != 0 {
		t.Error("nothing is left to carry out")
	}
}

func TestConsumerResults(t *testing.T) {
	pool := dbtest.New(t)
	s := service(t, pool)
	c := consumer(s, erasure.ModeApply)
	process(t, c, &kgo.Record{Topic: erasure.Topic, Key: []byte("yt:account:" + ch)}, erasure.Tombstone)
	process(t, c, &kgo.Record{Topic: erasure.Topic, Value: []byte{0xff, 0x01}}, erasure.Invalid)
	other := request("6900000000000000001")
	other.Platform, other.SubjectId, other.ReplacementId = "tt", "tt:account:6900000000000000001", "tt:account:"+rep
	process(t, c, record(t, other), erasure.NotYouTube)
	person := &lifecyclev1.Erasure{EventId: "evt-fake-er-0002", RequestId: "er-fake-0002", SubjectType: lifecyclev1.SubjectType_SUBJECT_TYPE_PERSON,
		SubjectId: "person:17", OwnerOrderRef: "D-098/er-fake-0002", RequestedAt: timestamppb.Now(),
		Scope: lifecyclev1.ErasureScope_ERASURE_SCOPE_PERSONAL_DATA}
	process(t, c, record(t, person), erasure.Person)
	for name, change := range map[string]func(m *lifecyclev1.Erasure){
		"no scope":              func(m *lifecyclev1.Erasure) { m.Scope = 0 },
		"no replacement":        func(m *lifecyclev1.Erasure) { m.ReplacementId = "" },
		"a bare replacement":    func(m *lifecyclev1.Erasure) { m.ReplacementId = "yt:account:fakeR4nd0m" },
		"a handle, not an ID":   func(m *lifecyclev1.Erasure) { m.SubjectId = "yt:account:@fakehandle" },
		"already a replacement": func(m *lifecyclev1.Erasure) { m.SubjectId = "yt:account:" + rep },
		"another order":         func(m *lifecyclev1.Erasure) { m.OwnerOrderRef = "D-097/x" },
	} {
		m := request(ch)
		change(m)
		if got, err := c.Process(context.Background(), record(t, m)); err != nil || got != erasure.Invalid {
			t.Errorf("%s: %q, %v; want invalid", name, got, err)
		}
	}
	if n := count(t, pool, `SELECT count(*) FROM erasure_requests`) + count(t, pool, `SELECT count(*) FROM suppression_list`); n != 0 {
		t.Errorf("none of these is a request for yts, but %d rows were stored", n)
	}
}

// A request made before D-098 (by an admin, deleting everything) is not
// carried out any more.
func TestOldRequestsAreNotCarriedOut(t *testing.T) {
	pool := dbtest.New(t)
	seed(t, pool)
	s := service(t, pool)
	var id int64
	if err := pool.QueryRow(context.Background(), `INSERT INTO erasure_requests (kind, target, target_key) VALUES ('channel', $1, '\x00')
		RETURNING id`, ch).Scan(&id); err != nil {
		t.Fatal(err)
	}
	if next, err := s.Handlers()[erasure.KindErasure](context.Background(), queue.Job{Kind: erasure.KindErasure, EntityID: itoa(id)}); err != nil || !next.IsZero() {
		t.Fatalf("next %v, err %v", next, err)
	}
	if n := count(t, pool, `SELECT count(*) FROM erasure_requests WHERE id = $1 AND status = 'failed' AND error LIKE 'replaced by D-098%'`, id); n != 1 {
		t.Error("an old request must be marked failed, replaced by D-098")
	}
	if n := count(t, pool, `SELECT count(*) FROM videos`); n != 1 {
		t.Error("an old request deletes nothing")
	}
}

// The owner's D-098 follow-up (20 December): "Run each request a second
// time about 10 minutes after the first, after every replica's
// suppression list has refreshed … Then drop the plain id once the second
// pass is done." What a replica stored between the passes, its list not
// refreshed yet, is erased by the second; the raw files naming the
// account are rewritten by the first.
func TestSecondPass(t *testing.T) {
	pool := dbtest.New(t)
	seed(t, pool)
	ctx := context.Background()
	s := service(t, pool)

	// A raw file naming the account, read (indexed) before the request.
	raw := media.FileStore{Dir: t.TempDir()}
	const key = "yts/keep/2026/12/18/next/090000-fake.json.gz"
	body := `{"contents":{"twoColumnWatchNextResults":{"results":{"results":{"contents":[
 {"videoPrimaryInfoRenderer":{"title":{"runs":[{"text":"the video's title"}]}}},
 {"videoSecondaryInfoRenderer":{"owner":{"videoOwnerRenderer":{"title":{"runs":[{"text":"Fake Owner","navigationEndpoint":{"browseEndpoint":{"browseId":"` + ch + `"}}}]},
   "subscriberCountText":{"simpleText":"5 subscribers"}}}}}]}}}}}`
	data, err := rawstore.Encode(rawstore.Record{V: 1, At: time.Now(), Endpoint: "next", URL: "https://www.youtube.com/youtubei/v1/next", Status: 200, Body: body})
	if err != nil {
		t.Fatal(err)
	}
	if err := raw.Put(ctx, key, "application/gzip", data); err != nil {
		t.Fatal(err)
	}
	if r, err := (&rawscrub.Scrubber{Pool: pool, Store: raw, Keyer: s.Keyer, Sup: s.Sup, Log: quiet}).Run(ctx); err != nil || r.Read != 1 {
		t.Fatalf("indexing the raw file: %+v, %v", r, err)
	}
	s.Raw = raw

	c := consumer(s, erasure.ModeApply)
	process(t, c, record(t, request(ch)), erasure.Accepted)
	id := requestID(t, pool)
	firstPass(t, s, id)
	if n := count(t, pool, `SELECT count(*) FROM erasure_requests WHERE id = $1 AND status <> 'done' AND target = $2
		AND first_pass_at IS NOT NULL`, id, ch); n != 1 {
		t.Fatal("after the first pass the request waits for the second, the account's ID kept for it")
	}
	got, err := raw.Get(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	rec, err := rawstore.Decode(got)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(rec.Body, ch) || strings.Contains(rec.Body, "Fake Owner") || strings.Contains(rec.Body, "5 subscribers") ||
		!strings.Contains(rec.Body, "the video's title") || !strings.Contains(rec.Body, rep) {
		t.Errorf("the raw file keeps the video, under the replacement, without the profile:\n%s", rec.Body)
	}
	if n := count(t, pool, `SELECT count(*) FROM erasure_audit WHERE request_id = $1 AND step = 'raw files rewritten' AND rows = 1`, id); n != 1 {
		t.Error("the audit log counts the raw files rewritten")
	}

	// A replica whose list was not refreshed yet stores the account's
	// profile and a named comment.
	for _, sql := range []string{
		`INSERT INTO channel_snapshots (channel_id, taken_at, subscribers_min) VALUES ($1, now(), 7)`,
		`INSERT INTO authors (id, handle, display_name) VALUES ($1, '@fakeowner', 'Fake Owner')`,
		`INSERT INTO comments (id, parent_kind, parent_id, channel_id, author_id, author_handle, author_name, text, text_hash, first_seen, last_seen)
			VALUES ('fakeEc6', 'video', 'fakeEv1', '` + rep + `', $1, '@fakeowner', 'Fake Owner', 'between the passes', '\x00', now(), now())`,
	} {
		if _, err := pool.Exec(ctx, sql, ch); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	secondPass(t, s, id)
	if n := count(t, pool, `SELECT count(*) FROM comments WHERE id = 'fakeEc6' AND author_id = $1 AND author_name IS NULL
		AND author_handle IS NULL AND text = 'between the passes'`, rep); n != 1 {
		t.Error("the second pass keeps the comment as written, under the replacement, without the name")
	}
	if l := left(t, pool, ch); len(l) != 0 {
		t.Errorf("after the second pass the account's ID is still stored in %v", l)
	}
	if n := count(t, pool, `SELECT count(*) FROM erasure_requests WHERE id = $1 AND status = 'done' AND target IS NULL`, id); n != 1 {
		t.Error("the plain ID is dropped once the second pass is done")
	}

	// A replay changes nothing.
	before := count(t, pool, `SELECT count(*) FROM event_outbox WHERE kind <> 'tombstone'`)
	process(t, c, record(t, request(ch)), erasure.Accepted)
	runJob(t, s, id)
	if n := count(t, pool, `SELECT count(*) FROM event_outbox WHERE kind <> 'tombstone'`); n != before {
		t.Errorf("a replay added %d events", n-before)
	}
	if again, err := raw.Get(ctx, key); err != nil || !bytes.Equal(again, got) {
		t.Errorf("a replay rewrote the raw file again (%v)", err)
	}
}
