package country

import "testing"

func TestCode(t *testing.T) {
	for shown, want := range map[string]string{
		// As yts reads pages (Arabic), and in English.
		"العراق": "IQ",
		"Iraq":   "IQ",
		" iraq ": "IQ",
		"IRAQ":   "IQ",
		"المملكة العربية السعودية": "SA",
		"Saudi Arabia": "SA",
		"الإمارات العربية المتحدة": "AE",
		"الأردن":           "JO",
		"الاردن":           "JO", // without the hamza
		"إيران":            "IR",
		"ايران":            "IR",
		"سوريا":            "SY",
		"الكويت":           "KW",
		"عُمان":            "OM", // with a short vowel
		"عمان":             "OM",
		"United States":    "US",
		"الولايات المتحدة": "US",
		"United Kingdom":   "GB",
		"Germany":          "DE",
		"ألمانيا":          "DE",
		// Newer names and common forms.
		"Türkiye":         "TR",
		"Turkey":          "TR",
		"تركيا":           "TR",
		"Côte d’Ivoire":   "CI",
		"Cote d'Ivoire":   "CI",
		"Palestine":       "PS",
		"فلسطين":          "PS",
		"North Macedonia": "MK",
		"Czechia":         "CZ",
		"Myanmar (Burma)": "MM",
		"the Netherlands": "NL",
		// Already a code.
		"iq": "IQ",
		"IQ": "IQ",
		// Nothing, or nothing known.
		"":          "",
		"   ":       "",
		"Atlantis":  "",
		"ZZ":        "",
		"EU":        "",
		"Worldwide": "",
	} {
		if got := Code(shown); got != want {
			t.Errorf("Code(%q) = %q, want %q", shown, got, want)
		}
	}
}

// Every country has its own Arabic and English names: none is lost to a
// name two countries share, and each finds its code.
func TestEveryNameFindsItsCode(t *testing.T) {
	once.Do(build)
	codes := map[string]bool{}
	for name, code := range byName {
		if code == "" {
			t.Errorf("the name %q is shared by two countries", name)
			continue
		}
		codes[code] = true
	}
	if len(codes) < 240 {
		t.Errorf("only %d countries have names", len(codes))
	}
}
