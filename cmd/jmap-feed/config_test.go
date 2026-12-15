package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeConfig(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

const goodConfig = `{
  "url": "https://mail.example.org",
  "publicUrl": "https://feeds.example.org/",
  "accounts": [{"user": "a@example.org", "passwordEnv": "P", "subject": "s1"}],
  "oidc": {"issuer": "https://id.example.org", "clientId": "c", "clientSecretEnv": "S", "userGroups": ["feeds"]},
  "trustedProxies": ["127.0.0.1", "::1", "10.0.0.0/8"]
}`

func TestConfigDefaults(t *testing.T) {
	c, err := loadConfig(writeConfig(t, goodConfig))
	if err != nil {
		t.Fatal(err)
	}
	if c.Folder != "Newsletters" || c.MaxEntries != 50 || c.Listen != "127.0.0.1:8080" || c.MetricsListen != "127.0.0.1:9180" || c.PublicURL != "https://feeds.example.org" || len(c.proxies) != 3 {
		t.Errorf("%+v", c)
	}
	if c.OIDC.GroupsClaim != "groups" || strings.Join(c.OIDC.Scopes, " ") != "profile email groups" {
		t.Errorf("%+v", c.OIDC)
	}
}

func TestConfigErrors(t *testing.T) {
	for _, c := range []struct{ change, want string }{
		{`"publicUrl": "http://feeds.example.org"`, "https"},
		{`"publicUrl": "https://feeds.example.org/sub"`, "scheme and host"},
		{`"trustedProxies": ["nope"]`, "no address"},
		{`"interval": "5s"`, "at least"},
		{`"accounts": [{"user": "a@example.org", "passwordEnv": "P"}]`, "subject"},
		{`"accounts": [{"user": "a@example.org", "passwordEnv": "P", "subject": "s"}, {"user": "b@example.org", "passwordEnv": "P", "subject": "s"}]`, "two accounts"},
		{`"trustedHeader": {"proxies": ["127.0.0.1"]}`, "exactly one"},
		{`"bogus": 1`, "unknown field"},
	} {
		// A changed key comes twice; the later one wins in encoding/json.
		// Accounts are replaced, since a second list would be merged into
		// the elements of the first.
		body := strings.TrimSuffix(goodConfig, "}") + ", " + c.change + "}"
		if strings.HasPrefix(c.change, `"accounts"`) {
			body = strings.Replace(goodConfig, `"accounts": [{"user": "a@example.org", "passwordEnv": "P", "subject": "s1"}]`, c.change, 1)
		}
		_, err := loadConfig(writeConfig(t, body))
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: got %v, want %q", c.change, err, c.want)
		}
	}
}

func TestLocalhostMayUseHTTP(t *testing.T) {
	body := strings.Replace(goodConfig, "https://feeds.example.org/", "http://localhost:8080", 1)
	if _, err := loadConfig(writeConfig(t, body)); err != nil {
		t.Fatal(err)
	}
}

func TestPublicURLIsNormalised(t *testing.T) {
	for in, want := range map[string]string{
		"https://Feeds.Example.ORG:443/": "https://feeds.example.org",
		"https://feeds.example.org:8443": "https://feeds.example.org:8443",
		"http://LOCALHOST:80":            "http://localhost",
	} {
		body := strings.Replace(goodConfig, "https://feeds.example.org/", in, 1)
		c, err := loadConfig(writeConfig(t, body))
		if err != nil {
			t.Fatalf("%s: %v", in, err)
		}
		if c.PublicURL != want {
			t.Errorf("%s: got %q, want %q", in, c.PublicURL, want)
		}
	}
}

func TestDirectories(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", "/x/config")
	t.Setenv("XDG_STATE_HOME", "/x/state")
	t.Setenv("STATE_DIRECTORY", "")
	if p, _ := defaultConfigPath(); p != "/x/config/jmap-feed/config.json" {
		t.Errorf("config path %s", p)
	}
	c := &config{}
	if d, _ := c.stateDir(); d != "/x/state/jmap-feed" {
		t.Errorf("state dir %s", d)
	}
	t.Setenv("STATE_DIRECTORY", "/var/lib/jmap-feed:/other")
	if d, _ := c.stateDir(); d != "/var/lib/jmap-feed" {
		t.Errorf("state dir %s", d)
	}
	t.Setenv("XDG_CONFIG_HOME", "relative")
	t.Setenv("HOME", "/home/u")
	if p, _ := defaultConfigPath(); p != "/home/u/.config/jmap-feed/config.json" {
		t.Errorf("relative XDG_CONFIG_HOME not ignored: %s", p)
	}
}
