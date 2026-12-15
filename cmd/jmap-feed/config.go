package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	jmapcore "github.com/tioan/jmap-core"
)

// config is the JSON file. Unknown fields are an error.
type config struct {
	// URL and APIBase are the mail server (see jmapcore.Options).
	URL     string `json:"url"`
	APIBase string `json:"apiBase,omitempty"`
	// Accounts are the mail accounts, each with the login that may use it.
	Accounts []accountConfig `json:"accounts"`

	// Folder is where the newsletters arrive (a path), default
	// "Newsletters"; its subfolders count too.
	Folder string `json:"folder"`
	// Fold is how folder names are compared: "exact" (default) or
	// "stalwart".
	Fold string `json:"fold"`
	// Interval between two reads of the mail, default 5m.
	Interval duration `json:"interval"`
	// MaxEntries is the number of the newest mails per feed, default 50.
	MaxEntries int `json:"maxEntries"`
	// StripImages removes all images from the feeds, not only tracking
	// pixels.
	StripImages bool `json:"stripImages"`

	// PublicURL is the address users and feed readers reach the web
	// interface at, for example https://feeds.example.org.
	PublicURL string `json:"publicUrl"`
	// Listen is the web interface's address, default 127.0.0.1:8080.
	Listen string `json:"listen"`
	// MetricsListen is the metrics address, default 127.0.0.1:9180;
	// "off" switches it off.
	MetricsListen string `json:"metricsListen"`
	// MetricsPrefix is the prefix of the metric names, default "jmap_feed_".
	MetricsPrefix string `json:"metricsPrefix"`
	// HashAccountLabels and LabelSalt: see jmapcore.AccountLabel.
	HashAccountLabels bool   `json:"hashAccountLabels"`
	LabelSalt         string `json:"labelSalt"`
	// TrustedProxies are the addresses (CIDR or single) whose
	// X-Forwarded-For is believed.
	TrustedProxies []string `json:"trustedProxies"`
	// StateDir holds the newsletters; default $STATE_DIRECTORY, else
	// $XDG_STATE_HOME/jmap-feed.
	StateDir string `json:"stateDir"`
	// SessionIdle and SessionMax end a web session after so long without a
	// request and after so long in all; defaults 8h and 7 days.
	SessionIdle duration `json:"sessionIdle"`
	SessionMax  duration `json:"sessionMax"`

	// Exactly one of OIDC and TrustedHeader says who logs in.
	OIDC          *oidcConfig          `json:"oidc"`
	TrustedHeader *trustedHeaderConfig `json:"trustedHeader"`

	// Filled in by validate.
	proxies []netip.Prefix
	public  *url.URL
}

// accountConfig is a jmap-core account plus who may use it.
type accountConfig struct {
	jmapcore.AccountConfig
	// Subject is the OIDC "sub" of the login that owns the account.
	Subject string `json:"subject"`
	// RemoteUser is the user name the trusted proxy sends for it.
	RemoteUser string `json:"remoteUser"`
}

type oidcConfig struct {
	Issuer   string `json:"issuer"`
	ClientID string `json:"clientId"`
	// Exactly one of the three holds the client secret.
	ClientSecretCredential string `json:"clientSecretCredential"`
	ClientSecretFile       string `json:"clientSecretFile"`
	ClientSecretEnv        string `json:"clientSecretEnv"`
	// Scopes besides openid; default profile, email, groups.
	Scopes []string `json:"scopes"`
	// GroupsClaim is the claim with the groups, default "groups". When the
	// ID token has none and groups are configured, userinfo is asked.
	GroupsClaim string `json:"groupsClaim"`
	// UserGroups may log in (empty: every user of the issuer);
	// AdminGroups also see the status of all accounts.
	UserGroups  []string `json:"userGroups"`
	AdminGroups []string `json:"adminGroups"`

	clientSecret string
}

type trustedHeaderConfig struct {
	// Proxies are the only addresses whose header is believed (required).
	Proxies []string `json:"proxies"`
	// UserHeader names the user, default Remote-User.
	UserHeader string `json:"userHeader"`
	// GroupsHeader lists the groups, comma separated, default
	// Remote-Groups.
	GroupsHeader string   `json:"groupsHeader"`
	UserGroups   []string `json:"userGroups"`
	AdminGroups  []string `json:"adminGroups"`

	proxies []netip.Prefix
}

