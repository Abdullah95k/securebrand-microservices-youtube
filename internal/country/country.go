// Package country turns the country a channel states, as YouTube shows it,
// into its ISO 3166-1 alpha-2 code (the owner's location work, D-101,
// signal 1).
//
// The website shows the country as a name in the page's language, not as
// a code: yts reads pages in Arabic ("العراق"), so a name is looked up in
// the CLDR region names, in Arabic and English, with a few newer or
// common spellings beside them. A name that is unknown, or that two
// countries share, gives no code: an empty code is better than a wrong
// one.
package country

import (
	"strings"
	"sync"
	"unicode"

	"golang.org/x/text/language"
	"golang.org/x/text/language/display"
	"golang.org/x/text/unicode/norm"
)

// Code is the ISO 3166-1 alpha-2 code (upper case) of the country shown,
// "" when there is none or it can't be told.
func Code(shown string) string {
	shown = strings.TrimSpace(shown)
	if shown == "" {
		return ""
	}
	if len(shown) == 2 {
		if r, err := language.ParseRegion(shown); err == nil && r.IsCountry() && !r.IsPrivateUse() &&
			r.Canonicalize().String() == strings.ToUpper(shown) {
			return r.String() // already a code
		}
	}
	once.Do(build)
	if c, ok := byName[normalize(shown)]; ok {
		return c // "" when two countries share the name
	}
	if i := strings.IndexAny(shown, "(（"); i > 0 { // "Myanmar (Burma)"
		return byName[normalize(shown[:i])]
	}
	return ""
}

var (
	once   sync.Once
	byName map[string]string
)

// Spellings beside CLDR's names: newer official names and common short
// forms, as YouTube may show them.
var aliases = map[string][]string{
	"AE": {"UAE", "الإمارات"},
	"CI": {"Ivory Coast", "Côte d'Ivoire", "كوت ديفوار"},
	"CZ": {"Czech Republic", "جمهورية التشيك"},
	"GB": {"UK", "Great Britain", "بريطانيا"},
	"MK": {"North Macedonia", "مقدونيا الشمالية"},
	"MM": {"Burma", "بورما"},
	"PS": {"Palestine", "State of Palestine", "فلسطين", "دولة فلسطين"},
	"SZ": {"Eswatini", "إسواتيني"},
	"TR": {"Türkiye", "تركيا"},
	"US": {"USA", "United States of America", "الولايات المتحدة الأمريكية", "أمريكا"},
}

func build() {
	byName = map[string]string{}
	add := func(name, code string) {
		k := normalize(name)
		if k == "" {
			return
		}
		if c, ok := byName[k]; ok && c != code {
			byName[k] = "" // shared by two countries: no code
			return
		}
		byName[k] = code
	}
	namers := []display.Namer{display.Arabic.Regions(), display.English.Regions()}
	for a := 'A'; a <= 'Z'; a++ {
		for b := 'A'; b <= 'Z'; b++ {
			code := string([]rune{a, b})
			r, err := language.ParseRegion(code)
			if err != nil || !r.IsCountry() || r.Canonicalize().String() != code || r.IsPrivateUse() {
				continue // not a country, or a retired code (DD, YD, HV…) replaced by another
			}
			for _, n := range namers {
				if name := n.Name(r); name != "" {
					add(name, code)
				}
			}
		}
	}
	for code, names := range aliases {
		for _, name := range names {
			add(name, code)
		}
	}
}

// normalize folds what varies in how a name is written: case, accents and
// Arabic marks (hamza on alef, short vowels, tatweel), alef maqsura, ta
// marbuta, apostrophes, punctuation and spaces, and a leading "the".
func normalize(s string) string {
	var b strings.Builder
	space := false
	for _, r := range norm.NFD.String(strings.ToLower(s)) {
		switch {
		case unicode.Is(unicode.Mn, r) || r == 'ـ':
			continue
		case r == 'ى':
			r = 'ي'
		case r == 'ة':
			r = 'ه'
		case r == 'ٱ':
			r = 'ا'
		}
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			if space && b.Len() > 0 {
				b.WriteByte(' ')
			}
			b.WriteRune(r)
			space = false
		} else if r != '\'' && r != '’' {
			space = true
		}
	}
	return strings.TrimPrefix(b.String(), "the ")
}
