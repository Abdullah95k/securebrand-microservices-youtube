package rawstore

// Erasing an account from raw responses (the owner's D-098, 20 December:
// "not delete the posts and their data just delete the personal
// information").
//
// A raw response naming an erased account keeps what was published in it:
// videos, posts and comments, with the text as written. What describes the
// account goes: its channel header, About panel and metadata, and its
// name, handle, pictures and badges beside its content. Its ID is replaced
// with the replacement wherever it appears (endpoints, links, the playlists
// derived from it), and page tokens that encode it are emptied. A response
// holding nothing but the account's profile is dropped.
//
// The same rules as the database: a profile part is recognised by the
// account's ID inside it, or by the handle and pictures learned from the
// parts that hold the ID.

import (
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Decode reads a stored raw file (a gzipped JSON record).
func Decode(obj []byte) (Record, error) {
	zr, err := gzip.NewReader(bytes.NewReader(obj))
	if err != nil {
		return Record{}, fmt.Errorf("rawstore: not gzipped: %w", err)
	}
	defer zr.Close()
	raw, err := io.ReadAll(io.LimitReader(zr, 256<<20))
	if err != nil {
		return Record{}, fmt.Errorf("rawstore: %w", err)
	}
	var rec Record
	if err := json.Unmarshal(raw, &rec); err != nil {
		return Record{}, fmt.Errorf("rawstore: not a raw record: %w", err)
	}
	return rec, nil
}

// Encode writes a record as it is stored (gzipped JSON).
func Encode(rec Record) ([]byte, error) {
	raw, err := json.Marshal(rec)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(raw); err != nil {
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// Accounts returns the channel IDs ("UC…") a raw response names: in its
// URL, its body, behind the playlists derived from a channel ("UU…",
// "UULF…"), and inside the page tokens that encode one. Sorted.
func Accounts(rec Record) []string {
	set := map[string]bool{}
	for _, s := range []string{rec.URL, rec.Kept, rec.Body} {
		scanIDs([]byte(s), set, 2)
	}
	scanIDs(rec.BodyBase64, set, 2)
	out := make([]string, 0, len(set))
	for id := range set {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

// Erasure is what Erase did to a record.
type Erasure struct {
	Named    bool // the record named an erased account
	Changed  bool // it was rewritten
	Drop     bool // it holds nothing but the account's profile
	Removed  int  // profile parts and author fields removed
	Replaced int  // values with an ID, a handle, a picture or a token replaced
}

// Erase rewrites rec for the erased accounts (channel ID → replacement,
// the native "erased:<random>").
func Erase(rec *Record, erased map[string]string) Erasure {
	e := newEraser(erased)
	if len(e.subs) == 0 {
		return Erasure{}
	}
	named := false
	for _, id := range Accounts(*rec) {
		if e.byID(id) != nil {
			named = true
		}
	}
	if !named {
		return Erasure{}
	}
	before := *rec
	trimmed := strings.TrimSpace(rec.Body)
	switch {
	case len(rec.BodyBase64) > 0:
		rec.BodyBase64 = e.bytes(rec.BodyBase64)
	case strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "["):
		e.jsonBody(rec)
	case isFeed(rec.Body):
		e.feed(rec)
	case strings.Contains(strings.ToLower(rec.Body[:min(len(rec.Body), 2048)]), "<html") || strings.Contains(rec.Body, "ytInitial"):
		e.page(rec)
	default:
		rec.Body = e.counted(rec.Body)
	}
	rec.URL = e.counted(rec.URL)
	rec.Kept = e.counted(rec.Kept)
	return Erasure{Named: true, Removed: e.removed, Replaced: e.replaced, Drop: e.drop,
		Changed: rec.Body != before.Body || rec.URL != before.URL || rec.Kept != before.Kept ||
			!bytes.Equal(rec.BodyBase64, before.BodyBase64)}
}

func isFeed(body string) bool {
	head := body[:min(len(body), 1024)]
	return strings.Contains(head, "<feed") && strings.Contains(head, "xmlns:yt")
}

// subject is one erased account, and what the response says about it.
type subject struct {
	id, suffix, rep string
	handles         map[string]bool // as found, without "@"
	names           map[string]bool
	texts           map[string]bool // its About text, for page attributes
	pictures        map[string]bool // picture URLs without scheme or size
}

type eraser struct {
	subs              []*subject
	removed, replaced int
	drop              bool
	// skeletons put back, once the file is known to be kept, the paths to
	// the account's ID in the parts removed (see skeleton).
	skeletons []skeletonAt
}

type skeletonAt struct {
	m   map[string]any
	key string
	v   any
}

func newEraser(erased map[string]string) *eraser {
	e := &eraser{}
	ids := make([]string, 0, len(erased))
	for id := range erased {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		rep := erased[id]
		if len(id) != 24 || !strings.HasPrefix(id, "UC") || rep == "" {
			continue
		}
		e.subs = append(e.subs, &subject{id: id, suffix: id[2:], rep: rep, handles: map[string]bool{},
			names: map[string]bool{}, texts: map[string]bool{}, pictures: map[string]bool{}})
	}
	return e
}

func (e *eraser) byID(id string) *subject {
	for _, s := range e.subs {
		if s.id == id {
			return s
		}
	}
	return nil
}

// Keys holding a channel's ID.
var idKeys = set("channelId", "browseId", "externalId", "externalChannelId", "authorExternalChannelId",
	"ownerChannelId", "ucid", "authorChannelId", "channelExternalId", "creatorChannelId")

// Parts that describe a channel (its header, About panel, metadata, cards
// and pictures) or show its author beside content (name, picture, badge):
// removed when they name an erased account.
var partKeys = set(
	// profile
	"c4TabbedHeaderRenderer", "pageHeaderRenderer", "pageHeaderViewModel", "carouselHeaderRenderer",
	"interactiveTabbedHeaderRenderer", "channelMetadataRenderer", "microformatDataRenderer",
	"aboutChannelRenderer", "aboutChannelViewModel", "channelAboutFullMetadataRenderer", "channelRenderer",
	"gridChannelRenderer", "videoOwnerRenderer", "channelHeaderLinksRenderer", "channelHeaderLinksViewModel",
	"channelTaglineRenderer", "imageBannerViewModel", "banner", "tvBanner", "mobileBanner",
	// beside content
	"ownerText", "shortBylineText", "longBylineText", "authorText", "bylineText", "authorCommentBadge",
	"authorThumbnail", "channelThumbnail", "channelThumbnailSupportedRenderers", "channelThumbnailWithLinkRenderer",
	"avatar", "avatarViewModel", "decoratedAvatarViewModel", "creatorThumbnail", "ownerBadges", "authorBadges",
)

// Profile parts among partKeys: their title is the account's name.
var profileKeys = set("c4TabbedHeaderRenderer", "pageHeaderRenderer", "pageHeaderViewModel", "carouselHeaderRenderer",
	"interactiveTabbedHeaderRenderer", "channelMetadataRenderer", "microformatDataRenderer", "aboutChannelRenderer",
	"aboutChannelViewModel", "channelAboutFullMetadataRenderer", "channelRenderer", "gridChannelRenderer",
	"videoOwnerRenderer")

// Fields beside an erased account's ID that describe it.
var besideKeys = set("author", "authorName", "authorDisplayName", "displayName", "ownerChannelName", "channelName",
	"channelTitle", "ownerProfileUrl", "canonicalBaseUrl", "canonicalChannelUrl", "vanityChannelUrl", "channelUrl",
	"avatarThumbnailUrl", "channelHandle", "handle", "isVerified", "isArtist", "sponsorBadgeA11y")

var nameKeys = set("author", "authorName", "authorDisplayName", "displayName", "ownerChannelName", "channelName", "channelTitle")

// What a response is about once the account's parts are gone: if none of
// these is left, it held nothing but the account's profile.
var contentKeys = set("videoRenderer", "gridVideoRenderer", "compactVideoRenderer", "playlistVideoRenderer",
	"playlistPanelVideoRenderer", "reelItemRenderer", "shortsLockupViewModel", "lockupViewModel", "playlistRenderer",
	"gridPlaylistRenderer", "commentEntityPayload", "commentRenderer", "commentViewModel", "commentThreadRenderer",
	"backstagePostRenderer", "backstagePostThreadRenderer", "postRenderer", "sharedPostRenderer",
	"videoPrimaryInfoRenderer", "videoSecondaryInfoRenderer", "videoDetails", "playerMicroformatRenderer",
	"transcriptSegmentRenderer", "transcriptCueGroupRenderer")

func set(keys ...string) map[string]bool {
	m := make(map[string]bool, len(keys))
	for _, k := range keys {
		m[k] = true
	}
	return m
}

// about returns the erased account a JSON object belongs to: one of its
// ID fields, or its browse endpoint, names it.
func (e *eraser) about(m map[string]any) *subject {
	for k, v := range m {
		if !idKeys[k] {
			continue
		}
		id, _ := v.(string)
		if vm, ok := v.(map[string]any); ok {
			id, _ = vm["value"].(string)
		}
		if s := e.byID(id); s != nil {
			return s
		}
	}
	if be, ok := m["browseEndpoint"].(map[string]any); ok {
		id, _ := be["browseId"].(string)
		return e.byID(id)
	}
	return nil
}

// names returns the erased account a string names, if any.
func (e *eraser) names(s string) *subject {
	for _, sub := range e.subs {
		if strings.Contains(s, sub.suffix) {
			return sub
		}
		for h := range sub.handles {
			if hasHandle(s, h) {
				return sub
			}
		}
		if len(sub.pictures) > 0 && isPicture(s) && sub.pictures[pictureBase(s)] {
			return sub
		}
	}
	if isToken(s) {
		return e.tokenNames(s)
	}
	return nil
}

func (e *eraser) tokenNames(s string) *subject {
	for _, layer := range decodeToken(s, 2) {
		for _, sub := range e.subs {
			if bytes.Contains(layer, []byte(sub.suffix)) {
				return sub
			}
		}
	}
	return nil
}

// mentions returns the erased account named anywhere in v.
func (e *eraser) mentions(v any) *subject {
	switch t := v.(type) {
	case string:
		return e.names(t)
	case map[string]any:
		for _, c := range t {
			if s := e.mentions(c); s != nil {
				return s
			}
		}
	case []any:
		for _, c := range t {
			if s := e.mentions(c); s != nil {
				return s
			}
		}
	}
	return nil
}

// learn collects the names, handles and pictures of the erased accounts
// from the parts that name them.
func (e *eraser) learn(v any) {
	switch t := v.(type) {
	case map[string]any:
		if sub := e.about(t); sub != nil {
			for k, c := range t {
				if !besideKeys[k] {
					continue
				}
				s, ok := c.(string)
				if !ok {
					continue
				}
				switch {
				case nameKeys[k]:
					sub.addName(s)
				case isPicture(s):
					sub.pictures[pictureBase(s)] = true
				default:
					sub.addHandleFrom(s)
				}
			}
		}
		for k, c := range t {
			if partKeys[k] {
				if sub := e.mentions(c); sub != nil {
					sub.learnPart(k, c)
				}
			}
			e.learn(c)
		}
	case []any:
		for _, c := range t {
			e.learn(c)
		}
	}
}

func (s *subject) addName(n string) {
	n = strings.TrimSpace(n)
	switch {
	case strings.HasPrefix(n, "@") && !strings.ContainsAny(n, " \t\n"):
		s.handles[n[1:]] = true
	case utf8.RuneCountInString(n) >= 2:
		s.names[n] = true
	}
}

var handleRe = regexp.MustCompile(`/@([^/?#"'&\s]+)`)

func (s *subject) addHandleFrom(v string) {
	for _, m := range handleRe.FindAllStringSubmatch(v, -1) {
		s.handles[m[1]] = true
		if u, err := url.PathUnescape(m[1]); err == nil {
			s.handles[u] = true
		}
	}
}

// learnPart reads a part naming the account: the handles and pictures in
// it, its name (the title of a profile part, the text of a by-line), and
// its About text.
func (s *subject) learnPart(key string, v any) {
	walkStrings(v, func(str string) {
		switch {
		case strings.HasPrefix(str, "@") && len(str) > 1 && !strings.ContainsAny(str, " \t\n"):
			s.handles[str[1:]] = true
		case isPicture(str):
			s.pictures[pictureBase(str)] = true
		case strings.Contains(str, "/@"):
			s.addHandleFrom(str)
		}
	})
	m, _ := v.(map[string]any)
	if profileKeys[key] {
		if n := textOf(m["title"]); n != "" {
			s.addName(n)
		}
		if d := textOf(m["description"]); d != "" {
			s.texts[d] = true
		}
		return
	}
	if n := textOf(v); n != "" && !isPicture(n) {
		s.addName(n)
	}
}

// textOf is the text of a YouTube text field (a string, simpleText, runs,
// content or a dynamic text view model).
func textOf(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case map[string]any:
		for _, k := range []string{"simpleText", "content"} {
			if s, ok := t[k].(string); ok {
				return s
			}
		}
		if runs, ok := t["runs"].([]any); ok {
			var b strings.Builder
			for _, r := range runs {
				if rm, ok := r.(map[string]any); ok {
					s, _ := rm["text"].(string)
					b.WriteString(s)
				}
			}
			return b.String()
		}
		for _, k := range []string{"text", "dynamicTextViewModel"} {
			if c, ok := t[k]; ok {
				return textOf(c)
			}
		}
	}
	return ""
}

func walkStrings(v any, f func(string)) {
	switch t := v.(type) {
	case string:
		f(t)
	case map[string]any:
		for _, c := range t {
			walkStrings(c, f)
		}
	case []any:
		for _, c := range t {
			walkStrings(c, f)
		}
	}
}

// node rewrites a JSON value in place.
func (e *eraser) node(v any, key string) any {
	switch t := v.(type) {
	case map[string]any:
		sub := e.about(t)
		for k, c := range t {
			if partKeys[k] && e.mentions(c) != nil {
				if sk := e.skeleton(c); sk != nil {
					e.skeletons = append(e.skeletons, skeletonAt{t, k, sk})
				}
				delete(t, k)
				e.removed++
				continue
			}
			if _, isMap := c.(map[string]any); sub != nil && besideKeys[k] && !isMap {
				delete(t, k)
				e.removed++
				continue
			}
			t[k] = e.node(c, k)
		}
		return t
	case []any:
		out := t[:0]
		for _, c := range t {
			m, wasMap := c.(map[string]any)
			full := wasMap && len(m) > 0
			c = e.node(c, key)
			if m, ok := c.(map[string]any); ok && full && len(m) == 0 {
				continue // an item that was only the account's part
			}
			out = append(out, c)
		}
		return out
	case string:
		return e.str(key, t)
	}
	return v
}

// skeleton keeps, of a part removed, only the paths to the erased
// accounts' IDs, each ID replaced: where the account's ID appeared, its
// replacement stays (the owner's "put replacement_id where the id
// appears"), so a video's owner is still its replacement, as in the
// database. Nothing else of the part stays. nil when it holds no ID.
func (e *eraser) skeleton(v any) any {
	switch t := v.(type) {
	case map[string]any:
		out := map[string]any{}
		for k, c := range t {
			if id, ok := c.(string); ok {
				if sub := e.byID(id); sub != nil && idKeys[k] {
					out[k] = sub.rep
					e.replaced++
				}
				continue
			}
			if sk := e.skeleton(c); sk != nil {
				out[k] = sk
			}
		}
		if len(out) == 0 {
			return nil
		}
		return out
	case []any:
		var out []any
		for _, c := range t {
			if sk := e.skeleton(c); sk != nil {
				out = append(out, sk)
			}
		}
		if len(out) == 0 {
			return nil
		}
		return out
	}
	return nil
}

// putSkeletons puts back the skeletons of the parts removed (a file that
// is kept). A part whose parent went too (an item that was only the part)
// stays gone.
func (e *eraser) putSkeletons() {
	for _, s := range e.skeletons {
		s.m[s.key] = s.v
	}
	e.skeletons = nil
}

// Keys holding text as written (a comment, a post): kept as it is, a
// mention of the account by name included.
var writtenKeys = set("text", "content", "simpleText")

// str rewrites one JSON string.
func (e *eraser) str(key, s string) string {
	orig := s
	s = e.text(s)
	for _, sub := range e.subs {
		for h := range sub.handles {
			if !writtenKeys[key] && strings.EqualFold(s, "@"+h) {
				s = ""
			}
		}
		if len(sub.pictures) > 0 && isPicture(s) && sub.pictures[pictureBase(s)] {
			s = ""
		}
		if s != "" && isLabel(key) {
			for n := range sub.names {
				s = removeWord(s, n, false)
			}
			for h := range sub.handles {
				s = removeWord(s, "@"+h, true)
			}
		}
	}
	if s != orig {
		e.replaced++
	}
	return s
}

// counted is text, counted.
func (e *eraser) counted(s string) string {
	out := e.text(s)
	if out != s {
		e.replaced++
	}
	return out
}

// text replaces the erased accounts' IDs, handle links and page tokens in
// free text (a URL, a page, a feed).
func (e *eraser) text(s string) string {
	if len(s) >= minToken {
		s = e.tokens(s)
	}
	for _, sub := range e.subs {
		if strings.Contains(s, sub.suffix) {
			s = strings.ReplaceAll(s, sub.id, sub.rep)
			s = strings.ReplaceAll(s, sub.suffix, sub.rep)
		}
		for h := range sub.handles {
			s = replaceHandleLinks(s, h, "/channel/"+sub.rep)
		}
	}
	return s
}

// tokens empties the page tokens inside s that encode an erased account.
func (e *eraser) tokens(s string) string {
	b := []byte(s)
	var out []byte
	last, cut := 0, false
	for i := 0; i < len(b); {
		if !isTokenChar(b[i]) {
			i++
			continue
		}
		j := i
		for j < len(b) && isTokenChar(b[j]) {
			j++
		}
		if j-i >= minToken && e.tokenNames(string(b[i:j])) != nil {
			out = append(out, b[last:i]...)
			last, cut = j, true
		}
		i = j
	}
	if !cut {
		return s
	}
	return string(append(out, b[last:]...))
}

// jsonBody rewrites a JSON response.
func (e *eraser) jsonBody(rec *Record) {
	dec := json.NewDecoder(strings.NewReader(rec.Body))
	dec.UseNumber()
	var tree any
	if err := dec.Decode(&tree); err != nil || dec.More() {
		rec.Body = e.counted(rec.Body)
		return
	}
	e.learn(tree)
	e.learn(tree) // again, with the handles and pictures learned
	tree = e.node(tree, "")
	if e.removed > 0 && countKeys(tree, contentKeys) == 0 && countKeys(tree, profileKeys) == 0 {
		e.drop = true
	} else {
		e.putSkeletons()
	}
	if out, err := marshal(tree, false); err == nil {
		rec.Body = out
	}
}

func marshal(v any, escapeHTML bool) (string, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(escapeHTML)
	if err := enc.Encode(v); err != nil {
		return "", err
	}
	return strings.TrimSuffix(buf.String(), "\n"), nil
}

func countKeys(v any, keys map[string]bool) int {
	n := 0
	switch t := v.(type) {
	case map[string]any:
		for k, c := range t {
			if keys[k] {
				n++
			}
			n += countKeys(c, keys)
		}
	case []any:
		for _, c := range t {
			n += countKeys(c, keys)
		}
	}
	return n
}

// The JSON a page carries.
var blobMarkers = []string{"ytInitialData", "ytInitialPlayerResponse"}

type blob struct {
	start, end int
	tree       any
}

// page rewrites an HTML page: the JSON it carries as JSON, the rest as
// text, and the page's own tags (title, meta, links) that hold the
// account's name, handle, About text or picture. A page is never dropped.
func (e *eraser) page(rec *Record) {
	body := rec.Body
	var blobs []blob
	for pos := 0; pos < len(body); {
		next, marker := -1, ""
		for _, m := range blobMarkers {
			if i := strings.Index(body[pos:], m); i >= 0 && (next < 0 || i < next) {
				next, marker = i, m
			}
		}
		if next < 0 {
			break
		}
		at := pos + next + len(marker)
		brace := strings.IndexByte(body[at:min(len(body), at+16)], '{')
		if brace < 0 {
			pos = at
			continue
		}
		start := at + brace
		dec := json.NewDecoder(strings.NewReader(body[start:]))
		dec.UseNumber()
		var tree any
		if err := dec.Decode(&tree); err != nil {
			pos = at
			continue
		}
		end := start + int(dec.InputOffset())
		blobs = append(blobs, blob{start: start, end: end, tree: tree})
		pos = end
	}
	for i := 0; i < 2; i++ {
		for _, b := range blobs {
			e.learn(b.tree)
		}
	}
	var out strings.Builder
	last := 0
	for _, b := range blobs {
		out.WriteString(e.pageText(body[last:b.start]))
		tree := e.node(b.tree, "")
		e.putSkeletons() // a page is never dropped
		js, err := marshal(tree, true)
		if err != nil {
			js = body[b.start:b.end]
		}
		out.WriteString(js)
		last = b.end
	}
	out.WriteString(e.pageText(body[last:]))
	rec.Body = out.String()
}

// pageText rewrites HTML outside the JSON a page carries.
func (e *eraser) pageText(s string) string {
	s = e.counted(s)
	for _, sub := range e.subs {
		var values []string
		for n := range sub.names {
			values = append(values, n)
		}
		for t := range sub.texts {
			values = append(values, t)
		}
		for h := range sub.handles {
			values = append(values, "@"+h)
		}
		for _, v := range values {
			for _, q := range []string{html.EscapeString(v), v} {
				if q == "" {
					continue
				}
				if n := strings.Count(s, `="`+q+`"`); n > 0 {
					s = strings.ReplaceAll(s, `="`+q+`"`, `=""`)
					e.removed += n
				}
				if strings.Contains(s, "<title>"+q+" - YouTube</title>") {
					s = strings.ReplaceAll(s, "<title>"+q+" - YouTube</title>", "<title> - YouTube</title>")
					e.removed++
				}
			}
		}
		for p := range sub.pictures {
			s = removeURLs(s, p, &e.removed)
		}
	}
	return s
}

// removeURLs empties the attribute values holding a picture.
func removeURLs(s, base string, n *int) string {
	for {
		i := strings.Index(s, base)
		if i < 0 {
			return s
		}
		from := strings.LastIndexAny(s[:i], `"' `) + 1
		to := i + strings.IndexAny(s[i:]+`"`, `"' `)
		s = s[:from] + s[to:]
		*n++
	}
}

var authorRe = regexp.MustCompile(`(?s)<author>\s*<name>(.*?)</name>\s*<uri>(.*?)</uri>\s*</author>`)

// feed rewrites a channel's RSS feed: the author's name goes, the videos
// stay. A feed with no video left is dropped.
func (e *eraser) feed(rec *Record) {
	body := rec.Body
	for _, m := range authorRe.FindAllStringSubmatch(body, -1) {
		if sub := e.names(m[2]); sub != nil {
			sub.addName(html.UnescapeString(m[1]))
		}
	}
	body = authorRe.ReplaceAllStringFunc(body, func(a string) string {
		m := authorRe.FindStringSubmatch(a)
		if e.names(m[2]) == nil {
			return a
		}
		e.removed++
		return "<author><name></name><uri>" + e.counted(m[2]) + "</uri></author>"
	})
	head, rest := body, ""
	if i := strings.Index(body, "<entry>"); i >= 0 {
		head, rest = body[:i], body[i:]
	}
	for _, sub := range e.subs {
		for n := range sub.names {
			t := "<title>" + html.EscapeString(n) + "</title>"
			if strings.Contains(head, t) {
				head = strings.Replace(head, t, "<title></title>", 1)
				e.removed++
			}
		}
	}
	rec.Body = e.counted(head + rest)
	if e.removed > 0 && !strings.Contains(rec.Body, "<entry>") {
		e.drop = true
	}
}

// bytes replaces the IDs in a body that isn't text.
func (e *eraser) bytes(b []byte) []byte {
	out := b
	for _, sub := range e.subs {
		if bytes.Contains(out, []byte(sub.suffix)) {
			out = bytes.ReplaceAll(out, []byte(sub.id), []byte(sub.rep))
			out = bytes.ReplaceAll(out, []byte(sub.suffix), []byte(sub.rep))
			e.replaced++
		}
	}
	return out
}

func isLabel(key string) bool {
	k := strings.ToLower(key)
	return k == "accessibilitytext" || strings.Contains(k, "a11y") || strings.HasSuffix(k, "label") ||
		strings.HasSuffix(k, "tooltip")
}

// removeWord removes w from s where it stands as a word.
func removeWord(s, w string, fold bool) string {
	if w == "" || len(w) > len(s) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); {
		if i+len(w) <= len(s) && (fold && strings.EqualFold(s[i:i+len(w)], w) || !fold && s[i:i+len(w)] == w) &&
			boundary(s, i, i+len(w)) {
			i += len(w)
			continue
		}
		b.WriteByte(s[i])
		i++
	}
	return b.String()
}

func boundary(s string, from, to int) bool {
	if from > 0 {
		r, _ := utf8.DecodeLastRuneInString(s[:from])
		if isWordRune(r) {
			return false
		}
	}
	if to < len(s) {
		r, _ := utf8.DecodeRuneInString(s[to:])
		if isWordRune(r) {
			return false
		}
	}
	return true
}

func isWordRune(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' }

func isHandleRune(r rune) bool { return isWordRune(r) || r == '.' || r == '-' || r == '·' }

// hasHandle reports whether s is the handle or links to it.
func hasHandle(s, h string) bool {
	if strings.EqualFold(s, "@"+h) {
		return true
	}
	return handleLink(s, h, 0) >= 0
}

// handleLink finds "/@h" in s from i, ending where the handle ends.
func handleLink(s, h string, i int) int {
	for {
		j := strings.Index(s[i:], "/@")
		if j < 0 {
			return -1
		}
		at := i + j + 2
		if at+len(h) <= len(s) && strings.EqualFold(s[at:at+len(h)], h) {
			if at+len(h) == len(s) {
				return i + j
			}
			if r, _ := utf8.DecodeRuneInString(s[at+len(h):]); !isHandleRune(r) {
				return i + j
			}
		}
		i = at
	}
}

func replaceHandleLinks(s, h, with string) string {
	for i := 0; ; {
		j := handleLink(s, h, i)
		if j < 0 {
			return s
		}
		s = s[:j] + with + s[j+2+len(h):]
		i = j + len(with)
	}
}

// Pictures of a channel (avatars and banners); video thumbnails are
// content and stay.
func isPicture(s string) bool {
	return strings.Contains(s, "yt3.ggpht.com/") || strings.Contains(s, "yt3.googleusercontent.com/") ||
		strings.Contains(s, "yt4.ggpht.com/")
}

// pictureBase is a picture's URL without scheme, size or query.
func pictureBase(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.Index(s, "//"); i >= 0 && i < 8 {
		s = s[i+2:]
	}
	if i := strings.IndexAny(s, "=?"); i >= 0 {
		s = s[:i]
	}
	return s
}

// Page tokens: base64 (often URL-escaped) that may encode an ID.
const minToken = 32

func isTokenChar(c byte) bool {
	return isIDChar(c) || c == '+' || c == '/' || c == '=' || c == '%'
}

func isToken(s string) bool {
	if len(s) < minToken {
		return false
	}
	for i := 0; i < len(s); i++ {
		if !isTokenChar(s[i]) {
			return false
		}
	}
	return true
}

// decodeToken returns the layers a token decodes to (up to depth).
func decodeToken(tok string, depth int) [][]byte {
	s := tok
	if strings.Contains(s, "%") {
		if u, err := url.QueryUnescape(s); err == nil {
			s = u
		}
	}
	s = strings.TrimRight(s, "=")
	var dec []byte
	for _, enc := range []*base64.Encoding{base64.RawURLEncoding, base64.RawStdEncoding} {
		if d, err := enc.DecodeString(s); err == nil {
			dec = d
			break
		}
	}
	if dec == nil {
		return nil
	}
	out := [][]byte{dec}
	if depth > 1 {
		for i := 0; i < len(dec); {
			if !isTokenChar(dec[i]) {
				i++
				continue
			}
			j := i
			for j < len(dec) && isTokenChar(dec[j]) {
				j++
			}
			if j-i >= minToken {
				out = append(out, decodeToken(string(dec[i:j]), depth-1)...)
			}
			i = j
		}
	}
	return out
}

func isIDChar(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c == '_' || c == '-'
}

func isUpper(c byte) bool { return c >= 'A' && c <= 'Z' }

// scanIDs adds the channel IDs in b to set: whole words "UC"+22, and the
// channels behind derived playlists ("UU"+22, "UULF"+22…); then those in
// the page tokens b holds, decoded (up to depth).
func scanIDs(b []byte, set map[string]bool, depth int) {
	for i := 0; i < len(b); {
		if !isIDChar(b[i]) {
			i++
			continue
		}
		j := i
		for j < len(b) && isIDChar(b[j]) {
			j++
		}
		run := b[i:j]
		switch {
		case len(run) == 24 && run[0] == 'U' && (run[1] == 'C' || run[1] == 'U'):
			set["UC"+string(run[2:])] = true
		case len(run) == 26 && run[0] == 'U' && run[1] == 'U' && isUpper(run[2]) && isUpper(run[3]):
			set["UC"+string(run[4:])] = true
		}
		i = j
	}
	if depth == 0 {
		return
	}
	for i := 0; i < len(b); {
		if !isTokenChar(b[i]) {
			i++
			continue
		}
		j := i
		for j < len(b) && isTokenChar(b[j]) {
			j++
		}
		if j-i >= minToken {
			for _, layer := range decodeToken(string(b[i:j]), depth) {
				binaryIDs(layer, set)
			}
		}
		i = j
	}
}

// binaryIDs adds the channel IDs inside decoded bytes (a protobuf string
// is preceded by its length, so only the start is bounded).
func binaryIDs(b []byte, set map[string]bool) {
	for i := 0; i+24 <= len(b); i++ {
		if b[i] != 'U' || b[i+1] != 'C' && b[i+1] != 'U' || i > 0 && isIDChar(b[i-1]) {
			continue
		}
		if allID(b[i+2 : i+24]) {
			set["UC"+string(b[i+2:i+24])] = true
		}
		if b[i+1] == 'U' && i+26 <= len(b) && isUpper(b[i+2]) && isUpper(b[i+3]) && allID(b[i+4:i+26]) {
			set["UC"+string(b[i+4:i+26])] = true
		}
	}
}

func allID(b []byte) bool {
	for _, c := range b {
		if !isIDChar(c) {
			return false
		}
	}
	return true
}

// errErased: a response held nothing but an erased account's profile.
var errErased = errors.New("rawstore: nothing but an erased account's profile")
