package sanitize

import (
	"strings"
	"testing"
)

func TestHTML(t *testing.T) {
	cases := []struct{ name, in, want string }{
		{"text is escaped", `a < b & c > d "q"`, `a &lt; b &amp; c &gt; d &#34;q&#34;`},
		{"entities are normalised", `&lt;script&gt; &amp;amp; &#x41;`, `&lt;script&gt; &amp;amp; A`},
		{"script and content gone", `x<script>alert(1)</script>y`, `xy`},
		{"script end tag needs a delimiter", `<script>a</scripty>b</script>c`, `c`},
		{"script case insensitive", `<SCRIPT>alert(1)</ScRiPt >z`, `z`},
		{"style gone", `<style>p{}</style><p>t</p>`, `<p>t</p>`},
		{"unclosed script drops the rest", `a<script>alert(1)`, `a`},
		{"event handler dropped", `<p onclick="x()" title="t">p</p>`, `<p title="t">p</p>`},
		{"style attribute dropped", `<div style="background:url(javascript:x)">d</div>`, `<div>d</div>`},
		{"javascript link dropped", `<a href="javascript:alert(1)">l</a>`, `<a rel="noopener noreferrer nofollow">l</a>`},
		{"obfuscated javascript link dropped", "<a href=\"java\tscript:alert(1)\">l</a>", `<a rel="noopener noreferrer nofollow">l</a>`},
		{"entity javascript link dropped", `<a href="&#106;avascript:alert(1)">l</a>`, `<a rel="noopener noreferrer nofollow">l</a>`},
		{"data link dropped", `<a href="data:text/html,x">l</a>`, `<a rel="noopener noreferrer nofollow">l</a>`},
		{"relative link dropped", `<a href="/x">l</a>`, `<a rel="noopener noreferrer nofollow">l</a>`},
		{"https link kept", `<a href="https://example.org/a?b=1&amp;c=2" target="_blank">l</a>`, `<a href="https://example.org/a?b=1&amp;c=2" rel="noopener noreferrer nofollow">l</a>`},
		{"mailto kept", `<a href="mailto:a@example.org">m</a>`, `<a href="mailto:a@example.org" rel="noopener noreferrer nofollow">m</a>`},
		{"iframe gone", `<iframe src="https://x"></iframe>t`, `t`},
		{"form controls gone, text kept", `<form action="https://x"><input name=a><button>Go</button>txt</form>`, `txt`},
		{"svg gone with content", `<svg><script>x</script><text>s</text></svg>after`, `after`},
		{"nested svg", `<svg><svg/><svg>a</svg>b</svg>c`, `c`},
		{"comment gone", `a<!-- <script>x</script> -->b`, `ab`},
		{"conditional comment gone", `a<!--[if mso]><p>x</p><![endif]-->b`, `ab`},
		{"doctype gone", `<!DOCTYPE html><html><body>b</body></html>`, `b`},
		{"head gone", `<html><head><title>T</title><meta charset="utf-8"></head><body><p>b</p></body></html>`, `<p>b</p>`},
		{"unclosed elements closed", `<div><p><b>x`, `<div><p><b>x</b></p></div>`},
		{"stray end tags dropped", `</div>a</b>`, `a`},
		{"misnested closed in order", `<b><i>x</b>y</i>`, `<b><i>x</i></b>y`},
		{"lone lt kept as text", `1 < 2 <3 <`, `1 &lt; 2 &lt;3 &lt;`},
		{"tag broken at the end dropped", `a<p title="x`, `a`},
		{"attribute without quotes", `<td colspan=2 align=center>c</td>`, `<td colspan="2" align="center">c</td>`},
		{"layout value with markup dropped", `<td width="1&quot;><script>">c</td>`, `<td>c</td>`},
		{"title escaped", `<p title='"><script>'>p</p>`, `<p title="&#34;&gt;&lt;script&gt;">p</p>`},
		{"center becomes div", `<center>c</center>`, `<div>c</div>`},
		{"unknown tag dropped, text kept", `<font color=red>f</font>`, `f`},
		{"image kept", `<img src="https://img.example.org/a.png" alt="A" width="600" onerror="x">`, `<img src="https://img.example.org/a.png" alt="A" width="600" loading="lazy" referrerpolicy="no-referrer">`},
		{"tracking pixel dropped", `<img src="https://t.example.org/o.gif" width="1" height="1">`, ``},
		{"tracking pixel px dropped", `<img src="https://t.example.org/o.gif" height="0px">`, ``},
		{"data image dropped", `<img src="data:image/png;base64,AAAA">`, ``},
		{"cid image dropped", `<img src="cid:part1">`, ``},
		{"mailto image dropped", `<img src="mailto:a@b">`, ``},
		{"plaintext drops the rest", `a<plaintext><p>b`, `a`},
		{"textarea content gone", `<textarea></p><script>x</script></textarea>t`, `t`},
		{"bogus end tag", `a</ x>b`, `ab`},
		{"processing instruction", `a<?xml version="1.0"?>b`, `ab`},
		{"self closing br", `a<br/>b`, `a<br>b`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := HTML(c.in, Options{}); got != c.want {
				t.Errorf("HTML(%q)\n got %q\nwant %q", c.in, got, c.want)
			}
		})
	}
}

