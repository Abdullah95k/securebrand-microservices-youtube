package discovery

import (
	"math"
	"time"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/policy"
)

// The channel score (the owner, 20 December: "a channel score (reach,
// relevance, activity) and tiers, so the crawl budget goes to the best
// channels and dormant ones move down"). Each part is 0 to 1:
//
//   - reach: subscribers on a log scale (1K ≈ 0.43, 100K ≈ 0.71, 1M ≈ 0.86,
//     10M = 1);
//   - relevance: the Iraq filter's score (package iraq) doubled, at most 1,
//     so the country alone (0.5) counts as fully Iraqi and a +964 number
//     alone (0.3) as 0.6; a channel not scored (the owner's own, or listed
//     before the filter) counts as 1;
//   - activity: how recent the newest upload is (two weeks 1, a month 0.75,
//     three months 0.5, six months 0.25) averaged with how often it uploads
//     (12 or more in 90 days = 1); 0.5 while no upload is known.
//
// The score weighs reach 0.6, relevance 0.2 and activity 0.2. Tier A is a
// score of 0.80 or more, B 0.72 or more, C the rest, and D a channel with
// nothing uploaded in 180 days, whatever its score.
const (
	ScoreA = 0.80
	ScoreB = 0.72

	reachWeight     = 0.6
	relevanceWeight = 0.2
	activityWeight  = 0.2
	dormantAfter    = 180 * 24 * time.Hour
	relevanceFull   = 0.5 // the Iraq filter's weight for the country
)

// Signals are what a channel's score is made from.
type Signals struct {
	Subscribers int64
	Relevance   *float64  // the Iraq filter's score; nil = not scored
	Newest      time.Time // the newest upload known; zero = none known
	Uploads90   int       // uploads in the last 90 days
}

// Score is a channel's score, its parts and the tier it gives.
type Score struct {
	Reach, Relevance, Activity, Total float64
	Tier                              policy.Tier
}

// ScoreChannel scores a core channel and gives its tier.
func ScoreChannel(s Signals, now time.Time) Score {
	var sc Score
	if s.Subscribers > 0 {
		sc.Reach = math.Min(1, math.Log10(float64(s.Subscribers)+1)/7)
	}
	sc.Relevance = 1
	if s.Relevance != nil {
		sc.Relevance = math.Max(0, math.Min(1, *s.Relevance/relevanceFull))
	}
	sc.Activity = 0.5
	if !s.Newest.IsZero() {
		age := now.Sub(s.Newest)
		recency := 0.0
		switch {
		case age <= 14*24*time.Hour:
			recency = 1
		case age <= 30*24*time.Hour:
			recency = 0.75
		case age <= 90*24*time.Hour:
			recency = 0.5
		case age <= dormantAfter:
			recency = 0.25
		}
		sc.Activity = (recency + math.Min(1, float64(s.Uploads90)/12)) / 2
	}
	sc.Total = reachWeight*sc.Reach + relevanceWeight*sc.Relevance + activityWeight*sc.Activity
	switch {
	case !s.Newest.IsZero() && now.Sub(s.Newest) > dormantAfter:
		sc.Tier = policy.D
	case sc.Total >= ScoreA:
		sc.Tier = policy.A
	case sc.Total >= ScoreB:
		sc.Tier = policy.B
	default:
		sc.Tier = policy.C
	}
	return sc
}
