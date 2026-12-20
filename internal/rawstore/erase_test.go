package rawstore

import (
	"context"
	"encoding/base64"
	"strings"
	"sync"
	"testing"
	"time"
)

// Synthetic accounts only (fixturescan: "UCfake").
const (
	erasedCh = "UCfakeERASEDchannel00001"
	otherCh  = "UCfakeOTHERchannel000002"
	thirdCh  = "UCfakeTHIRDchannel000003"
	rep      = "erased:0d9f4c2afake4e51a3c6f1d2e5b7a904"
	handle   = "fakeerased"
	name     = "Fake Erased Name"
	avatar   = "https://yt3.ggpht.com/fakeAvatarERASED"
)

// token is a page token encoding id, as YouTube's continuations do
// (protobuf, base64, URL-escaped).
func token(id string) string {
	inner := base64.RawURLEncoding.EncodeToString(append(append([]byte{0x12, 0x18}, id...), 0x1a, 0x02, 'x', 'y'))
	outer := base64.URLEncoding.EncodeToString(append([]byte{0xe2, 0xa9, 0x85, 0xb2, 0x02, 0x40, 0x12, byte(len(inner))}, inner...))
	return strings.ReplaceAll(outer, "=", "%3D")
}

var erased = map[string]string{erasedCh: rep}

func erase(t *testing.T, rec Record) (Record, Erasure) {
	t.Helper()
	res := Erase(&rec, erased)
	if again := Erase(&rec, erased); again.Named || again.Changed {
		t.Errorf("erasing twice changed it again: %+v", again)
	}
	for _, id := range Accounts(rec) {
		if id == erasedCh {
			t.Errorf("the erased account is still named:\n%s %s", rec.URL, rec.Body)
		}
	}
	return rec, res
}

func mustContain(t *testing.T, body string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(body, w) {
			t.Errorf("%q is gone, it must stay:\n%s", w, body)
		}
	}
}

func mustNot(t *testing.T, body string, gone ...string) {
	t.Helper()
	for _, g := range gone {
		if strings.Contains(body, g) {
			t.Errorf("%q must go:\n%s", g, body)
		}
	}
}

