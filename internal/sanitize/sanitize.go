// Package sanitize turns the HTML of a mail into HTML that is safe to put
// into a feed or a web page.
//
// It never passes markup through. The input is split into tags and text by a
// small tokenizer, and the output is written anew from what the allowlist
// keeps: every text is escaped, every kept attribute is written quoted and
// escaped, every element that is opened is closed. A construct the tokenizer
// reads differently from a browser can therefore only lose content, never
// smuggle markup into the output.
//
// What is removed: scripts, styles, forms and their controls, frames,
// objects, SVG and MathML (with their content), comments, every attribute
// outside the allowlist (event handlers and "style" among them), URLs with a
// scheme other than http, https and mailto (images: http and https only),
// relative URLs (a mail has no base to resolve them against) and images of
// at most one pixel in width or height (tracking pixels). Links get
// rel="noopener noreferrer nofollow".
package sanitize

import (
	"html"
	"net/url"
	"strconv"
	"strings"
)

// Options change what is kept.
type Options struct {
	// StripImages removes every image, not only tracking pixels: a reader
	// then loads nothing from the sender's servers.
	StripImages bool
}

// MaxDepth is the deepest nesting kept; tags below it are dropped, their
// text is kept.
const MaxDepth = 64

// allowed are the kept elements, each with its kept attributes (besides the
// global ones).
var allowed = map[string][]string{
	"a": {"href"}, "abbr": nil, "address": nil, "article": nil, "aside": nil,
	"b": nil, "bdi": nil, "bdo": nil, "blockquote": nil, "br": nil,
	"caption": nil, "center": nil, "cite": nil, "code": nil,
	"col": {"span", "width"}, "colgroup": {"span", "width"},
	"dd": nil, "del": nil, "details": nil, "dfn": nil, "div": {"align"},
	"dl": nil, "dt": nil, "em": nil, "figcaption": nil, "figure": nil,
	"footer": nil, "h1": {"align"}, "h2": {"align"}, "h3": {"align"},
	"h4": {"align"}, "h5": {"align"}, "h6": {"align"}, "header": nil,
	"hr": nil, "i": nil, "img": {"src", "alt", "width", "height"},
	"ins": nil, "kbd": nil, "li": nil, "main": nil, "mark": nil, "nav": nil,
	"ol": {"start", "type", "reversed"}, "p": {"align"}, "pre": nil,
	"q": nil, "s": nil, "samp": nil, "section": nil, "small": nil,
	"span": nil, "strike": nil, "strong": nil, "sub": nil, "summary": nil,
	"sup": nil, "table": {"width", "align", "border", "cellpadding", "cellspacing"},
	"tbody": nil, "td": {"colspan", "rowspan", "align", "valign", "width"},
	"tfoot": nil, "th": {"colspan", "rowspan", "align", "valign", "width", "scope"},
	"thead": nil, "time": nil, "tr": {"align", "valign"}, "tt": nil,
	"u": nil, "ul": nil, "var": nil, "wbr": nil,
}

// global are the attributes kept on every allowed element.
var global = map[string]bool{"title": true, "dir": true, "lang": true}

// void elements have no end tag.
var void = map[string]bool{"br": true, "col": true, "hr": true, "img": true, "wbr": true,
	"area": true, "base": true, "embed": true, "input": true, "link": true,
	"meta": true, "param": true, "source": true, "track": true, "keygen": true}

// dropContent are elements removed together with everything in them. The
// raw-text ones among them (rawText) end only at their own end tag.
var dropContent = map[string]bool{
	"script": true, "style": true, "title": true, "textarea": true, "xmp": true,
	"iframe": true, "noembed": true, "noframes": true, "noscript": true,
	"plaintext": true, "object": true, "applet": true, "svg": true,
	"math": true, "select": true, "template": true, "head": true,
	"audio": true, "video": true, "canvas": true, "frameset": true,
	"button": true, "datalist": true, "map": true,
}

// rawText elements hold text, not markup, up to their end tag.
var rawText = map[string]bool{
	"script": true, "style": true, "title": true, "textarea": true, "xmp": true,
	"iframe": true, "noembed": true, "noframes": true, "noscript": true,
}

