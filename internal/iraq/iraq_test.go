package iraq_test

import (
	"slices"
	"testing"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/iraq"
)

func TestSignals(t *testing.T) {
	for _, c := range []struct {
		name    string
		country string
		texts   []string
		want    []string
	}{
		{"country", "Iraq", nil, []string{iraq.RuleRegion}},
		{"country in Arabic", "العراق", nil, []string{iraq.RuleRegion}},
		{"+964 number", "", []string{"للحجز +964 770 000 0000"}, []string{iraq.RulePhone}},
		{"00964 number", "", []string{"call 00964-750-0000000"}, []string{iraq.RulePhone}},
		{"local mobile", "", []string{"واتساب 07700000000"}, []string{iraq.RulePhone}},
		{"another country's number", "", []string{"call +44 20 0000 0000 or 0200000000"}, nil},
		{"dialect, two words", "", []string{"شلونكم اليوم؟ ماكو شي جديد"}, []string{iraq.RuleDialect}},
		{"dialect, one word", "", []string{"ماكو"}, nil},
		{"Kurdish", "", []string{"ئەمڕۆ لە سلێمانی"}, []string{iraq.RuleKurdish}},
		{"nothing", "Egypt", []string{"pasta night"}, nil},
	} {
		if got := iraq.Signals(c.country, c.texts...); !slices.Equal(got, c.want) {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}

func TestScore(t *testing.T) {
	if s := iraq.Score(nil, 0, 0); s != 0 {
		t.Errorf("nothing: %v", s)
	}
	if s := iraq.Score([]string{iraq.RuleRegion}, 0, 0); s != 0.5 || s < iraq.Low {
		t.Errorf("country alone: %v, and over the low mark", s)
	}
	if s := iraq.Score(nil, 1, 0.05); s >= iraq.Low {
		t.Errorf("one keyword and 5%% matching: %v, under the low mark", s)
	}
	if s := iraq.Score([]string{iraq.RuleRegion, iraq.RulePhone, iraq.RuleDialect}, 9, 1); s != 1 {
		t.Errorf("everything: %v, capped at 1", s)
	}
}

func TestOwnPage(t *testing.T) {
	for _, c := range []struct {
		name    string
		country string
		own     string
		checked []string
		want    bool
	}{
		{"country", "Iraq", "", nil, true},
		{"country, as its check read it", "", "", []string{iraq.RuleRegion}, true},
		{"a place in the title", "", "Radio Baghdad", nil, true},
		{"Iraq in Arabic, with a prefix", "", "اخبار من العراق والعالم", nil, true},
		{"an Iraqi number", "", "واتساب +964 770 000 0000", nil, true},
		{"Kurdish", "", "هەواڵی ئەمڕۆ لە جیهان", nil, true},
		{"dialect alone", "", "شلونكم هسه", nil, false},
		{"signals of its videos, not of its page", "", "pasta night", []string{iraq.RuleDialect, iraq.RuleShare}, false},
		{"abroad", "Egypt", "اخبار الرياضة", nil, false},
		{"nothing", "", "", nil, false},
	} {
		if got := iraq.OwnPage(c.country, c.own, c.checked); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}
