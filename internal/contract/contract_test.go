package contract_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/abdullah95k/securebrand-contracts/conformance"
	contentv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/content/v1"
	coveragev1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/coverage/v1"
	discoveryv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/discovery/v1"
	mediav1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/media/v1"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/collecttest"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/contract"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/outbox"
)

const chID = collecttest.ChannelID

var prod = conformance.Options{Production: true}

// Everything the collector wrote maps to messages the contract accepts in
// production, keyed as the contract says.
func TestEveryEventConformsEndToEnd(t *testing.T) {
	r := collecttest.Run(t)
	rows, err := outbox.Unsent(context.Background(), r.Pool, 0, 10000)
	if err != nil {
		t.Fatal(err)
	}
	m := &contract.Mapper{Options: prod, Keywords: func() contract.KeywordIDs { return r.Live.Matcher() }}
	kinds := map[string]int{}
	topics := map[string]int{}
	byID := map[string]contract.Message{}
	coverage := map[string]*contentv1.Post{} // each post's newest event that carries coverage
	for _, row := range rows {
		kinds[row.Kind]++
		msgs, err := m.Map(row)
		if err != nil {
			t.Errorf("event %d (%s %s): %v", row.ID, row.Kind, row.EntityID, err)
			continue
		}
		for _, msg := range msgs {
			topics[msg.Topic]++
			env := envelopeOf(t, msg)
			if p, ok := msg.Msg.(*contentv1.Post); ok && p.GetCoverage() != nil &&
				p.GetEnvelope().GetVersion() >= coverage[env.GetId()].GetEnvelope().GetVersion() {
				coverage[env.GetId()] = p
			}
			if row.Kind != "comment_coverage" { // the coverage alone: checked below
				byID[msg.Topic+" "+env.GetId()] = msg
			}
			if env.GetVersion() != row.ObservedAt.UnixMicro() || env.GetProvenance().GetCollector() != "yts" ||
				env.GetProvenance().GetExitCountry() != "IQ" || len(env.GetProvenance().GetJobIds()) != 1 {
				t.Errorf("%s %s: envelope %v", msg.Topic, env.GetId(), env)
			}
			// Comments and counts are keyed by their post.
			if (msg.Topic == contract.TopicComment || msg.Topic == contract.TopicMetrics) && !strings.HasPrefix(msg.Key, "yt:post:") {
				t.Errorf("%s keyed %q, want the post", msg.Topic, msg.Key)
			}
		}
	}
	for _, k := range []string{"channel", "channel_snapshot", "video", "video_metrics", "post", "post_metrics", "comment",
		"comment_metrics", "comment_coverage", "playlist", "author", "media"} {
		if kinds[k] == 0 {
			t.Errorf("no %s events (events by kind: %v)", k, kinds)
		}
	}
	for _, tp := range []string{contract.TopicAccount, contract.TopicAccountSnapshot, contract.TopicPost, contract.TopicComment,
		contract.TopicMetrics, contract.TopicPlaylist, contract.TopicMedia} {
		if topics[tp] == 0 {
			t.Errorf("no %s messages (by topic: %v)", tp, topics)
		}
	}

	// The Baghdad video: relevant, with the contract's keyword ID, exact
	// time, and its account.
	if p, ok := byID[contract.TopicPost+" yt:post:fakeKV1"].Msg.(*contentv1.Post); !ok {
		t.Error("no post for fakeKV1")
	} else {
		if got := p.GetRelevance().GetMatchedKeywordIds(); !contains(got, "baghdad:ar:بغداد") || !p.GetRelevance().GetRelevant() {
			t.Errorf("relevance %v", p.GetRelevance())
		}
		if p.GetPublishedAt().GetPrecision() != contentv1.TimePrecision_TIME_PRECISION_EXACT || p.GetAccountId() != "yt:account:"+chID ||
			p.GetType() != contentv1.PostType_POST_TYPE_VIDEO || p.GetVideo().GetDurationMs() != 300000 {
			t.Errorf("post %v", p)
		}
	}
	// Every video's comments were read, and the newest coverage says so.
	for id, n := range map[string]int64{"fakeKV1": 3, "fakeKV2": 0, "fakeKV3": 0} {
		if c := coverage["yt:post:"+id].GetCoverage(); c.GetCommentsState() != contentv1.CommentsState_COMMENTS_STATE_COMPLETE ||
			c.GetCommentsCollected() != n || c.GetSyncedAt().GetAt() == nil {
			t.Errorf("%s: newest coverage %v; want its %d comments read", id, c, n)
		}
	}
	// The reply: depth 1 under its thread, by the channel itself.
	if c, ok := byID[contract.TopicComment+" yt:comment:fakeKC1.r1"].Msg.(*contentv1.Comment); !ok {
		t.Error("no comment for the reply")
	} else if c.GetDepth() != 1 || c.GetRootCommentId() != "yt:comment:fakeKC1" || !c.GetFlags().GetByPostOwner() ||
		c.GetPostId() != "yt:post:fakeKV1" || !strings.Contains(c.GetUrl(), "lc=fakeKC1.r1") {
		t.Errorf("reply %v", c)
	}
	// "1.2K" likes are rounded; the estimate sits at the start of its hour.
	if c, ok := byID[contract.TopicComment+" yt:comment:fakeKC1"].Msg.(*contentv1.Comment); ok {
		if l := c.GetCounts().GetLikes(); l.GetExactness() != contentv1.CountExactness_COUNT_EXACTNESS_ROUNDED || l.GetValue() != 1200 {
			t.Errorf("likes %v", l)
		}
		if pa := c.GetPublishedAt(); pa.GetPrecision() != contentv1.TimePrecision_TIME_PRECISION_HOUR || pa.GetAt().AsTime().Minute() != 0 {
			t.Errorf("published %v", pa)
		}
	}
	// The channel: a full account with its scope; commenters not monitored.
	if a, ok := byID[contract.TopicAccount+" yt:account:"+chID].Msg.(*contentv1.Account); !ok {
		t.Error("no account for the channel")
	} else if a.GetScope() != contentv1.CollectionScope_COLLECTION_SCOPE_FULL || a.GetHandle() != "@fakecontract" ||
		a.GetCounts().GetFollowers().GetExactness() != contentv1.CountExactness_COUNT_EXACTNESS_ROUNDED {
		t.Errorf("channel account %v", a)
	}
	if a, ok := byID[contract.TopicAccount+" yt:account:UCfakeKAUTHOR00000000001"].Msg.(*contentv1.Account); !ok {
		t.Error("no account for the commenter")
	} else if a.GetScope() != contentv1.CollectionScope_COLLECTION_SCOPE_NOT_MONITORED {
		t.Errorf("commenter account %v", a)
	}
	// The playlist and its two videos, from position 0.
	if p, ok := byID[contract.TopicPlaylist+" yt:playlist:PLfakeKLIST01"].Msg.(*contentv1.Playlist); !ok {
		t.Error("no playlist")
	} else if len(p.GetItems()) != 2 || p.GetItems()[0].GetPosition() != 0 {
		t.Errorf("playlist items %v", p.GetItems())
	}
}

