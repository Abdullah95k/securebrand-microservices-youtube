// Package privacy holds the building blocks of plan §8.9:
//
//   - keyed hashes (HMAC-SHA256 with a server secret) of authors, channels
//     and items, used by the suppression list and by pseudonymized exports;
//   - the suppression list: erased authors, channels and items, checked
//     before anything is written so erased data never comes back. An
//     account erased under the owner's D-098 carries its replacement: what
//     it publishes later is stored under that anonymous ID, without its
//     personal fields (ReplacementOf);
//   - retention settings. Everything is kept forever (D18, D26); time limits,
//     redacting deleted comments and pseudonymized exports exist as
//     settings, all switched off.
//
// The secret is read from a file and never logged. Back it up: without it
// the suppression list cannot be checked.
package privacy

import (
	"bufio"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/db"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/secrets"
)

// Kinds of things that can be erased and suppressed.
const (
	Author  = "author"
	Channel = "channel"
	Video   = "video"
	Comment = "comment"
	Post    = "post"
)

// Kinds lists every kind.
var Kinds = []string{Author, Channel, Video, Comment, Post}

// ValidKind reports whether k is one of Kinds.
func ValidKind(k string) bool {
	for _, x := range Kinds {
		if k == x {
			return true
		}
	}
	return false
}

// MinSecretLen is the shortest accepted secret (32 bytes, e.g. the output
// of "openssl rand -hex 32" is 64 characters).
const MinSecretLen = 32

// Keyer computes keyed hashes.
type Keyer struct{ secret []byte }

// NewKeyer checks the secret's length.
func NewKeyer(secret []byte) (*Keyer, error) {
	if len(secret) < MinSecretLen {
		return nil, fmt.Errorf("privacy: the secret must be at least %d bytes", MinSecretLen)
	}
	return &Keyer{secret: append([]byte(nil), secret...)}, nil
}

// LoadKeyer reads the secret from a file (owner-only permissions).
func LoadKeyer(path string) (*Keyer, error) {
	s, err := secrets.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return NewKeyer([]byte(s))
}

// Key is HMAC-SHA256(secret, kind 0x00 id).
func (k *Keyer) Key(kind, id string) []byte {
	m := hmac.New(sha256.New, k.secret)
	m.Write([]byte(kind))
	m.Write([]byte{0})
	m.Write([]byte(strings.TrimSpace(id)))
	return m.Sum(nil)
}

// AuthorKey is an author's keyed hash, added to exports on request beside
// the author's ID and name (no longer in their place, since 20 December),
// for anything that still counts or joins authors by it.
func (k *Keyer) AuthorKey(authorID string) string {
	return hex.EncodeToString(k.Key(Author, authorID))
}

// ReplacementPrefix starts every replacement: an erased account's native
// ID in kept content is "erased:<random>", so its contract ID is the
// request's "yt:account:erased:<random>" (D-098).
const ReplacementPrefix = "erased:"

// IsReplacement reports whether id is an erased account's replacement.
func IsReplacement(id string) bool {
	return strings.HasPrefix(id, ReplacementPrefix) && len(id) > len(ReplacementPrefix)
}

// Suppressor answers "is this erased?" from an in-memory copy of the
// suppression list, refreshed from the database.
type Suppressor struct {
	k   *Keyer
	mu  sync.RWMutex
	set map[string]string // kind + "\x00" + key → the replacement ("" for none)
	at  time.Time
	// reps counts the entries with a replacement (accounts erased under
	// D-098), so Erasing costs nothing on the hot path.
	reps int
}

// NewSuppressor returns an empty suppressor; call Refresh before use.
func NewSuppressor(k *Keyer) *Suppressor {
	return &Suppressor{k: k, set: map[string]string{}}
}

func setKey(kind string, key []byte) string { return kind + "\x00" + string(key) }