// A video page of the erased account's video: the video, the comments and
// the related videos stay; the owner block, the name, handle, picture and
// badges beside its content go, and its ID is replaced.
func TestEraseVideoPage(t *testing.T) {
	body := `{"contents":{"twoColumnWatchNextResults":{"results":{"results":{"contents":[
 {"videoPrimaryInfoRenderer":{"title":{"runs":[{"text":"My video"}]},"viewCount":{"videoViewCountRenderer":{"viewCount":{"simpleText":"1,234 views"}}}}},
 {"videoSecondaryInfoRenderer":{"owner":{"videoOwnerRenderer":{"title":{"runs":[{"text":"` + name + `","navigationEndpoint":{"browseEndpoint":{"browseId":"` + erasedCh + `","canonicalBaseUrl":"/@` + handle + `"}}}]},
   "thumbnail":{"thumbnails":[{"url":"` + avatar + `=s88-c-k"}]},"subscriberCountText":{"simpleText":"1.2K subscribers"}}},
   "attributedDescription":{"content":"the video's description"},
   "subscribeButton":{"subscribeButtonRenderer":{"channelId":"` + erasedCh + `","buttonText":{"simpleText":"Subscribe"}}}}}]}},
 "secondaryResults":{"secondaryResults":{"results":[
  {"compactVideoRenderer":{"videoId":"fakeVID0002","title":{"simpleText":"Their video"},
   "longBylineText":{"runs":[{"text":"Other Name","navigationEndpoint":{"browseEndpoint":{"browseId":"` + otherCh + `"}}}]}}},
  {"compactVideoRenderer":{"videoId":"fakeVID0003","title":{"simpleText":"Another of mine"},"playlistId":"UU` + erasedCh[2:] + `",
   "longBylineText":{"runs":[{"text":"` + name + `","navigationEndpoint":{"browseEndpoint":{"browseId":"` + erasedCh + `"}}}]},
   "accessibility":{"accessibilityData":{"label":"Another of mine by ` + name + ` 5 views"}}}}]}}}},
 "frameworkUpdates":{"entityBatchUpdate":{"mutations":[
  {"payload":{"commentEntityPayload":{"properties":{"content":{"content":"I wrote this, ask @fakeother"},"authorButtonA11y":"@` + handle + `"},
   "author":{"channelId":"` + erasedCh + `","displayName":"@` + handle + `","avatarThumbnailUrl":"` + avatar + `=s48","isVerified":true,"isCreator":true,
    "channelCommand":{"innertubeCommand":{"commandMetadata":{"webCommandMetadata":{"url":"/@` + handle + `"}},"browseEndpoint":{"browseId":"` + erasedCh + `","canonicalBaseUrl":"/@` + handle + `"}}}},
   "avatar":{"avatarViewModel":{"image":{"sources":[{"url":"` + avatar + `=s88"}]}}}}}},
  {"payload":{"commentEntityPayload":{"properties":{"content":{"content":"nice @` + handle + `"},
    "commandRuns":[{"startIndex":5,"length":11,"onTap":{"innertubeCommand":{"browseEndpoint":{"browseId":"` + erasedCh + `","canonicalBaseUrl":"/@` + handle + `"}}}}]},
   "author":{"channelId":"` + otherCh + `","displayName":"@fakeother","avatarThumbnailUrl":"https://yt3.ggpht.com/fakeAvatarOTHER=s48","isVerified":false},
   "toolbar":{"creatorThumbnailUrl":"` + avatar + `=s88","heartActiveTooltip":"❤ by ` + name + `"}}}},
  {"payload":{"engagementToolbarStateEntityPayload":{"key":"x"}}}]}},
 "onResponseReceivedEndpoints":[{"appendContinuationItemsAction":{"continuationItems":[
  {"continuationItemRenderer":{"continuationEndpoint":{"clickTrackingParams":"CBkQ7zsYACITCJ7sfakeTRACKING0123456789abc","continuationCommand":{"token":"` + token(erasedCh) + `"}}}}]}}]}`
	rec, res := erase(t, Record{URL: "https://www.youtube.com/youtubei/v1/next?prettyPrint=false", Body: body})
	if !res.Named || !res.Changed || res.Drop {
		t.Fatalf("the page is rewritten and kept: %+v", res)
	}
	mustContain(t, rec.Body, "My video", "1,234 views", "the video's description", "I wrote this, ask @fakeother",
		"nice @"+handle, "Their video", "Other Name", otherCh, "fakeAvatarOTHER", "@fakeother", "Another of mine",
		rep, `"isCreator":true`, "/channel/"+rep, "UU"+rep, "CBkQ7zsYACITCJ7sfakeTRACKING0123456789abc")
	mustNot(t, rec.Body, erasedCh, erasedCh[2:], name, "fakeAvatarERASED", "1.2K subscribers", `"isVerified":true`,
		"canonicalBaseUrl\":\"/@"+handle)
	if n := strings.Count(rec.Body, handle); n != 1 {
		t.Errorf("the handle is left only in the comment that mentions it, as written; found %d times:\n%s", n, rec.Body)
	}
	// The subscribe button is beside the ID but is not a profile field.
	mustContain(t, rec.Body, `"buttonText":{"simpleText":"Subscribe"}`)
	// The owner's part keeps only the path to its ID, the ID replaced: the
	// video's owner is still its replacement.
	mustContain(t, rec.Body, `"videoOwnerRenderer":{"title":{"runs":[{"navigationEndpoint":{"browseEndpoint":{"browseId":"`+rep+`"}}}]}}`)
}