func envelopeOf(t *testing.T, msg contract.Message) *contentv1.Envelope {
	t.Helper()
	switch v := msg.Msg.(type) {
	case *contentv1.Account:
		return v.GetEnvelope()
	case *contentv1.AccountSnapshot:
		return v.GetEnvelope()
	case *contentv1.Post:
		return v.GetEnvelope()
	case *contentv1.Comment:
		return v.GetEnvelope()
	case *contentv1.Metrics:
		return v.GetEnvelope()
	case *contentv1.Playlist:
		return v.GetEnvelope()
	case *contentv1.Media:
		return v.GetEnvelope()
	}
	t.Fatalf("unexpected %s", msg.Type())
	return nil
}

func contains(s []string, v string) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}

func row(kind, id, key, payload string) outbox.Row {
	return outbox.Row{ID: 1, Kind: kind, EntityID: id, PartitionKey: key, ObservedAt: time.Date(2026, 11, 7, 9, 0, 0, 0, time.UTC),
		Payload: []byte(payload), Provenance: []byte(`{"collector":"yts","collector_version":"dev","parser_version":"1","job_id":"video/x/1","job_kind":"video","operations":["next"]}`)}
}

// A channel's number of videos is exact when its text was, rounded when the
// text shortened it, and only a lower bound when the text wasn't stored.
func TestNumberOfVideosSaysHowExact(t *testing.T) {
	m := &contract.Mapper{Options: prod}
	for name, c := range map[string]struct {
		text  string
		want  contentv1.CountExactness
		shown string
	}{
		"exact":     {`,"videos_text":"1,225 videos"`, contentv1.CountExactness_COUNT_EXACTNESS_EXACT, "1,225 videos"},
		"shortened": {`,"videos_text":"1.2K videos"`, contentv1.CountExactness_COUNT_EXACTNESS_ROUNDED, "1.2K videos"},
		"no text":   {`,"videos_text":null`, contentv1.CountExactness_COUNT_EXACTNESS_LOWER_BOUND, ""},
		"before":    {``, contentv1.CountExactness_COUNT_EXACTNESS_LOWER_BOUND, ""},
	} {
		msgs, err := m.Map(row("channel", chID, chID, `{"id":"`+chID+`","kind":"core","status":"listed","title":"Fake channel","videos_min":1200`+c.text+`}`))
		if err != nil {
			t.Fatal(err)
		}
		account := msgs[0].Msg.(*contentv1.Account).GetCounts().GetPosts()
		if msgs, err = m.Map(row("channel_snapshot", chID, chID, `{"counts":{},"observed":{"videos_min":1200`+c.text+`},"title":"Fake channel","status":"listed"}`)); err != nil {
			t.Fatal(err)
		}
		for what, n := range map[string]*contentv1.Count{"account": account, "snapshot": msgs[0].Msg.(*contentv1.AccountSnapshot).GetCounts().GetPosts()} {
			if n.GetValue() != 1200 || n.GetExactness() != c.want || n.GetDisplayed() != c.shown {
				t.Errorf("%s, %s: %v", name, what, n)
			}
		}
	}
}

// A removal and a deletion are partial events: keys and status, no
// content.
func TestRemovalsArePartial(t *testing.T) {
	m := &contract.Mapper{Options: prod}
	msgs, err := m.Map(row("video", "fakeKV9", "fakeKV9", `{"id":"fakeKV9","channel_id":"`+chID+`","kind":"video","title":"kept",
		"published_at":"2026-11-01T10:00:00+00:00","published_precision_s":0,"removed_at":"2026-11-07T08:00:00+00:00"}`))
	if err != nil {
		t.Fatal(err)
	}
	p := msgs[0].Msg.(*contentv1.Post)
	if !p.GetEnvelope().GetPartial() || p.GetTitle() != nil || p.GetStatus().GetAvailability() != contentv1.Availability_AVAILABILITY_UNAVAILABLE {
		t.Errorf("removed video %v", p)
	}
	msgs, err = m.Map(row("comment", "fakeKC9", "fakeKV9", `{"id":"fakeKC9","parent_kind":"video","parent_id":"fakeKV9","channel_id":"`+chID+`",
		"thread_id":"fakeKC8","text":"kept","deleted_at":"2026-11-07T08:00:00+00:00"}`))
	if err != nil {
		t.Fatal(err)
	}
	c := msgs[0].Msg.(*contentv1.Comment)
	if !c.GetEnvelope().GetPartial() || c.GetText() != nil || c.GetStatus().GetAvailability() != contentv1.Availability_AVAILABILITY_DELETED ||
		c.GetDepth() != 1 || msgs[0].Key != "yt:post:fakeKV9" {
		t.Errorf("deleted comment %v", c)
	}
}