// HTML sanitises a mail's HTML.
func HTML(in string, o Options) string {
	s := &state{opts: o}
	s.run(in)
	return s.out.String()
}

// Text turns a plain-text mail into HTML: paragraphs at blank lines, line
// breaks kept, http(s) links made clickable.
func Text(in string) string {
	in = strings.ReplaceAll(strings.ReplaceAll(in, "\r\n", "\n"), "\r", "\n")
	var b strings.Builder
	for _, para := range strings.Split(in, "\n\n") {
		para = strings.Trim(para, "\n")
		if strings.TrimSpace(para) == "" {
			continue
		}
		b.WriteString("<p>")
		for i, line := range strings.Split(para, "\n") {
			if i > 0 {
				b.WriteString("<br>")
			}
			writeLinkified(&b, line)
		}
		b.WriteString("</p>\n")
	}
	return b.String()
}

func writeLinkified(b *strings.Builder, line string) {
	for line != "" {
		i := indexURL(line)
		if i < 0 {
			b.WriteString(html.EscapeString(line))
			return
		}
		b.WriteString(html.EscapeString(line[:i]))
		end := i
		for end < len(line) && !strings.ContainsRune(" \t<>\"", rune(line[end])) {
			end++
		}
		raw := strings.TrimRight(line[i:end], ".,;:!?)]}'")
		end = i + len(raw)
		if u, ok := cleanURL(raw, linkSchemes); ok {
			b.WriteString(`<a href="` + html.EscapeString(u) + `" rel="noopener noreferrer nofollow">` + html.EscapeString(raw) + `</a>`)
		} else {
			b.WriteString(html.EscapeString(raw))
		}
		line = line[end:]
	}
}

func indexURL(s string) int {
	a, b := strings.Index(s, "https://"), strings.Index(s, "http://")
	switch {
	case a < 0:
		return b
	case b < 0:
		return a
	}
	return min(a, b)
}

var (
	linkSchemes  = map[string]bool{"http": true, "https": true, "mailto": true}
	imageSchemes = map[string]bool{"http": true, "https": true}
)

// cleanURL returns the URL as it is written into the output, or false when
// it is not kept: an absolute URL with an allowed scheme (and a host for
// http and https).
func cleanURL(raw string, schemes map[string]bool) (string, bool) {
	// Browsers ignore control characters and whitespace in a URL; take them
	// out before looking at the scheme, so "java\tscript:" is seen as what
	// a browser would see.
	clean := strings.Map(func(r rune) rune {
		if r <= ' ' || r == 0x7f {
			return -1
		}
		return r
	}, raw)
	u, err := url.Parse(clean)
	if err != nil || u.Scheme == "" {
		return "", false
	}
	scheme := strings.ToLower(u.Scheme)
	if !schemes[scheme] {
		return "", false
	}
	if scheme != "mailto" && (u.Host == "" || u.Opaque != "") {
		return "", false
	}
	u.Scheme = scheme
	return u.String(), true
}

type state struct {
	opts  Options
	out   strings.Builder
	stack []string
	// dropped counts open tags beyond MaxDepth, so their end tags are
	// dropped as well.
	dropped int
}

func (s *state) run(in string) {
	s.parse(in)
	for len(s.stack) > 0 {
		s.close()
	}
}

// parse writes the output of in; it returns early where the input ends
// inside a construct, which drops that construct.
func (s *state) parse(in string) {
	i := 0
	for i < len(in) {
		lt := strings.IndexByte(in[i:], '<')
		if lt < 0 {
			s.text(in[i:])
			break
		}
		s.text(in[i : i+lt])
		i += lt
		rest := in[i:]
		switch {
		case strings.HasPrefix(rest, "<!--"):
			end := strings.Index(rest[4:], "-->")
			if end < 0 {
				return
			}
			i += 4 + end + 3
		case strings.HasPrefix(rest, "<!") || strings.HasPrefix(rest, "<?"):
			end := strings.IndexByte(rest, '>')
			if end < 0 {
				return
			}
			i += end + 1
		case len(rest) > 1 && rest[1] == '/':
			if len(rest) > 2 && isLetter(rest[2]) {
				name, n := tagName(rest[2:])
				end := strings.IndexByte(rest[2+n:], '>')
				if end < 0 {
					return
				}
				i += 2 + n + end + 1
				s.end(name)
			} else {
				// "</" without a name: a bogus comment up to ">".
				end := strings.IndexByte(rest, '>')
				if end < 0 {
					return
				}
				i += end + 1
			}
		case len(rest) > 1 && isLetter(rest[1]):
			name, attrs, n, ok := parseTag(rest)
			if !ok {
				return
			}
			i += n
			if dropContent[name] {
				if name == "plaintext" {
					return
				}
				i += skipElement(in[i:], name)
				continue
			}
			s.start(name, attrs)
		default:
			s.text("<")
			i++
		}
	}
}