// A channel's About panel is nothing but the profile: the file goes.
func TestEraseAboutPanelIsDropped(t *testing.T) {
	body := `{"onResponseReceivedEndpoints":[{"appendContinuationItemsAction":{"continuationItems":[{"aboutChannelRenderer":{"metadata":{
 "aboutChannelViewModel":{"channelId":"` + erasedCh + `","description":"my bio","country":"Iraq","canonicalChannelUrl":"http://www.youtube.com/@` + handle + `",
 "links":[{"channelExternalLinkViewModel":{"title":{"content":"site"},"link":{"content":"example.org/fake"}}}],
 "subscriberCountText":"1.2K subscribers","joinedDateText":{"content":"Joined Jan 1, 2020"}}}}}]}}]}`
	_, res := erase(t, Record{URL: "https://www.youtube.com/youtubei/v1/browse", Body: body})
	if !res.Drop {
		t.Fatalf("an About panel holds nothing but the profile: %+v", res)
	}
}

// The account's channel page: the header and metadata go (the header is
// recognised by the handle and picture learned from the metadata), its
// videos stay.
func TestEraseChannelPage(t *testing.T) {
	body := `{"header":{"pageHeaderRenderer":{"pageTitle":"` + name + `","content":{"pageHeaderViewModel":{
  "title":{"dynamicTextViewModel":{"text":{"content":"` + name + `"}}},
  "image":{"decoratedAvatarViewModel":{"avatar":{"avatarViewModel":{"image":{"sources":[{"url":"` + avatar + `=s160"}]}}}}},
  "metadata":{"contentMetadataViewModel":{"metadataRows":[{"metadataParts":[{"text":{"content":"@` + handle + `"}},{"text":{"content":"1.2K subscribers"}}]}]}},
  "banner":{"imageBannerViewModel":{"image":{"sources":[{"url":"https://yt3.googleusercontent.com/fakeBannerERASED=w1060"}]}}}}}}},
 "metadata":{"channelMetadataRenderer":{"title":"` + name + `","description":"my bio","externalId":"` + erasedCh + `",
  "vanityChannelUrl":"http://www.youtube.com/@` + handle + `","avatar":{"thumbnails":[{"url":"` + avatar + `=s900"}]}}},
 "contents":{"twoColumnBrowseResultsRenderer":{"tabs":[{"tabRenderer":{"title":"Videos","endpoint":{"commandMetadata":{"webCommandMetadata":{"url":"/@` + handle + `/videos"}},"browseEndpoint":{"browseId":"` + erasedCh + `","params":"EgZ2aWRlb3PyBgQKAjoA","canonicalBaseUrl":"/@` + handle + `"}},
  "content":{"richGridRenderer":{"contents":[{"richItemRenderer":{"content":{"lockupViewModel":{"contentId":"fakeVID0001","contentType":"LOCKUP_CONTENT_TYPE_VIDEO",
   "metadata":{"lockupMetadataViewModel":{"title":{"content":"My video"}}}}}}}]}}}}]}}}`
	rec, res := erase(t, Record{URL: "https://www.youtube.com/youtubei/v1/browse", Body: body})
	if res.Drop || !res.Changed {
		t.Fatalf("the videos keep the file: %+v", res)
	}
	mustContain(t, rec.Body, "My video", "fakeVID0001", "Videos", "/channel/"+rep+"/videos")
	mustNot(t, rec.Body, erasedCh, name, "my bio", handle, "fakeAvatarERASED", "fakeBannerERASED", "1.2K subscribers")
}