// A video's coverage: the last reading's, the same in its own event and in
// the partial one that carries it alone.
func TestVideoCoverage(t *testing.T) {
	m := &contract.Mapper{Options: prod}
	coverage := func(kind, fields string) *contentv1.ItemCoverage {
		t.Helper()
		msgs, err := m.Map(row(kind, "fakeKV9", "fakeKV9", `{"id":"fakeKV9","channel_id":"`+chID+`","kind":"video",
			"published_at":"2026-11-01T10:00:00+00:00","published_precision_s":0,"comments_min":12,`+fields+`}`))
		if err != nil {
			t.Fatal(err)
		}
		p := msgs[0].Msg.(*contentv1.Post)
		if msgs[0].Topic != contract.TopicPost || msgs[0].Key != "yt:post:fakeKV9" || p.GetEnvelope().GetPartial() != (kind == "comment_coverage") {
			t.Errorf("%s: %v", kind, msgs[0])
		}
		return p.GetCoverage()
	}
	read := `"comments_complete_pct":80,"comment_read":{"read_at":"2026-11-07T08:00:00.123456+00:00","collected":8,"reported":10}`
	for _, kind := range []string{"video", "comment_coverage"} {
		if c := coverage(kind, read); c.GetCommentsState() != contentv1.CommentsState_COMMENTS_STATE_COMPLETE || c.GetCommentsCollected() != 8 ||
			c.GetCommentsReported() != 10 || c.GetSyncedAt().GetAt().AsTime() != time.Date(2026, 11, 7, 8, 0, 0, 123456000, time.UTC) ||
			c.GetCompleteness() < 0.79 || c.GetCompleteness() > 0.81 {
			t.Errorf("%s, read: %v", kind, c)
		}
		if c := coverage(kind, `"comments_disabled":true,`+read); c.GetCommentsState() != contentv1.CommentsState_COMMENTS_STATE_DISABLED || c.GetSyncedAt() == nil {
			t.Errorf("%s, comments off: %v", kind, c)
		}
		// YouTube showed no count: none is said, and none guessed.
		if c := coverage(kind, `"comments_complete_pct":100,"comment_read":{"read_at":null,"collected":8,"reported":null}`); c.CommentsReported != nil || c.SyncedAt != nil {
			t.Errorf("%s, no count shown, time unknown: %v", kind, c)
		}
	}
	// Never read, and an event from before readings were kept.
	for fields, want := range map[string]contentv1.CommentsState{
		`"comment_read":null`:         contentv1.CommentsState_COMMENTS_STATE_NOT_READ,
		`"comments_complete_pct":100`: contentv1.CommentsState_COMMENTS_STATE_COMPLETE,
	} {
		if c := coverage("video", fields); c.GetCommentsState() != want || c.SyncedAt != nil || c.CommentsCollected != nil || c.GetCommentsReported() != 12 {
			t.Errorf("%s: %v", fields, c)
		}
	}
}

// Estimates sit at the start of their unit (D-013): days at 00:00 Iraq
// time, 21:00 UTC the day before.
func TestDayEstimateAtIraqMidnight(t *testing.T) {
	m := &contract.Mapper{Options: prod}
	msgs, err := m.Map(row("post", "UgkxFAKE9", "UgkxFAKE9", `{"id":"UgkxFAKE9","channel_id":"`+chID+`","text":"t",
		"published_at":"2026-11-04T09:30:00+00:00","published_precision_s":86400,"published_text":"3 days ago"}`))
	if err != nil {
		t.Fatal(err)
	}
	pa := msgs[0].Msg.(*contentv1.Post).GetPublishedAt()
	want := time.Date(2026, 11, 3, 21, 0, 0, 0, time.UTC)
	if !pa.GetAt().AsTime().Equal(want) || pa.GetPrecision() != contentv1.TimePrecision_TIME_PRECISION_DAY || pa.GetDisplayed() != "3 days ago" {
		t.Errorf("published %v, want %v at day precision", pa, want)
	}
}

// A listed channel's commenter events add no account: the channel's own
// events describe it.
func TestListedCommenterNotDuplicated(t *testing.T) {
	m := &contract.Mapper{Options: prod}
	msgs, err := m.Map(row("author", chID, chID, `{"id":"`+chID+`","handle":"@fakecontract","monitored":true}`))
	if err != nil || len(msgs) != 0 {
		t.Errorf("monitored commenter: %d messages, err %v", len(msgs), err)
	}
}

// A channel whose page gave no name is a partial account: what is known,
// and nothing blanked (11 November: the contract refused 3 such events).
func TestNamelessChannelIsPartial(t *testing.T) {
	m := &contract.Mapper{Options: prod}
	msgs, err := m.Map(row("channel", chID, chID, `{"id":"`+chID+`","kind":"core","status":"listed","tier":"A",
		"description":"kept","subscribers_min":1200,"subscribers_text":"1.2K subscribers"}`))
	if err != nil {
		t.Fatal(err)
	}
	a := msgs[0].Msg.(*contentv1.Account)
	if !a.GetEnvelope().GetPartial() || a.GetDisplayName() != "" || a.GetHandle() != "" || a.GetBio().GetText() != "kept" ||
		a.GetCounts().GetFollowers() == nil || a.GetScope() != contentv1.CollectionScope_COLLECTION_SCOPE_FULL {
		t.Errorf("nameless channel %v", a)
	}
	msgs, err = m.Map(row("channel", chID, chID, `{"id":"`+chID+`","kind":"core","status":"listed","title":"Fake channel"}`))
	if err != nil {
		t.Fatal(err)
	}
	if a := msgs[0].Msg.(*contentv1.Account); a.GetEnvelope().GetPartial() || a.GetDisplayName() != "Fake channel" {
		t.Errorf("a named channel is a full account: %v", a)
	}
}

// The stated country goes out as shown and as its ISO code (D-101, signal
// 1): the website shows a name in the page's language (Arabic), not a code.
func TestStatedCountryCode(t *testing.T) {
	m := &contract.Mapper{Options: prod}
	for _, tc := range []struct{ kind, payload, shown, code string }{
		{"channel", `{"id":"` + chID + `","kind":"core","status":"listed","title":"Fake channel","country":"العراق"}`, "العراق", "IQ"},
		{"channel", `{"id":"` + chID + `","kind":"core","status":"listed","title":"Fake channel"}`, "", ""},
		{"channel", `{"id":"` + chID + `","kind":"core","status":"listed","title":"Fake channel","country":"Atlantis"}`, "Atlantis", ""},
		{"author", `{"id":"` + chID + `","handle":"@fakecontract","profile":{"country":"Jordan"}}`, "Jordan", "JO"},
		{"author", `{"id":"` + chID + `","handle":"@fakecontract"}`, "", ""},
	} {
		msgs, err := m.Map(row(tc.kind, chID, chID, tc.payload))
		if err != nil || len(msgs) != 1 {
			t.Fatalf("%s: %d messages, err %v", tc.payload, len(msgs), err)
		}
		a := msgs[0].Msg.(*contentv1.Account)
		if a.GetStatedCountry() != tc.shown || a.GetStatedCountryCode() != tc.code {
			t.Errorf("%s: stated country %q code %q; want %q %q", tc.payload, a.GetStatedCountry(), a.GetStatedCountryCode(), tc.shown, tc.code)
		}
	}
}

// What the contract refuses is not published: Map says why.
func TestRejectedByTheContract(t *testing.T) {
	m := &contract.Mapper{Options: prod}
	_, err := m.Map(row("video_metrics", "fakeKV7", "fakeKV7", `{"counts":{"views":-10},"channel_id":"`+chID+`"}`))
	var rej *contract.Rejected
	if !errors.As(err, &rej) || rej.Topic != contract.TopicMetrics || !strings.Contains(err.Error(), "counts.views is negative") {
		t.Errorf("a negative count: %v", err)
	}
	if _, err := m.Map(row("nonsense", "x", "x", `{}`)); !errors.Is(err, contract.ErrUnknownKind) {
		t.Errorf("unknown kind: %v", err)
	}
}

