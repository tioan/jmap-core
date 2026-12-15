// jmap-feed turns newsletters into Atom feeds. It reads the mail of a
// folder over JMAP, sorts it into newsletters by sender, domain, +tag or
// subfolder, and serves one feed per newsletter, at an address with a
// secret token that a feed reader subscribes to. A small web interface,
// behind an OpenID Connect login, lists the newsletters, adds and edits
// their rules, previews their mails and exports them as OPML.
//
//	jmap-feed [--config FILE]           serve the web interface and the feeds
//	jmap-feed [--config FILE] --check   check the config and the provider, then exit
//	jmap-feed [--config FILE] --once    read every account once and print what was found
//
// The default config is $XDG_CONFIG_HOME/jmap-feed/config.json. The
// newsletters are kept in newsletters.json in the state directory
// ($STATE_DIRECTORY, else $XDG_STATE_HOME/jmap-feed). The mail is not:
// the feeds are served from memory, filled from the server at every read.
//
// Exit status: 0 stopped by a signal (or --check/--once worked), 1 a
// listener or --once failed, 2 usage or config.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sort"
	"syscall"
	"time"

	jmapcore "github.com/tioan/jmap-core"
	"github.com/tioan/jmap-core/internal/oidc"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	fl := flag.NewFlagSet("jmap-feed", flag.ContinueOnError)
	fl.SetOutput(stderr)
	configPath := fl.String("config", "", "config file (default $XDG_CONFIG_HOME/jmap-feed/config.json)")
	check := fl.Bool("check", false, "check the config and the OIDC provider, then exit")
	once := fl.Bool("once", false, "read every account once, print the result and exit")
	if err := fl.Parse(args); err != nil {
		return 2
	}
	if fl.NArg() > 0 {
		fmt.Fprintln(stderr, "jmap-feed: no arguments besides the flags")
		return 2
	}
	log := slog.New(slog.NewTextHandler(stderr, nil))
	if *configPath == "" {
		p, err := defaultConfigPath()
		if err != nil {
			fmt.Fprintln(stderr, "jmap-feed:", err)
			return 2
		}
		*configPath = p
	}
	cfg, err := loadConfig(*configPath)
	if err != nil {
		fmt.Fprintln(stderr, "jmap-feed:", err)
		return 2
	}
	accounts, err := resolve(cfg)
	if err != nil {
		fmt.Fprintln(stderr, "jmap-feed:", err)
		return 2
	}
	dir, err := cfg.stateDir()
	if err != nil {
		fmt.Fprintln(stderr, "jmap-feed:", err)
		return 2
	}
	st, err := openStore(dir)
	if err != nil {
		fmt.Fprintln(stderr, "jmap-feed:", err)
		return 2
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	c := newCache()
	sy := newSyncer(cfg, accounts, st, c, log)
	if *once {
		return readOnce(ctx, sy, accounts, st, c, stdout)
	}

	var provider *oidc.Provider
	if o := cfg.OIDC; o != nil {
		if err := o.resolveSecret(); err != nil {
			fmt.Fprintln(stderr, "jmap-feed:", err)
			return 2
		}
		provider, err = oidc.Discover(ctx, oidc.Config{
			Issuer: o.Issuer, ClientID: o.ClientID, ClientSecret: o.clientSecret,
			RedirectURL: cfg.PublicURL + "/auth/callback", Scopes: o.Scopes,
		})
		if err != nil {
			fmt.Fprintln(stderr, "jmap-feed:", err)
			return 1
		}
	}
	if *check {
		fmt.Fprintf(stdout, "config ok: %d accounts, state in %s\n", len(accounts), dir)
		if provider != nil {
			fmt.Fprintf(stdout, "provider ok: %s; register the redirect URL %s/auth/callback and the logout URL %s/logged-out\n", provider.Metadata().Issuer, cfg.PublicURL, cfg.PublicURL)
		}
		return 0
	}

	srv, err := newServer(cfg, accounts, st, c, sy, provider, log)
	if err != nil {
		fmt.Fprintln(stderr, "jmap-feed:", err)
		return 1
	}
	return serve(ctx, cfg, srv, sy, log)
}

// resolve reads the account passwords.
func resolve(cfg *config) ([]account, error) {
	var plain []jmapcore.AccountConfig
	for _, a := range cfg.Accounts {
		plain = append(plain, a.AccountConfig)
	}
	res, err := jmapcore.ResolveAccounts(plain, "")
	if err != nil {
		return nil, err
	}
	out := make([]account, len(res))
	for i, r := range res {
		out[i] = account{User: r.User, Auth: r.Auth, Subject: cfg.Accounts[i].Subject, RemoteUser: cfg.Accounts[i].RemoteUser}
	}
	return out, nil
}

func serve(ctx context.Context, cfg *config, srv *server, sy *syncer, log *slog.Logger) int {
	public := &http.Server{
		Addr:              cfg.Listen,
		Handler:           srv.handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    16 << 10,
		ErrorLog:          slog.NewLogLogger(log.Handler(), slog.LevelWarn),
	}
	servers := []*http.Server{public}
	if cfg.MetricsListen != "off" {
		servers = append(servers, &http.Server{
			Addr: cfg.MetricsListen, Handler: srv.metricsHandler(),
			ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 10 * time.Second,
		})
	}
	errs := make(chan error, len(servers))
	for _, h := range servers {
		ln, err := net.Listen("tcp", h.Addr)
		if err != nil {
			log.Error("listen", "addr", h.Addr, "err", err)
			return 1
		}
		log.Info("listening", "addr", ln.Addr().String())
		go func(h *http.Server, ln net.Listener) { errs <- h.Serve(ln) }(h, ln)
	}
	go sy.run(ctx)
	go func() {
		t := time.NewTicker(time.Minute)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				srv.sessions.expire()
			}
		}
	}()
	code := 0
	select {
	case <-ctx.Done():
	case err := <-errs:
		if !errors.Is(err, http.ErrServerClosed) {
			log.Error("server", "err", err)
			code = 1
		}
	}
	shut, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for _, h := range servers {
		_ = h.Shutdown(shut)
	}
	return code
}

// readOnce reads every account and prints a line per newsletter and the
// senders no newsletter takes. It does carry out the newsletters' actions.
func readOnce(ctx context.Context, sy *syncer, accounts []account, st *store, c *cache, out io.Writer) int {
	code := 0
	for _, a := range accounts {
		sy.syncAccount(ctx, a)
		s, _ := c.status(a.User)
		if s.LastError != "" {
			fmt.Fprintf(out, "%s: error: %s\n", a.User, s.LastError)
			code = 1
			continue
		}
		for _, n := range st.list(a.User) {
			f := s.Feeds[n.ID]
			count, entries := 0, 0
			if f != nil {
				count, entries = f.Count, len(f.Entries)
			}
			fmt.Fprintf(out, "%s: %s: %d mails, %d in the feed\n", a.User, n.Title, count, entries)
		}
		sort.Slice(s.Unmatched, func(i, j int) bool { return s.Unmatched[i].Count > s.Unmatched[j].Count })
		for _, u := range s.Unmatched {
			fmt.Fprintf(out, "%s: no newsletter for %s (%d mails)\n", a.User, u.Email, u.Count)
		}
	}
	return code
}