// Refresh reloads the active entries (those not lifted by an admin).
func (s *Suppressor) Refresh(ctx context.Context, q db.Querier) error {
	rows, err := q.Query(ctx, `SELECT kind, key, COALESCE(replacement, '') FROM suppression_list WHERE override_at IS NULL`)
	if err != nil {
		return err
	}
	defer rows.Close()
	set, reps := map[string]string{}, 0
	for rows.Next() {
		var kind, replacement string
		var key []byte
		if err := rows.Scan(&kind, &key, &replacement); err != nil {
			return err
		}
		set[setKey(kind, key)] = replacement
		if replacement != "" {
			reps++
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	s.set, s.at, s.reps = set, time.Now(), reps
	s.mu.Unlock()
	return nil
}

// Erasing reports whether any account erased under D-098 is on the list
// (an entry with a replacement). Until one is, nothing needs rewriting.
func (s *Suppressor) Erasing() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.reps > 0
}

// RefreshedAt is when the list was last loaded.
func (s *Suppressor) RefreshedAt() time.Time {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.at
}

// Suppressed reports whether id of kind is on the list. Empty IDs never are.
func (s *Suppressor) Suppressed(kind, id string) bool {
	if strings.TrimSpace(id) == "" {
		return false
	}
	k := setKey(kind, s.k.Key(kind, id))
	s.mu.RLock()
	defer s.mu.RUnlock()
	_, ok := s.set[k]
	return ok
}

// ReplacementOf is the replacement of an account erased under D-098 (as
// an author or a channel): its later content is stored under it. "" when
// id is not suppressed, or was erased before D-098 (its data is dropped).
func (s *Suppressor) ReplacementOf(kind, id string) string {
	if strings.TrimSpace(id) == "" {
		return ""
	}
	k := setKey(kind, s.k.Key(kind, id))
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.set[k]
}

// Add puts id on the list (again, if an admin had lifted it).
func (s *Suppressor) Add(ctx context.Context, q db.Querier, kind, id, reason string, requestID *int64) error {
	if !ValidKind(kind) {
		return fmt.Errorf("privacy: unknown kind %q", kind)
	}
	if strings.TrimSpace(id) == "" || strings.TrimSpace(reason) == "" {
		return errors.New("privacy: suppression needs an ID and a reason")
	}
	key := s.k.Key(kind, id)
	_, err := q.Exec(ctx, `INSERT INTO suppression_list (kind, key, reason, request_id) VALUES ($1, $2, $3, $4)
		ON CONFLICT (kind, key) DO UPDATE SET reason = EXCLUDED.reason, request_id = EXCLUDED.request_id,
			created_at = now(), override_at = NULL, override_reason = NULL`, kind, key, reason, requestID)
	if err != nil {
		return err
	}
	s.mu.Lock()
	if _, ok := s.set[setKey(kind, key)]; !ok {
		s.set[setKey(kind, key)] = ""
	}
	s.mu.Unlock()
	return nil
}

// AddAccount suppresses an account erased under D-098, as an author and as
// a channel (a YouTube account is both), with its replacement. A
// replacement already stored for it is kept: the sender chooses it once,
// and content already stored under it must stay findable as one account.
// It returns the replacement in force.
func (s *Suppressor) AddAccount(ctx context.Context, q db.Querier, id, replacement string, requestID *int64) (string, error) {
	if strings.TrimSpace(id) == "" || !IsReplacement(replacement) {
		return "", errors.New("privacy: an account's suppression needs its ID and a replacement")
	}
	inForce := replacement
	for _, kind := range []string{Author, Channel} {
		key := s.k.Key(kind, id)
		if err := q.QueryRow(ctx, `INSERT INTO suppression_list (kind, key, reason, request_id, replacement) VALUES ($1, $2, $3, $4, $5)
			ON CONFLICT (kind, key) DO UPDATE SET reason = EXCLUDED.reason, request_id = EXCLUDED.request_id,
				replacement = COALESCE(suppression_list.replacement, EXCLUDED.replacement), override_at = NULL, override_reason = NULL
			RETURNING replacement`, kind, key, ErasureReason, requestID, inForce).Scan(&inForce); err != nil {
			return "", err
		}
		s.mu.Lock()
		if s.set[setKey(kind, key)] == "" {
			s.reps++
		}
		s.set[setKey(kind, key)] = inForce
		s.mu.Unlock()
	}
	return inForce, nil
}

// ReplacementTaken reports whether replacement already stands for another
// account than id: erasing id under it would make the two one. It doesn't
// matter for an account that has a replacement in force, which it keeps.
func (s *Suppressor) ReplacementTaken(ctx context.Context, q db.Querier, id, replacement string) (bool, error) {
	var taken bool
	err := q.QueryRow(ctx, `WITH own AS (SELECT kind, key FROM (VALUES ('author', $1::bytea), ('channel', $2::bytea)) AS o (kind, key))
		SELECT EXISTS (SELECT 1 FROM suppression_list s WHERE s.replacement = $3 AND NOT EXISTS (SELECT 1 FROM own WHERE own.kind = s.kind AND own.key = s.key))
			AND NOT EXISTS (SELECT 1 FROM suppression_list s JOIN own USING (kind, key) WHERE s.replacement IS NOT NULL)`,
		s.k.Key(Author, id), s.k.Key(Channel, id), replacement).Scan(&taken)
	return taken, err
}

// MarkHeld notes, on an erased account's request, that something stored
// named it (a row, a raw file, a line of the archive): the request's
// answer is then "done", not "nothing held". Called with the change or
// before it, so that a crash in between can't lose it.
func (s *Suppressor) MarkHeld(ctx context.Context, q db.Querier, kind, id string) error {
	_, err := q.Exec(ctx, `UPDATE erasure_requests r SET held = true FROM suppression_list s
		WHERE s.kind = $1 AND s.key = $2 AND r.id = s.request_id AND r.held IS NOT TRUE`, kind, s.k.Key(kind, id))
	return err
}

// ErasureReason is the suppression list's reason for an erasure.
const ErasureReason = "erasure request"

// Override lifts a suppression; plan §8.9 requires a recorded reason.
func (s *Suppressor) Override(ctx context.Context, q db.Querier, kind, id, reason string) error {
	if strings.TrimSpace(reason) == "" {
		return errors.New("privacy: lifting a suppression needs a reason")
	}
	key := s.k.Key(kind, id)
	tag, err := q.Exec(ctx, `UPDATE suppression_list SET override_at = now(), override_reason = $3
		WHERE kind = $1 AND key = $2 AND override_at IS NULL`, kind, key, reason)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return errors.New("privacy: not on the suppression list")
	}
	s.mu.Lock()
	delete(s.set, setKey(kind, key))
	s.mu.Unlock()
	return nil
}