// The same row always gives the same event ID; a different read time, a
// different one.
func TestEventIDsAreStable(t *testing.T) {
	m := &contract.Mapper{Options: prod}
	r := row("video_metrics", "fakeKV1", "fakeKV1", `{"counts":{"views":10},"channel_id":"`+chID+`"}`)
	a, _ := m.Map(r)
	b, _ := m.Map(r)
	r.ObservedAt = r.ObservedAt.Add(time.Second)
	c, _ := m.Map(r)
	ida, idb, idc := envelopeOf(t, a[0]).GetEventId(), envelopeOf(t, b[0]).GetEventId(), envelopeOf(t, c[0]).GetEventId()
	if ida == "" || ida != idb || ida == idc {
		t.Errorf("event IDs %q %q %q", ida, idb, idc)
	}
}

// A video's own events say "refresh" whichever job read its page; the
// comment check's own events keep its mode.
func TestCrawlModeOfAVideoReadByItsCommentCheck(t *testing.T) {
	m := &contract.Mapper{Options: prod}
	const refresh, incremental, full = contentv1.CrawlMode_CRAWL_MODE_REFRESH, contentv1.CrawlMode_CRAWL_MODE_INCREMENTAL, contentv1.CrawlMode_CRAWL_MODE_FULL
	for _, c := range []struct {
		kind, job string
		want      contentv1.CrawlMode
	}{
		{"video", "video", refresh}, {"video", "comments", refresh}, {"video", "sweep", refresh},
		{"video_metrics", "comments", refresh}, {"video_metrics", "sweep", refresh},
		{"video", "tabs", incremental}, {"video", "backfill", contentv1.CrawlMode_CRAWL_MODE_BACKFILL},
		{"comment_coverage", "comments", incremental}, {"comment_coverage", "sweep", full},
	} {
		r := row(c.kind, "fakeKV9", "fakeKV9", `{"id":"fakeKV9","channel_id":"`+chID+`","kind":"video","counts":{"views":10},
			"published_at":"2026-11-01T10:00:00+00:00","published_precision_s":0,"comments_complete_pct":80}`)
		r.Provenance = []byte(`{"job_id":"j1","job_kind":"` + c.job + `","operations":["next"],"collector":"yts","parser_version":"test"}`)
		msgs, err := m.Map(r)
		if err != nil {
			t.Fatal(err)
		}
		if got := envelopeOf(t, msgs[0]).GetProvenance().GetMode(); got != c.want {
			t.Errorf("%s read by a %s job: %s, want %s", c.kind, c.job, got, c.want)
		}
	}
}

// A candidate: its source, its evidence (an official-API hit only by its
// keyword), the outcome, and the API's 30-day terms when only the API
// found it. The contract's Candidate check passes.
func TestCandidates(t *testing.T) {
	m := &contract.Mapper{Options: prod}
	for _, tc := range []struct {
		name, payload string
		outcome       discoveryv1.Outcome
		source        discoveryv1.Source
		apiOnly       bool
	}{
		{"API only, pending", `{"channel_id":"UCfakeCAND00000000000001","first_found":"2026-11-01T09:00:00+00:00","sources":["api_search"],
			"status":"new","evidence":[{"engine":"api","keyword":"baghdad","found_at":"2026-11-01T09:00:00+00:00"}]}`,
			discoveryv1.Outcome_OUTCOME_PENDING, discoveryv1.Source_SOURCE_OFFICIAL_API_SEARCH, true},
		{"website, added as mention", `{"channel_id":"UCfakeCAND00000000000001","first_found":"2026-11-01T09:00:00+00:00",
			"sources":["web_search","api_search"],"status":"listed","checked_at":"2026-11-02T09:00:00+00:00","decision":"mention: Iraq",
			"channel":{"kind":"mention","status":"listed"},
			"evidence":[{"engine":"web","keyword":"baghdad","video_id":"fakeCANDv1","published_at":"2026-10-31T12:00:00+00:00",
				"found_at":"2026-11-02T12:00:00+00:00"}]}`,
			discoveryv1.Outcome_OUTCOME_ADDED_RELEVANT_ONLY, discoveryv1.Source_SOURCE_KEYWORD_SEARCH, false},
		{"commenter, gone", `{"channel_id":"UCfakeCAND00000000000001","first_found":"2026-11-01T09:00:00+00:00","sources":["commenter"],
			"status":"no_match","checked_at":"2026-11-02T09:00:00+00:00","decision":"channel not found","evidence":[]}`,
			discoveryv1.Outcome_OUTCOME_UNAVAILABLE, discoveryv1.Source_SOURCE_COMMENTER, false},
	} {
		msgs, err := m.Map(row("candidate", "UCfakeCAND00000000000001", "UCfakeCAND00000000000001", tc.payload))
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		c := msgs[0].Msg.(*discoveryv1.Candidate)
		if msgs[0].Topic != contract.TopicCandidate || msgs[0].Key != "yt:account:UCfakeCAND00000000000001" ||
			c.GetOutcome() != tc.outcome || c.GetSource() != tc.source || c.GetTargetPlatform() != "yt" {
			t.Errorf("%s: %s %s %v", tc.name, msgs[0].Topic, msgs[0].Key, c)
		}
		if got := c.GetProvenance().GetTermsExpireAt() != nil; got != tc.apiOnly {
			t.Errorf("%s: terms_expire_at set %v, want %v", tc.name, got, tc.apiOnly)
		}
		for _, e := range c.GetEvidence() {
			if e.GetVia() == "api_search" && (e.GetContentId() != "" || e.GetUrl() != "") {
				t.Errorf("%s: an API hit carries a video: %v", tc.name, e)
			}
			if e.GetVia() == "web_search" && (e.GetContentId() != "yt:post:fakeCANDv1" || e.GetContentTime().GetPrecision() != contentv1.TimePrecision_TIME_PRECISION_DAY) {
				t.Errorf("%s: website evidence %v", tc.name, e)
			}
		}
	}
}

