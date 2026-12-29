package ytapi

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

const testKey = "test-key-not-real"

func fakeAPI(t *testing.T) (*httptest.Server, *[]*http.Request) {
	t.Helper()
	var seen []*http.Request
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.Clone(context.Background()))
		if r.Header.Get("X-Goog-Api-Key") != testKey {
			w.WriteHeader(http.StatusForbidden)
			w.Write([]byte(`{"error":{"errors":[{"reason":"keyInvalid"}]}}`))
			return
		}
		switch r.URL.Path {
		case "/search":
			w.Write([]byte(`{"nextPageToken":"P2","pageInfo":{"totalResults":2},"items":[
			  {"id":{"videoId":"fakevid0001"},"snippet":{"channelId":"UCfakeCHANNELCHANNEL0001","channelTitle":"c","title":"بغداد","publishedAt":"2026-10-31T10:00:00Z"}}]}`))
		case "/videos":
			if strings.HasPrefix(r.URL.Query().Get("id"), "fakeV1") { // one with likes hidden and comments off, one that is gone
				w.Write([]byte(`{"items":[{"id":"fakeV1","statistics":{"viewCount":"100","likeCount":"5","commentCount":"0"}},{"id":"fakeV2","statistics":{"viewCount":"7"}}]}`))
				return
			}
			w.Write([]byte(`{"items":[{"id":"fakevid0001","snippet":{"publishedAt":"2026-10-31T10:00:00Z","categoryId":"25","tags":["a","b"],"channelId":"UCfakeCHANNELCHANNEL0001"},
			  "statistics":{"viewCount":"12345","likeCount":"678"},"contentDetails":{"duration":"PT12M34S"}}]}`))
		case "/channels":
			w.Write([]byte(`{"items":[{"id":"UCfakeCHANNELCHANNEL0001","snippet":{"title":"t","description":"d","country":"IQ"},
			  "statistics":{"subscriberCount":"1230","videoCount":"45"},"brandingSettings":{"channel":{"keywords":"a b"}},
			  "contentDetails":{"relatedPlaylists":{"uploads":"UUfakeCHANNELCHANNEL0001"}}},
			  {"id":"UCfakeCHANNELCHANNEL0002","snippet":{"title":"hidden"},"statistics":{"hiddenSubscriberCount":true}}]}`))
		case "/playlistItems":
			switch r.URL.Query().Get("playlistId") {
			case "UUfakeCHANNELCHANNEL0001": // two uploads, one of them private by now
				w.Write([]byte(`{"items":[{"snippet":{"title":"بغداد","publishedAt":"2026-11-02T10:00:00Z"},"contentDetails":{"videoId":"fakeV1","videoPublishedAt":"2026-11-01T10:00:00Z"}},
				  {"snippet":{"title":"Private video","publishedAt":"2026-10-02T10:00:00Z"},"contentDetails":{"videoId":"fakeV2"}}]}`))
			case "UUfakeHIDDEN":
				w.WriteHeader(http.StatusForbidden)
				w.Write([]byte(`{"error":{"errors":[{"reason":"playlistItemsNotAccessible"}]}}`))
			case "UUfakeQUOTA":
				w.WriteHeader(http.StatusForbidden)
				w.Write([]byte(`{"error":{"errors":[{"reason":"quotaExceeded"}]}}`))
			default:
				w.WriteHeader(http.StatusNotFound)
				w.Write([]byte(`{"error":{"errors":[{"reason":"playlistNotFound"}]}}`))
			}
		case "/videoCategories":
			w.Write([]byte(`{"items":[]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &seen
}

func TestSearchSendsKeyInHeaderOnly(t *testing.T) {
	srv, seen := fakeAPI(t)
	l, _ := NewLedger("", DefaultDailyQuota)
	c := New(testKey, srv.URL, l)
	res, err := c.Search(context.Background(), "بغداد|البصرة", SearchOptions{RegionCode: "IQ", RelevanceLanguage: "ar", PublishedAfter: time.Date(2026, 10, 31, 0, 0, 0, 0, time.UTC)})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Hits) != 1 || res.Hits[0].ChannelID != "UCfakeCHANNELCHANNEL0001" || res.NextPageToken != "P2" {
		t.Errorf("result = %+v", res)
	}
	r := (*seen)[0]
	if strings.Contains(r.URL.RawQuery, testKey) {
		t.Error("the API key must never be in the URL")
	}
	q := r.URL.Query()
	if q.Get("order") != "date" || q.Get("type") != "video" || q.Get("regionCode") != "IQ" || q.Get("q") != "بغداد|البصرة" || q.Get("publishedAfter") != "2026-10-31T00:00:00Z" {
		t.Errorf("query = %v", q)
	}
	if _, total := l.Used(time.Now()); total != CostSearch {
		t.Errorf("ledger total = %d, want %d", total, CostSearch)
	}
}

func TestVideosListAndErrors(t *testing.T) {
	srv, _ := fakeAPI(t)
	l, _ := NewLedger("", DefaultDailyQuota)
	vs, err := New(testKey, srv.URL, l).VideosList(context.Background(), []string{"fakevid0001"})
	if err != nil {
		t.Fatal(err)
	}
	if len(vs) != 1 || vs[0].Views != 12345 || !vs[0].HasLikes || vs[0].Likes != 678 || vs[0].HasComments || vs[0].TagCount != 2 {
		t.Errorf("stats = %+v", vs)
	}
	_, err = New("wrong", srv.URL, l).VideosList(context.Background(), []string{"x"})
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Reason != "keyInvalid" || strings.Contains(err.Error(), "wrong") {
		t.Errorf("err = %v", err)
	}
	if _, err := New(testKey, srv.URL, l).VideosList(context.Background(), make([]string, 51)); err == nil {
		t.Error("want error for more than 50 IDs")
	}
}

func TestChannelsList(t *testing.T) {
	srv, seen := fakeAPI(t)
	l, _ := NewLedger("", DefaultDailyQuota)
	c := New(testKey, srv.URL, l)
	chs, err := c.ChannelsList(context.Background(), []string{"UCfakeCHANNELCHANNEL0001", "UCfakeCHANNELCHANNEL0002", "UCfakeCHANNELCHANNEL0003"})
	if err != nil {
		t.Fatal(err)
	}
	want := []Channel{{ID: "UCfakeCHANNELCHANNEL0001", Title: "t", Description: "d", Keywords: "a b", Country: "IQ", Subscribers: 1230, Videos: 45,
		Uploads: "UUfakeCHANNELCHANNEL0001"},
		{ID: "UCfakeCHANNELCHANNEL0002", Title: "hidden", Videos: -1}}
	if !slices.Equal(chs, want) {
		t.Errorf("channels = %+v; want %+v", chs, want)
	}
	if q := (*seen)[0].URL.Query(); q.Get("id") != "UCfakeCHANNELCHANNEL0001,UCfakeCHANNELCHANNEL0002,UCfakeCHANNELCHANNEL0003" || q.Get("maxResults") != "50" {
		t.Errorf("query = %v", q)
	}
	if _, total := l.Used(time.Now()); total != CostChannelsList {
		t.Errorf("ledger total = %d", total)
	}
	if chs, err := c.ChannelsList(context.Background(), nil); chs != nil || err != nil || len(*seen) != 1 {
		t.Error("no IDs: no call")
	}
	if _, err := c.ChannelsList(context.Background(), make([]string, 51)); err == nil {
		t.Error("want error for more than 50 IDs")
	}
}

func TestLatestUploads(t *testing.T) {
	srv, seen := fakeAPI(t)
	l, _ := NewLedger("", DefaultDailyQuota)
	c := New(testKey, srv.URL, l)
	ctx := context.Background()
	ups, ok, err := c.LatestUploads(ctx, "UUfakeCHANNELCHANNEL0001")
	want := []Upload{{Title: "بغداد", PublishedAt: time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC)}}
	if err != nil || !ok || !slices.Equal(ups, want) {
		t.Errorf("uploads %+v, %v, %v; want %+v", ups, ok, err, want)
	}
	if q := (*seen)[0].URL.Query(); q.Get("maxResults") != "50" || q.Get("part") != "snippet,contentDetails" {
		t.Errorf("query = %v", q)
	}
	if _, total := l.Used(time.Now()); total != CostPlaylistItems {
		t.Errorf("ledger total = %d", total)
	}
	for _, list := range []string{"UUfakeGONE", "UUfakeHIDDEN", ""} { // no list, or shown to nobody: no refusal
		if ups, ok, err := c.LatestUploads(ctx, list); ups != nil || ok || err != nil {
			t.Errorf("%q: %v, %v, %v; want no list and no error", list, ups, ok, err)
		}
	}
	if len(*seen) != 3 {
		t.Errorf("%d calls; want 3: none without a playlist", len(*seen))
	}
	var e *APIError
	if _, _, err := c.LatestUploads(ctx, "UUfakeQUOTA"); !errors.As(err, &e) || e.Reason != "quotaExceeded" {
		t.Errorf("err = %v; want the refusal", err)
	}
}

func TestVideoCounts(t *testing.T) {
	srv, seen := fakeAPI(t)
	l, _ := NewLedger("", DefaultDailyQuota)
	c := New(testKey, srv.URL, l)
	got, err := c.VideoCounts(context.Background(), []string{"fakeV1", "fakeV2", "fakeV3"})
	if err != nil {
		t.Fatal(err)
	}
	n := func(p *int64) int64 {
		if p == nil {
			return -1
		}
		return *p
	}
	for id, want := range map[string][3]int64{"fakeV1": {100, 5, 0}, "fakeV2": {7, -1, -1}, "fakeV3": {-1, -1, -1}} {
		if g := got[id]; n(g.Views) != want[0] || n(g.Likes) != want[1] || n(g.Comments) != want[2] {
			t.Errorf("%s: %d %d %d; want %v", id, n(g.Views), n(g.Likes), n(g.Comments), want)
		}
	}
	if q := (*seen)[0].URL.Query(); q.Get("part") != "statistics" || q.Get("id") != "fakeV1,fakeV2,fakeV3" {
		t.Errorf("query = %v", q)
	}
	if _, total := l.Used(time.Now()); total != CostVideosList {
		t.Errorf("ledger total = %d", total)
	}
	if got, err := c.VideoCounts(context.Background(), nil); got != nil || err != nil || len(*seen) != 1 {
		t.Error("no IDs: no call")
	}
	if _, err := c.VideoCounts(context.Background(), make([]string, 51)); err == nil {
		t.Error("want error for more than 50 IDs")
	}
}

// Only the videos in the answer are there; an answer that isn't one says
// nothing about any of them.
func TestVideosPresent(t *testing.T) {
	answer := `{"kind":"youtube#batchGetStatsResponse","items":[{"kind":"youtube#videoStats","id":"fakeV1"},{"id":"fakeV3"}],"summary":{"failedVideoIds":["fakeV2"]}}`
	var seen []*http.Request
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r)
		_, _ = w.Write([]byte(answer))
	}))
	t.Cleanup(srv.Close)
	l, _ := NewLedger("", DefaultDailyQuota)
	c := New(testKey, srv.URL, l)
	ids := []string{"fakeV1", "fakeV2", "fakeV3"}
	got, err := c.VideosPresent(context.Background(), ids)
	if err != nil || len(got) != 2 || !got["fakeV1"] || !got["fakeV3"] {
		t.Errorf("%v, %v; want fakeV1 and fakeV3", got, err)
	}
	if u := seen[0].URL; u.Path != "/videos:batchGetStats" || u.Query().Get("part") != "id" || u.Query().Get("id") != "fakeV1,fakeV2,fakeV3" || strings.Contains(u.String(), testKey) {
		t.Errorf("called %s", u)
	}
	answer = `{"kind":"youtube#batchGetStatsResponse"}`
	if got, err := c.VideosPresent(context.Background(), ids); err != nil || got == nil || len(got) != 0 {
		t.Errorf("none of them: %v, %v", got, err)
	}
	answer = `{}`
	if _, err := c.VideosPresent(context.Background(), ids); err == nil {
		t.Error("an empty answer must be an error")
	}
	if got, err := c.VideosPresent(context.Background(), nil); got != nil || err != nil || len(seen) != 3 {
		t.Error("no IDs: no call")
	}
	if _, err := c.VideosPresent(context.Background(), make([]string, 51)); err == nil {
		t.Error("want error for more than 50 IDs")
	}
}

func TestLedgerCeilingAndPacificReset(t *testing.T) {
	path := filepath.Join(t.TempDir(), "quota.json")
	l, err := NewLedger(path, 250)
	if err != nil {
		t.Fatal(err)
	}
	// 09:00 Iraq time (UTC+3) on 2 Nov 2026 is 23:00 on 1 Nov in Los Angeles (PST).
	before := time.Date(2026, 11, 2, 6, 0, 0, 0, time.UTC)
	if err := l.Charge(before, "search", 100); err != nil {
		t.Fatal(err)
	}
	if err := l.Charge(before, "search", 100); err != nil {
		t.Fatal(err)
	}
	if err := l.Charge(before, "search", 100); !errors.Is(err, ErrQuota) {
		t.Fatalf("err = %v, want ErrQuota at the ceiling", err)
	}
	// The count survives a restart.
	l2, err := NewLedger(path, 250)
	if err != nil {
		t.Fatal(err)
	}
	if _, total := l2.Used(before); total != 200 {
		t.Errorf("reloaded total = %d", total)
	}
	// 11:00 Iraq time = midnight Pacific (PST): a new quota day.
	after := time.Date(2026, 11, 2, 8, 0, 0, 0, time.UTC)
	if err := l2.Charge(after, "search", 100); err != nil {
		t.Fatalf("after the Pacific midnight reset: %v", err)
	}
	if PacificDay(before) == PacificDay(after) {
		t.Error("quota days should differ across Pacific midnight")
	}
}

func TestCheckKey(t *testing.T) {
	srv, _ := fakeAPI(t)
	l, _ := NewLedger("", DefaultDailyQuota)
	if err := New(testKey, srv.URL, l).CheckKey(context.Background()); err != nil {
		t.Fatal(err)
	}
	if used, _ := l.Used(time.Now()); used["videoCategories"] != 1 {
		t.Errorf("check should cost 1 unit, used %v", used)
	}
}
