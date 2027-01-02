package iraq

import (
	"slices"
	"sync"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/keywords"
)

// places matches Iraq and its places by the built-in names without a second
// meaning: no keyword anybody added, suggested or discovered.
var places = sync.OnceValue(func() *keywords.Matcher {
	seed, err := keywords.Seed()
	if err != nil {
		panic("iraq: the built-in place names: " + err.Error()) // embedded in the program
	}
	return keywords.NewMatcher(slices.DeleteFunc(seed, func(k keywords.Keyword) bool { return k.Ambiguous }))
})

// OwnPage reports whether a channel's own page ties it to Iraq, whatever its
// videos say: the country, an Iraqi phone number, Kurdish writing, or Iraq or
// one of its places by name. own is its title, description and keywords;
// checked are the signals its candidate check found (for the country, which
// the channel's own row may lack). Only fixed signals count, so the answer
// doesn't move with the keywords.
func OwnPage(country, own string, checked []string) bool {
	if slices.Contains(checked, RuleRegion) {
		return true
	}
	for _, r := range Signals(country, own) {
		if r != RuleDialect { // a few of those words are used in the Gulf and the Levant too
			return true
		}
	}
	return len(places().Match(own)) > 0
}