// The date of a video that a search found is as precise as the text the
// search showed ("1 year ago" can be a year off), never "to the day" for all.
func TestEvidenceDatesArePreciseAsTheTextWas(t *testing.T) {
	m := &contract.Mapper{Options: prod}
	found := time.Date(2026, 12, 26, 9, 0, 0, 0, time.UTC)
	const day = 24 * time.Hour
	for _, tc := range []struct {
		ago  time.Duration
		want contentv1.TimePrecision
	}{
		{0, contentv1.TimePrecision_TIME_PRECISION_MINUTE},
		{59 * time.Minute, contentv1.TimePrecision_TIME_PRECISION_MINUTE},
		{time.Hour, contentv1.TimePrecision_TIME_PRECISION_HOUR},
		{23 * time.Hour, contentv1.TimePrecision_TIME_PRECISION_HOUR},
		{day, contentv1.TimePrecision_TIME_PRECISION_DAY},
		{6 * day, contentv1.TimePrecision_TIME_PRECISION_DAY},
		{7 * day, contentv1.TimePrecision_TIME_PRECISION_WEEK},
		{28 * day, contentv1.TimePrecision_TIME_PRECISION_WEEK},
		{30 * day, contentv1.TimePrecision_TIME_PRECISION_MONTH},
		{11 * 30 * day, contentv1.TimePrecision_TIME_PRECISION_MONTH},
		{365 * day, contentv1.TimePrecision_TIME_PRECISION_YEAR},
		{5 * 365 * day, contentv1.TimePrecision_TIME_PRECISION_YEAR},
		{-1, contentv1.TimePrecision_TIME_PRECISION_YEAR}, // -1: not said when it was found
	} {
		at, seen := found.Add(-tc.ago), `"`+found.Format(time.RFC3339)+`"`
		if tc.ago == -1 {
			at, seen = found, "null"
		}
		for _, engine := range []string{"web", "hashtag", "trending"} {
			msgs, err := m.Map(row("candidate", "UCfakeCAND00000000000001", "UCfakeCAND00000000000001",
				`{"channel_id":"UCfakeCAND00000000000001","first_found":"2026-11-01T09:00:00+00:00","sources":["web_search"],"status":"new",
				"evidence":[{"engine":"`+engine+`","video_id":"fakeCANDv1","published_at":"`+at.Format(time.RFC3339)+`","found_at":`+seen+`}]}`))
			if err != nil {
				t.Fatal(err)
			}
			if got := msgs[0].Msg.(*discoveryv1.Candidate).GetEvidence()[0].GetContentTime().GetPrecision(); got != tc.want {
				t.Errorf("%s, %v ago: %s, want %s", engine, tc.ago, got, tc.want)
			}
		}
	}
}

// An hour's roll-up: its counters, its status and why, keyed by its job.
func TestCoverage(t *testing.T) {
	m := &contract.Mapper{Options: prod}
	msgs, err := m.Map(row("coverage", "comments@2026-11-07T08:00Z", "comments@2026-11-07T08:00Z",
		`{"hour":"2026-11-07T08:00:00+00:00","kind":"comments","jobs":40,"failures":3,"requests":120,"bytes":500000,"blocks":2,"run_ms":90000}`))
	if err != nil {
		t.Fatal(err)
	}
	c := msgs[0].Msg.(*coveragev1.JobCoverage)
	if msgs[0].Topic != contract.TopicCoverage || msgs[0].Key != "yts:comments@2026-11-07T08:00Z" || c.GetJobCount() != 40 ||
		c.GetStatus() != coveragev1.JobStatus_JOB_STATUS_PARTIAL || c.GetCounters()["requests"] != 120 || c.GetCounters()["blocked"] != 2 ||
		len(c.GetReasons()) != 2 || c.GetWindowTo().AsTime().Sub(c.GetWindowFrom().AsTime()) != time.Hour {
		t.Errorf("coverage %s %v", msgs[0].Key, c)
	}
}

