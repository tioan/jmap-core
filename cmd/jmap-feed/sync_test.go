package main

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestSyncSortsMailIntoNewsletters(t *testing.T) {
	cfg := testConfig(t)
	cfg.MaxEntries = 2
	f := newsletterFake(t)
	addMail(f, "m1", "2026-12-01T08:00:00Z", "news@shop.example.com", "me@example.org", "Shop 1", `<p>Hi<script>x()</script></p><img src="https://t.example/p.gif" width="1" height="1">`, "nl")
	addMail(f, "m2", "2026-12-02T08:00:00Z", "deals@mail.shop.example.com", "me@example.org", "Shop 2", `<p>Deal</p>`, "nl")
	addMail(f, "m3", "2026-12-03T08:00:00Z", "deals@shop.example.com", "me@example.org", "Shop 3", `<p>More</p>`, "nl")
	addMail(f, "m4", "2026-12-04T08:00:00Z", "letter@blog.example", "me+blog@example.org", "Blog", `<p>Post</p>`, "nl")
	addMail(f, "m5", "2026-12-05T08:00:00Z", "weekly@x.example", "me@example.org", "Weekly", `<p>W</p>`, "nlsub")
	addMail(f, "m6", "2026-12-06T08:00:00Z", "other@y.example", "me@example.org", "Other", `<p>O</p>`, "nl")
	addMail(f, "m7", "2026-12-07T08:00:00Z", "news@shop.example.com", "me@example.org", "Inbox mail", `<p>I</p>`, "inbox")
	f.Emails["m6"].From[0].Name = "Other Sender"

	st, _ := openStore(cfg.StateDir)
	now := time.Now()
	shop, _ := st.add("a@example.org", Newsletter{Title: "Shop", Match: Match{"domain", "shop.example.com"}, Action: Action{Kind: "keep"}}, now)
	blog, _ := st.add("a@example.org", Newsletter{Title: "Blog", Match: Match{"tag", "blog"}, Action: Action{Kind: "read"}}, now)
	weekly, _ := st.add("a@example.org", Newsletter{Title: "Weekly", Match: Match{"folder", "Weekly"}, Action: Action{Kind: "keep"}}, now)
	c := newCache()
	sy := syncerFor(t, cfg, f, st, c)
	sy.syncAccount(context.Background(), testAccounts()[0])

	s, _ := c.status("a@example.org")
	if s.LastError != "" {
		t.Fatal(s.LastError)
	}
	fs := s.Feeds[shop.ID]
	if fs.Count != 3 || len(fs.Entries) != 2 || fs.Entries[0].EmailID != "m3" || fs.Entries[1].EmailID != "m2" {
		t.Errorf("shop feed: count %d, entries %+v", fs.Count, fs.Entries)
	}
	if !fs.LastMail.Equal(time.Date(2026, 12, 3, 8, 0, 0, 0, time.UTC)) {
		t.Errorf("last mail %v", fs.LastMail)
	}
	if b := s.Feeds[blog.ID]; b.Count != 1 || b.Entries[0].EmailID != "m4" {
		t.Errorf("blog feed %+v", b)
	}
	if w := s.Feeds[weekly.ID]; w.Count != 1 || w.Entries[0].EmailID != "m5" {
		t.Errorf("weekly feed %+v", w)
	}
	if len(s.Unmatched) != 1 || s.Unmatched[0].Email != "other@y.example" || s.Unmatched[0].Name != "Other Sender" {
		t.Errorf("unmatched %+v", s.Unmatched)
	}
	// The mail in the Inbox is not read, though it matches.
	for _, fs := range s.Feeds {
		for _, e := range fs.Entries {
			if e.EmailID == "m7" {
				t.Error("mail outside the newsletter folder in a feed")
			}
		}
	}
	// The blog's action marked its mail read, the others are untouched.
	if !f.HasKeyword("m4", "$seen") || f.HasKeyword("m3", "$seen") {
		t.Error("read action")
	}
	if s.Actions != 1 {
		t.Errorf("actions %d", s.Actions)
	}

	// A second run fetches no body again, and marks nothing again.
	gets := f.CallCount("Email/get")
	sy.syncAccount(context.Background(), testAccounts()[0])
	if n := f.CallCount("Email/get") - gets; n != 1 {
		t.Errorf("second run made %d Email/get calls, want 1 (headers only)", n)
	}
	if s2, _ := c.status("a@example.org"); s2.Actions != 1 {
		t.Errorf("actions after the second run %d", s2.Actions)
	}

	all := c.bodies["a@example.org"]
	if _, ok := all["m1"]; ok {
		t.Error("a mail beyond maxEntries is kept in memory")
	}
}

