package jmapcore

import (
	"context"
	"reflect"
	"sort"
	"strings"
	"testing"
)

func TestFoldersPathsRolesAndSubtree(t *testing.T) {
	f := newFake(t)
	f.Seed()
	c := clientFor(t, f, Options{})
	folders, err := LoadFolders(context.Background(), c, nil)
	if err != nil {
		t.Fatal(err)
	}

	if got := folders.Path("arch2025"); got != "Archive/2025" {
		t.Errorf("Path = %q", got)
	}
	if id, ok := folders.ByPath("Archive/2025"); !ok || id != "arch2025" {
		t.Errorf("ByPath = %q, %v", id, ok)
	}
	if id, ok := folders.ByRole("inbox"); !ok || id != "inbox" {
		t.Errorf("ByRole(inbox) = %q, %v", id, ok)
	}
	if _, ok := folders.ByRole("trash"); ok {
		t.Error("ByRole found a role the account does not have")
	}
	sub := folders.Subtree("archive")
	got := make([]string, 0, len(sub))
	for id := range sub {
		got = append(got, id)
	}
	sort.Strings(got)
	if want := []string{"arch2025", "archive"}; !reflect.DeepEqual(got, want) {
		t.Errorf("Subtree = %v, want %v", got, want)
	}
	if want := []string{"archive", "arch2025", "inbox", "sent"}; !reflect.DeepEqual(folders.IDs(), want) {
		t.Errorf("IDs = %v, want %v (sorted by path)", folders.IDs(), want)
	}
}

func TestFoldComparison(t *testing.T) {
	f := newFake(t)
	f.Seed()
	c := clientFor(t, f, Options{})

	byDefault, err := LoadFolders(context.Background(), c, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := byDefault.ByPath("archive"); ok {
		t.Error("without a fold function the comparison must be exact")
	}

	exact, err := LoadFolders(context.Background(), c, FoldExact)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := exact.ByPath("archive/2025"); ok {
		t.Error("the default comparison must be exact")
	}

	stalwart, err := LoadFolders(context.Background(), c, FoldStalwart)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"archive/2025", " Archive / 2025 ", "ARCHIVE/2025"} {
		if id, ok := stalwart.ByPath(p); !ok || id != "arch2025" {
			t.Errorf("FoldStalwart: ByPath(%q) = %q, %v", p, id, ok)
		}
	}
}

func TestCreatePath(t *testing.T) {
	f := newFake(t)
	f.Seed()
	c := clientFor(t, f, Options{})
	folders, err := LoadFolders(context.Background(), c, nil)
	if err != nil {
		t.Fatal(err)
	}

	id, created, err := folders.CreatePath(context.Background(), "Archive/2026/Q1")
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"Archive/2026", "Archive/2026/Q1"}; !reflect.DeepEqual(created, want) {
		t.Errorf("created %v, want %v (Archive existed)", created, want)
	}
	if folders.Path(id) != "Archive/2026/Q1" {
		t.Errorf("the returned id is %q", folders.Path(id))
	}
	if n := f.CallCount("Mailbox/set"); n != 2 {
		t.Errorf("%d Mailbox/set calls, want one per new level", n)
	}

	again, created, err := folders.CreatePath(context.Background(), "Archive/2026/Q1")
	if err != nil || again != id || len(created) != 0 {
		t.Errorf("a second CreatePath: id %q created %v err %v", again, created, err)
	}
	if n := f.CallCount("Mailbox/set"); n != 2 {
		t.Errorf("an existing path made %d more calls", n-2)
	}

	if _, _, err := folders.CreatePath(context.Background(), "Archive//Q2"); err == nil {
		t.Error("an empty name in the path should be an error")
	}
	for _, p := range []string{" Spaced", "Archive/ 2027", "Archive/2027 "} {
		before := f.CallCount("Mailbox/set")
		if _, _, err := folders.CreatePath(context.Background(), p); err == nil || !strings.Contains(err.Error(), "spaces around") {
			t.Errorf("CreatePath(%q): want an error about spaces, got %v", p, err)
		}
		if f.CallCount("Mailbox/set") != before {
			t.Errorf("CreatePath(%q) asked the server before refusing", p)
		}
	}
}

func TestCreatePathTakesTheFolderAnEarlierLostAnswerMade(t *testing.T) {
	f := newFake(t)
	f.Seed()
	c := clientFor(t, f, Options{})
	folders, err := LoadFolders(context.Background(), c, nil)
	if err != nil {
		t.Fatal(err)
	}
	f.Mu.Lock()
	f.DropAfter = "Mailbox/set"
	f.Mu.Unlock()

	id, created, err := folders.CreatePath(context.Background(), "Archive/2026")
	if err != nil {
		t.Fatalf("the folder exists on the server, CreatePath should find it: %v", err)
	}
	if folders.Path(id) != "Archive/2026" {
		t.Errorf("path of the returned id: %q", folders.Path(id))
	}
	if len(created) != 0 {
		t.Errorf("created %v: a folder found after a lost answer is not claimed as made here", created)
	}
	if n := f.CallCount("Mailbox/set"); n != 1 {
		t.Errorf("%d Mailbox/set calls, want 1: a second create would make a second folder", n)
	}
}
