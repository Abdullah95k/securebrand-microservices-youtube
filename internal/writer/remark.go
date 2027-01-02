package writer

import (
	"context"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/outbox"
)

// Whether a video or post is about Iraq, and by which keywords, is marked
// when it is read. After the keywords changed, each gets its new mark at its
// next reading, with an event; the ones no longer read keep the old. Remark
// marks them from the stored text, without a request.

// RemarkPlan is what Remark is to do.
type RemarkPlan struct {
	Since  time.Time // published since then (or first seen, without a date); zero: all
	Apply  bool      // store the new marks; otherwise they are only counted
	Events bool      // with Apply: send an event for each item changed
	// Pause is the time between two batches written, for the database and
	// the relay.
	Pause time.Duration
}

// Remarked counts, for videos or posts of one age.
type Remarked struct {
	Kind string // "videos" or "posts"
	Age  string // "0 to 7 days", …
	Read int64
	Lost int64 // no longer about Iraq
	New  int64 // about Iraq now
	// Words: still or still not about Iraq, by other keywords.
	Words int64
}

// Changed is how many marks are other than the stored ones.
func (r Remarked) Changed() int64 { return r.Lost + r.New + r.Words }

// remarkBatch is how many items are read and written at once.
const remarkBatch = 500

type age struct {
	name string
	to   time.Duration
}

// remarkAges are the ages counted apart.
var remarkAges = []age{
	{"0 to 7 days", 7 * 24 * time.Hour}, {"8 to 28 days", 28 * 24 * time.Hour}, {"29 to 365 days", 365 * 24 * time.Hour}, {"older", 1<<63 - 1},
}

// Remark marks the stored videos and posts anew, as their next reading
// would. It returns what changed, or would change, by kind and age, and how
// many events it wrote.
func (w *Writer) Remark(ctx context.Context, p RemarkPlan) (out []Remarked, events int64, err error) {
	for _, t := range []struct {
		kind  string
		table outbox.Table
		// text is what the keywords are looked for in, as the writes do it.
		text string
		// unsent: known from the official API alone, which the platform's
		// events never carry. Its first reading sends it.
		unsent string
	}{
		{"videos", outbox.Videos, `concat_ws(E'\n', COALESCE(title, ''), COALESCE(description, ''), array_to_string(COALESCE(tags, '{}'), ' '))`,
			`source = 'api_search' AND last_checked IS NULL`},
		{"posts", outbox.Posts, `COALESCE(text, '')`, `false`},
	} {
		by := make([]Remarked, len(remarkAges))
		for i, a := range remarkAges {
			by[i] = Remarked{Kind: t.kind, Age: a.name}
		}
		now := w.now()
		sql := `SELECT id, ` + t.text + `, COALESCE(published_at, first_seen), relevant, matched_keywords, ` + t.unsent + ` FROM ` + t.kind
		for last, more := "", true; more; {
			rows, err := w.Pool.Query(ctx, sql+` WHERE id > $1 AND COALESCE(published_at, first_seen) >= $2 ORDER BY id LIMIT $3`, last, p.Since, remarkBatch)
			if err != nil {
				return nil, events, err
			}
			items, err := pgx.CollectRows(rows, scanMark)
			if err != nil {
				return nil, events, err
			}
			more = len(items) == remarkBatch
			var changed []string
			for _, it := range items {
				last = it.id
				r := &by[slices.IndexFunc(remarkAges, func(a age) bool { return now.Sub(it.at) < a.to })]
				r.Read++
				relevant, kws := w.Match(it.text)
				switch {
				case relevant == it.relevant && slices.Equal(nonNil(kws), it.keywords):
					continue
				case relevant == it.relevant:
					r.Words++
				case relevant:
					r.New++
				default:
					r.Lost++
				}
				changed = append(changed, it.id)
			}
			if !p.Apply || len(changed) == 0 {
				continue
			}
			sent, err := w.remark(ctx, t.table, sql, t.kind, changed, p.Events)
			if err != nil {
				return nil, events, err
			}
			events += sent
			select {
			case <-ctx.Done():
				return nil, events, ctx.Err()
			case <-time.After(p.Pause):
			}
		}
		out = append(out, by...)
	}
	return out, events, nil
}

// mark is an item's text and its stored mark.
type mark struct {
	id, text string
	at       time.Time
	relevant bool
	keywords []string
	unsent   bool
}

func scanMark(r pgx.CollectableRow) (mark, error) {
	var m mark
	err := r.Scan(&m.id, &m.text, &m.at, &m.relevant, &m.keywords, &m.unsent)
	return m, err
}

// remark stores the new marks of ids. It reads their texts again under the
// rows' locks: one may have been read on YouTube in the meantime.
func (w *Writer) remark(ctx context.Context, t outbox.Table, sql, table string, ids []string, events bool) (int64, error) {
	var sent int64
	err := pgx.BeginFunc(ctx, w.Pool, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, sql+` WHERE id = ANY($1) ORDER BY id FOR UPDATE`, ids)
		if err != nil {
			return err
		}
		items, err := pgx.CollectRows(rows, scanMark)
		if err != nil {
			return err
		}
		var b pgx.Batch
		var send []string
		for _, it := range items {
			relevant, kws := w.Match(it.text)
			b.Queue(`UPDATE `+table+` SET relevant = $2, matched_keywords = $3 WHERE id = $1`, it.id, relevant, nonNil(kws))
			if events && !it.unsent {
				send = append(send, it.id)
			}
		}
		if err := tx.SendBatch(ctx, &b).Close(); err != nil {
			return err
		}
		sent, err = outbox.New(ctx, w.now()).Content(ctx, tx, t, send...)
		return err
	})
	return sent, err
}
