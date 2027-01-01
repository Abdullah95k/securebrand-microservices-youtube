// Package rawscrub keeps erasures in force in the raw bucket (the owner's
// D-098 follow-up, 20 December: "Rewrite each file naming an erased
// account: drop the profile parts and put replacement_id where the id
// appears. Keep the posts, videos and comments in it with the text as
// written. Drop a whole file only if it holds nothing but that account's
// profile").
//
// Every file under yts/keep/ is read once, and the accounts it names are
// recorded by keyed hash (raw_files, raw_accounts). A file naming an
// account erased under D-098 is rewritten (rawstore.Erase) or, when it
// holds nothing but the account's profile, deleted. An erasure finds the
// files already read through the index; the scheduler's "raw scrub" reads
// the new ones and those naming an account erased since. Files under
// yts/30d/ expire on their own. Counts only in logs.
package rawscrub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/db"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/media"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/privacy"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/rawstore"
)

// Store is the raw bucket: it lists keys too.
type Store interface {
	media.Store
	media.Lister
}

// DefaultBudget is how many files a run reads at most.
const DefaultBudget = 1000

// settingKey holds where the reading of new files stands.
const settingKey = "raw_scrub"

type state struct {
	// Cursor: every file up to it, on days that are over, has been read.
	Cursor string `json:"cursor"`
	// AllRead is when the newest run that read every file began.
	AllRead time.Time `json:"all_read,omitzero"`
}

// AllRead is when the newest run began that left no file under yts/keep/
// unread, and none naming an account erased before it (the database's
// clock; zero: none yet). An erasure's answer waits for one that began
// after its second pass.
func AllRead(ctx context.Context, q db.Querier) (time.Time, error) {
	var st state
	_, err := db.GetSetting(ctx, q, settingKey, &st)
	return st.AllRead, err
}

// Scrubber reads and rewrites raw files.
type Scrubber struct {
	Pool  *pgxpool.Pool
	Store Store
	Keyer *privacy.Keyer
	Sup   *privacy.Suppressor
	Log   *slog.Logger
	Now   func() time.Time
	// Budget: files read a run (default DefaultBudget).
	Budget int
}

// Result counts files.
type Result struct {
	Named      int // files naming the account (a dry run: nothing read)
	Read       int
	Rewritten  int
	Dropped    int // nothing but an erased account's profile: deleted
	Unreadable int // not a raw record: left as it is
}

func (r *Result) add(o Result) {
	r.Named += o.Named
	r.Read += o.Read
	r.Rewritten += o.Rewritten
	r.Dropped += o.Dropped
	r.Unreadable += o.Unreadable
}

func (s *Scrubber) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Scrubber) budget() int {
	if s.Budget > 0 {
		return s.Budget
	}
	return DefaultBudget
}

// account is how raw_accounts names a channel.
func (s *Scrubber) account(id string) []byte {
	return s.Keyer.Key(privacy.Channel, id)[:8]
}

// Account rewrites the files already read that name one account (an
// erasure); dry only counts them.
func (s *Scrubber) Account(ctx context.Context, id string, dry bool) (Result, error) {
	keys, err := s.keys(ctx, `SELECT f.key FROM raw_accounts a JOIN raw_files f ON f.id = a.file_id
		WHERE a.account = $1 ORDER BY f.key`, s.account(id))
	if err != nil {
		return Result{}, err
	}
	res := Result{Named: len(keys)}
	if dry {
		return res, nil
	}
	for _, k := range keys {
		r, err := s.file(ctx, k)
		res.add(r)
		if err != nil {
			return res, err
		}
	}
	return res, nil
}

// Run reads the files that name an account erased since they were read,
// then new files, up to the budget.
func (s *Scrubber) Run(ctx context.Context) (Result, error) {
	budget := s.budget()
	var res Result
	var start time.Time
	if err := s.Pool.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&start); err != nil {
		return res, err
	}
	keys, err := s.keys(ctx, `SELECT DISTINCT f.key FROM suppression_list s
		JOIN raw_accounts a ON a.account = substring(s.key FROM 1 FOR 8)
		JOIN raw_files f ON f.id = a.file_id
		WHERE s.kind = 'channel' AND s.replacement IS NOT NULL AND s.override_at IS NULL
		ORDER BY f.key LIMIT $1`, budget)
	if err != nil {
		return res, err
	}
	if len(keys) == budget {
		start = time.Time{} // more may be waiting: this run doesn't reach all
	}
	for _, k := range keys {
		r, err := s.file(ctx, k)
		res.add(r)
		if err != nil {
			return res, err
		}
		budget--
	}
	r, err := s.readNew(ctx, budget, start)
	res.add(r)
	return res, err
}

