// Package xlinks finds accounts on the platform's other collectors'
// platforms (Facebook, Instagram, TikTok) in what yts already reads on
// YouTube: a channel's About links and description, and a commenter's. Each
// is recorded once and goes out as discovery.candidate.v1 for the collector
// of its platform (the owner, 20 December: "Lets make the discovery more
// complete by doing all your suggestions"). No request is made for this.
package xlinks

import (
	"context"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/db"
	"github.com/Abdullah95k/securebrand-microservices-youtube/internal/outbox"
)

// The contract's platform codes (registry/platforms.yaml); only active
// platforms can be targets in production.
const (
	Facebook  = "fb"
	Instagram = "ig"
	TikTok    = "tt"
)

// Where a link was found.
const (
	InAbout       = "about"       // a channel's About links
	InDescription = "description" // a channel's description
	InProfile     = "profile"     // a commenter's About links or description
)

// Ref is one account on another platform.
type Ref struct {
	Platform string // Facebook, Instagram or TikTok
	Handle   string // the username or page name, without "@"
	NativeID string // Facebook's numeric ID, when the link gives it
	URL      string // the account's address, normalised
}

// Key is the account's identity: platform and lower-case username, or
// platform and native ID.
func (r Ref) Key() string {
	if r.NativeID != "" {
		return r.Platform + ":id:" + r.NativeID
	}
	return r.Platform + ":" + strings.ToLower(r.Handle)
}

var (
	instagramURL = regexp.MustCompile(`(?i)(?:https?://)?(?:www\.|m\.)?(?:instagram\.com|instagr\.am)/([A-Za-z0-9._]{1,30})`)
	tiktokURL    = regexp.MustCompile(`(?i)(?:https?://)?(?:www\.|m\.)?tiktok\.com/@([A-Za-z0-9._]{2,24})`)
	facebookURL  = regexp.MustCompile(`(?i)(?:https?://)?(?:[a-z0-9-]+\.)*(?:facebook\.com|fb\.com|fb\.me)/([^\s<>"'()\[\]{}|\\^]+)`)
	// "Instagram: @name", "IG @name", "انستغرام @name"; "TikTok: @name".
	instagramText = regexp.MustCompile(`(?i)(?:instagram|insta|\big|انستغرام|انستقرام|إنستغرام|انستا)\s*[:：\-–]?\s*@([A-Za-z0-9._]{1,30})`)
	tiktokText    = regexp.MustCompile(`(?i)(?:tik\s?tok|تيك\s?توك|تيكتوك)\s*[:：\-–]?\s*@([A-Za-z0-9._]{2,24})`)
	fbNumeric     = regexp.MustCompile(`^[0-9]{5,20}$`)
	fbName        = regexp.MustCompile(`^[A-Za-z0-9.\-]{2,60}$`)
)

// Paths on each site that are not accounts.
var (
	instagramReserved = set("p", "reel", "reels", "tv", "explore", "stories", "accounts", "direct", "about", "developer",
		"legal", "web", "s", "share", "sharing", "privacy", "terms", "help", "challenge", "emails")
	facebookReserved = set("sharer", "sharer.php", "share", "share.php", "watch", "events", "groups", "hashtag", "photo",
		"photo.php", "photos", "story.php", "permalink.php", "login", "login.php", "help", "policies", "privacy", "dialog",
		"plugins", "tr", "l.php", "home.php", "search", "marketplace", "gaming", "reel", "reels", "videos", "video.php",
		"stories", "notes", "media", "business", "ads", "messages", "settings", "terms", "legal", "about", "pg")
)

func set(xs ...string) map[string]bool {
	m := make(map[string]bool, len(xs))
	for _, x := range xs {
		m[x] = true
	}
	return m
}

