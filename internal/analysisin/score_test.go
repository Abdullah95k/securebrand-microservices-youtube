package analysisin_test

import (
	"context"
	"testing"
	"time"

	analysisv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/analysis/v1"
	contentv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/content/v1"
	"github.com/twmb/franz-go/pkg/kgo"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/analysisin"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/db/dbtest"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/queue"
)

const (
	high = "UCfakeSCOREHIGH000000001"
	low  = "UCfakeSCORELOW0000000001"
	none = "UCfakeSCORENONE000000001"
	gone = "UCfakeSCOREGONE000000001"
)

var scoredAt = time.Date(2026, 12, 20, 9, 5, 0, 0, time.UTC)

// scoreRecord is a synthetic CandidateScore, shaped like the contract's
// sample.
func scoreRecord(t *testing.T, platform, channel string, score float64, band string, at time.Time) *kgo.Record {
	t.Helper()
	m := &analysisv1.CandidateScore{
		EventId: "evt-fake-score-" + channel, TargetPlatform: platform,
		Account:   &contentv1.AccountRef{Platform: platform, Id: platform + ":account:" + channel, NativeId: channel},
		Relevance: &contentv1.Relevance{Relevant: proto.Bool(score >= 0.3), Score: proto.Float64(score), MatchedKeywordIds: []string{"fakeplace:en:fakeplace"}},
		Topics:    []string{"services.fake"}, ScoredAt: timestamppb.New(at), Band: band, CandidateEventId: "evt-fake-cand",
	}
	v, err := proto.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return &kgo.Record{Topic: analysisin.TopicCandidateScore, Key: []byte(m.GetAccount().GetId()), Value: v}
}

func rank(t *testing.T, ctx context.Context, c *analysisin.Consumer, channel string) int {
	t.Helper()
	return count(t, c.Pool, `SELECT tier_rank FROM schedule WHERE kind = 'candidate' AND entity_id = $1`, channel)
}

// Analysis's scores order the waiting candidate checks: high first, low
// last, the rest in turn; nothing is dropped. Scores for other platforms or
// unknown channels, and older ones, change nothing; a tombstone gives the
// check its usual turn back.
func TestCandidateScores(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	c := &analysisin.Consumer{Pool: pool, Log: quiet}
	now := time.Now()
	// Without scores the oldest is checked first: none, then low, then high.
	for i, ch := range []string{none, low, high} {
		if _, err := pool.Exec(ctx, `INSERT INTO candidates (channel_id) VALUES ($1)`, ch); err != nil {
			t.Fatal(err)
		}
		if _, err := queue.Ensure(ctx, pool, queue.KindCandidate, ch, ch, queue.P3, now.Add(time.Duration(i-10)*time.Minute)); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name string
		r    *kgo.Record
		want analysisin.Result
	}{
		{"high", scoreRecord(t, "yt", high, 0.82, "high", scoredAt), analysisin.Applied},
		{"low, by score alone", scoreRecord(t, "yt", low, 0.12, "", scoredAt), analysisin.Applied},
		{"an older score", scoreRecord(t, "yt", high, 0.10, "low", scoredAt.Add(-time.Hour)), analysisin.Older},
		{"not a candidate here", scoreRecord(t, "yt", gone, 0.9, "high", scoredAt), analysisin.Skipped},
		{"another platform", scoreRecord(t, "fb", high, 0.9, "high", scoredAt), analysisin.Skipped},
		{"not a message", &kgo.Record{Topic: analysisin.TopicCandidateScore, Value: []byte{0xff, 0x01}}, analysisin.Invalid},
	} {
		got, err := c.Process(ctx, tc.r)
		if err != nil || got != tc.want {
			t.Errorf("%s: %q (%v), want %q", tc.name, got, err, tc.want)
		}
	}
	if r := rank(t, ctx, c, high); r != 1 {
		t.Errorf("a high score goes first: rank %d", r)
	}
	if r := rank(t, ctx, c, low); r != 3 {
		t.Errorf("a low score goes last: rank %d", r)
	}
	if r := rank(t, ctx, c, none); r != 2 {
		t.Errorf("no score keeps its turn: rank %d", r)
	}
	if n := count(t, pool, `SELECT count(*) FROM candidate_scores WHERE channel_id = $1 AND band = 'high' AND topics = '{services.fake}'`, high); n != 1 {
		t.Error("the newest score is kept, with its topics")
	}
	if n := count(t, pool, `SELECT count(*) FROM candidate_scores WHERE channel_id = $1`, gone); n != 0 {
		t.Error("no score is kept for a channel that isn't a candidate")
	}
	// A check queued again later takes its score's rank.
	if _, err := pool.Exec(ctx, `DELETE FROM schedule WHERE entity_id = $1`, high); err != nil {
		t.Fatal(err)
	}
	if _, err := queue.Ensure(ctx, pool, queue.KindCandidate, high, high, queue.P3, now); err != nil {
		t.Fatal(err)
	}
	if r := rank(t, ctx, c, high); r != 1 {
		t.Errorf("a new check of a scored candidate: rank %d", r)
	}
	// Checks run high first, then the unscored, then low.
	jobs, err := queue.Lease(ctx, pool, "test", []string{queue.KindCandidate}, 3, time.Minute)
	if err != nil || len(jobs) != 3 {
		t.Fatalf("lease: %v, err %v", jobs, err)
	}
	if jobs[0].EntityID != high || jobs[1].EntityID != none || jobs[2].EntityID != low {
		t.Errorf("order %s, %s, %s; want high, none, low", jobs[0].EntityID, jobs[1].EntityID, jobs[2].EntityID)
	}
	// A tombstone removes the score.
	if got, err := c.Process(ctx, &kgo.Record{Topic: analysisin.TopicCandidateScore, Key: []byte("yt:account:" + low)}); err != nil || got != analysisin.Dropped {
		t.Errorf("tombstone: %q (%v)", got, err)
	}
	if n := count(t, pool, `SELECT count(*) FROM candidate_scores WHERE channel_id = $1`, low); n != 0 {
		t.Error("a tombstone removes the score")
	}
	if got, _ := c.Process(ctx, &kgo.Record{Topic: analysisin.TopicCandidateScore, Key: []byte("fb:account:fake")}); got != analysisin.Invalid {
		t.Errorf("a tombstone for another platform: %q", got)
	}
}