// asciiLower lowers A-Z only, so that byte offsets stay valid (strings.ToLower
// changes the length of invalid UTF-8).
func asciiLower(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + 'a' - 'A'
		}
	}
	return string(b)
}

func isLetter(c byte) bool { return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' }

// tagName reads a tag name and returns it in lower case with its length.
func tagName(s string) (string, int) {
	n := 0
	for n < len(s) && !strings.ContainsRune(" \t\n\r\f/>", rune(s[n])) {
		n++
	}
	return strings.ToLower(s[:n]), n
}

type attr struct{ name, value string }

// parseTag reads a start tag at the start of s ("<name ...>") and returns
// the length read. ok is false when the input ends inside the tag.
func parseTag(s string) (name string, attrs []attr, n int, ok bool) {
	name, n = tagName(s[1:])
	n++
	for {
		for n < len(s) && strings.ContainsRune(" \t\n\r\f/", rune(s[n])) {
			n++
		}
		if n >= len(s) {
			return "", nil, 0, false
		}
		if s[n] == '>' {
			return name, attrs, n + 1, true
		}
		start := n
		n++ // an attribute name may start with "="
		for n < len(s) && !strings.ContainsRune(" \t\n\r\f/>=", rune(s[n])) {
			n++
		}
		an := strings.ToLower(s[start:n])
		for n < len(s) && strings.ContainsRune(" \t\n\r\f", rune(s[n])) {
			n++
		}
		value := ""
		if n < len(s) && s[n] == '=' {
			n++
			for n < len(s) && strings.ContainsRune(" \t\n\r\f", rune(s[n])) {
				n++
			}
			if n >= len(s) {
				return "", nil, 0, false
			}
			if q := s[n]; q == '"' || q == '\'' {
				end := strings.IndexByte(s[n+1:], q)
				if end < 0 {
					return "", nil, 0, false
				}
				value = s[n+1 : n+1+end]
				n += end + 2
			} else {
				vs := n
				for n < len(s) && !strings.ContainsRune(" \t\n\r\f>", rune(s[n])) {
					n++
				}
				value = s[vs:n]
			}
		}
		attrs = append(attrs, attr{an, html.UnescapeString(value)})
	}
}

// skipElement returns the length of the content of a dropped element and
// its end tag. A raw-text element ends at the first "</name"; any other at
// the end tag that matches its nesting. Without an end tag the rest of the
// input is dropped.
func skipElement(s, name string) int {
	if rawText[name] {
		lower := asciiLower(s)
		for off := 0; ; {
			j := strings.Index(lower[off:], "</"+name)
			if j < 0 {
				return len(s)
			}
			k := off + j + 2 + len(name)
			if k == len(s) || strings.ContainsRune(" \t\n\r\f/>", rune(s[k])) {
				end := strings.IndexByte(s[k:], '>')
				if end < 0 {
					return len(s)
				}
				return k + end + 1
			}
			off = k
		}
	}
	depth := 1
	i := 0
	for i < len(s) {
		lt := strings.IndexByte(s[i:], '<')
		if lt < 0 {
			return len(s)
		}
		i += lt
		rest := s[i:]
		switch {
		case strings.HasPrefix(rest, "<!--"):
			end := strings.Index(rest[4:], "-->")
			if end < 0 {
				return len(s)
			}
			i += 4 + end + 3
		case len(rest) > 2 && rest[1] == '/' && isLetter(rest[2]):
			n, l := tagName(rest[2:])
			end := strings.IndexByte(rest[2+l:], '>')
			if end < 0 {
				return len(s)
			}
			i += 2 + l + end + 1
			if n == name {
				depth--
				if depth == 0 {
					return i
				}
			}
		case len(rest) > 1 && isLetter(rest[1]):
			n, _, l, ok := parseTag(rest)
			if !ok {
				return len(s)
			}
			i += l
			if n == name && !strings.HasSuffix(strings.TrimSpace(rest[:l-1]), "/") {
				depth++
			} else if rawText[n] {
				i += skipElement(s[i:], n)
			}
		default:
			i++
		}
	}
	return len(s)
}

func (s *state) text(t string) {
	if t == "" {
		return
	}
	s.out.WriteString(html.EscapeString(html.UnescapeString(t)))
}

func (s *state) start(name string, attrs []attr) {
	kept, ok := allowed[name]
	if !ok {
		// An unknown element is dropped, its content kept.
		return
	}
	if name == "img" {
		s.image(attrs)
		return
	}
	if len(s.stack) >= MaxDepth && !void[name] {
		s.dropped++
		return
	}
	out := name
	if name == "center" {
		out = "div"
	}
	var b strings.Builder
	b.WriteString("<" + out)
	for _, a := range attrs {
		if !global[a.name] && !contains(kept, a.name) {
			continue
		}
		v := a.value
		if a.name == "href" {
			u, ok := cleanURL(v, linkSchemes)
			if !ok {
				continue
			}
			v = u
		}
		if !global[a.name] && a.name != "href" && !plainValue(v) {
			continue
		}
		b.WriteString(" " + a.name + `="` + html.EscapeString(v) + `"`)
	}
	if name == "a" {
		b.WriteString(` rel="noopener noreferrer nofollow"`)
	}
	b.WriteString(">")
	s.out.WriteString(b.String())
	if !void[name] {
		s.stack = append(s.stack, name)
	}
}

// plainValue accepts the values of the layout attributes: short, without
// anything that could be a URL or markup.
func plainValue(v string) bool {
	if len(v) > 64 {
		return false
	}
	for _, r := range v {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '%' || r == '.' || r == '-' || r == ' ' || r == '_') {
			return false
		}
	}
	return true
}

