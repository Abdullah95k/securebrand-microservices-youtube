package xlinks_test

import (
	"context"
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/db/dbtest"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/outbox"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/xlinks"
)

func TestFind(t *testing.T) {
	links := []string{
		"https://www.instagram.com/fake.iraq_page/",
		"instagram.com/p/FakePostCode", // a post, not an account
		"https://www.tiktok.com/@fakeiraqtok?lang=ar",
		"facebook.com/fakeIraqPage",
		"https://m.facebook.com/profile.php?id=100000000000001",
		"https://www.facebook.com/sharer/sharer.php?u=x", // a share button
		"https://notinstagram.com/fakeother",             // another site
		"https://www.youtube.com/@fakechannel",
	}
	desc := "Follow us! Instagram: @fake_second.ig and TikTok @fake_second_tok. " +
		"انستغرام @fake_arabic_ig — page: https://www.facebook.com/pages/Fake-Page/123456789012 " +
		"and again instagram.com/FAKE.IRAQ_PAGE."
	got := xlinks.Find(links, desc)
	var keys []string
	for _, r := range got {
		keys = append(keys, r.Key())
	}
	want := []string{"ig:fake.iraq_page", "tt:fakeiraqtok", "fb:fakeiraqpage", "fb:id:100000000000001",
		"fb:id:123456789012", "ig:fake_second.ig", "ig:fake_arabic_ig", "tt:fake_second_tok"}
	if !slices.Equal(keys, want) {
		t.Errorf("Find keys = %q\nwant %q", keys, want)
	}
	if got[0].URL != "https://www.instagram.com/fake.iraq_page/" || got[1].URL != "https://www.tiktok.com/@fakeiraqtok" ||
		got[3].URL != "https://www.facebook.com/profile.php?id=100000000000001" || got[4].Handle != "Fake-Page" {
		t.Errorf("refs %+v", got)
	}
	if len(xlinks.Find(nil, "no accounts here, youtube.com/@fake and a big @word")) != 0 {
		t.Error("nothing to find")
	}
}

// Each account is recorded once, with one candidate event; seeing it again
// changes only last_seen and adds no event.
func TestRecordOnce(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)
	refs := xlinks.Find([]string{"https://www.instagram.com/fakeiraqig/", "tiktok.com/@fakeiraqtt"}, "")
	n, err := xlinks.Record(ctx, pool, outbox.New(ctx, now), "UCfakeXLINKS000000000001", xlinks.InAbout, refs, now)
	if err != nil || n != 2 {
		t.Fatalf("first record: %d new (%v), want 2", n, err)
	}
	later := now.Add(time.Hour)
	if n, err := xlinks.Record(ctx, pool, outbox.New(ctx, later), "UCfakeXLINKS000000000002", xlinks.InProfile, refs[:1], later); err != nil || n != 0 {
		t.Fatalf("seen again: %d new (%v), want 0", n, err)
	}
	rows, err := pool.Query(ctx, `SELECT entity_id, partition_key, payload FROM event_outbox WHERE kind = 'xcandidate' ORDER BY entity_id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var id, key string
		var payload []byte
		if err := rows.Scan(&id, &key, &payload); err != nil {
			t.Fatal(err)
		}
		var p map[string]any
		_ = json.Unmarshal(payload, &p)
		if key != "UCfakeXLINKS000000000001" || p["found_in"] != "about" {
			t.Errorf("event %s: key %s, payload %v", id, key, p)
		}
		got = append(got, id)
	}
	if want := []string{"ig:fakeiraqig", "tt:fakeiraqtt"}; !slices.Equal(got, want) {
		t.Errorf("events %q, want %q (once each, from the first channel)", got, want)
	}
}

func TestYouTube(t *testing.T) {
	const self = "UCfakeSELF00000000000001"
	links := []string{
		"https://www.youtube.com/channel/UCfakeLINKED000000000001",
		"youtube.com/@fakelinked",
		"https://m.youtube.com/c/FakeCustom",
		"https://www.youtube.com/channel/" + self, // the channel itself
		"https://www.instagram.com/fake/",
	}
	ids, inputs := xlinks.YouTube(links, "", self, false)
	if !slices.Equal(ids, []string{"UCfakeLINKED000000000001"}) ||
		!slices.Equal(inputs, []string{"@fakelinked", "https://www.youtube.com/c/FakeCustom"}) {
		t.Errorf("links: %q %q", ids, inputs)
	}
	// A video description: bare handles count, except another platform's.
	desc := "With @fakeguest and @FakeLinked again. Instagram: @fakeinsta, تيك توك @faketok, mail me at fake@example.invalid. " +
		"(@fakesecond) and youtube.com/@fakethird."
	_, inputs = xlinks.YouTube(nil, desc, self, true)
	if !slices.Equal(inputs, []string{"@fakethird", "@fakeguest", "@FakeLinked", "@fakesecond"}) {
		t.Errorf("description: %q", inputs)
	}
	// Without bare, a channel description's "@name" is not taken as YouTube's.
	if _, inputs := xlinks.YouTube(nil, "Follow @fakeguest", self, false); len(inputs) != 0 {
		t.Errorf("bare off: %q", inputs)
	}
}