// A stored image: its record (content.media, kept forever), its
// announcement to analysis with its object, deadline and consumers, and
// its deletion. Every one passes the contract's check.
func TestMedia(t *testing.T) {
	m := &contract.Mapper{Options: prod, MediaBucket: "sb-media", MediaPrefix: "yts/"}
	const sha = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	base := `"kind":"thumb","entity_id":"fakeMEDv1","channel_id":"` + chID + `","sha256":"` + sha + `",
		"object_key":"thumb/fakeMEDv1/` + sha + `.jpg","source_url":"https://i.ytimg.com/vi/fakeMEDv1/hqdefault.jpg",
		"content_type":"image/jpeg","bytes":20000,"first_seen":"2026-11-07T08:00:00+00:00"`
	const id = "yt:media:thumb:fakeMEDv1:0123456789abcdef"

	msgs, err := m.Map(row("media", "thumb:fakeMEDv1:0123456789abcdef", "", `{`+base+`,"attempt":0}`))
	if err != nil {
		t.Fatal(err)
	}
	rec := msgs[0].Msg.(*contentv1.Media)
	if msgs[0].Topic != contract.TopicMedia || msgs[0].Key != id || rec.GetEnvelope().GetId() != id ||
		rec.GetOwnerId() != "yt:post:fakeMEDv1" || rec.GetOwnerKind() != "post" || rec.GetRole() != contentv1.MediaRole_MEDIA_ROLE_THUMBNAIL ||
		rec.GetType() != contentv1.MediaType_MEDIA_TYPE_IMAGE || rec.GetSizeBytes() != 20000 || rec.GetEnvelope().GetContentHash() == "" {
		t.Errorf("media %s %v", msgs[0].Key, rec)
	}

	msgs, err = m.Map(row("media_ready", "thumb:fakeMEDv1:0123456789abcdef", "",
		`{`+base+`,"announced_at":"2026-11-07T09:00:00+00:00","delete_after":"2026-11-10T09:00:00+00:00","attempt":1}`))
	if err != nil {
		t.Fatal(err)
	}
	ready := msgs[0].Msg.(*mediav1.MediaReady)
	if msgs[0].Topic != contract.TopicMediaReady || msgs[0].Key != id || ready.GetAccountId() != "yt:account:"+chID ||
		ready.GetObject().GetBucket() != "sb-media" || ready.GetObject().GetKey() != "yts/thumb/fakeMEDv1/"+sha+".jpg" ||
		ready.GetObject().GetSha256() != sha || ready.GetAttempt() != 1 || !contains(ready.GetRequiredConsumers(), "sb-analysis") ||
		ready.GetDeleteAfter().AsTime().Sub(ready.GetStoredAt().AsTime()) != 73*time.Hour {
		t.Errorf("media_ready %s %v", msgs[0].Key, ready)
	}
	// Without a bucket nothing can be announced.
	if _, err := (&contract.Mapper{Options: prod}).Map(row("media_ready", "x", "", `{`+base+`,"attempt":1}`)); err == nil {
		t.Error("an announcement without a bucket must fail")
	}
	// A deadline under 24 hours after the file was stored is refused.
	var rej *contract.Rejected
	if _, err := m.Map(row("media_ready", "x", "", `{`+base+`,"delete_after":"2026-11-07T09:00:00+00:00","attempt":1}`)); !errors.As(err, &rej) {
		t.Errorf("a deadline an hour after storing: %v", err)
	}

	for reason, want := range map[string]mediav1.DeleteReason{"processed": mediav1.DeleteReason_DELETE_REASON_PROCESSED,
		"expired": mediav1.DeleteReason_DELETE_REASON_EXPIRED} {
		msgs, err = m.Map(row("media_deleted", "thumb:fakeMEDv1:0123456789abcdef", "",
			`{`+base+`,"attempt":1,"deleted_at":"2026-11-08T09:00:00+00:00","delete_reason":"`+reason+`"}`))
		if err != nil {
			t.Fatal(err)
		}
		del := msgs[0].Msg.(*mediav1.MediaDeleted)
		if msgs[0].Topic != contract.TopicMediaDeleted || msgs[0].Key != id || del.GetReason() != want || del.GetDeletedAt() == nil {
			t.Errorf("media_deleted %s %v", reason, del)
		}
	}

	// Avatars and banners belong to their channel; a commenter's avatar to
	// the commenter.
	for kind, role := range map[string]contentv1.MediaRole{"avatar": contentv1.MediaRole_MEDIA_ROLE_PROFILE_PICTURE,
		"banner": contentv1.MediaRole_MEDIA_ROLE_BANNER, "author_avatar": contentv1.MediaRole_MEDIA_ROLE_PROFILE_PICTURE} {
		msgs, err := m.Map(row("media", kind, "", `{"kind":"`+kind+`","entity_id":"UCfakeMEDAUTHOR000000001","sha256":"`+sha+`",
			"object_key":"k","source_url":"https://yt3.ggpht.com/fake","content_type":"image/jpeg","bytes":1,"first_seen":"2026-11-07T08:00:00+00:00"}`))
		if err != nil {
			t.Fatalf("%s: %v", kind, err)
		}
		rec := msgs[0].Msg.(*contentv1.Media)
		if rec.GetOwnerId() != "yt:account:UCfakeMEDAUTHOR000000001" || rec.GetOwnerKind() != "account" || rec.GetRole() != role {
			t.Errorf("%s: %v", kind, rec)
		}
		// Handed off too (the owner, 11 November): announced to analysis
		// as the account's picture, in production mode.
		msgs, err = m.Map(row("media_ready", kind, "", `{"kind":"`+kind+`","entity_id":"UCfakeMEDAUTHOR000000001","sha256":"`+sha+`",
			"object_key":"`+kind+`/k.jpg","source_url":"https://yt3.ggpht.com/fake","content_type":"image/jpeg","bytes":1,
			"first_seen":"2026-11-07T08:00:00+00:00","announced_at":"2026-11-07T09:00:00+00:00","delete_after":"2026-11-10T09:00:00+00:00","attempt":1}`))
		if err != nil {
			t.Fatalf("%s ready: %v", kind, err)
		}
		ready := msgs[0].Msg.(*mediav1.MediaReady)
		if ready.GetOwnerId() != "yt:account:UCfakeMEDAUTHOR000000001" || ready.GetAccountId() != "yt:account:UCfakeMEDAUTHOR000000001" ||
			ready.GetRole() != role || ready.GetObject().GetKey() != "yts/"+kind+"/k.jpg" {
			t.Errorf("%s ready: %v", kind, ready)
		}
	}

	// A community post's image (fix 21) belongs to its post, as the post's
	// own content, and is handed off with its channel as the account.
	msgs, err = m.Map(row("media", "post_image", "", `{"kind":"post_image","entity_id":"UgkxFAKEMEDPOST","channel_id":"`+chID+`",
		"sha256":"`+sha+`","object_key":"k","source_url":"https://yt3.ggpht.com/fakepost","content_type":"image/jpeg","bytes":1,
		"first_seen":"2026-11-13T08:00:00+00:00"}`))
	if err != nil {
		t.Fatal(err)
	}
	rec = msgs[0].Msg.(*contentv1.Media)
	if rec.GetOwnerId() != "yt:post:UgkxFAKEMEDPOST" || rec.GetOwnerKind() != "post" || rec.GetRole() != contentv1.MediaRole_MEDIA_ROLE_CONTENT {
		t.Errorf("post image: %v", rec)
	}
	msgs, err = m.Map(row("media_ready", "post_image", "", `{"kind":"post_image","entity_id":"UgkxFAKEMEDPOST","channel_id":"`+chID+`",
		"sha256":"`+sha+`","object_key":"post_image/k.jpg","source_url":"https://yt3.ggpht.com/fakepost","content_type":"image/jpeg","bytes":1,
		"first_seen":"2026-11-13T08:00:00+00:00","announced_at":"2026-11-13T09:00:00+00:00","delete_after":"2026-11-16T09:00:00+00:00","attempt":1}`))
	if err != nil {
		t.Fatal(err)
	}
	if ready := msgs[0].Msg.(*mediav1.MediaReady); ready.GetOwnerId() != "yt:post:UgkxFAKEMEDPOST" ||
		ready.GetAccountId() != "yt:account:"+chID || ready.GetRole() != contentv1.MediaRole_MEDIA_ROLE_CONTENT {
		t.Errorf("post image ready: %v", ready)
	}
}