// duration is a time.Duration written as "5m" in JSON.
type duration time.Duration

func (d *duration) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return errors.New(`a duration is a string such as "5m"`)
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return err
	}
	*d = duration(v)
	return nil
}

func loadConfig(path string) (*config, error) {
	var c config
	if err := jmapcore.LoadConfig(path, &c); err != nil {
		return nil, err
	}
	if err := c.validate(); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &c, nil
}

func (c *config) validate() error {
	if c.URL == "" {
		return errors.New("url is required")
	}
	if c.Folder == "" {
		c.Folder = "Newsletters"
	}
	if c.Fold == "" {
		c.Fold = "exact"
	}
	if c.Fold != "exact" && c.Fold != "stalwart" {
		return errors.New(`fold is "exact" or "stalwart"`)
	}
	if c.Interval == 0 {
		c.Interval = duration(5 * time.Minute)
	}
	if time.Duration(c.Interval) < 30*time.Second {
		return errors.New("interval must be at least 30s")
	}
	if c.MaxEntries == 0 {
		c.MaxEntries = 50
	}
	if c.MaxEntries < 1 || c.MaxEntries > 500 {
		return errors.New("maxEntries is between 1 and 500")
	}
	if c.Listen == "" {
		c.Listen = "127.0.0.1:8080"
	}
	if c.MetricsListen == "" {
		c.MetricsListen = "127.0.0.1:9180"
	}
	if c.MetricsPrefix == "" {
		c.MetricsPrefix = "jmap_feed_"
	}
	if c.SessionIdle == 0 {
		c.SessionIdle = duration(8 * time.Hour)
	}
	if c.SessionMax == 0 {
		c.SessionMax = duration(7 * 24 * time.Hour)
	}
	if c.SessionIdle > c.SessionMax {
		return errors.New("sessionIdle is longer than sessionMax")
	}

	u, err := url.Parse(c.PublicURL)
	if err != nil || u.Host == "" || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return errors.New("publicUrl must be a scheme and host, such as https://feeds.example.org")
	}
	u.Host = strings.ToLower(u.Host)
	if u.Scheme != "https" && !(u.Scheme == "http" && isLoopbackHost(u.Hostname())) {
		return errors.New("publicUrl must be https (http only for localhost)")
	}
	// The form a browser sends as Origin: host in lower case, no default
	// port. Otherwise every form would fail the origin check.
	u.Path = ""
	if p := u.Port(); (u.Scheme == "https" && p == "443") || (u.Scheme == "http" && p == "80") {
		u.Host = strings.TrimSuffix(u.Host, ":"+p)
	}
	c.public = u
	c.PublicURL = u.String()

	if c.proxies, err = parsePrefixes(c.TrustedProxies); err != nil {
		return fmt.Errorf("trustedProxies: %w", err)
	}

	if (c.OIDC == nil) == (c.TrustedHeader == nil) {
		return errors.New("set exactly one of oidc and trustedHeader")
	}
	if o := c.OIDC; o != nil {
		if o.Issuer == "" || o.ClientID == "" {
			return errors.New("oidc: issuer and clientId are required")
		}
		if o.Scopes == nil {
			o.Scopes = []string{"profile", "email", "groups"}
		}
		if o.GroupsClaim == "" {
			o.GroupsClaim = "groups"
		}
	}
	if h := c.TrustedHeader; h != nil {
		if len(h.Proxies) == 0 {
			return errors.New("trustedHeader: proxies is required")
		}
		if h.proxies, err = parsePrefixes(h.Proxies); err != nil {
			return fmt.Errorf("trustedHeader.proxies: %w", err)
		}
		if h.UserHeader == "" {
			h.UserHeader = "Remote-User"
		}
		if h.GroupsHeader == "" {
			h.GroupsHeader = "Remote-Groups"
		}
	}

	if len(c.Accounts) == 0 {
		return errors.New("no accounts")
	}
	subjects, remote, users := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, a := range c.Accounts {
		if users[a.User] {
			return fmt.Errorf("account %s is listed twice", a.User)
		}
		users[a.User] = true
		if c.OIDC != nil && a.Subject == "" {
			return fmt.Errorf("account %s: subject (the OIDC sub of its owner) is required", a.User)
		}
		if c.TrustedHeader != nil && a.RemoteUser == "" {
			return fmt.Errorf("account %s: remoteUser is required with trustedHeader", a.User)
		}
		if a.Subject != "" && subjects[a.Subject] {
			return fmt.Errorf("subject %s owns two accounts", a.Subject)
		}
		if a.RemoteUser != "" && remote[a.RemoteUser] {
			return fmt.Errorf("remoteUser %s owns two accounts", a.RemoteUser)
		}
		subjects[a.Subject], remote[a.RemoteUser] = true, true
	}
	return nil
}

