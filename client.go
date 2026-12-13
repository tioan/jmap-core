package jmapcore

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"syscall"
	"time"
)

// Capability URNs.
const (
	CapCore  = "urn:ietf:params:jmap:core"
	CapMail  = "urn:ietf:params:jmap:mail"
	CapSieve = "urn:ietf:params:jmap:sieve"
)

// DefaultBusyWaits are the pauses before each retry of a request the server
// refused as busy.
var DefaultBusyWaits = []time.Duration{
	500 * time.Millisecond,
	1 * time.Second,
	2 * time.Second,
	4 * time.Second,
	8 * time.Second,
	15 * time.Second,
	30 * time.Second,
	60 * time.Second,
}

const (
	defaultTimeout      = 120 * time.Second
	defaultMaxRedirects = 5
	maxPage             = 256
	maxBatch            = 100
)

// Options configure a Client.
type Options struct {
	// URL is the server: either its base ("https://mail.example.org", the
	// session is then fetched from /.well-known/jmap) or the session resource
	// itself (a URL with a path).
	URL string
	// APIBase, when set, replaces scheme and host of every URL the client
	// requests: the session URL, redirects, the announced apiUrl and
	// downloadUrl. For a tool on the mail host that talks to the server on
	// loopback while the server announces its public name.
	APIBase string
	// Auth is the value of the Authorization header, for example from
	// BasicAuth.
	Auth string
	// HTTPClient is used for requests when set; its CheckRedirect is replaced
	// on a copy, the client is not modified. Default: a new client with one
	// kept-alive transport.
	HTTPClient *http.Client
	// Timeout of one HTTP request. Default 120 seconds.
	Timeout time.Duration
	// BusyWaits are the pauses before each retry of a request refused as
	// busy. nil: DefaultBusyWaits. A non-nil empty slice: no retry.
	BusyWaits []time.Duration
	// MaxRedirects bounds the redirects of one request. Default 5.
	MaxRedirects int
}

// BasicAuth is the Authorization header value for HTTP basic authentication.
func BasicAuth(user, password string) string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+password))
}

// Session is the part of the JMAP session resource the client uses.
type Session struct {
	PrimaryAccounts map[string]string          `json:"primaryAccounts"`
	APIURL          string                     `json:"apiUrl"`
	DownloadURL     string                     `json:"downloadUrl"`
	Capabilities    map[string]json.RawMessage `json:"capabilities"`
}

// HTTPError is a response with status 400 or above.
type HTTPError struct {
	Status int
	URL    string
	// Type, Title, Detail and Limit are the fields of an RFC 7807 problem
	// document in the body, when there was one: server text, never mail
	// content.
	Type, Title, Detail, Limit string
}

func (e *HTTPError) Error() string {
	var parts []string
	for _, p := range []string{e.Type, e.Title, e.Detail, e.Limit} {
		if p != "" {
			parts = append(parts, truncate(p, 300))
		}
	}
	msg := fmt.Sprintf("HTTP %d from %s", e.Status, e.URL)
	if len(parts) > 0 {
		msg += " (" + strings.Join(parts, "; ") + ")"
	}
	return msg
}

// MethodError is a JMAP method-level error response (RFC 8620 3.6.2).
type MethodError struct {
	Method      string
	Type        string
	Description string
}

func (e *MethodError) Error() string {
	if e.Description != "" {
		return fmt.Sprintf("JMAP error in %s: %s (%s)", e.Method, e.Type, e.Description)
	}
	return fmt.Sprintf("JMAP error in %s: %s", e.Method, e.Type)
}

// Client talks to one JMAP account.
type Client struct {
	opts      Options
	http      *http.Client
	session   Session
	apiBase   *url.URL
	trusted   map[string]bool
	busyWaits []time.Duration
	page      int
	batch     int
}