// Retention holds the retention settings. A zero value keeps everything
// forever, which is the default (D18, D26).
type Retention struct {
	// Days to keep each kind of data; 0 means forever.
	CommentsDays  int `json:"comments_days"`
	SnapshotsDays int `json:"snapshots_days"`
	ProfilesDays  int `json:"profiles_days"`
	// RedactDeletedComments blanks the text and author of comments their
	// authors deleted, instead of keeping them marked deleted.
	RedactDeletedComments bool `json:"redact_deleted_comments"`
	// PseudonymizeExports adds each author's AuthorKey to exports, beside
	// the author's ID and name. Until 20 December it replaced them; the
	// owner then ruled: "Show the names and all information of all
	// accounts/pages not just codes". The name is kept so stored settings
	// still load.
	PseudonymizeExports bool `json:"pseudonymize_exports"`
}

// Forever reports whether no time limit is set.
func (r Retention) Forever() bool {
	return r.CommentsDays == 0 && r.SnapshotsDays == 0 && r.ProfilesDays == 0
}

// RetentionKey is the settings key.
const RetentionKey = "retention"

// LoadRetention reads the settings (the zero value when never set).
func LoadRetention(ctx context.Context, q db.Querier) (Retention, error) {
	var r Retention
	_, err := db.GetSetting(ctx, q, RetentionKey, &r)
	return r, err
}

