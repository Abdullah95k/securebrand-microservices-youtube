package analysisin

import (
	"context"
	"strings"

	analysisv1 "github.com/abdullah95k/securebrand-contracts/gen/go/securebrand/analysis/v1"
	"github.com/twmb/franz-go/pkg/kgo"
	"google.golang.org/protobuf/proto"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/discovery"
)

// score keeps analysis's score of one of yts's candidates and moves its
// waiting check: high ones first, low ones last, the rest in turn
// (score_rank). A score for another platform, for a channel that isn't a
// candidate here (never found, or erased), or older than the one kept
// changes nothing.
func (c *Consumer) score(ctx context.Context, r *kgo.Record) (Result, error) {
	if len(r.Value) == 0 {
		id, _ := discovery.Target(string(r.Key), "", "", "")
		if id == "" || !strings.HasPrefix(string(r.Key), "yt:") {
			return Invalid, nil
		}
		if _, err := c.Pool.Exec(ctx, `DELETE FROM candidate_scores WHERE channel_id = $1`, id); err != nil {
			return "", err
		}
		return Dropped, c.rerank(ctx, id)
	}
	var m analysisv1.CandidateScore
	if err := proto.Unmarshal(r.Value, &m); err != nil {
		return Invalid, nil
	}
	if m.GetTargetPlatform() != "yt" {
		return Skipped, nil
	}
	a := m.GetAccount()
	id, _ := discovery.Target(a.GetId(), a.GetNativeId(), "", a.GetUrl())
	if id == "" || m.GetScoredAt() == nil {
		return Invalid, nil
	}
	rel := m.GetRelevance()
	var score *float64
	if rel != nil && rel.Score != nil {
		s := rel.GetScore()
		score = &s
	}
	band := strings.ToLower(m.GetBand())
	tag, err := c.Pool.Exec(ctx, `INSERT INTO candidate_scores (channel_id, score, band, topics, matched_keywords, event_id, candidate_event_id, scored_at)
		SELECT $1, $2, NULLIF($3, ''), $4, $5, NULLIF($6, ''), NULLIF($7, ''), $8
		WHERE EXISTS (SELECT 1 FROM candidates WHERE channel_id = $1)
		ON CONFLICT (channel_id) DO UPDATE SET score = EXCLUDED.score, band = EXCLUDED.band, topics = EXCLUDED.topics,
			matched_keywords = EXCLUDED.matched_keywords, event_id = EXCLUDED.event_id,
			candidate_event_id = EXCLUDED.candidate_event_id, scored_at = EXCLUDED.scored_at, received_at = now()
		WHERE candidate_scores.scored_at <= EXCLUDED.scored_at`,
		id, score, band, nonNil(m.GetTopics()), nonNil(rel.GetMatchedKeywordIds()), m.GetEventId(), m.GetCandidateEventId(),
		m.GetScoredAt().AsTime())
	if err != nil {
		return "", err
	}
	if tag.RowsAffected() == 0 {
		var known bool
		if err := c.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM candidates WHERE channel_id = $1)`, id).Scan(&known); err != nil {
			return "", err
		}
		if !known {
			return Skipped, nil
		}
		return Older, nil
	}
	return Applied, c.rerank(ctx, id)
}

// rerank gives the channel's candidate check, if it is waiting, the rank
// its score (or, without one, its channel) gives.
func (c *Consumer) rerank(ctx context.Context, channelID string) error {
	_, err := c.Pool.Exec(ctx, `UPDATE schedule s SET tier_rank = COALESCE(
			(SELECT score_rank(band, score) FROM candidate_scores WHERE channel_id = $1),
			(SELECT queue_rank(tier, relevance_score) FROM channels WHERE id = $1), 2)
		WHERE kind = 'candidate' AND entity_id = $1 AND (lease_until IS NULL OR lease_until < now())`, channelID)
	return err
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}
