package jmapcore

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestSessionRebasedOntoAPIBase(t *testing.T) {
	f := newFake(t)
	f.Seed()
	c := clientFor(t, f, Options{})

	s := c.Session()
	if !strings.HasPrefix(s.APIURL, f.URL+"/jmap/") {
		t.Errorf("apiUrl %q was not moved onto the API base %q", s.APIURL, f.URL)
	}
	if !strings.Contains(s.DownloadURL, "{blobId}") {
		t.Errorf("downloadUrl %q lost its template placeholders", s.DownloadURL)
	}
	if c.Account(CapSieve) != "a1" || c.Account("urn:example:unknown") != "a1" {
		t.Errorf("Account: sieve %q, unknown capability %q, want a1 (mail fallback)", c.Account(CapSieve), c.Account("urn:example:unknown"))
	}
	if c.PageSize() != 3 || c.BatchSize() != 2 {
		t.Errorf("page %d batch %d, want the server's limits 3 and 2", c.PageSize(), c.BatchSize())
	}

	if _, err := c.Call(context.Background(), "Mailbox/get", map[string]any{"ids": nil}); err != nil {
		t.Fatalf("Call: %v", err)
	}
	f.Mu.Lock()
	defer f.Mu.Unlock()
	// Session redirect, session, one API call: the credentials went on every hop.
	if len(f.AuthSeen) != 3 {
		t.Fatalf("%d requests, want 3: %v", len(f.AuthSeen), f.AuthSeen)
	}
	for i, a := range f.AuthSeen {
		if a != testAuth {
			t.Errorf("request %d carried Authorization %q", i, a)
		}
	}
}

func TestOneConnectionForTheWholeRun(t *testing.T) {
	f := newFake(t)
	f.Seed()
	c := clientFor(t, f, Options{})
	for range 5 {
		if _, err := c.Call(context.Background(), "Mailbox/get", map[string]any{"ids": nil}); err != nil {
			t.Fatal(err)
		}
	}
	if n := f.Conns.Load(); n != 1 {
		t.Errorf("%d connections, want 1 kept alive", n)
	}
}

func TestBusyIsRetried(t *testing.T) {
	f := newFake(t)
	f.Seed()
	c := clientFor(t, f, Options{})
	f.Mu.Lock()
	f.BusyLeft = 3
	f.Mu.Unlock()
	if _, err := c.Call(context.Background(), "Mailbox/get", map[string]any{"ids": nil}); err != nil {
		t.Fatalf("a request refused as busy three times should pass the fourth: %v", err)
	}
	if n := f.CallCount("Mailbox/get"); n != 1 {
		t.Errorf("the method ran %d times, want once", n)
	}
}

func TestBusyGivesUp(t *testing.T) {
	f := newFake(t)
	f.Seed()
	c := clientFor(t, f, Options{})
	f.Mu.Lock()
	f.BusyLeft = 100
	f.Mu.Unlock()
	_, err := c.Call(context.Background(), "Mailbox/get", map[string]any{"ids": nil})
	var he *HTTPError
	if !errors.As(err, &he) {
		t.Fatalf("want an *HTTPError, got %v", err)
	}
	if he.Status != 429 || he.Limit != "maxConcurrentRequests" {
		t.Errorf("status %d limit %q", he.Status, he.Limit)
	}
	if !strings.Contains(err.Error(), "maxConcurrentRequests") || !strings.HasPrefix(err.Error(), "Mailbox/get: ") {
		t.Errorf("error text %q lacks the method or the problem details", err)
	}
}

func TestBusyRetryCanBeSwitchedOff(t *testing.T) {
	f := newFake(t)
	f.Seed()
	c := clientFor(t, f, Options{BusyWaits: []time.Duration{}})
	f.Mu.Lock()
	f.BusyLeft = 1
	f.Mu.Unlock()
	if _, err := c.Call(context.Background(), "Mailbox/get", map[string]any{"ids": nil}); err == nil {
		t.Fatal("an empty BusyWaits must not retry")
	}
}

func TestBusyWaitHonoursContext(t *testing.T) {
	f := newFake(t)
	f.Seed()
	c := clientFor(t, f, Options{BusyWaits: []time.Duration{time.Hour}})
	f.Mu.Lock()
	f.BusyLeft = 1
	f.Mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := c.Call(ctx, "Mailbox/get", map[string]any{"ids": nil})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("want the context's error, got %v", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Error("the wait did not stop with the context")
	}
}

func TestProblemDetailsInError(t *testing.T) {
	f := newFake(t)
	f.Seed()
	c := clientFor(t, f, Options{})
	_, err := c.fetch(context.Background(), http.MethodGet, f.URL+"/problem", nil, "application/json", true)
	var he *HTTPError
	if !errors.As(err, &he) {
		t.Fatalf("want an *HTTPError, got %v", err)
	}
	for _, want := range []string{"HTTP 403", "urn:example:forbidden", "Forbidden", "this account may not do that"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q lacks %q", err, want)
		}
	}
	_, err = c.fetch(context.Background(), http.MethodGet, f.URL+"/nope", nil, "application/json", true)
	if !errors.As(err, &he) || he.Status != 404 || he.Type != "" {
		t.Errorf("a plain 404 should be an HTTPError without problem details, got %v", err)
	}
}