// The owner, 20 December: "Show the names and all information of all
// accounts/pages not just codes". A comment's author carries the commenter's
// ID, URL, handle, picture and verification as the comment showed them.
func TestCommentAuthorIdentity(t *testing.T) {
	m := &contract.Mapper{Options: prod}
	msgs, err := m.Map(row("comment", "fakeKC7", "fakeKV7", `{"id":"fakeKC7","parent_kind":"video","parent_id":"fakeKV7","channel_id":"`+chID+`",
		"author_id":"UCfakeCOMMENTER000000001","author_handle":"@fakecommenter","author_avatar_url":"https://yt3.example.invalid/fake.jpg",
		"author_badges":{"verified":true},"text":"synthetic","text_hash":"AA==","published_at":"2026-12-01T10:00:00+00:00",
		"published_precision_s":3600}`))
	if err != nil {
		t.Fatal(err)
	}
	ref := msgs[0].Msg.(*contentv1.Comment).GetAuthor().GetAccount()
	if ref.GetNativeId() != "UCfakeCOMMENTER000000001" || ref.GetHandle() != "@fakecommenter" || ref.GetUrl() == "" ||
		ref.GetPictureUrl() != "https://yt3.example.invalid/fake.jpg" || !ref.GetVerified() || ref.Verified == nil {
		t.Errorf("comment author %v", ref)
	}
	// Without badge information, verification is left unknown, not false.
	msgs, err = m.Map(row("comment", "fakeKC6", "fakeKV7", `{"id":"fakeKC6","parent_kind":"video","parent_id":"fakeKV7","channel_id":"`+chID+`",
		"author_id":"UCfakeCOMMENTER000000002","author_handle":"Fake Name","text":"synthetic","text_hash":"AA=="}`))
	if err != nil {
		t.Fatal(err)
	}
	ref = msgs[0].Msg.(*contentv1.Comment).GetAuthor().GetAccount()
	if ref.Verified != nil || ref.GetDisplayName() != "Fake Name" {
		t.Errorf("comment author without badges %v", ref)
	}
	// An erased account's comment (D-098), on an erased account's video:
	// the replacement only, with no link, and it passes the checks.
	msgs, err = m.Map(row("comment", "fakeKC5", "fakeKV7", `{"id":"fakeKC5","parent_kind":"video","parent_id":"fakeKV7",
		"channel_id":"erased:fakeOWNER","author_id":"erased:fakeAUTHOR","text":"synthetic","text_hash":"AA=="}`))
	if err != nil {
		t.Fatal(err)
	}
	c := msgs[0].Msg.(*contentv1.Comment)
	ref = c.GetAuthor().GetAccount()
	if ref.GetId() != "yt:account:erased:fakeAUTHOR" || ref.GetNativeId() != "" || ref.GetUrl() != "" || ref.GetHandle() != "" ||
		ref.GetDisplayName() != "" {
		t.Errorf("an erased author %v; want the replacement only", ref)
	}
	if c.GetAccountId() != "yt:account:erased:fakeOWNER" {
		t.Errorf("an erased owner %q; want the replacement", c.GetAccountId())
	}
}

// Accounts on the other collectors' platforms seen on YouTube go out as
// discovery.candidate for that platform (the owner, 20 December), and pass
// the contract's production checks.
func TestCrossPlatformCandidates(t *testing.T) {
	m := &contract.Mapper{Options: prod}
	for _, tc := range []struct {
		name, payload, target, handle, native, id, via string
	}{
		{"Instagram from an About panel", `{"ref":"ig:fakeiraqig","platform":"ig","handle":"fakeiraqig","native_id":null,
			"url":"https://www.instagram.com/fakeiraqig/","channel_id":"` + chID + `","found_in":"about",
			"first_seen":"2026-12-20T09:00:00+00:00","last_seen":"2026-12-20T09:00:00+00:00"}`,
			"ig", "fakeiraqig", "", "", "about_panel"},
		{"Facebook by ID from a commenter", `{"ref":"fb:id:100000000000001","platform":"fb","handle":null,
			"native_id":"100000000000001","url":"https://www.facebook.com/profile.php?id=100000000000001",
			"channel_id":"UCfakeCOMMENTER000000001","found_in":"profile","first_seen":"2026-12-20T09:00:00+00:00",
			"last_seen":"2026-12-20T09:00:00+00:00"}`,
			"fb", "", "100000000000001", "fb:account:100000000000001", "commenter_profile"},
	} {
		msgs, err := m.Map(row("xcandidate", "ref", chID, tc.payload))
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		c := msgs[0].Msg.(*discoveryv1.Candidate)
		a := c.GetAccount()
		if msgs[0].Topic != contract.TopicCandidate || c.GetTargetPlatform() != tc.target || c.GetSourcePlatform() != "yt" ||
			c.GetFoundBy() != "yts" || c.GetSource() != discoveryv1.Source_SOURCE_PROFILE_LINK ||
			c.GetOutcome() != discoveryv1.Outcome_OUTCOME_PENDING || a.GetPlatform() != tc.target || a.GetHandle() != tc.handle ||
			a.GetNativeId() != tc.native || a.GetId() != tc.id || a.GetUrl() == "" {
			t.Errorf("%s: %s %v", tc.name, msgs[0].Topic, c)
		}
		if len(c.GetEvidence()) != 1 || c.GetEvidence()[0].GetVia() != tc.via || c.GetEvidence()[0].GetUrl() == "" {
			t.Errorf("%s: evidence %v", tc.name, c.GetEvidence())
		}
	}
}

// A candidate another collector handed in: the outcome says who found it,
// on which platform and how (the owner, 20 December).
func TestHandedInCandidate(t *testing.T) {
	m := &contract.Mapper{Options: prod}
	msgs, err := m.Map(row("candidate", "UCfakeCAND00000000000002", "UCfakeCAND00000000000002",
		`{"channel_id":"UCfakeCAND00000000000002","first_found":"2026-12-20T09:00:00+00:00","sources":["handoff"],"status":"new",
		"handoff_by":"igs","handoff_from":"ig","handoff_source":"SOURCE_MENTION","evidence":[]}`))
	if err != nil {
		t.Fatal(err)
	}
	c := msgs[0].Msg.(*discoveryv1.Candidate)
	if c.GetTargetPlatform() != "yt" || c.GetFoundBy() != "igs" || c.GetSourcePlatform() != "ig" ||
		c.GetSource() != discoveryv1.Source_SOURCE_MENTION || c.GetOutcome() != discoveryv1.Outcome_OUTCOME_PENDING {
		t.Errorf("handed-in candidate %v", c)
	}
	// Without a known source name: a profile link.
	msgs, err = m.Map(row("candidate", "UCfakeCAND00000000000002", "UCfakeCAND00000000000002",
		`{"channel_id":"UCfakeCAND00000000000002","first_found":"2026-12-20T09:00:00+00:00","sources":["handoff"],"status":"new",
		"handoff_by":"fbs","handoff_from":"fb","handoff_source":"SOURCE_NOT_A_NAME","evidence":[]}`))
	if err != nil {
		t.Fatal(err)
	}
	if c := msgs[0].Msg.(*discoveryv1.Candidate); c.GetSource() != discoveryv1.Source_SOURCE_PROFILE_LINK || c.GetFoundBy() != "fbs" {
		t.Errorf("unknown source %v", c)
	}
}

