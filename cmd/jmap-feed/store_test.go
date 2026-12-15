package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestStore(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	s, err := openStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	n, err := s.add("a", Newsletter{Title: "T", Match: Match{"from", "x@y.z"}, Action: Action{Kind: "keep"}}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(n.Token) != 43 { // 32 bytes, base64url
		t.Errorf("token %q", n.Token)
	}
	fi, err := os.Stat(filepath.Join(dir, "newsletters.json"))
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("state file %v %v", fi, err)
	}
	if d, _ := os.Stat(dir); d.Mode().Perm() != 0o700 {
		t.Errorf("state dir mode %v", d.Mode().Perm())
	}
	again, err := openStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := again.get("a", n.ID); !ok || got.Token != n.Token {
		t.Fatal("not reloaded")
	}
	if acc, _, ok := again.byFeed(n.ID, n.Token); !ok || acc != "a" {
		t.Fatal("byFeed")
	}
	if _, _, ok := again.byFeed(n.ID, ""); ok {
		t.Fatal("empty token accepted")
	}
	if _, ok := again.get("b", n.ID); ok {
		t.Fatal("found in another account")
	}
}

func TestNormalise(t *testing.T) {
	ok := []Newsletter{
		{Title: " T ", Match: Match{"domain", "@Example.ORG"}, Action: Action{Kind: "keep"}},
		{Title: "T", Match: Match{"tag", "Shop"}, Action: Action{Kind: "move", Folder: "/Archive/News/"}},
		{Title: "T", Match: Match{"folder", "/Weekly/"}, Action: Action{Kind: "read", Folder: "ignored"}},
	}
	for _, n := range ok {
		if err := n.normalise(); err != nil {
			t.Errorf("%+v: %v", n, err)
		}
	}
	n := ok[0]
	_ = n.normalise()
	if n.Title != "T" || n.Match.Value != "example.org" {
		t.Errorf("normalised %+v", n)
	}
	m := ok[1]
	_ = m.normalise()
	if m.Action.Folder != "Archive/News" || m.Match.Value != "shop" {
		t.Errorf("normalised %+v", m)
	}
	bad := []Newsletter{
		{Title: "T", Match: Match{"tag", "a+b"}, Action: Action{Kind: "keep"}},
		{Title: "T", Match: Match{"domain", "nodot"}, Action: Action{Kind: "keep"}},
		{Title: "T", Match: Match{"from", "a@b\nc"}, Action: Action{Kind: "keep"}},
		{Title: "T", Match: Match{"from", "a@b.c"}, Action: Action{Kind: "move", Folder: "A//B"}},
		{Title: "T", Match: Match{"from", "a@b.c"}, Action: Action{Kind: "move", Folder: "A/ B"}},
		{Title: "T", Match: Match{"from", "a@b.c"}, Action: Action{Kind: "delete"}},
	}
	for _, n := range bad {
		if err := n.normalise(); err == nil {
			t.Errorf("%+v accepted", n)
		}
	}
}