// New fetches the session and returns a client for it.
func New(ctx context.Context, o Options) (*Client, error) {
	if o.URL == "" {
		return nil, errors.New("jmapcore: no server URL")
	}
	c := &Client{opts: o, trusted: map[string]bool{}}
	if o.APIBase != "" {
		b, err := url.Parse(o.APIBase)
		if err != nil || b.Scheme == "" || b.Host == "" {
			return nil, fmt.Errorf("jmapcore: API base %q is not a URL with scheme and host", o.APIBase)
		}
		c.apiBase = b
	}
	c.busyWaits = o.BusyWaits
	if c.busyWaits == nil {
		c.busyWaits = DefaultBusyWaits
	}
	timeout := o.Timeout
	if timeout == 0 {
		timeout = defaultTimeout
	}
	hc := &http.Client{Timeout: timeout}
	if o.HTTPClient != nil {
		copied := *o.HTTPClient
		hc = &copied
		if hc.Timeout == 0 {
			hc.Timeout = timeout
		}
	}
	// Redirects are followed by hand: every hop is rebased and checked.
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	c.http = hc

	sessionURL, err := url.Parse(strings.TrimRight(o.URL, "/"))
	if err != nil || sessionURL.Host == "" {
		return nil, fmt.Errorf("jmapcore: %q is not a server URL", o.URL)
	}
	if sessionURL.Path == "" {
		sessionURL.Path = "/.well-known/jmap"
	}
	start := c.rebase(sessionURL.String())
	if u, err := url.Parse(start); err == nil {
		c.trusted[u.Host] = true
	}
	data, err := c.fetch(ctx, http.MethodGet, start, nil, "application/json", true)
	if err != nil {
		return nil, err
	}
	var s Session
	if err := json.Unmarshal(data, &s); err != nil || s.APIURL == "" {
		return nil, fmt.Errorf("jmapcore: no JMAP session at %s", start)
	}
	// The session came over the authenticated channel: the hosts it names
	// may get the credentials too, unless everything is rebased anyway.
	// DownloadURL stays the template as announced: rebasing would escape its
	// {braces}. Download rebases the finished URL.
	s.APIURL = c.rebase(s.APIURL)
	for _, raw := range []string{s.APIURL, c.rebase(s.DownloadURL)} {
		if u, err := url.Parse(raw); err == nil && u.Host != "" {
			c.trusted[u.Host] = true
		}
	}
	c.session = s
	c.page, c.batch = maxPage, maxBatch
	var core struct {
		MaxObjectsInGet int `json:"maxObjectsInGet"`
		MaxObjectsInSet int `json:"maxObjectsInSet"`
	}
	if raw, ok := s.Capabilities[CapCore]; ok {
		if err := json.Unmarshal(raw, &core); err != nil {
			return nil, fmt.Errorf("jmapcore: core capability at %s: %w", start, err)
		}
	}
	if core.MaxObjectsInGet > 0 && core.MaxObjectsInGet < c.page {
		c.page = core.MaxObjectsInGet
	}
	if core.MaxObjectsInSet > 0 && core.MaxObjectsInSet < c.batch {
		c.batch = core.MaxObjectsInSet
	}
	return c, nil
}

// Session is the session the client was created with. APIURL is rebased onto
// the API base; DownloadURL is the template as the server announced it.
func (c *Client) Session() Session { return c.session }

// Account is the account id for a capability, falling back to the mail
// account; empty if the session has neither.
func (c *Client) Account(capability string) string {
	if id, ok := c.session.PrimaryAccounts[capability]; ok {
		return id
	}
	return c.session.PrimaryAccounts[CapMail]
}

// PageSize is how many objects one get or query request asks for.
func (c *Client) PageSize() int { return c.page }

// BatchSize is how many objects one set request changes.
func (c *Client) BatchSize() int { return c.batch }

