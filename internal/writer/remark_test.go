package writer_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/kwstore"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/writer"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/ytparse"
)

// After the keywords changed, Remark marks what is stored as the next
// reading would: counted only, stored, or stored with events.
func TestRemark(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	const day = 24 * time.Hour
	word, err := kwstore.Add(ctx, r.pool, kwstore.New{Label: "regarding", Kind: "term", Source: "suggestion"})
	if err != nil {
		t.Fatal(err)
	}
	kw := fmt.Sprintf("kw-%d", word)
	var live kwstore.Live
	if _, err := live.Refresh(ctx, r.pool); err != nil {
		t.Fatal(err)
	}
	r.w.KW = &live
	read := func(id, title, desc string, tags []string, age time.Duration) {
		t.Helper()
		v := writer.Video{ID: id, ChannelID: ch, ListingKind: ytparse.KindVideo, HasPlayer: true,
			Watch:        ytparse.WatchInfo{Title: title, Description: desc},
			Player:       ytparse.PlayerInfo{VideoID: id, Title: title, Keywords: tags},
			PublishedEst: ytparse.TimeEstimate{At: r.now.Add(-age), OK: true}}
		if _, err := r.w.Video(ctx, v); err != nil {
			t.Fatal(err)
		}
	}
	read("fakeRMlost1", "something regarding cars", "", nil, 2*day)
	read("fakeRMwords", "regarding Baghdad", "", nil, 10*day)
	read("fakeRMsame1", "Baghdad today", "", nil, 2*day)
	read("fakeRMtags1", "a b", "c", []string{"something", "regarding"}, 40*day)
	read("fakeRMnew01", "the newword here", "", nil, 2*day)
	if _, err := r.w.ListedVia(ctx, ch, ytparse.VideoItem{VideoID: "fakeRMapi01", Title: "regarding boats", Kind: ytparse.KindVideo,
		Published: ytparse.TimeEstimate{At: r.now.Add(-day), OK: true}}, "api_search"); err != nil {
		t.Fatal(err)
	}
	for id, text := range map[string]string{"fakeRMpost1": "regarding the weather", "fakeRMpost2": "العراق"} {
		if _, err := r.w.Post(ctx, ch, ytparse.Post{ID: id, Text: text, Published: ytparse.TimeEstimate{At: r.now.Add(-400 * day), OK: true}}); err != nil {
			t.Fatal(err)
		}
	}
	// The word becomes a general one, and another keyword comes.
	yes := true
	if err := kwstore.Update(ctx, r.pool, word, kwstore.Change{Ambiguous: &yes}); err != nil {
		t.Fatal(err)
	}
	if _, err := kwstore.Add(ctx, r.pool, kwstore.New{Label: "newword", Kind: "term"}); err != nil {
		t.Fatal(err)
	}
	if _, err := live.Refresh(ctx, r.pool); err != nil {
		t.Fatal(err)
	}

	state := func() string {
		t.Helper()
		var s string
		if err := r.pool.QueryRow(ctx, `SELECT string_agg(id || ' ' || relevant || ' ' || array_to_string(matched_keywords, ','), '; ' ORDER BY id)
			FROM (SELECT id, relevant, matched_keywords FROM videos UNION ALL SELECT id, relevant, matched_keywords FROM posts) x`).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	events := func() (n int) {
		t.Helper()
		if err := r.pool.QueryRow(ctx, `SELECT count(*) FROM event_outbox`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	remark := func(p writer.RemarkPlan) (map[string]writer.Remarked, int64) {
		t.Helper()
		marks, sent, err := r.w.Remark(ctx, p)
		if err != nil {
			t.Fatal(err)
		}
		by := map[string]writer.Remarked{}
		for _, m := range marks {
			by[m.Kind+" "+m.Age] = m
		}
		return by, sent
	}
	before, sent := state(), events()
	by, n := remark(writer.RemarkPlan{})
	for key, want := range map[string]writer.Remarked{
		"videos 0 to 7 days":    {Read: 4, Lost: 2, New: 1},
		"videos 8 to 28 days":   {Read: 1},
		"videos 29 to 365 days": {Read: 1, Lost: 1},
		"videos older":          {},
		"posts older":           {Read: 2, Lost: 1},
		"posts 0 to 7 days":     {},
	} {
		got := by[key]
		got.Kind, got.Age = "", ""
		if got != want {
			t.Errorf("%s: %+v, want %+v", key, got, want)
		}
	}
	if n != 0 || state() != before || events() != sent {
		t.Error("counting must store and send nothing")
	}

	// Stored, for the last 28 days: the older ones keep their mark.
	by, n = remark(writer.RemarkPlan{Since: r.now.Add(-28 * day), Apply: true})
	if by["videos 29 to 365 days"].Read != 0 || by["videos 0 to 7 days"].Changed() != 3 || n != 0 || events() != sent {
		t.Errorf("stored: %+v, %d events", by, n)
	}
	want := "fakeRMapi01 false " + kw + "; fakeRMlost1 false " + kw + "; fakeRMnew01 true kw-" + fmt.Sprint(word+1) +
		"; fakeRMpost1 true " + kw + "; fakeRMpost2 true iraq; fakeRMsame1 true baghdad; fakeRMtags1 true " + kw + "; fakeRMwords true baghdad," + kw
	if got := state(); got != want {
		t.Errorf("marks\n%s\nwant\n%s", got, want)
	}
	// The next reading sends the event that wasn't sent.
	kinds := len(r.events(t, "fakeRMlost1"))
	r.now = r.now.Add(time.Minute)
	read("fakeRMlost1", "something regarding cars", "", nil, 2*day)
	if got := r.events(t, "fakeRMlost1"); len(got) != kinds+1 {
		t.Errorf("the next reading sent %v; want one more", got[kinds:])
	}

	// With events: one for each one changed, and none for what only the
	// official API told.
	if _, err := r.pool.Exec(ctx, `UPDATE videos SET relevant = NOT relevant WHERE id = 'fakeRMapi01'`); err != nil {
		t.Fatal(err)
	}
	sent = events()
	if by, n = remark(writer.RemarkPlan{Apply: true, Events: true}); n != 2 || events() != sent+2 {
		t.Errorf("%d events (%d in the outbox); want the older video's and the post's", n, events()-sent)
	}
	if got, want := state(), "fakeRMapi01 false "+kw+"; fakeRMlost1 false "+kw+"; fakeRMnew01 true kw-"+fmt.Sprint(word+1)+
		"; fakeRMpost1 false "+kw+"; fakeRMpost2 true iraq; fakeRMsame1 true baghdad; fakeRMtags1 false "+kw+"; fakeRMwords true baghdad,"+kw; got != want {
		t.Errorf("all marks\n%s\nwant\n%s", got, want)
	}
	if by, _ = remark(writer.RemarkPlan{}); by["videos 0 to 7 days"].Changed()+by["videos 29 to 365 days"].Changed()+by["posts older"].Changed() != 0 {
		t.Errorf("once more: %+v; want nothing left", by)
	}
}

// More than one batch, and a mark of other keywords only.
func TestRemarkReadsAll(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	if _, err := r.pool.Exec(ctx, `INSERT INTO videos (id, channel_id, kind, title, relevant, matched_keywords, first_seen)
		SELECT 'fakeRA' || i, $1, 'video', 'Baghdad', true, CASE WHEN i % 2 = 0 THEN '{kw-7}' ELSE '{baghdad}' END::text[], $2 FROM generate_series(1, 1201) i`, ch, r.now); err != nil {
		t.Fatal(err)
	}
	marks, _, err := r.w.Remark(ctx, writer.RemarkPlan{Apply: true})
	if err != nil {
		t.Fatal(err)
	}
	if m := marks[0]; m.Read != 1201 || m.Words != 600 || m.Lost+m.New != 0 {
		t.Errorf("%+v; want all 1,201 read, 600 by other keywords", m)
	}
	var n int
	if err := r.pool.QueryRow(ctx, `SELECT count(*) FROM videos WHERE matched_keywords = '{baghdad}' AND relevant`).Scan(&n); err != nil || n != 1201 {
		t.Errorf("%d marked (err %v)", n, err)
	}
}
