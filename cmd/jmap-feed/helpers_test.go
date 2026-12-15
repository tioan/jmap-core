package main

import (
	"context"
	"io"
	"log/slog"
	"net/netip"
	"net/url"
	"testing"
	"time"

	jmapcore "github.com/tioan/jmap-core"
	"github.com/tioan/jmap-core/internal/fakejmap"
)

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

// testConfig is a valid config with two accounts, A and B.
func testConfig(t *testing.T) *config {
	t.Helper()
	c := &config{
		URL:       "https://" + fakejmap.PublicHost,
		PublicURL: "https://feeds.example.org",
		StateDir:  t.TempDir(),
		Accounts: []accountConfig{
			{AccountConfig: jmapcore.AccountConfig{User: "a@example.org", PasswordEnv: "X"}, Subject: "user-1"},
			{AccountConfig: jmapcore.AccountConfig{User: "b@example.org", PasswordEnv: "X"}, Subject: "user-2"},
		},
		OIDC: &oidcConfig{Issuer: "https://id.example.org", ClientID: "c", ClientSecretEnv: "S"},
	}
	if err := c.validate(); err != nil {
		t.Fatal(err)
	}
	return c
}

func testAccounts() []account {
	return []account{
		{User: "a@example.org", Auth: "Basic YTp4", Subject: "user-1"},
		{User: "b@example.org", Auth: "Basic Yjp4", Subject: "user-2"},
	}
}

// newsletterFake is a fake account with a newsletter folder, a subfolder
// of it and an archive.
func newsletterFake(t *testing.T) *fakejmap.Server {
	f := fakejmap.New(t)
	f.MaxGet = 50
	f.AddMailbox("inbox", "Inbox", "", "inbox")
	f.AddMailbox("nl", "Newsletters", "", "")
	f.AddMailbox("nlsub", "Weekly", "nl", "")
	f.AddMailbox("arch", "Archive", "", "archive")
	return f
}

func addMail(f *fakejmap.Server, id, received, from, to, subject, html string, mailboxes ...string) {
	f.AddEmail(id, received, mailboxes...)
	e := f.Emails[id]
	e.From = []fakejmap.Address{{Name: "Sender " + id, Email: from}}
	e.To = []fakejmap.Address{{Email: to}}
	e.Subject = subject
	e.MessageID = id + "@mail.example.net"
	e.HTML = html
}

func syncerFor(t *testing.T, cfg *config, f *fakejmap.Server, st *store, c *cache) *syncer {
	t.Helper()
	sy := newSyncer(cfg, testAccounts(), st, c, quiet)
	sy.connect = func(ctx context.Context, a account) (*jmapcore.Client, error) {
		return jmapcore.New(ctx, jmapcore.Options{URL: cfg.URL, APIBase: f.URL, Auth: a.Auth, BusyWaits: []time.Duration{}})
	}
	return sy
}

func mustPrefixes(t *testing.T, s ...string) []netip.Prefix {
	t.Helper()
	p, err := parsePrefixes(s)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func mustURL(t *testing.T, s string) *url.URL {
	t.Helper()
	u, err := url.Parse(s)
	if err != nil {
		t.Fatal(err)
	}
	return u
}
