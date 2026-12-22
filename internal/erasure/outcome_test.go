package erasure_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/abdullah95k/securebrand-contracts/conformance"
	lifecyclev1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/lifecycle/v1"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/contract"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/db"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/db/dbtest"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/erasure"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/outbox"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/privacy"
)

// nobody is an account yts has never seen.
const nobody = "UCfakeERASURENOBODY00001"

func exec(t *testing.T, pool *pgxpool.Pool, sql string, args ...any) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

// sendAll marks every waiting event sent, as the relay does.
func sendAll(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	ctx := context.Background()
	rows, err := outbox.Pending(ctx, pool, 10000)
	if err != nil {
		t.Fatal(err)
	}
	answers, err := outbox.PendingAnswers(ctx, pool, 100)
	if err != nil {
		t.Fatal(err)
	}
	rows = append(rows, answers...)
	var ids []int64
	for _, r := range rows {
		ids = append(ids, r.ID)
	}
	if err := outbox.MarkSent(ctx, pool, ids, time.Now()); err != nil {
		t.Fatal(err)
	}
}

// answers are the answers waiting in the outbox, as the relay would send
// them. None may name the account or its replacement.
func answers(t *testing.T, pool *pgxpool.Pool) []*lifecyclev1.ErasureOutcome {
	t.Helper()
	rows, err := outbox.PendingAnswers(context.Background(), pool, 100)
	if err != nil {
		t.Fatal(err)
	}
	m := contract.Mapper{Options: conformance.Options{Production: true}}
	var out []*lifecyclev1.ErasureOutcome
	for _, r := range rows {
		msgs, err := m.Map(r)
		if err != nil || len(msgs) != 1 || msgs[0].Topic != "lifecycle.erasure_outcomes.v1" {
			t.Fatalf("mapping an answer: %+v, %v", msgs, err)
		}
		o := msgs[0].Msg.(*lifecyclev1.ErasureOutcome)
		if msgs[0].Key != o.GetRequestId()+":yts" {
			t.Errorf("key %q", msgs[0].Key)
		}
		row, _ := json.Marshal(r)
		for _, s := range []string{string(row), string(r.Payload), msgs[0].Key, o.String()} {
			if strings.Contains(s, ch) || strings.Contains(s, nobody) || strings.Contains(s, "erased:") {
				t.Errorf("an answer names the account or its replacement: %s", s)
			}
		}
		out = append(out, o)
	}
	return out
}

func answer(t *testing.T, pool *pgxpool.Pool, raw bool, want int, why string) {
	t.Helper()
	if n, err := erasure.Answer(context.Background(), pool, raw, time.Now()); err != nil || n != want {
		t.Fatalf("%s: %d answered, %v; want %d", why, n, err, want)
	}
}

// one is the only waiting answer, checked.
func one(t *testing.T, pool *pgxpool.Pool, ref string, result lifecyclev1.ErasureResult, reason lifecyclev1.ErasureRefusal) *lifecyclev1.ErasureOutcome {
	t.Helper()
	got := answers(t, pool)
	if len(got) != 1 || got[0].GetRequestId() != ref || got[0].GetResult() != result || got[0].GetReason() != reason {
		t.Fatalf("answers %v; want one, %s %s %s", got, ref, result, reason)
	}
	return got[0]
}

const (
	done    = lifecyclev1.ErasureResult_ERASURE_RESULT_DONE
	nothing = lifecyclev1.ErasureResult_ERASURE_RESULT_NOTHING_HELD
	refused = lifecyclev1.ErasureResult_ERASURE_RESULT_REFUSED
	noWhy   = lifecyclev1.ErasureRefusal_ERASURE_REFUSAL_UNSPECIFIED
)

