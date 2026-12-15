package main

import (
	"net/http/httptest"
	"net/netip"
	"testing"
	"time"
)

func TestClientIP(t *testing.T) {
	trusted := mustPrefixes(t, "10.0.0.0/8", "::1")
	for _, c := range []struct {
		peer, xff, want string
	}{
		{"192.0.2.1:1", "", "192.0.2.1"},
		{"192.0.2.1:1", "198.51.100.1", "192.0.2.1"},             // untrusted peer
		{"10.0.0.1:1", "198.51.100.1", "198.51.100.1"},           // one proxy
		{"10.0.0.1:1", "1.2.3.4, 198.51.100.1", "198.51.100.1"},  // the client cannot prepend
		{"10.0.0.1:1", "198.51.100.1, 10.0.0.2", "198.51.100.1"}, // two proxies
		{"10.0.0.1:1", "garbage", "10.0.0.1"},
		{"[::1]:1", "2001:db8::5", "2001:db8::5"},
		{"10.0.0.1:1", "10.0.0.3", "10.0.0.3"}, // only proxies: the farthest
	} {
		r := httptest.NewRequest("GET", "/", nil)
		r.RemoteAddr = c.peer
		if c.xff != "" {
			r.Header.Set("X-Forwarded-For", c.xff)
		}
		if got := clientIP(r, trusted); got.String() != c.want {
			t.Errorf("%s / %q: got %s, want %s", c.peer, c.xff, got, c.want)
		}
	}
}

func TestLimiter(t *testing.T) {
	l := newLimiter(60, 3)
	now := time.Now()
	l.now = func() time.Time { return now }
	a := netip.MustParseAddr("192.0.2.1")
	for i := 0; i < 3; i++ {
		if !l.allow(a) {
			t.Fatalf("request %d refused", i)
		}
	}
	if l.allow(a) {
		t.Fatal("burst exceeded")
	}
	if !l.allow(netip.MustParseAddr("192.0.2.2")) {
		t.Fatal("another client refused")
	}
	now = now.Add(time.Second)
	if !l.allow(a) || l.allow(a) {
		t.Fatal("refill is not one per second")
	}
	// The addresses of one IPv6 /64 share a bucket.
	v6 := newLimiter(60, 1)
	v6.now = l.now
	if !v6.allow(netip.MustParseAddr("2001:db8::1")) || v6.allow(netip.MustParseAddr("2001:db8::2")) {
		t.Fatal("IPv6 /64 not shared")
	}
}

func TestSafeNext(t *testing.T) {
	for in, want := range map[string]string{
		"/status": "/status", "/n/x?e=1": "/n/x?e=1", "": "/", "//evil.example": "/",
		"https://evil.example": "/", "/\\evil": "/", "\\\\evil": "/", "/a\r\nb": "/", "status": "/",
	} {
		if got := safeNext(in); got != want {
			t.Errorf("safeNext(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestFullLimiterDropsOnlyTheOldestBuckets(t *testing.T) {
	l := newLimiter(1, 2)
	now := time.Now()
	l.now = func() time.Time { return now }
	addr := func(i int) netip.Addr { return netip.AddrFrom4([4]byte{10, byte(i >> 16), byte(i >> 8), byte(i)}) }
	// One more address than the table holds, each newer than the last.
	for i := 0; i <= maxBuckets; i++ {
		now = now.Add(time.Microsecond)
		l.allow(addr(i))
	}
	if n := len(l.buckets); n > maxBuckets || n < maxBuckets*9/10 {
		t.Fatalf("%d buckets after the sweep", n)
	}
	if l.buckets[addr(0)] != nil {
		t.Error("the oldest bucket was kept")
	}
	// The limits of the recent clients hold: their spent token is still spent.
	if b := l.buckets[addr(maxBuckets-1)]; b == nil || b.tokens >= l.burst {
		t.Fatal("a recent bucket was dropped")
	}
}