// resolveSecret reads the OIDC client secret.
func (o *oidcConfig) resolveSecret() error {
	n := 0
	for _, s := range []string{o.ClientSecretCredential, o.ClientSecretFile, o.ClientSecretEnv} {
		if s != "" {
			n++
		}
	}
	if n != 1 {
		return errors.New("oidc: give exactly one of clientSecretCredential, clientSecretFile and clientSecretEnv")
	}
	var path string
	switch {
	case o.ClientSecretCredential != "":
		dir := os.Getenv("CREDENTIALS_DIRECTORY")
		if dir == "" || o.ClientSecretCredential != filepath.Base(o.ClientSecretCredential) {
			return errors.New("oidc: clientSecretCredential needs systemd credentials and a plain name")
		}
		path = filepath.Join(dir, o.ClientSecretCredential)
	case o.ClientSecretFile != "":
		path = o.ClientSecretFile
	default:
		o.clientSecret = strings.TrimSpace(os.Getenv(o.ClientSecretEnv))
		if o.clientSecret == "" {
			return fmt.Errorf("oidc: environment variable %s is not set", o.ClientSecretEnv)
		}
		return nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("oidc: cannot read the client secret from %s", path)
	}
	o.clientSecret = strings.TrimSpace(string(data))
	if o.clientSecret == "" {
		return fmt.Errorf("oidc: %s is empty", path)
	}
	return nil
}

func parsePrefixes(list []string) ([]netip.Prefix, error) {
	var out []netip.Prefix
	for _, s := range list {
		if p, err := netip.ParsePrefix(s); err == nil {
			out = append(out, p.Masked())
			continue
		}
		a, err := netip.ParseAddr(s)
		if err != nil {
			return nil, fmt.Errorf("%q is no address or CIDR", s)
		}
		out = append(out, netip.PrefixFrom(a.Unmap(), a.Unmap().BitLen()))
	}
	return out, nil
}

func isLoopbackHost(h string) bool {
	if h == "localhost" {
		return true
	}
	a, err := netip.ParseAddr(h)
	return err == nil && a.IsLoopback()
}

// stateDir is where the newsletters are kept: the config's, systemd's
// StateDirectory, or $XDG_STATE_HOME/jmap-feed.
func (c *config) stateDir() (string, error) {
	if c.StateDir != "" {
		return c.StateDir, nil
	}
	if d := os.Getenv("STATE_DIRECTORY"); d != "" {
		first, _, _ := strings.Cut(d, ":")
		return first, nil
	}
	return xdgDir("XDG_STATE_HOME", ".local/state")
}

// defaultConfigPath is $XDG_CONFIG_HOME/jmap-feed/config.json.
func defaultConfigPath() (string, error) {
	d, err := xdgDir("XDG_CONFIG_HOME", ".config")
	if err != nil {
		return "", err
	}
	return filepath.Join(d, "config.json"), nil
}

func xdgDir(env, fallback string) (string, error) {
	base := os.Getenv(env)
	if !filepath.IsAbs(base) {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("no $%s and no home directory", env)
		}
		base = filepath.Join(home, fallback)
	}
	return filepath.Join(base, "jmap-feed"), nil
}