// An erasure is answered only once it is finished everywhere; a replay,
// which finds nothing left, repeats "done".
func TestAnsweredOnceFinishedEverywhere(t *testing.T) {
	pool := dbtest.New(t)
	seed(t, pool)
	ctx := context.Background()
	s := service(t, pool)
	c := consumer(s, erasure.ModeApply)
	// An archived part not scrubbed since; a refused event of another
	// channel, which must not matter.
	exec(t, pool, `INSERT INTO archive_index (table_name, month, part, object_key, rows, bytes, sha256, scrubbed_at)
		VALUES ('channel_snapshots', '2025-06-01', 1, 'x', 1, 1, 'x', now() - interval '1 day')`)
	exec(t, pool, `INSERT INTO event_outbox (kind, entity_id, partition_key, observed_at, payload, provenance, failure)
		VALUES ('video', 'fakeOther', 'fakeOther', now(), '{"channel_id": "UCfakeSOMEONEELSE0000001"}', '{}', 'refused')`)

	process(t, c, record(t, request(ch)), erasure.Accepted)
	id := requestID(t, pool)
	answer(t, pool, true, 0, "only read")
	firstPass(t, s, id)
	sendAll(t, pool)
	exec(t, pool, `UPDATE archive_index SET scrubbed_at = now() + interval '1 minute'`)
	read := func(at string) {
		exec(t, pool, `INSERT INTO settings (key, value) VALUES ('raw_scrub', jsonb_build_object('cursor', '', 'all_read', now() + $1::interval))
			ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value`, at)
	}
	read("1 minute")
	answer(t, pool, true, 0, "after the first pass")

	// The second pass finds something more, published again.
	exec(t, pool, `INSERT INTO comments (id, parent_kind, parent_id, channel_id, author_id, author_name, text, text_hash, first_seen, last_seen)
		VALUES ('fakeEc7', 'video', 'fakeEv1', $2, $1, 'Fake Owner', 'late', '\x00', now(), now())`, ch, rep)
	secondPass(t, s, id)
	answer(t, pool, true, 0, "its events are not sent")
	// The contract refuses one of the records published again: not finished.
	exec(t, pool, `UPDATE event_outbox SET failure = 'refused' WHERE entity_id = 'fakeEc7' AND published_at IS NULL`)
	sendAll(t, pool)
	answer(t, pool, true, 0, "a record of the account is refused")
	exec(t, pool, `UPDATE event_outbox SET failure = NULL WHERE entity_id = 'fakeEc7'`)
	sendAll(t, pool)

	read("-1 hour")
	answer(t, pool, true, 0, "the raw files were read before the second pass")
	read("1 minute")
	exec(t, pool, `UPDATE archive_index SET scrubbed_at = now() - interval '1 day'`)
	answer(t, pool, true, 0, "the archive is not scrubbed")
	exec(t, pool, `UPDATE archive_index SET scrubbed_at = now() + interval '1 minute'`)
	exec(t, pool, `INSERT INTO webhook_events (type, entity_id, payload) VALUES ('erasure', 'erasure:' || $1::bigint, '{"id": "x"}')`, id)
	answer(t, pool, true, 0, "a webhook event still names the account")
	exec(t, pool, `UPDATE webhook_events SET payload = '{"redacted": true}'`)

	answer(t, pool, true, 1, "finished everywhere")
	first := one(t, pool, "er-fake-0001", done, noWhy)
	answer(t, pool, true, 0, "answered already")
	sendAll(t, pool)

	// A replay repeats it, with its new time.
	process(t, c, record(t, request(ch)), erasure.Accepted)
	answer(t, pool, false, 0, "read again, not carried out yet")
	runJob(t, s, id)
	sendAll(t, pool)
	answer(t, pool, false, 1, "the replay is finished (no raw bucket)")
	again := one(t, pool, "er-fake-0001", done, noWhy)
	if !again.GetFinishedAt().AsTime().After(first.GetFinishedAt().AsTime()) || again.GetEventId() == first.GetEventId() {
		t.Error("a repeated answer has its own time and event ID")
	}
	if ok, err := db.GetSetting(ctx, pool, "raw_scrub", &struct{}{}); !ok || err != nil {
		t.Fatal(err)
	}
}

// Nothing stored about the account: it is suppressed all the same. A raw or
// archive file that names it makes the answer "done".
func TestNothingHeld(t *testing.T) {
	for name, tc := range map[string]struct {
		file bool
		want lifecyclev1.ErasureResult
	}{"nothing": {false, nothing}, "only a file": {true, done}} {
		t.Run(name, func(t *testing.T) {
			pool := dbtest.New(t)
			seed(t, pool)
			sendAll(t, pool)
			s := service(t, pool)
			process(t, consumer(s, erasure.ModeApply), record(t, request(nobody)), erasure.Accepted)
			id := requestID(t, pool)
			runJob(t, s, id)
			if tc.file {
				if err := s.Sup.MarkHeld(context.Background(), pool, privacy.Author, nobody); err != nil {
					t.Fatal(err)
				}
			}
			sendAll(t, pool)
			answer(t, pool, false, 1, "finished")
			one(t, pool, "er-fake-0001", tc.want, noWhy)
			if s.Sup.ReplacementOf(privacy.Author, nobody) != rep {
				t.Error("the account must be known from now on")
			}
		})
	}
}