// rebase is raw with the scheme and host of the API base; unchanged without
// one.
func (c *Client) rebase(raw string) string {
	if c.apiBase == nil || raw == "" {
		return raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	u.Scheme, u.Host = c.apiBase.Scheme, c.apiBase.Host
	return u.String()
}

// fetch sends a request and follows redirects and busy answers. resend says
// whether a request may be sent again when the connection broke before an
// answer came: false for one that creates objects, which the server may have
// processed already.
func (c *Client) fetch(ctx context.Context, method, rawURL string, body []byte, accept string, resend bool) ([]byte, error) {
	maxRedirects := c.opts.MaxRedirects
	if maxRedirects == 0 {
		maxRedirects = defaultMaxRedirects
	}
	waited := 0
	for range maxRedirects + len(c.busyWaits) + 1 {
		u, err := url.Parse(rawURL)
		if err != nil {
			return nil, fmt.Errorf("jmapcore: bad URL %q: %w", rawURL, err)
		}
		if !c.trusted[u.Host] {
			return nil, fmt.Errorf("jmapcore: not sending credentials to %s: a redirect or the session named a host the session URL does not", u.Host)
		}
		resp, data, err := c.roundTrip(ctx, method, rawURL, body, accept, resend)
		if err != nil {
			return nil, err
		}
		switch resp.StatusCode {
		case 301, 302, 303, 307, 308:
			if loc := resp.Header.Get("Location"); loc != "" {
				next, err := u.Parse(loc)
				if err != nil {
					return nil, fmt.Errorf("jmapcore: bad redirect from %s: %w", rawURL, err)
				}
				rawURL = c.rebase(next.String())
				if resp.StatusCode == 303 {
					method, body = http.MethodGet, nil
				}
				continue
			}
		}
		if resp.StatusCode >= 400 && isBusy(data) && waited < len(c.busyWaits) {
			// The server counts the owner's other clients too: wait and
			// send the same request again.
			if err := sleep(ctx, c.busyWaits[waited]); err != nil {
				return nil, err
			}
			waited++
			continue
		}
		if resp.StatusCode >= 400 {
			return nil, problem(resp.StatusCode, rawURL, data)
		}
		return data, nil
	}
	return nil, fmt.Errorf("jmapcore: too many redirects or retries from %s", rawURL)
}

func (c *Client) roundTrip(ctx context.Context, method, rawURL string, body []byte, accept string, resend bool) (*http.Response, []byte, error) {
	var lastErr error
	// A kept-alive connection the server has closed fails on first use:
	// open it again once. Not for a request that creates objects: the
	// connection may have broken after the server processed it, and a second
	// try would make a second folder. The caller reloads and looks first.
	for attempt := range 2 {
		var rd io.Reader
		if body != nil {
			rd = bytes.NewReader(body)
		}
		req, err := http.NewRequestWithContext(ctx, method, rawURL, rd)
		if err != nil {
			return nil, nil, err
		}
		req.Header.Set("Accept", accept)
		if c.opts.Auth != "" {
			req.Header.Set("Authorization", c.opts.Auth)
		}
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := c.http.Do(req)
		if err == nil {
			data, rerr := io.ReadAll(resp.Body)
			resp.Body.Close()
			if rerr == nil {
				return resp, data, nil
			}
			err = rerr
		}
		lastErr = err
		if attempt == 0 && isStale(err) && ctx.Err() == nil {
			c.http.CloseIdleConnections()
			if resend {
				continue
			}
			return nil, nil, fmt.Errorf("jmapcore: cannot reach %s: %w (not sent again: a request that creates objects may have been processed, check before repeating it)", rawURL, lastErr)
		}
		break
	}
	return nil, nil, fmt.Errorf("jmapcore: cannot reach %s: %w", rawURL, lastErr)
}

func isStale(err error) bool {
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, net.ErrClosed)
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// isBusy reports whether an HTTP error body is the server's concurrency
// limit, which passes.
func isBusy(data []byte) bool {
	var p struct {
		Limit string `json:"limit"`
	}
	if json.Unmarshal(data, &p) != nil {
		return false
	}
	return p.Limit == "maxConcurrentRequests" || p.Limit == "maxConcurrentUpload"
}

// problem builds the error of an HTTP error response from its RFC 7807 body,
// when it has one.
func problem(status int, rawURL string, data []byte) *HTTPError {
	e := &HTTPError{Status: status, URL: rawURL}
	var p struct {
		Type   string `json:"type"`
		Title  string `json:"title"`
		Detail string `json:"detail"`
		Limit  string `json:"limit"`
	}
	if json.Unmarshal(data, &p) == nil {
		e.Type, e.Title, e.Detail, e.Limit = p.Type, p.Title, p.Detail, p.Limit
	}
	return e
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

// CallCap sends one method call and returns its result. The account is the
// primary account of the capability (the mail account if there is none), and
// the request lists the core, mail and the given capability.
//
// When the connection breaks before an answer, a call is sent once more on a
// fresh connection, except one with a "create" argument: the server may have
// created the objects already, so that call fails and the caller looks
// before it tries again (Folders.CreatePath does: it reloads the folders and
// takes the one the first try made). Updates and queries are safe to repeat.
func (c *Client) CallCap(ctx context.Context, capability, method string, args map[string]any) (json.RawMessage, error) {
	call := make(map[string]any, len(args)+1)
	for k, v := range args {
		call[k] = v
	}
	call["accountId"] = c.Account(capability)
	using := []string{CapCore, CapMail}
	if capability != CapCore && capability != CapMail {
		using = append(using, capability)
	}
	body, err := json.Marshal(map[string]any{
		"using":       using,
		"methodCalls": []any{[]any{method, call, "c"}},
	})
	if err != nil {
		return nil, fmt.Errorf("%s: %w", method, err)
	}
	data, err := c.fetch(ctx, http.MethodPost, c.session.APIURL, body, "application/json", !creates(args))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", method, err)
	}
	var resp struct {
		MethodResponses []json.RawMessage `json:"methodResponses"`
	}
	if err := json.Unmarshal(data, &resp); err != nil || len(resp.MethodResponses) == 0 {
		return nil, fmt.Errorf("%s: the response has no method response", method)
	}
	var triple []json.RawMessage
	if err := json.Unmarshal(resp.MethodResponses[0], &triple); err != nil || len(triple) < 2 {
		return nil, fmt.Errorf("%s: malformed method response", method)
	}
	var name string
	if err := json.Unmarshal(triple[0], &name); err != nil {
		return nil, fmt.Errorf("%s: malformed method response", method)
	}
	if name == "error" {
		var e struct {
			Type        string `json:"type"`
			Description string `json:"description"`
		}
		_ = json.Unmarshal(triple[1], &e)
		return nil, &MethodError{Method: method, Type: e.Type, Description: e.Description}
	}
	return triple[1], nil
}

// creates reports whether a call asks the server to create objects: it has a
// "create" argument.
func creates(args map[string]any) bool {
	return args["create"] != nil
}

// Call is CallCap with the mail capability.
func (c *Client) Call(ctx context.Context, method string, args map[string]any) (json.RawMessage, error) {
	return c.CallCap(ctx, CapMail, method, args)
}

// Invoke is CallCap with the result decoded into T.
func Invoke[T any](ctx context.Context, c *Client, capability, method string, args map[string]any) (T, error) {
	var out T
	raw, err := c.CallCap(ctx, capability, method, args)
	if err != nil {
		return out, err
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return out, fmt.Errorf("%s: %w", method, err)
	}
	return out, nil
}

// Download fetches a blob through the session's download URL.
func (c *Client) Download(ctx context.Context, capability, blobID string) ([]byte, error) {
	target := strings.NewReplacer(
		"{accountId}", url.PathEscape(c.Account(capability)),
		"{blobId}", url.PathEscape(blobID),
		"{type}", "application%2Foctet-stream",
		"{name}", "blob",
	).Replace(c.session.DownloadURL)
	return c.fetch(ctx, http.MethodGet, c.rebase(target), nil, "*/*", true)
}

// GetAll runs method (for example "Email/get") for the ids in pages of
// PageSize and returns the objects it lists, in order.
func (c *Client) GetAll(ctx context.Context, capability, method string, ids, properties []string) ([]map[string]any, error) {
	var out []map[string]any
	for i := 0; i < len(ids); i += c.page {
		r, err := Invoke[struct {
			List []map[string]any `json:"list"`
		}](ctx, c, capability, method, map[string]any{
			"ids":        ids[i:min(i+c.page, len(ids))],
			"properties": properties,
		})
		if err != nil {
			return nil, err
		}
		out = append(out, r.List...)
	}
	return out, nil
}

// Query returns the ids of the messages matching an Email/query filter,
// oldest received first, page by page.
func (c *Client) Query(ctx context.Context, filter map[string]any) ([]string, error) {
	var ids []string
	for {
		r, err := Invoke[struct {
			IDs []string `json:"ids"`
		}](ctx, c, CapMail, "Email/query", map[string]any{
			"filter":   filter,
			"sort":     []any{map[string]any{"property": "receivedAt", "isAscending": true}},
			"position": len(ids),
			"limit":    c.page,
		})
		if err != nil {
			return nil, err
		}
		if len(r.IDs) == 0 {
			return ids, nil
		}
		ids = append(ids, r.IDs...)
	}
}

// Pointer escapes a key for use as a JSON pointer segment in a patch path
// (RFC 6901).
func Pointer(key string) string {
	return strings.NewReplacer("~", "~0", "/", "~1").Replace(key)
}