// A channel of the owner's list that waits in the ranking: source IMPORT.
func TestImportedCandidate(t *testing.T) {
	m := &contract.Mapper{Options: prod}
	msgs, err := m.Map(row("candidate", "UCfakeCAND00000000000007", "UCfakeCAND00000000000007",
		`{"channel_id":"UCfakeCAND00000000000007","first_found":"2026-12-26T09:00:00+00:00","sources":["import"],"status":"new","evidence":[]}`))
	if err != nil {
		t.Fatal(err)
	}
	if c := msgs[0].Msg.(*discoveryv1.Candidate); c.GetSource() != discoveryv1.Source_SOURCE_IMPORT || c.GetOutcome() != discoveryv1.Outcome_OUTCOME_PENDING ||
		c.GetFoundBy() != "yts" {
		t.Errorf("imported candidate %v", c)
	}
}

// A candidate found on a hashtag page: source HASHTAG_PAGE, with the video
// as evidence.
func TestHashtagCandidate(t *testing.T) {
	m := &contract.Mapper{Options: prod}
	msgs, err := m.Map(row("candidate", "UCfakeCAND00000000000003", "UCfakeCAND00000000000003",
		`{"channel_id":"UCfakeCAND00000000000003","first_found":"2026-12-20T09:00:00+00:00","sources":["hashtag_search"],"status":"new",
		"evidence":[{"engine":"hashtag","keyword":"basra","video_id":"fakeTAGv1","published_at":"2026-12-20T08:00:00+00:00"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	c := msgs[0].Msg.(*discoveryv1.Candidate)
	if c.GetSource() != discoveryv1.Source_SOURCE_HASHTAG_PAGE || len(c.GetEvidence()) != 1 ||
		c.GetEvidence()[0].GetVia() != "hashtag_search" || c.GetEvidence()[0].GetContentId() != "yt:post:fakeTAGv1" {
		t.Errorf("hashtag candidate %v", c)
	}
}

// A candidate from the trending page in Iraq: related, with the video.
func TestTrendingCandidate(t *testing.T) {
	m := &contract.Mapper{Options: prod}
	msgs, err := m.Map(row("candidate", "UCfakeCAND00000000000004", "UCfakeCAND00000000000004",
		`{"channel_id":"UCfakeCAND00000000000004","first_found":"2026-12-20T09:00:00+00:00","sources":["trending"],"status":"new",
		"evidence":[{"engine":"trending","keyword":null,"video_id":"fakeTRv1","published_at":"2026-12-20T08:00:00+00:00"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	c := msgs[0].Msg.(*discoveryv1.Candidate)
	if c.GetSource() != discoveryv1.Source_SOURCE_RELATED || len(c.GetEvidence()) != 1 ||
		c.GetEvidence()[0].GetVia() != "trending_iq" || c.GetEvidence()[0].GetContentId() != "yt:post:fakeTRv1" {
		t.Errorf("trending candidate %v", c)
	}
}

// A checked candidate carries the Iraq filter's rules, keywords and score
// (the owner, 20 December); a low score is marked not relevant.
func TestCandidateRelevance(t *testing.T) {
	m := &contract.Mapper{Options: prod}
	for _, tc := range []struct {
		score    string
		relevant bool
	}{{"0.8", true}, {"0.1", false}} {
		msgs, err := m.Map(row("candidate", "UCfakeCAND00000000000005", "UCfakeCAND00000000000005",
			`{"channel_id":"UCfakeCAND00000000000005","first_found":"2026-12-20T09:00:00+00:00","sources":["web_search"],
			"status":"listed","checked_at":"2026-12-20T10:00:00+00:00","decision":"core: country is Iraq","channel":{"kind":"core","status":"listed"},
			"relevance_score":`+tc.score+`,"relevance_rules":["region-IQ","phone-964"],"relevance_keywords":[],"evidence":[]}`))
		if err != nil {
			t.Fatal(err)
		}
		r := msgs[0].Msg.(*discoveryv1.Candidate).GetRelevance()
		if r == nil || r.GetRelevant() != tc.relevant || r.Score == nil || len(r.GetMatchedRules()) != 2 || r.GetMatchedRules()[0] != "region-IQ" {
			t.Errorf("score %s: relevance %v", tc.score, r)
		}
	}
}

// A candidate that waits in the ranking is pending, with its relevance; one
// the ranking followed was decided when it was followed, not when checked.
func TestCandidateRanking(t *testing.T) {
	m := &contract.Mapper{Options: prod}
	for _, tc := range []struct {
		name, fields string
		outcome      discoveryv1.Outcome
		decided      string
	}{
		{"waiting", `"status":"checked","decision":"core: country is Iraq"`, discoveryv1.Outcome_OUTCOME_PENDING, ""},
		{"followed", `"status":"listed","decision":"core: country is Iraq","followed_at":"2026-12-28T09:00:00+00:00","channel":{"kind":"core","status":"listed"}`,
			discoveryv1.Outcome_OUTCOME_ADDED, "2026-12-28T09:00:00Z"},
		{"listed by its check", `"status":"listed","decision":"core: country is Iraq","followed_at":null,"channel":{"kind":"core","status":"listed"}`,
			discoveryv1.Outcome_OUTCOME_ADDED, "2026-12-26T10:00:00Z"},
		{"listed by somebody else", `"status":"listed","decision":null,"channel":{"kind":"core","status":"listed"}`,
			discoveryv1.Outcome_OUTCOME_ALREADY_LISTED, "2026-12-26T10:00:00Z"},
	} {
		msgs, err := m.Map(row("candidate", "UCfakeCAND00000000000006", "UCfakeCAND00000000000006",
			`{"channel_id":"UCfakeCAND00000000000006","first_found":"2026-12-25T09:00:00+00:00","sources":["web_search"],
			"checked_at":"2026-12-26T10:00:00+00:00","relevance_score":0.8,"relevance_rules":["region-IQ"],"evidence":[],`+tc.fields+`}`))
		if err != nil {
			t.Fatal(err)
		}
		c := msgs[0].Msg.(*discoveryv1.Candidate)
		got := ""
		if c.DecidedAt != nil {
			got = c.GetDecidedAt().AsTime().Format(time.RFC3339)
		}
		if c.GetOutcome() != tc.outcome || got != tc.decided || !c.GetRelevance().GetRelevant() {
			t.Errorf("%s: outcome %v, decided %q, relevance %v", tc.name, c.GetOutcome(), got, c.GetRelevance())
		}
	}
}