// Two accounts must never become one: a replacement that stands for another
// account is refused, and a corrected record is then carried out.
func TestReplacementTaken(t *testing.T) {
	pool := dbtest.New(t)
	seed(t, pool)
	s := service(t, pool)
	c := consumer(s, erasure.ModeApply)
	process(t, c, record(t, request(authorX)), erasure.Accepted)
	sendAll(t, pool)

	second := request(ch)
	second.RequestId, second.OwnerOrderRef = "er-fake-0002", "D-098/er-fake-0002"
	process(t, c, record(t, second), erasure.Taken)
	one(t, pool, "er-fake-0002", refused, lifecyclev1.ErasureRefusal_ERASURE_REFUSAL_REPLACEMENT_TAKEN)
	if s.Sup.Suppressed(privacy.Channel, ch) || count(t, pool, `SELECT count(*) FROM videos WHERE channel_id = $1`, ch) != 1 {
		t.Error("a refused request erases and suppresses nothing")
	}
	if n := count(t, pool, `SELECT count(*) FROM erasure_requests WHERE request_ref = 'er-fake-0002' AND status = 'failed'
		AND target IS NULL AND replacement IS NULL`); n != 1 {
		t.Error("the refusal is kept, without the account's ID")
	}
	if n := count(t, pool, `SELECT count(*) FROM schedule WHERE kind = $1`, erasure.KindErasure); n != 1 {
		t.Errorf("%d erasure jobs, want only the first request's", n)
	}
	sendAll(t, pool)
	answer(t, pool, false, 0, "a refusal is answered once")

	// The first account's own record, read again, is not refused.
	process(t, c, record(t, request(authorX)), erasure.Accepted)
	second.ReplacementId = "yt:account:erased:fakeCORRECTED"
	process(t, c, record(t, second), erasure.Accepted)
	if s.Sup.ReplacementOf(privacy.Channel, ch) != "erased:fakeCORRECTED" {
		t.Error("the corrected record is carried out")
	}
	var id int64
	if err := pool.QueryRow(context.Background(), `SELECT id FROM erasure_requests WHERE request_ref = 'er-fake-0002'`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	runJob(t, s, id)
	sendAll(t, pool)
	answer(t, pool, false, 1, "the corrected request is finished (the first one's worker hasn't run)")
	one(t, pool, "er-fake-0002", done, noWhy)
}

// Two requests recorded with one replacement: once the mode is apply, the
// first is carried out and the second refused.
func TestRecordedReplacementTaken(t *testing.T) {
	pool := dbtest.New(t)
	seed(t, pool)
	sendAll(t, pool)
	s := service(t, pool)
	c := consumer(s, erasure.ModeRecord)
	process(t, c, record(t, request(authorX)), erasure.Recorded)
	second := request(ch)
	second.RequestId = "er-fake-0002"
	process(t, c, record(t, second), erasure.Recorded)
	answer(t, pool, false, 0, "record mode answers nothing")
	if got := answers(t, pool); len(got) != 0 {
		t.Errorf("record mode answered %v", got)
	}
	if n, err := s.AcceptRecorded(context.Background()); err != nil || n != 2 {
		t.Fatalf("AcceptRecorded: %d, %v", n, err)
	}
	one(t, pool, "er-fake-0002", refused, lifecyclev1.ErasureRefusal_ERASURE_REFUSAL_REPLACEMENT_TAKEN)
}

// A record that can't be used is answered in apply mode when it says which
// request it is, and only counted otherwise.
func TestInvalidIsAnswered(t *testing.T) {
	const invalid = lifecyclev1.ErasureRefusal_ERASURE_REFUSAL_INVALID
	for name, tc := range map[string]struct {
		mode   string
		change func(m *lifecyclev1.Erasure)
		want   bool
	}{
		"no scope":              {erasure.ModeApply, func(m *lifecyclev1.Erasure) { m.Scope = 0 }, true},
		"a handle, not an ID":   {erasure.ModeApply, func(m *lifecyclev1.Erasure) { m.SubjectId = "yt:account:@fakehandle" }, true},
		"record mode":           {erasure.ModeRecord, func(m *lifecyclev1.Erasure) { m.Scope = 0 }, false},
		"no reference":          {erasure.ModeApply, func(m *lifecyclev1.Erasure) { m.RequestId = "" }, false},
		"it names the account":  {erasure.ModeApply, func(m *lifecyclev1.Erasure) { m.Scope, m.RequestId = 0, "er-"+ch }, false},
		"it names an account":   {erasure.ModeApply, func(m *lifecyclev1.Erasure) { m.Scope, m.RequestId = 0, "yt:account:x" }, false},
		"no kind of subject":    {erasure.ModeApply, func(m *lifecyclev1.Erasure) { m.SubjectType = 0 }, false},
		"a person, not for yts": {erasure.ModeApply, func(m *lifecyclev1.Erasure) { m.SubjectType = lifecyclev1.SubjectType_SUBJECT_TYPE_PERSON }, false},
	} {
		t.Run(name, func(t *testing.T) {
			pool := dbtest.New(t)
			m := request(ch)
			tc.change(m)
			process(t, consumer(service(t, pool), tc.mode), record(t, m), erasure.Invalid)
			if tc.want {
				one(t, pool, "er-fake-0001", refused, invalid)
			} else if got := answers(t, pool); len(got) != 0 {
				t.Errorf("answered %v", got)
			}
		})
	}
}

// A valid request whose reference names the account is carried out, and not
// answered: the answer would name them.
func TestReferenceNamingTheAccount(t *testing.T) {
	pool := dbtest.New(t)
	seed(t, pool)
	s := service(t, pool)
	m := request(ch)
	m.RequestId = "er-" + ch
	process(t, consumer(s, erasure.ModeApply), record(t, m), erasure.Accepted)
	id := requestID(t, pool)
	runJob(t, s, id)
	sendAll(t, pool)
	answer(t, pool, false, 0, "no reference to answer under")
	if n := count(t, pool, `SELECT count(*) FROM erasure_requests WHERE status = 'done' AND request_ref = ''`); n != 1 {
		t.Error("the request is carried out, without its reference")
	}
}
