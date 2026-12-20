package kwstore

import (
	"context"
	"errors"
	"strings"
	"time"

	contracts "github.com/abdullah95k/securebrand-contracts"
	"github.com/jackc/pgx/v5"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/db"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/keywords"
)

// Discovered is one of analysis's discovered keywords
// (analysis.discovered_keywords.v1, a DiscoveredKeyword message; contracts
// v1.7.0), in kwstore's terms: a search term analysis found next to a
// tracked brand and a model accepted (the owner, D-094 and REQ-027).
type Discovered struct {
	// KeywordID is contracts.KeywordID(Group, Language, Spelling), the
	// topic's key; matches made with the term report it.
	KeywordID string
	Spelling  string
	Group     string // the keyword group, or the entity's ID for an entity's group
	Language  string // ar, ar-Latn, ckb, kmr, en
	Script    string // arabic, latin or ""
	EntityID  string
	Source    string // hashtag, phrase, rising, entity, pinned, other
	Score     float32
	Ambiguous bool
	Pinned    bool // no expiry

	FirstSeenAt, LastMatchedAt, ExpiresAt, DecidedAt *time.Time

	// Evidence over the last 7 days of matched items.
	Items, Authors, Sources uint32
	Trend                   float32

	Version uint32
	EventID string
}

// ErrBadDiscovered is a term whose ID isn't contracts.KeywordID's for its
// group, language and spelling, or whose spelling has no letters or digits.
var ErrBadDiscovered = errors.New("kwstore: the discovered keyword's ID doesn't match its group, language and spelling")

// SetDiscovered keeps one of analysis's discovered keywords, replacing what
// was kept for its ID unless that is newer (a higher version). It joins the
// keyword of its group, the one the shared list made (ImportList), or a new
// one labelled with the group, and is matched and searched like a variant,
// at lower trust than the owner's list:
//
//   - a spelling some keyword already has (the list's, the seed's, yours or
//     analysis's variants) stays that keyword's, so a discovered term never
//     turns an ambiguous keyword into a plain one;
//   - an ambiguous term counts only beside another keyword and is never
//     searched;
//   - its searches wait behind the list's, best score first, on the website
//     only (SearchTerms);
//   - it stops at its expiry unless pinned, even without a tombstone.
//
// It reports whether the term was kept (false: older than the one kept).
func SetDiscovered(ctx context.Context, q db.Querier, d Discovered) (bool, error) {
	if !contracts.ValidKeywordID(d.KeywordID) {
		return false, ErrBadKeywordID
	}
	norm := keywords.Normalize(d.Spelling)
	if norm == "" || d.Group == "" || contracts.KeywordID(d.Group, d.Language, d.Spelling) != d.KeywordID {
		return false, ErrBadDiscovered
	}
	group := strings.SplitN(d.KeywordID, ":", 2)[0]
	kept := false
	err := pgx.BeginFunc(ctx, txStarter{q}, func(tx pgx.Tx) error {
		var version int64
		err := tx.QueryRow(ctx, `SELECT version FROM discovered_keywords WHERE keyword_id = $1 FOR UPDATE`, d.KeywordID).Scan(&version)
		switch {
		case err == nil && int64(d.Version) < version:
			return nil
		case err != nil && !errors.Is(err, pgx.ErrNoRows):
			return err
		}
		id, _, err := groupKeyword(ctx, tx, group, group, "for analysis's discovered keywords")
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO discovered_keywords (keyword_id, yts_keyword, grp, spelling, normalized, lang, script,
				entity_id, source, score, ambiguous, pinned, first_seen_at, last_matched_at, expires_at,
				evidence_items, evidence_authors, evidence_sources, evidence_trend, version, event_id, decided_at)
			VALUES ($1, $2, $3, $4, $5, $6, NULLIF($7, ''), NULLIF($8, ''), $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20,
				NULLIF($21, ''), $22)
			ON CONFLICT (keyword_id) DO UPDATE SET yts_keyword = EXCLUDED.yts_keyword, grp = EXCLUDED.grp, spelling = EXCLUDED.spelling,
				normalized = EXCLUDED.normalized, lang = EXCLUDED.lang, script = EXCLUDED.script, entity_id = EXCLUDED.entity_id,
				source = EXCLUDED.source, score = EXCLUDED.score, ambiguous = EXCLUDED.ambiguous, pinned = EXCLUDED.pinned,
				first_seen_at = EXCLUDED.first_seen_at, last_matched_at = EXCLUDED.last_matched_at, expires_at = EXCLUDED.expires_at,
				evidence_items = EXCLUDED.evidence_items, evidence_authors = EXCLUDED.evidence_authors,
				evidence_sources = EXCLUDED.evidence_sources, evidence_trend = EXCLUDED.evidence_trend, version = EXCLUDED.version,
				event_id = EXCLUDED.event_id, decided_at = EXCLUDED.decided_at, received_at = now()`,
			d.KeywordID, id, group, d.Spelling, norm, d.Language, d.Script, d.EntityID, d.Source, d.Score, d.Ambiguous, d.Pinned,
			d.FirstSeenAt, d.LastMatchedAt, d.ExpiresAt, int64(d.Items), int64(d.Authors), int64(d.Sources), d.Trend,
			int64(d.Version), d.EventID, d.DecidedAt); err != nil {
			return err
		}
		kept = true
		return touch(ctx, tx, []int64{id})
	})
	if err != nil {
		return false, err
	}
	return kept, nil
}

// DropDiscovered removes one of analysis's discovered keywords (a tombstone
// on analysis.discovered_keywords.v1: expired, blocked, or out of its
// group's top 20), so it is no longer matched or searched. It reports
// whether there was one. The group's keyword stays.
func DropDiscovered(ctx context.Context, q db.Querier, keywordID string) (bool, error) {
	gone := false
	err := pgx.BeginFunc(ctx, txStarter{q}, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `DELETE FROM discovered_keywords WHERE keyword_id = $1 RETURNING yts_keyword`, keywordID)
		if err != nil {
			return err
		}
		ids, err := pgx.CollectRows(rows, pgx.RowTo[int64])
		if err != nil {
			return err
		}
		gone = len(ids) > 0
		return touch(ctx, tx, ids)
	})
	return gone, err
}
