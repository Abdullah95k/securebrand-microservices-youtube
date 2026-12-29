package discovery

import (
	"strings"
	"time"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/iraq"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/registry"
)

// facts are what a channel is judged by: read on the website by its check
// (candidate), or over the official API by its review (review).
type facts struct {
	Country     string   // as the website shows it ("Iraq")
	Own         string   // its title, descriptions and keywords
	Recent      []string // the titles of its latest uploads
	Found       []string // the titles the website's searches found of it
	Subscribers int64
	Newest      time.Time // zero: no upload known
	Uploads90   int       // uploads in the last 90 days
}

// verdict is what judge makes of a channel.
type verdict struct {
	Decision
	Score     Score    // its channel score
	Relevance float64  // the Iraq filter's score
	Rules     []string // the filter's signals
	Keywords  []string // the contract IDs of the keywords that matched
}

// judge decides about a channel, by the same rules wherever the facts come
// from: followed in full, for what matches only, or not at all (Classify);
// the Iraq filter's signals and score (the owner, 20 December), which go out
// with the decision and order the crawl; and the channel score, which gives
// a core channel its tier.
func (r *Runner) judge(f facts) verdict {
	match := func(s string) bool { ok, _ := r.Write.Match(s); return ok }
	v := verdict{Decision: Classify(f.Country, match(f.Own), f.Recent, f.Found, match, f.Subscribers, f.Newest, r.now())}
	v.Rules = iraq.Signals(f.Country, append([]string{f.Own}, f.Recent...)...)
	share := 0.0
	if len(f.Recent) > 0 {
		m := 0
		for _, t := range f.Recent {
			if match(t) {
				m++
			}
		}
		share = float64(m) / float64(len(f.Recent))
	}
	if share*100 >= CoreSharePct {
		v.Rules = append(v.Rules, iraq.RuleShare)
	}
	all := strings.Join(append(append([]string{f.Own}, f.Recent...), f.Found...), "\n")
	_, matched := r.Write.Match(all)
	v.Keywords = r.Write.ContractIDs(all, matched)
	v.Relevance = iraq.Score(v.Rules, len(v.Keywords), share)
	v.Score = ScoreChannel(Signals{Subscribers: f.Subscribers, Relevance: &v.Relevance, Newest: f.Newest, Uploads90: f.Uploads90}, r.now())
	if v.List && v.Kind == registry.Core {
		v.Tier = v.Score.Tier
	}
	return v
}