// Find lists the accounts in links (About-panel addresses) and text (a
// description), each once, in the order found.
func Find(links []string, text string) []Ref {
	var out []Ref
	seen := map[string]bool{}
	add := func(r Ref) {
		if k := r.Key(); !seen[k] {
			seen[k] = true
			out = append(out, r)
		}
	}
	for _, s := range append(append([]string{}, links...), text) {
		for _, m := range matches(instagramURL, s) {
			if u := strings.TrimRight(m[1], "."); u != "" && !instagramReserved[strings.ToLower(u)] {
				add(Ref{Platform: Instagram, Handle: u, URL: "https://www.instagram.com/" + u + "/"})
			}
		}
		for _, m := range matches(tiktokURL, s) {
			if u := strings.TrimRight(m[1], "."); u != "" {
				add(Ref{Platform: TikTok, Handle: u, URL: "https://www.tiktok.com/@" + u})
			}
		}
		for _, m := range matches(facebookURL, s) {
			if r, ok := facebookRef(m[1]); ok {
				add(r)
			}
		}
		for _, m := range instagramText.FindAllStringSubmatch(s, -1) {
			if u := strings.TrimRight(m[1], "."); u != "" {
				add(Ref{Platform: Instagram, Handle: u, URL: "https://www.instagram.com/" + u + "/"})
			}
		}
		for _, m := range tiktokText.FindAllStringSubmatch(s, -1) {
			if u := strings.TrimRight(m[1], "."); u != "" {
				add(Ref{Platform: TikTok, Handle: u, URL: "https://www.tiktok.com/@" + u})
			}
		}
	}
	return out
}

// matches is FindAllStringSubmatch without matches inside a longer host
// ("notinstagram.com/x").
func matches(re *regexp.Regexp, s string) [][]string {
	var out [][]string
	for _, ix := range re.FindAllStringSubmatchIndex(s, -1) {
		if ix[0] > 0 && isHostChar(s[ix[0]-1]) {
			continue
		}
		m := make([]string, len(ix)/2)
		for i := range m {
			if ix[2*i] >= 0 {
				m[i] = s[ix[2*i]:ix[2*i+1]]
			}
		}
		out = append(out, m)
	}
	return out
}

func isHostChar(c byte) bool {
	return c == '.' || c == '-' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

// facebookRef reads a Facebook address after the host: a page name, a
// profile.php?id=, or pages/<name>/<id> and people/<name>/<id>.
func facebookRef(rest string) (Ref, bool) {
	rest = strings.TrimRight(rest, ".,;:!?…")
	path, query, _ := strings.Cut(rest, "?")
	segs := strings.Split(strings.Trim(path, "/"), "/")
	if len(segs) == 0 || segs[0] == "" {
		return Ref{}, false
	}
	first := strings.ToLower(segs[0])
	switch {
	case first == "profile.php":
		q, _ := url.ParseQuery(query)
		if id := q.Get("id"); fbNumeric.MatchString(id) {
			return Ref{Platform: Facebook, NativeID: id, URL: "https://www.facebook.com/profile.php?id=" + id}, true
		}
		return Ref{}, false
	case (first == "pages" || first == "people") && len(segs) >= 3 && fbNumeric.MatchString(segs[2]):
		return Ref{Platform: Facebook, Handle: segs[1], NativeID: segs[2], URL: "https://www.facebook.com/" + segs[2]}, true
	case facebookReserved[first] || first == "pages" || first == "people":
		return Ref{}, false
	case fbNumeric.MatchString(segs[0]):
		return Ref{Platform: Facebook, NativeID: segs[0], URL: "https://www.facebook.com/" + segs[0]}, true
	case fbName.MatchString(segs[0]):
		return Ref{Platform: Facebook, Handle: segs[0], URL: "https://www.facebook.com/" + segs[0]}, true
	}
	return Ref{}, false
}

// Record stores the accounts found on channelID (where: InAbout,
// InDescription or InProfile) and adds a discovery.candidate event for each
// one not seen before, through ev in the caller's transaction. It returns
// how many were new.
func Record(ctx context.Context, q db.Querier, ev *outbox.Events, channelID, where string, refs []Ref, now time.Time) (int, error) {
	if len(refs) == 0 {
		return 0, nil
	}
	keys := make([]string, 0, len(refs))
	for _, r := range refs {
		k := r.Key()
		if _, err := q.Exec(ctx, `INSERT INTO platform_links (ref, platform, handle, native_id, url, channel_id, found_in, first_seen, last_seen)
			VALUES ($1, $2, NULLIF($3, ''), NULLIF($4, ''), $5, $6, $7, $8, $8)
			ON CONFLICT (ref) DO UPDATE SET last_seen = EXCLUDED.last_seen`,
			k, r.Platform, r.Handle, r.NativeID, r.URL, channelID, where, now); err != nil {
			return 0, err
		}
		keys = append(keys, k)
	}
	n, err := ev.Content(ctx, q, outbox.PlatformLinks, keys...)
	return int(n), err
}
