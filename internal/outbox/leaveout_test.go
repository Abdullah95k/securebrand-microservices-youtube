package outbox_test

import (
	"context"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	contentv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/content/v1"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/contract"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/db/dbtest"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/outbox"
)

// A comment's first counts are left out only when its content.comment of the
// same save carries every number that its content.metrics would: both are
// taken through the contract's mapping here. A comment without one of them
// goes out as always.
func TestFirstCountsLeftOutOnlyWhenTheCommentSaysThem(t *testing.T) {
	ctx := context.Background()
	rows := []struct {
		id, likes, replies, thread, deleted string
		leftOut                             bool
	}{
		{"fakeLOall", "3", "2", "NULL", "NULL", true},
		{"fakeLOzero", "0", "0", "NULL", "NULL", true},
		{"fakeLOnolikes", "NULL", "2", "NULL", "NULL", false},
		{"fakeLOnoreplies", "3", "NULL", "NULL", "NULL", false},
		{"fakeLOnoreplies2", "3", "NULL", "''", "NULL", false},
		{"fakeLOreply", "3", "NULL", "'fakeLOall'", "NULL", true},
		{"fakeLOreplynolikes", "NULL", "0", "'fakeLOall'", "NULL", false},
		{"fakeLOdeleted", "3", "2", "NULL", "now()", false},
	}
	for _, leaveOut := range []bool{false, true} {
		pool := dbtest.New(t)
		exec(t, pool, `INSERT INTO videos (id, channel_id, kind, title) VALUES ($1, $2, 'video', 'A title')`, videoID, chID)
		var ids []string
		out := 0
		for _, r := range rows {
			exec(t, pool, `INSERT INTO comments (id, parent_kind, parent_id, channel_id, text, text_hash, first_seen, last_seen, published_at, likes_min, reply_count, thread_id, deleted_at)
				VALUES ($1, 'video', $2, $3, 'words', '\x00', $4, $4, $4, `+r.likes+`, `+r.replies+`, `+r.thread+`, `+r.deleted+`)`, r.id, videoID, chID, t0)
			ids = append(ids, r.id)
			if r.leftOut && leaveOut {
				out++
			}
		}
		got, err := outbox.New(ctx, t0).SaveComments(ctx, pool, leaveOut, ids...)
		if err != nil {
			t.Fatal(err)
		}
		if want := (outbox.Counts{First: int64(len(rows) - out), LeftOut: int64(out)}); got != want || got.All() != want.First {
			t.Errorf("leave out %v: %+v, want %+v", leaveOut, got, want)
		}
		said, sent := map[string]*contentv1.Engagement{}, map[string]*contentv1.Engagement{}
		unsent, err := outbox.Unsent(ctx, pool, 0, 100)
		if err != nil {
			t.Fatal(err)
		}
		for _, row := range unsent {
			msgs, err := (&contract.Mapper{}).Map(row)
			if err != nil {
				t.Fatalf("%s %s: %v", row.Kind, row.EntityID, err)
			}
			for _, m := range msgs {
				switch v := m.Msg.(type) {
				case *contentv1.Comment:
					said[row.EntityID] = v.GetCounts()
				case *contentv1.Metrics:
					sent[row.EntityID] = v.GetCounts()
				}
			}
		}
		if len(said) != len(rows) {
			t.Errorf("leave out %v: %d content events, want %d", leaveOut, len(said), len(rows))
		}
		for _, r := range rows {
			m := sent[r.id]
			if (m == nil) != (leaveOut && r.leftOut) {
				t.Errorf("leave out %v: %s has counts %v", leaveOut, r.id, m)
			}
			// What is left out is what the two would say alike.
			if m != nil && !leaveOut && r.leftOut && !proto.Equal(m, said[r.id]) {
				t.Errorf("%s: content.comment says %v, content.metrics %v", r.id, said[r.id], m)
			}
			if c := said[r.id]; leaveOut && r.leftOut && (c.GetLikes() == nil || c.GetReplies() == nil && r.thread == "NULL") {
				t.Errorf("%s was left out, but its comment says only %v", r.id, c)
			}
		}
	}
}

// After first counts that were left out, everything goes on as if they had
// been sent: the next change, and the daily repeat.
func TestCountsAfterFirstOnesLeftOut(t *testing.T) {
	ctx := context.Background()
	pool := dbtest.New(t)
	for _, id := range []string{"fakeLO1", "fakeLO2"} {
		exec(t, pool, `INSERT INTO comments (id, parent_kind, parent_id, channel_id, text, text_hash, likes_min, reply_count, first_seen, last_seen)
			VALUES ($1, 'video', $2, $3, 'words', '\x00', 1, 0, $4, $4)`, id, videoID, chID, t0)
	}
	// One whose comment went out before, and not in this save: its first
	// counts are sent.
	exec(t, pool, `INSERT INTO comments (id, parent_kind, parent_id, channel_id, text, text_hash, likes_min, reply_count, first_seen, last_seen)
		VALUES ('fakeLO3', 'video', $1, $2, 'words', '\x00', 1, 0, $3, $3)`, videoID, chID, t0)
	if _, err := outbox.New(ctx, t0.Add(-time.Hour)).Content(ctx, pool, outbox.Comments, "fakeLO3"); err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct {
		name string
		at   time.Duration
		sql  string
		want outbox.Counts
	}{
		{"first", 0, ``, outbox.Counts{First: 1, LeftOut: 2}},
		{"again", time.Hour, ``, outbox.Counts{}},
		{"likes", 2 * time.Hour, `UPDATE comments SET likes_min = 5 WHERE id = 'fakeLO1'`, outbox.Counts{Changed: 1}},
		// A new text and a new number in one save: a change is never left out.
		{"both", 3 * time.Hour, `UPDATE comments SET text = 'other words', likes_min = 9 WHERE id = 'fakeLO1'`, outbox.Counts{Changed: 1}},
		{"a day later", 24 * time.Hour, ``, outbox.Counts{Repeated: 2}},
	} {
		if step.sql != "" {
			exec(t, pool, step.sql)
		}
		got, err := outbox.New(ctx, t0.Add(step.at)).SaveComments(ctx, pool, true, "fakeLO1", "fakeLO2", "fakeLO3")
		if err != nil {
			t.Fatal(err)
		}
		if got != step.want {
			t.Errorf("%s: %+v, want %+v", step.name, got, step.want)
		}
	}
	if c, err := outbox.New(ctx, t0).SaveComments(ctx, pool, true); err != nil || c != (outbox.Counts{}) {
		t.Errorf("no comments: %+v, %v", c, err)
	}
}
