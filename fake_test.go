package jmapcore

import (
	"context"
	"testing"
	"time"

	"github.com/tioan/jmap-core/internal/fakejmap"
)

// The server announces this name; the tests reach it on loopback through the
// API base.
const (
	publicHost = fakejmap.PublicHost
	testAuth   = "Basic dGVzdDp0ZXN0" // test:test
)

func newFake(t *testing.T) *fakejmap.Server {
	t.Helper()
	return fakejmap.New(t)
}

// clientFor is a client of the fake server, with short busy waits.
func clientFor(t *testing.T, f *fakejmap.Server, o Options) *Client {
	t.Helper()
	if o.URL == "" {
		o.URL = "https://" + publicHost
	}
	if o.APIBase == "" {
		o.APIBase = f.URL
	}
	if o.Auth == "" {
		o.Auth = testAuth
	}
	if o.BusyWaits == nil {
		o.BusyWaits = []time.Duration{time.Millisecond, time.Millisecond, time.Millisecond, time.Millisecond}
	}
	c, err := New(context.Background(), o)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return c
}