func (s *state) image(attrs []attr) {
	if s.opts.StripImages {
		return
	}
	var src string
	var out []string
	for _, a := range attrs {
		switch a.name {
		case "src":
			u, ok := cleanURL(a.value, imageSchemes)
			if !ok {
				return
			}
			src = u
		case "width", "height":
			if px, ok := pixels(a.value); ok {
				if px <= 1 {
					return // a tracking pixel
				}
				out = append(out, a.name+`="`+strconv.Itoa(px)+`"`)
			}
		case "alt", "title":
			out = append(out, a.name+`="`+html.EscapeString(a.value)+`"`)
		}
	}
	if src == "" {
		return
	}
	s.out.WriteString(`<img src="` + html.EscapeString(src) + `"`)
	for _, o := range out {
		s.out.WriteString(" " + o)
	}
	s.out.WriteString(` loading="lazy" referrerpolicy="no-referrer">`)
}

// pixels reads a width or height in pixels ("1", "1px", "0.5").
func pixels(v string) (int, bool) {
	v = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(v)), "px")
	f, err := strconv.ParseFloat(v, 64)
	if err != nil || f < 0 || f > 100000 {
		return 0, false
	}
	return int(f), true
}

func (s *state) end(name string) {
	if _, ok := allowed[name]; !ok || void[name] {
		return
	}
	for i := len(s.stack) - 1; i >= 0; i-- {
		if s.stack[i] == name {
			for len(s.stack) > i {
				s.close()
			}
			return
		}
	}
	if s.dropped > 0 {
		s.dropped--
	}
}

func (s *state) close() {
	name := s.stack[len(s.stack)-1]
	s.stack = s.stack[:len(s.stack)-1]
	if name == "center" {
		name = "div"
	}
	s.out.WriteString("</" + name + ">")
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}