func TestSanitisedBodies(t *testing.T) {
	cfg := testConfig(t)
	f := newsletterFake(t)
	addMail(f, "m1", "2026-12-01T08:00:00Z", "news@shop.example.com", "me@example.org", "Shop", `<p onclick="x">Hi<script>x()</script></p><img src="https://t.example/p.gif" width="1" height="1">`, "nl")
	addMail(f, "m2", "2026-12-02T08:00:00Z", "news@shop.example.com", "me@example.org", "Plain", "", "nl")
	f.Emails["m2"].Text = "line <1>\nhttps://example.org"
	st, _ := openStore(cfg.StateDir)
	n, _ := st.add("a@example.org", Newsletter{Title: "Shop", Match: Match{"from", "news@shop.example.com"}, Action: Action{Kind: "keep"}}, time.Now())
	c := newCache()
	syncerFor(t, cfg, f, st, c).syncAccount(context.Background(), testAccounts()[0])
	fs, _ := c.feed("a@example.org", n.ID)
	if len(fs.Entries) != 2 {
		t.Fatalf("%d entries", len(fs.Entries))
	}
	if got := fs.Entries[1].HTML; got != "<p>Hi</p>" {
		t.Errorf("html body %q", got)
	}
	if got := fs.Entries[0].HTML; !strings.Contains(got, "line &lt;1&gt;<br><a href=\"https://example.org\"") {
		t.Errorf("text body %q", got)
	}
}

func TestMoveActionKeepsTheMailInTheFeed(t *testing.T) {
	cfg := testConfig(t)
	f := newsletterFake(t)
	addMail(f, "m1", "2026-12-01T08:00:00Z", "news@shop.example.com", "me@example.org", "Shop", `<p>x</p>`, "nl")
	addMail(f, "m2", "2026-12-01T09:00:00Z", "news@shop.example.com", "me@example.org", "Shop in archive", `<p>x</p>`, "arch")
	st, _ := openStore(cfg.StateDir)
	n, _ := st.add("a@example.org", Newsletter{Title: "Shop", Match: Match{"from", "news@shop.example.com"}, Action: Action{Kind: "move", Folder: "Read/Shop"}}, time.Now())
	c := newCache()
	sy := syncerFor(t, cfg, f, st, c)
	sy.syncAccount(context.Background(), testAccounts()[0])
	target := f.MailboxByPath("Read/Shop")
	if target == "" {
		t.Fatal("target folder not made")
	}
	if got := f.Where("m1"); len(got) != 1 || got[0] != target {
		t.Fatalf("m1 is in %v", got)
	}
	// Mail of the sender elsewhere (the archive) is not taken.
	if got := f.Where("m2"); len(got) != 1 || got[0] != "arch" {
		t.Fatalf("m2 is in %v", got)
	}
	// The next run reads the target folder too: the mail stays in the feed
	// and is not moved again.
	sets := f.CallCount("Email/set")
	sy.syncAccount(context.Background(), testAccounts()[0])
	fs, _ := c.feed("a@example.org", n.ID)
	if fs == nil || len(fs.Entries) != 1 || fs.Entries[0].EmailID != "m1" {
		t.Fatalf("feed after the move %+v", fs)
	}
	if f.CallCount("Email/set") != sets {
		t.Error("moved again")
	}
}

func TestMoveTargetPublishesOnlyMailThisServiceMoved(t *testing.T) {
	cfg := testConfig(t)
	f := newsletterFake(t)
	addMail(f, "m1", "2026-12-01T08:00:00Z", "news@github.example", "me@example.org", "Digest", `<p>digest</p>`, "nl")
	// Matching mail that was never in the newsletter folder: it was
	// archived by hand and must stay private.
	addMail(f, "m2", "2026-12-01T09:00:00Z", "noreply@github.example", "me@example.org", "Your recovery code", `<p>secret</p>`, "arch")
	st, _ := openStore(cfg.StateDir)
	n, _ := st.add("a@example.org", Newsletter{Title: "GitHub", Match: Match{"domain", "github.example"}, Action: Action{Kind: "move", Folder: "Archive"}}, time.Now())
	c := newCache()
	sy := syncerFor(t, cfg, f, st, c)
	for run := 1; run <= 2; run++ {
		sy.syncAccount(context.Background(), testAccounts()[0])
		s, _ := c.status("a@example.org")
		if s.LastError != "" {
			t.Fatal(s.LastError)
		}
		fs, _ := c.feed("a@example.org", n.ID)
		if run == 1 {
			// The first run reads the mail in the newsletter folder, then moves it.
			if got := f.Where("m1"); len(got) != 1 || got[0] != "arch" {
				t.Fatalf("m1 is in %v", got)
			}
			if !f.HasKeyword("m1", movedKeyword) || f.HasKeyword("m2", movedKeyword) {
				t.Fatal("keyword of the move")
			}
		}
		if fs == nil || fs.Count != 1 || len(fs.Entries) != 1 || fs.Entries[0].EmailID != "m1" {
			t.Fatalf("run %d: feed %+v", run, fs)
		}
	}
	if _, ok := c.bodies["a@example.org"]["m2"]; ok {
		t.Error("the body of a mail outside the feed was fetched")
	}
}