// readNew reads the files under yts/keep/ not read yet. The cursor moves
// only over days that are over (yesterday and today are listed again: an
// upload can land after a later key). When none is left, the run that began
// at start has reached every file (zero: it hasn't, whatever is left here).
func (s *Scrubber) readNew(ctx context.Context, budget int, start time.Time) (Result, error) {
	var res Result
	var st state
	var stored json.RawMessage // nil: nothing stored yet
	if ok, err := db.GetSetting(ctx, s.Pool, settingKey, &stored); err != nil {
		return res, err
	} else if ok {
		if err := json.Unmarshal(stored, &st); err != nil {
			return res, err
		}
	}
	open := s.now().UTC().AddDate(0, 0, -1).Format("2006/01/02")
	cursor, after, closed := st.Cursor, st.Cursor, true
	allRead := st.AllRead
	save := func(err error) (Result, error) {
		if now := (state{Cursor: cursor, AllRead: allRead}); now != st {
			if serr := s.store(ctx, stored, now); serr != nil && err == nil {
				err = serr
			}
		}
		return res, err
	}
	for {
		keys, err := s.Store.List(ctx, rawstore.KeepPrefix, after, 1000)
		if err != nil {
			return save(fmt.Errorf("rawscrub: listing: %w", err))
		}
		seen, err := s.seen(ctx, keys)
		if err != nil {
			return save(err)
		}
		for _, k := range keys {
			if !seen[k] {
				if budget <= 0 {
					return save(nil)
				}
				r, err := s.file(ctx, k)
				res.add(r)
				if err != nil {
					return save(err)
				}
				budget--
			}
			after = k
			if closed && day(k) < open {
				cursor = k
			} else {
				closed = false
			}
		}
		if len(keys) < 1000 {
			if !start.IsZero() {
				allRead = start
			}
			return save(nil)
		}
	}
}

// store saves where the reading stands, unless it was changed since this run
// began: someone had the reading start again (runbook §8, older files
// copied in), and the old place would undo that.
func (s *Scrubber) store(ctx context.Context, was json.RawMessage, now state) error {
	raw, err := json.Marshal(now)
	if err != nil {
		return err
	}
	_, err = s.Pool.Exec(ctx, `INSERT INTO settings (key, value) VALUES ($1, $2)
		ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value, updated_at = now() WHERE settings.value = $3::jsonb`,
		settingKey, raw, []byte(was))
	return err
}

// day is the UTC day in a key ("yts/keep/2026/12/20/…").
func day(key string) string {
	d := strings.TrimPrefix(key, rawstore.KeepPrefix)
	if len(d) < 10 {
		return ""
	}
	return d[:10]
}

func (s *Scrubber) seen(ctx context.Context, keys []string) (map[string]bool, error) {
	out := map[string]bool{}
	if len(keys) == 0 {
		return out, nil
	}
	found, err := s.keys(ctx, `SELECT key FROM raw_files WHERE key = ANY($1)`, keys)
	for _, k := range found {
		out[k] = true
	}
	return out, err
}

func (s *Scrubber) keys(ctx context.Context, sql string, args ...any) ([]string, error) {
	rows, err := s.Pool.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// Replacement is the replacement of an account erased under D-098 (as a
// channel or an author), "" for any other account.
func Replacement(sup *privacy.Suppressor, id string) string {
	if r := sup.ReplacementOf(privacy.Channel, id); r != "" {
		return r
	}
	return sup.ReplacementOf(privacy.Author, id)
}

func (s *Scrubber) replacement(id string) string { return Replacement(s.Sup, id) }

// file reads one file, rewrites or deletes it if it names an erased
// account, and records the accounts it names.
func (s *Scrubber) file(ctx context.Context, key string) (Result, error) {
	var res Result
	obj, err := s.Store.Get(ctx, key)
	if errors.Is(err, media.ErrNotFound) {
		_, err := s.Pool.Exec(ctx, `DELETE FROM raw_files WHERE key = $1`, key)
		return res, err
	}
	if err != nil {
		return res, fmt.Errorf("rawscrub: reading a file: %w", err)
	}
	rec, err := rawstore.Decode(obj)
	if err != nil {
		res.Unreadable++
		return res, s.index(ctx, key, nil)
	}
	res.Read++
	ids := rawstore.Accounts(rec)
	erased := map[string]string{}
	for _, id := range ids {
		if r := s.replacement(id); r != "" {
			erased[id] = r
		}
	}
	if len(erased) > 0 {
		for id := range erased {
			if err := s.Sup.MarkHeld(ctx, s.Pool, privacy.Channel, id); err != nil {
				return res, err
			}
		}
		e := rawstore.Erase(&rec, erased)
		switch {
		case e.Drop:
			if err := s.Store.Delete(ctx, key); err != nil {
				return res, fmt.Errorf("rawscrub: deleting a file: %w", err)
			}
			_, err := s.Pool.Exec(ctx, `DELETE FROM raw_files WHERE key = $1`, key)
			res.Dropped++
			return res, err
		case e.Changed:
			data, err := rawstore.Encode(rec)
			if err != nil {
				return res, err
			}
			if err := s.Store.Put(ctx, key, "application/gzip", data); err != nil {
				return res, fmt.Errorf("rawscrub: rewriting a file: %w", err)
			}
			res.Rewritten++
			ids = rawstore.Accounts(rec)
		}
	}
	// The erased accounts are not recorded again, even if a form of their
	// ID was left: the file is not read again for them.
	var accounts [][]byte
	for _, id := range ids {
		if erased[id] == "" {
			accounts = append(accounts, s.account(id))
		}
	}
	return res, s.index(ctx, key, accounts)
}

// index records that a file was read and the accounts it names.
func (s *Scrubber) index(ctx context.Context, key string, accounts [][]byte) error {
	return pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		var id int64
		if err := tx.QueryRow(ctx, `INSERT INTO raw_files (key) VALUES ($1)
			ON CONFLICT (key) DO UPDATE SET read_at = now() RETURNING id`, key).Scan(&id); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM raw_accounts WHERE file_id = $1`, id); err != nil {
			return err
		}
		if len(accounts) == 0 {
			return nil
		}
		_, err := tx.Exec(ctx, `INSERT INTO raw_accounts (account, file_id) SELECT DISTINCT unnest($2::bytea[]), $1::bigint
			ON CONFLICT DO NOTHING`, id, accounts)
		return err
	})
}
