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

// VariantSet is analysis's variants of one keyword on the shared list
// (analysis.keyword_variants.v1, a KeywordVariants message), in kwstore's
// terms.
type VariantSet struct {
	// KeywordID is the source keyword's contracts.KeywordID, the topic's key.
	KeywordID string
	// Spelling and Language are the source keyword's, as the list stores it.
	Spelling, Language string
	Version            uint32
	InputHash          string
	EventID            string
	GeneratedAt        *time.Time
	Variants           []Variant
}

// Variant is one of analysis's spellings.
type Variant struct {
	KeywordID  string // contracts.KeywordID(group, Language, Spelling)
	Spelling   string
	Language   string // ar, ar-Latn, ckb, kmr, en
	Kind       string // dialect, arabizi, nickname, misspelling, kurdish, hashtag, other
	Script     string // arabic, latin or ""
	Confidence float32
	Ambiguous  bool
}

// SetResult says what SetVariants did.
type SetResult struct {
	Applied  bool // false: an older version than the one kept, so nothing changed
	Variants int  // spellings kept, the source keyword's own included
	Skipped  int  // spellings left out: no letters, or an ID that isn't KeywordID's for it
}

// ErrBadKeywordID is a set whose keyword ID isn't contracts.KeywordID's form.
var ErrBadKeywordID = errors.New("kwstore: the keyword ID is not contracts.KeywordID's form")

// SetVariants replaces analysis's variants of one source keyword (the
// owner, 20 December: expanded variants; the platform: they arrive on
// analysis.keyword_variants.v1). They join the keyword of the source
// keyword's group, the one the shared list made (ImportList), or a new one
// if the list hasn't been read yet, and are matched and searched like its
// other spellings; an ambiguous one counts only beside another keyword and
// is not searched. The source keyword's own spelling is kept with them.
//
// The group is the source ID's first part, so a match on a variant reports
// the variant's own ID, as analysis made it. A set older than the one kept
// (a lower version) changes nothing; the same version again replaces it.
func SetVariants(ctx context.Context, q db.Querier, s VariantSet) (SetResult, error) {
	var res SetResult
	if !contracts.ValidKeywordID(s.KeywordID) {
		return res, ErrBadKeywordID
	}
	group := strings.SplitN(s.KeywordID, ":", 2)[0]
	type row struct {
		v    Variant
		norm string
	}
	var rows []row
	seen := map[string]bool{}
	add := func(v Variant) {
		norm := keywords.Normalize(v.Spelling)
		if norm == "" || contracts.KeywordID(group, v.Language, v.Spelling) != v.KeywordID {
			res.Skipped++
			return
		}
		if !seen[norm] {
			seen[norm] = true
			rows = append(rows, row{v, norm})
		}
	}
	// The source keyword first: its spelling is never ambiguous here (it is
	// on the list as it is).
	add(Variant{KeywordID: s.KeywordID, Spelling: s.Spelling, Language: s.Language, Kind: "keyword", Confidence: 1})
	for _, v := range s.Variants {
		add(v)
	}
	err := pgx.BeginFunc(ctx, txStarter{q}, func(tx pgx.Tx) error {
		var kept int64
		err := tx.QueryRow(ctx, `SELECT version FROM analysis_variant_sets WHERE keyword_id = $1 FOR UPDATE`, s.KeywordID).Scan(&kept)
		switch {
		case err == nil && int64(s.Version) < kept:
			return nil
		case err != nil && !errors.Is(err, pgx.ErrNoRows):
			return err
		}
		label := s.Spelling
		if strings.TrimSpace(label) == "" {
			label = group
		}
		id, _, err := listKeyword(ctx, tx, group, label)
		if err != nil {
			return err
		}
		touched, err := dropSet(ctx, tx, s.KeywordID)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO analysis_variant_sets (keyword_id, yts_keyword, version, input_hash, event_id, generated_at, variants)
			VALUES ($1, $2, $3, NULLIF($4, ''), NULLIF($5, ''), $6, $7)`,
			s.KeywordID, id, int64(s.Version), s.InputHash, s.EventID, s.GeneratedAt, len(rows)); err != nil {
			return err
		}
		for _, r := range rows {
			if _, err := tx.Exec(ctx, `INSERT INTO analysis_variants (from_keyword_id, keyword_id, variant, normalized, lang, kind, script, confidence, ambiguous)
				VALUES ($1, $2, $3, $4, NULLIF($5, ''), $6, NULLIF($7, ''), $8, $9)`,
				s.KeywordID, id, r.v.Spelling, r.norm, r.v.Language, r.v.Kind, r.v.Script, r.v.Confidence, r.v.Ambiguous); err != nil {
				return err
			}
		}
		res.Applied, res.Variants = true, len(rows)
		return touch(ctx, tx, append(touched, id))
	})
	if err != nil || !res.Applied {
		return SetResult{Skipped: res.Skipped}, err
	}
	return res, nil
}

// DropVariants removes analysis's variants of one source keyword (a
// tombstone on analysis.keyword_variants.v1: the keyword left the list). It
// reports how many spellings went. The keyword itself and the list's
// spellings stay: the list is add-only.
func DropVariants(ctx context.Context, q db.Querier, keywordID string) (int, error) {
	var n int
	err := pgx.BeginFunc(ctx, txStarter{q}, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM analysis_variants WHERE from_keyword_id = $1`, keywordID).Scan(&n); err != nil {
			return err
		}
		touched, err := dropSet(ctx, tx, keywordID)
		if err != nil {
			return err
		}
		return touch(ctx, tx, touched)
	})
	return n, err
}

// dropSet deletes a set and its spellings, and returns the keywords they
// belonged to.
func dropSet(ctx context.Context, tx pgx.Tx, keywordID string) ([]int64, error) {
	rows, err := tx.Query(ctx, `DELETE FROM analysis_variant_sets WHERE keyword_id = $1 RETURNING yts_keyword`, keywordID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[int64])
}

// touch moves the keywords' updated_at, so the live matchers rebuild.
func touch(ctx context.Context, tx pgx.Tx, ids []int64) error {
	if len(ids) == 0 {
		return nil
	}
	_, err := tx.Exec(ctx, `UPDATE keywords SET updated_at = now() WHERE id = ANY($1)`, ids)
	return err
}
