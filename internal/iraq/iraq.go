// Package iraq is the Iraq filter for discovery's candidates (the owner, 20
// December: discovery made more complete): from what a candidate check
// reads — the About panel's country, the channel's own texts and its recent
// titles — it names the signals that tie a channel to Iraq and gives a
// score, which goes out in discovery.candidate.v1's relevance and orders the
// crawl (low scores go last). It makes no request.
package iraq

import (
	"math"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/keywords"
)

// Rules, in the contract's style ("region-IQ", "phone-964", "lang-ckb").
const (
	RuleRegion  = "region-IQ"        // the About panel says Iraq
	RulePhone   = "phone-964"        // an Iraqi phone number: +964, 00964, or a mobile 07[3-9]x xxx xxxx
	RuleDialect = "dialect-iq"       // words of the Iraqi dialect
	RuleKurdish = keywords.KurdishID // Kurdish (Sorani or Badini) writing
	RuleShare   = "recent-matching"  // its recent items match the Iraq keywords
)

// Low is the score under which a channel is crawled last.
const Low = 0.3

var (
	phone964    = regexp.MustCompile(`(?:\+|\b00)\s?964[\s\-.]?\(?\d`)
	iraqiMobile = regexp.MustCompile(`(?:^|[^\d])07[3-9]\d[\s\-.]?\d{3}[\s\-.]?\d{4}(?:[^\d]|$)`)
)

// dialectWords are common words of the Iraqi dialect that standard Arabic
// and the neighbouring dialects rarely use (normalised as the keyword
// matcher normalises).
var dialectWords = func() map[string]bool {
	m := map[string]bool{}
	for _, w := range []string{"ماكو", "اكو", "شكو", "هسه", "هسة", "يمعود", "شلونك", "شلونكم", "شلون", "خوش", "هواية",
		"باچر", "شگد", "اگلك", "گلبي", "عيوني", "حجي", "ابوية", "مو", "شبيك", "اشوكت", "منو", "وين", "اريد"} {
		m[keywords.Normalize(w)] = true
	}
	return m
}()

// Signals lists the rules that country and texts meet, in a fixed order.
func Signals(country string, texts ...string) []string {
	var rules []string
	c := strings.ToLower(country)
	if strings.Contains(c, "iraq") || strings.Contains(country, "العراق") || strings.Contains(country, "عێراق") {
		rules = append(rules, RuleRegion)
	}
	all := strings.Join(texts, "\n")
	if phone964.MatchString(all) || iraqiMobile.MatchString(all) {
		rules = append(rules, RulePhone)
	}
	if dialect(all) >= 2 {
		rules = append(rules, RuleDialect)
	}
	if keywords.Kurdish(all) {
		rules = append(rules, RuleKurdish)
	}
	return rules
}

// dialect counts the distinct Iraqi dialect words in text.
func dialect(text string) int {
	seen := map[string]bool{}
	for _, w := range strings.FieldsFunc(keywords.Normalize(text), func(r rune) bool { return !unicode.IsLetter(r) }) {
		if dialectWords[w] {
			seen[w] = true
		}
	}
	return len(seen)
}

// Score weighs the signals, the number of Iraq keywords matched and the
// share of recent items that match (0 to 1) into a score from 0 to 1.
func Score(rules []string, matchedKeywords int, recentShare float64) float64 {
	s := 0.0
	if slices.Contains(rules, RuleRegion) {
		s += 0.5
	}
	if slices.Contains(rules, RulePhone) {
		s += 0.3
	}
	if slices.Contains(rules, RuleDialect) {
		s += 0.2
	}
	if slices.Contains(rules, RuleKurdish) {
		s += 0.2
	}
	s += math.Min(0.3, 0.1*float64(matchedKeywords))
	s += 0.5 * math.Max(0, math.Min(1, recentShare))
	return math.Round(math.Min(1, s)*100) / 100
}