// SaveRetention stores the settings.
func SaveRetention(ctx context.Context, q db.Querier, r Retention) error {
	if r.CommentsDays < 0 || r.SnapshotsDays < 0 || r.ProfilesDays < 0 {
		return errors.New("privacy: retention days cannot be negative")
	}
	return db.SetSetting(ctx, q, RetentionKey, r)
}

// Entry is one suppression-list row as copied for safekeeping: the kind,
// the keyed hash (hex), an erased account's replacement (D-098) and when it
// was added or lifted. It holds no personal data.
type Entry struct {
	Kind        string     `json:"kind"`
	Key         string     `json:"key"`
	Reason      string     `json:"reason"`
	Replacement string     `json:"replacement,omitempty"`
	CreatedAt   time.Time  `json:"created_at"`
	OverrideAt  *time.Time `json:"override_at,omitempty"`
}

// ExportList writes the suppression list as JSON lines. Database backups
// run once a day; this copy is made every hour, so a restored backup can
// get back the erasures made after it (ImportList), before the privacy
// audit erases their data again.
func ExportList(ctx context.Context, q db.Querier, w io.Writer) (int, error) {
	rows, err := q.Query(ctx, `SELECT kind, key, reason, COALESCE(replacement, ''), created_at, override_at FROM suppression_list ORDER BY created_at, kind`)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	enc := json.NewEncoder(w)
	n := 0
	for rows.Next() {
		var e Entry
		var key []byte
		if err := rows.Scan(&e.Kind, &key, &e.Reason, &e.Replacement, &e.CreatedAt, &e.OverrideAt); err != nil {
			return n, err
		}
		e.Key = hex.EncodeToString(key)
		if e.Reason != ErasureReason {
			e.Reason = "suppressed" // free text stays in the database
		}
		if err := enc.Encode(e); err != nil {
			return n, err
		}
		n++
	}
	return n, rows.Err()
}

// ImportList adds the entries of an exported list that the database lacks
// (and records lifts made after a backup). It returns how many it added.
func ImportList(ctx context.Context, q db.Querier, r io.Reader) (int, error) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
	added := 0
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var e Entry
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			return added, fmt.Errorf("privacy: a line of the list is not JSON: %w", err)
		}
		key, err := hex.DecodeString(e.Key)
		if err != nil || len(key) != sha256.Size || !ValidKind(e.Kind) || e.Replacement != "" && !IsReplacement(e.Replacement) {
			return added, errors.New("privacy: a line of the list has a bad kind, key or replacement")
		}
		reason := e.Reason
		if reason == "" {
			reason = "suppressed"
		}
		tag, err := q.Exec(ctx, `INSERT INTO suppression_list (kind, key, reason, created_at, override_at, replacement)
			VALUES ($1, $2, $3, $4, $5, NULLIF($6, '')) ON CONFLICT (kind, key) DO NOTHING`, e.Kind, key, reason, e.CreatedAt, e.OverrideAt, e.Replacement)
		if err != nil {
			return added, err
		}
		added += int(tag.RowsAffected())
		if e.Replacement != "" {
			if _, err := q.Exec(ctx, `UPDATE suppression_list SET replacement = $3 WHERE kind = $1 AND key = $2 AND replacement IS NULL`,
				e.Kind, key, e.Replacement); err != nil {
				return added, err
			}
		}
		if e.OverrideAt != nil {
			if _, err := q.Exec(ctx, `UPDATE suppression_list SET override_at = $3, override_reason = COALESCE(override_reason, 'restored from the list copy')
				WHERE kind = $1 AND key = $2 AND override_at IS NULL AND created_at <= $3`, e.Kind, key, *e.OverrideAt); err != nil {
				return added, err
			}
		}
	}
	return added, sc.Err()
}
