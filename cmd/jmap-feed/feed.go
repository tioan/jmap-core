package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"io"
	"time"
)

// feedURL is the address of a newsletter's feed.
func feedURL(public string, n Newsletter) string {
	return public + "/atom/" + n.ID + "/" + n.Token
}

type atomFeed struct {
	XMLName xml.Name    `xml:"http://www.w3.org/2005/Atom feed"`
	ID      string      `xml:"id"`
	Title   string      `xml:"title"`
	Updated string      `xml:"updated"`
	Link    []atomLink  `xml:"link"`
	Gen     string      `xml:"generator"`
	Entries []atomEntry `xml:"entry"`
}

type atomLink struct {
	Rel  string `xml:"rel,attr,omitempty"`
	Href string `xml:"href,attr"`
}

type atomEntry struct {
	ID      string      `xml:"id"`
	Title   string      `xml:"title"`
	Updated string      `xml:"updated"`
	Author  *atomPerson `xml:"author,omitempty"`
	Content atomContent `xml:"content"`
}

type atomPerson struct {
	Name  string `xml:"name"`
	Email string `xml:"email,omitempty"`
}

type atomContent struct {
	Type string `xml:"type,attr"`
	Body string `xml:",chardata"`
}

// renderAtom writes a newsletter's feed. Entry ids are derived from the
// Message-ID (else the JMAP id) and the newsletter, so that they stay the
// same when the mail moves and differ between two feeds.
func renderAtom(w io.Writer, public string, n Newsletter, fs *feedState, created time.Time) error {
	f := atomFeed{
		ID:    "urn:jmap-feed:" + n.ID,
		Title: n.Title,
		Link:  []atomLink{{Rel: "self", Href: feedURL(public, n)}},
		Gen:   "jmap-feed",
	}
	// The feed changed when its newest mail came; an empty feed when it
	// was made.
	updated := created
	if fs != nil {
		for i, e := range fs.Entries {
			if i == 0 || e.Received.After(updated) {
				updated = e.Received
			}
			key := e.MessageID
			if key == "" {
				key = "jmap:" + e.EmailID
			}
			sum := sha256.Sum256([]byte(n.ID + "\x00" + key))
			title := e.Subject
			if title == "" {
				title = "(no subject)"
			}
			ae := atomEntry{
				ID:      "urn:jmap-feed:" + n.ID + ":" + hex.EncodeToString(sum[:16]),
				Title:   title,
				Updated: e.Received.UTC().Format(time.RFC3339),
				Content: atomContent{Type: "html", Body: e.HTML},
			}
			if e.FromName != "" || e.FromEmail != "" {
				name := e.FromName
				if name == "" {
					name = e.FromEmail
				}
				ae.Author = &atomPerson{Name: name, Email: e.FromEmail}
			}
			f.Entries = append(f.Entries, ae)
		}
	}
	f.Updated = updated.UTC().Format(time.RFC3339)
	if _, err := io.WriteString(w, xml.Header); err != nil {
		return err
	}
	enc := xml.NewEncoder(w)
	enc.Indent("", "  ")
	if err := enc.Encode(f); err != nil {
		return err
	}
	_, err := io.WriteString(w, "\n")
	return err
}

type opml struct {
	XMLName xml.Name  `xml:"opml"`
	Version string    `xml:"version,attr"`
	Title   string    `xml:"head>title"`
	Body    []outline `xml:"body>outline"`
}

type outline struct {
	Type   string `xml:"type,attr"`
	Text   string `xml:"text,attr"`
	Title  string `xml:"title,attr"`
	XMLURL string `xml:"xmlUrl,attr"`
}

// renderOPML lists feeds for a feed reader's import.
func renderOPML(w io.Writer, public string, list []Newsletter) error {
	o := opml{Version: "2.0", Title: "Newsletters"}
	for _, n := range list {
		o.Body = append(o.Body, outline{Type: "rss", Text: n.Title, Title: n.Title, XMLURL: feedURL(public, n)})
	}
	if _, err := io.WriteString(w, xml.Header); err != nil {
		return err
	}
	enc := xml.NewEncoder(w)
	enc.Indent("", "  ")
	if err := enc.Encode(o); err != nil {
		return err
	}
	_, err := io.WriteString(w, "\n")
	return err
}

// etag is a strong validator of a response body.
func etag(b []byte) string {
	sum := sha256.Sum256(b)
	return `"` + hex.EncodeToString(sum[:12]) + `"`
}