func TestStripImages(t *testing.T) {
	got := HTML(`<p>a<img src="https://img.example.org/a.png">b</p>`, Options{StripImages: true})
	if got != `<p>ab</p>` {
		t.Errorf("got %q", got)
	}
}

func TestDepthIsBounded(t *testing.T) {
	in := strings.Repeat("<div>", 1000) + "x" + strings.Repeat("</div>", 1000)
	got := HTML(in, Options{})
	if n := strings.Count(got, "<div>"); n != MaxDepth {
		t.Errorf("%d divs kept, want %d", n, MaxDepth)
	}
	if strings.Count(got, "<div>") != strings.Count(got, "</div>") {
		t.Errorf("unbalanced output")
	}
}

// TestOutputHasNoActiveContent feeds hostile fragments and checks the output
// for anything a browser would run, whatever the exact output is.
func TestOutputHasNoActiveContent(t *testing.T) {
	inputs := []string{
		`<scr<script>ipt>alert(1)</script>`,
		`<<script>script>alert(1)<</script>/script>`,
		`<img src=x onerror=alert(1)//`,
		`<a href="jav&#x09;ascript:alert(1)">x</a>`,
		`<a href=" javascript:alert(1)">x</a>`,
		`<a href="JaVaScRiPt:alert(1)">x</a>`,
		`<a href="vbscript:x">x</a>`,
		`<div/onmouseover=alert(1)>x</div>`,
		`<img """><script>alert(1)</script>">`,
		`<p =onclick=alert(1)>x</p>`,
		`<math><mtext><table><mglyph><style><img src=x onerror=alert(1)>`,
		`<noscript><p title="</noscript><img src=x onerror=alert(1)>">`,
		`<a href="https://x" onfocus=alert(1) autofocus>x</a>`,
		`<base href="javascript:/">`,
		`<meta http-equiv="refresh" content="0;url=javascript:alert(1)">`,
		`<link rel=stylesheet href="https://evil">`,
		`<object data="https://evil"></object><embed src="https://evil">`,
	}
	for _, in := range inputs {
		out := strings.ToLower(HTML(in, Options{}))
		for _, bad := range []string{"<script", "javascript:", "vbscript:", "onerror", "onclick", "onmouseover", "onfocus", "<style", "<base", "<meta", "<link", "<object", "<embed", "<iframe"} {
			// Text may mention the words, escaped; only markup counts.
			if strings.Contains(stripText(out), bad) {
				t.Errorf("HTML(%q) = %q contains %q", in, out, bad)
			}
		}
	}
}

// stripText keeps only the markup of sanitised output: what is between
// "<" and ">", which the sanitiser writes only for tags.
func stripText(s string) string {
	var b strings.Builder
	in := false
	for _, r := range s {
		switch {
		case r == '<':
			in = true
			b.WriteRune(r)
		case r == '>':
			in = false
			b.WriteRune(r)
		case in:
			b.WriteRune(r)
		}
	}
	return b.String()
}

func TestText(t *testing.T) {
	got := Text("Hello <you>,\r\nsee https://example.org/a.\n\n\nBye & thanks")
	want := "<p>Hello &lt;you&gt;,<br>see <a href=\"https://example.org/a\" rel=\"noopener noreferrer nofollow\">https://example.org/a</a>.</p>\n<p>Bye &amp; thanks</p>\n"
	if got != want {
		t.Errorf("got  %q\nwant %q", got, want)
	}
}

func FuzzHTML(f *testing.F) {
	f.Add(`<p onclick=x>a<script>b</script><a href="javascript:x">c</a>`)
	f.Add(`<div><svg><p>x</svg>`)
	f.Fuzz(func(t *testing.T, in string) {
		out := HTML(in, Options{})
		markup := strings.ToLower(stripText(out))
		for _, bad := range []string{"<script", "javascript:", " on", "<style", "<iframe"} {
			if strings.Contains(markup, bad) {
				t.Fatalf("HTML(%q) = %q contains %q", in, out, bad)
			}
		}
		// The output is stable: sanitising it again changes nothing.
		if again := HTML(out, Options{}); again != out {
			t.Fatalf("not idempotent:\n%q\n%q", out, again)
		}
	})
}