// A watch page: its JSON as JSON, and its own tags.
func TestEraseWatchPage(t *testing.T) {
	body := `<!DOCTYPE html><html><head><title>My video - YouTube</title><meta name="description" content="the video's description">` +
		`<span itemprop="author" itemscope><link itemprop="url" href="http://www.youtube.com/@` + handle + `"><link itemprop="name" content="` + name + `"></span>` +
		`<meta itemprop="channelId" content="` + erasedCh + `"></head><body>` +
		`<script>var ytInitialPlayerResponse = {"videoDetails":{"videoId":"fakeVID0001","title":"My video","channelId":"` + erasedCh + `","author":"` + name + `"},` +
		`"microformat":{"playerMicroformatRenderer":{"title":{"simpleText":"My video"},"ownerProfileUrl":"http://www.youtube.com/@` + handle + `","externalChannelId":"` + erasedCh + `","ownerChannelName":"` + name + `"}}};</script>` +
		`<script>var ytInitialData = {"contents":{"x":"</script>-safe"}};</script></body></html>`
	rec, res := erase(t, Record{URL: "https://www.youtube.com/watch?v=fakeVID0001", Body: body})
	if res.Drop || !res.Changed {
		t.Fatalf("a page is kept: %+v", res)
	}
	mustContain(t, rec.Body, "<title>My video - YouTube</title>", "the video's description", `"title":"My video"`,
		"fakeVID0001", rep, `<script>var ytInitialPlayerResponse = {`, "</body></html>")
	mustNot(t, rec.Body, erasedCh, name, handle, "fakeAvatarERASED", `"x":"</script>`)
}

// A channel's feed: the author's name goes, the videos stay; a feed with
// no video left goes.
func TestEraseFeed(t *testing.T) {
	head := `<?xml version="1.0" encoding="UTF-8"?><feed xmlns:yt="http://www.youtube.com/xml/schemas/2015" xmlns="http://www.w3.org/2005/Atom">` +
		`<yt:channelId>` + erasedCh[2:] + `</yt:channelId><title>` + name + `</title><link rel="alternate" href="https://www.youtube.com/channel/` + erasedCh + `"/>` +
		`<author><name>` + name + `</name><uri>https://www.youtube.com/channel/` + erasedCh + `</uri></author>`
	entry := `<entry><yt:videoId>fakeVID0001</yt:videoId><yt:channelId>` + erasedCh + `</yt:channelId><title>My video</title>` +
		`<author><name>` + name + `</name><uri>https://www.youtube.com/channel/` + erasedCh + `</uri></author></entry>`
	url := "https://www.youtube.com/feeds/videos.xml?channel_id=" + erasedCh
	rec, res := erase(t, Record{URL: url, Body: head + entry + "</feed>"})
	if res.Drop || !res.Changed {
		t.Fatalf("a feed with videos is kept: %+v", res)
	}
	mustContain(t, rec.Body, "<title>My video</title>", "fakeVID0001", "<title></title>", rep)
	mustNot(t, rec.Body, erasedCh, erasedCh[2:], name)
	mustContain(t, rec.URL, "channel_id="+rep)
	if _, res := erase(t, Record{URL: url, Body: head + "</feed>"}); !res.Drop {
		t.Errorf("a feed with no video holds nothing but the profile: %+v", res)
	}
}

// A handle lookup is nothing but the profile; the request's URL loses the
// handle too.
func TestEraseHandleLookup(t *testing.T) {
	body := `{"endpoint":{"commandMetadata":{"webCommandMetadata":{"url":"/@` + handle + `","webPageType":"WEB_PAGE_TYPE_CHANNEL"}},` +
		`"browseEndpoint":{"browseId":"` + erasedCh + `","canonicalBaseUrl":"/@` + handle + `"}}}`
	rec, res := erase(t, Record{URL: "https://www.youtube.com/@" + handle + "/videos", Body: body})
	if !res.Drop {
		t.Errorf("a handle lookup holds nothing but the profile: %+v", res)
	}
	if rec.URL != "https://www.youtube.com/channel/"+rep+"/videos" {
		t.Errorf("URL %q", rec.URL)
	}
}