func TestMoveIntoTheNewsletterFolderIsNotDone(t *testing.T) {
	cfg := testConfig(t)
	f := newsletterFake(t)
	addMail(f, "m1", "2026-12-01T08:00:00Z", "news@shop.example.com", "me@example.org", "Shop", `<p>x</p>`, "nl")
	st, _ := openStore(cfg.StateDir)
	// The web form refuses this; a hand-edited state file may still hold it.
	st.mu.Lock()
	st.data.Accounts["a@example.org"] = []*Newsletter{{ID: "n1", Token: "t", Title: "S", Match: Match{"from", "news@shop.example.com"}, Action: Action{Kind: "move", Folder: "Newsletters/Weekly"}}}
	st.mu.Unlock()
	c := newCache()
	syncerFor(t, cfg, f, st, c).syncAccount(context.Background(), testAccounts()[0])
	if got := f.Where("m1"); len(got) != 1 || got[0] != "nl" {
		t.Fatalf("m1 is in %v", got)
	}
}

func TestSyncErrorKeepsTheLastFeeds(t *testing.T) {
	cfg := testConfig(t)
	f := newsletterFake(t)
	addMail(f, "m1", "2026-12-01T08:00:00Z", "news@shop.example.com", "me@example.org", "Shop", `<p>x</p>`, "nl")
	st, _ := openStore(cfg.StateDir)
	n, _ := st.add("a@example.org", Newsletter{Title: "Shop", Match: Match{"from", "news@shop.example.com"}, Action: Action{Kind: "keep"}}, time.Now())
	c := newCache()
	sy := syncerFor(t, cfg, f, st, c)
	sy.syncAccount(context.Background(), testAccounts()[0])
	f.RejectAuth["Basic YTp4"] = true
	sy.syncAccount(context.Background(), testAccounts()[0])
	s, _ := c.status("a@example.org")
	if s.Errors != 1 || s.LastError == "" || s.LastSuccess.IsZero() {
		t.Errorf("status %+v", s)
	}
	if fs, _ := c.feed("a@example.org", n.ID); fs == nil || len(fs.Entries) != 1 {
		t.Error("feed lost after a failed run")
	}
}

func TestMissingFolderIsAnError(t *testing.T) {
	cfg := testConfig(t)
	cfg.Folder = "Nope"
	f := newsletterFake(t)
	st, _ := openStore(cfg.StateDir)
	c := newCache()
	syncerFor(t, cfg, f, st, c).syncAll(context.Background())
	s, _ := c.status("a@example.org")
	if !strings.Contains(s.LastError, `"Nope" does not exist`) {
		t.Errorf("error %q", s.LastError)
	}
	if !c.isReady() {
		t.Error("not ready after a full pass")
	}
}

func TestMatches(t *testing.T) {
	m := &mail{From: []address{{Email: "News@Sub.Example.com"}}, To: []address{{Email: "Me+Shop@example.org"}}}
	for _, c := range []struct {
		r    Match
		want bool
	}{
		{Match{"from", "news@sub.example.com"}, true},
		{Match{"from", "news@example.com"}, false},
		{Match{"domain", "example.com"}, true},
		{Match{"domain", "sub.example.com"}, true},
		{Match{"domain", "ample.com"}, false},
		{Match{"tag", "shop"}, true},
		{Match{"tag", "sho"}, false},
	} {
		if got := matches(c.r, m, nil, "Newsletters", func(s string) string { return s }); got != c.want {
			t.Errorf("%+v: got %v", c.r, got)
		}
	}
}