func TestMethodError(t *testing.T) {
	f := newFake(t)
	f.Seed()
	c := clientFor(t, f, Options{})
	_, err := c.Call(context.Background(), "Thing/get", nil)
	var me *MethodError
	if !errors.As(err, &me) {
		t.Fatalf("want a *MethodError, got %v", err)
	}
	if me.Method != "Thing/get" || me.Type != "unknownMethod" || me.Description != "from the fake" {
		t.Errorf("got %+v", me)
	}
}

func TestCredentialsStayOnTheSessionHost(t *testing.T) {
	f := newFake(t)
	f.Seed()
	f.HostRedirect = "other.example.net"
	// No API base: the redirect names a host nobody trusted.
	_, err := New(context.Background(), Options{URL: f.URL, Auth: testAuth})
	if err == nil || !strings.Contains(err.Error(), "not sending credentials to other.example.net") {
		t.Fatalf("want a refusal to send credentials, got %v", err)
	}
	f.Mu.Lock()
	defer f.Mu.Unlock()
	if len(f.AuthSeen) != 1 {
		t.Errorf("%d requests reached the server, want only the first", len(f.AuthSeen))
	}
}

func TestNewNeedsAServer(t *testing.T) {
	if _, err := New(context.Background(), Options{}); err == nil {
		t.Error("no URL should be an error")
	}
	if _, err := New(context.Background(), Options{URL: "https://mail.example.org", APIBase: "not a url"}); err == nil {
		t.Error("a bad API base should be an error")
	}
}

func TestDownload(t *testing.T) {
	f := newFake(t)
	f.Seed()
	c := clientFor(t, f, Options{})
	data, err := c.Download(context.Background(), CapMail, "b1")
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "blob b1 application/octet-stream" {
		t.Errorf("got %q", data)
	}
}

func TestQueryAndGetAllPage(t *testing.T) {
	f := newFake(t)
	f.Seed()
	var want []string
	for i := 1; i <= 7; i++ {
		id := string(rune('a' + i - 1))
		f.AddEmail(id, "2026-01-0"+string(rune('0'+i)), "inbox")
		want = append(want, id)
	}
	c := clientFor(t, f, Options{})

	ids, err := c.Query(context.Background(), map[string]any{"inMailbox": "inbox"})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(ids, want) {
		t.Errorf("ids %v, want %v (oldest first)", ids, want)
	}
	// Pages of 3: 3 + 3 + 1, then the empty page that ends the loop.
	if n := f.CallCount("Email/query"); n != 4 {
		t.Errorf("%d Email/query calls, want 4", n)
	}

	list, err := c.GetAll(context.Background(), CapMail, "Email/get", ids, []string{"mailboxIds"})
	if err != nil {
		t.Fatalf("GetAll over the server's page limit: %v", err)
	}
	if len(list) != 7 || list[0]["id"] != "a" || list[6]["id"] != "g" {
		t.Errorf("GetAll returned %d objects, first %v", len(list), list[0])
	}
	if n := f.CallCount("Email/get"); n != 3 {
		t.Errorf("%d Email/get calls, want 3 pages", n)
	}
}

func TestCreateWithALostAnswerIsNotSentTwice(t *testing.T) {
	f := newFake(t)
	f.Seed()
	c := clientFor(t, f, Options{})
	f.Mu.Lock()
	f.DropAfter = "Mailbox/set"
	f.Mu.Unlock()
	_, err := c.Call(context.Background(), "Mailbox/set", map[string]any{
		"create": map[string]any{"new": map[string]any{"name": "Once", "parentId": nil}},
	})
	if err == nil || !strings.Contains(err.Error(), "not sent again") {
		t.Fatalf("a create whose answer was lost must fail without a second try, got %v", err)
	}
	if n := f.CallCount("Mailbox/set"); n != 1 {
		t.Errorf("the create reached the server %d times, want once", n)
	}
	f.Mu.Lock()
	defer f.Mu.Unlock()
	made := 0
	for _, m := range f.Mailboxes {
		if m.Name == "Once" {
			made++
		}
	}
	if made != 1 {
		t.Errorf("%d folders named Once, want 1", made)
	}
}

func TestAnUpdateIsSentAgain(t *testing.T) {
	f := newFake(t)
	f.Seed()
	f.AddEmail("e1", "2026-01-01", "inbox")
	c := clientFor(t, f, Options{})
	folders, err := LoadFolders(context.Background(), c, nil)
	if err != nil {
		t.Fatal(err)
	}
	f.Mu.Lock()
	f.DropAfter = "Email/set"
	f.Mu.Unlock()
	res, err := ApplyMoves(context.Background(), c, folders, []Move{
		{Email: "e1", Remove: map[string]string{"inbox": "Inbox"}, Add: []string{"Archive"}},
	}, ApplyOptions{})
	if err != nil || res.Done != 1 {
		t.Fatalf("%+v %v", res, err)
	}
	if n := f.CallCount("Email/set"); n != 2 {
		t.Errorf("the update reached the server %d times, want 2 (processed, answer lost, sent again)", n)
	}
	if got := f.Where("e1"); !reflect.DeepEqual(got, []string{"archive"}) {
		t.Errorf("e1 is in %v", got)
	}
}

func TestPointer(t *testing.T) {
	if got := Pointer("a/b~c"); got != "a~1b~0c" {
		t.Errorf("Pointer = %q", got)
	}
}