// Other responses are left alone, byte for byte; an error page has its ID
// replaced.
func TestEraseLeavesOthersAlone(t *testing.T) {
	body := `{ "videoDetails": {"channelId": "` + otherCh + `", "author": "Other Name"} }`
	rec := Record{URL: "https://www.youtube.com/youtubei/v1/player", Body: body}
	if res := Erase(&rec, erased); res.Named || res.Changed || rec.Body != body {
		t.Errorf("a response not naming the account changed: %+v %s", res, rec.Body)
	}
	page := Record{URL: "https://www.youtube.com/feeds/videos.xml?channel_id=" + erasedCh, Body: "Not Found", Kept: "failure: HTTP 404"}
	got, res := erase(t, page)
	if res.Drop || got.Body != "Not Found" || got.URL != "https://www.youtube.com/feeds/videos.xml?channel_id="+rep {
		t.Errorf("an error page keeps its body, with the ID replaced in its URL: %+v %+v", res, got)
	}
	bin := Record{BodyBase64: append([]byte{0xff, 0xfe}, erasedCh...)}
	got, res = erase(t, bin)
	if !res.Changed || strings.Contains(string(got.BodyBase64), erasedCh[2:]) {
		t.Errorf("a body that isn't text has the ID replaced: %+v", res)
	}
}

// Accounts finds plain IDs, the channels behind derived playlists and
// those inside page tokens.
func TestAccounts(t *testing.T) {
	rec := Record{URL: "https://www.youtube.com/youtubei/v1/browse",
		Body: `{"a":"` + otherCh + `","b":"https://www.youtube.com/playlist?list=UULF` + thirdCh[2:] + `","c":"` + token(erasedCh) + `","d":"UCfakeTOOSHORT","e":"x` + otherCh + `"}`}
	got := strings.Join(Accounts(rec), ",")
	if want := strings.Join([]string{erasedCh, otherCh, thirdCh}, ","); got != want {
		t.Errorf("accounts %s, want %s", got, want)
	}
}

type memPut struct {
	mu   sync.Mutex
	objs map[string][]byte
}

func (m *memPut) Put(_ context.Context, key, _ string, data []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.objs[key] = data
	return nil
}

// Responses naming an erased account are stored rewritten; one holding
// nothing but its profile is not stored.
func TestCaptureErases(t *testing.T) {
	put := &memPut{objs: map[string][]byte{}}
	var results []string
	var mu sync.Mutex
	s := New(put, Options{Sample: 1, Erased: func(id string) string { return erased[id] }, Erasing: func() bool { return true },
		OnResult: func(class, result string, _ int) { mu.Lock(); results = append(results, result); mu.Unlock() }})
	stop := s.Start(time.Second)
	ctx := context.Background()
	kept := s.Capture(ctx, Record{At: time.Now(), Endpoint: "player", URL: "https://www.youtube.com/youtubei/v1/player"},
		[]byte(`{"videoDetails":{"videoId":"fakeVID0001","title":"My video","channelId":"`+erasedCh+`","author":"`+name+`"}}`), "")
	gone := s.Capture(ctx, Record{At: time.Now(), Endpoint: "navigation/resolve_url", URL: "https://www.youtube.com/youtubei/v1/navigation/resolve_url"},
		[]byte(`{"endpoint":{"browseEndpoint":{"browseId":"`+erasedCh+`","canonicalBaseUrl":"/@`+handle+`"}}}`), "")
	stop()
	if kept == "" || gone != "" {
		t.Fatalf("refs %q %q", kept, gone)
	}
	if len(put.objs) != 1 {
		t.Fatalf("%d objects stored", len(put.objs))
	}
	for _, obj := range put.objs {
		rec, err := Decode(obj)
		if err != nil {
			t.Fatal(err)
		}
		mustContain(t, rec.Body, "My video", rep)
		mustNot(t, rec.Body, erasedCh, name)
	}
	if strings.Join(results, ",") != "erased,stored" && strings.Join(results, ",") != "stored,erased" {
		t.Errorf("results %v", results)
	}
}
