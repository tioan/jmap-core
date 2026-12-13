package jmapcore

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeFile(t *testing.T, dir, name, content string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestResolveAccountsFromEverySource(t *testing.T) {
	creds := t.TempDir()
	writeFile(t, creds, "tool-a", "secret-a\n")
	other := t.TempDir()
	pw := writeFile(t, other, "pw", "  secret-b  \n")
	t.Setenv("TOOL_TEST_PASSWORD", " secret-c ")

	got, err := ResolveAccounts([]AccountConfig{
		{User: "a@example.org", Credential: "tool-a"},
		{User: "b@example.org", PasswordFile: pw},
		{User: "c@example.org", PasswordEnv: "TOOL_TEST_PASSWORD"},
	}, creds)
	if err != nil {
		t.Fatal(err)
	}
	want := []Account{
		{User: "a@example.org", Auth: BasicAuth("a@example.org", "secret-a")},
		{User: "b@example.org", Auth: BasicAuth("b@example.org", "secret-b")},
		{User: "c@example.org", Auth: BasicAuth("c@example.org", "secret-c")},
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("account %d: got %+v", i, got[i])
		}
	}
}

func TestCredentialsDirectoryFromTheEnvironment(t *testing.T) {
	creds := t.TempDir()
	writeFile(t, creds, "tool-a", "secret-a")
	t.Setenv("CREDENTIALS_DIRECTORY", creds)
	got, err := ResolveAccounts([]AccountConfig{{User: "a@example.org", Credential: "tool-a"}}, "")
	if err != nil || got[0].Auth != BasicAuth("a@example.org", "secret-a") {
		t.Errorf("%+v %v", got, err)
	}
	t.Setenv("CREDENTIALS_DIRECTORY", "")
	if _, err := ResolveAccounts([]AccountConfig{{User: "a@example.org", Credential: "tool-a"}}, ""); err == nil ||
		!strings.Contains(err.Error(), "CREDENTIALS_DIRECTORY") {
		t.Errorf("a credential outside systemd should say why it fails, got %v", err)
	}
}

func TestResolveAccountsErrors(t *testing.T) {
	creds := t.TempDir()
	writeFile(t, creds, "empty", " \n")
	t.Setenv("TOOL_TEST_UNSET_PW", "")
	os.Unsetenv("TOOL_TEST_UNSET_PW")
	cases := map[string]AccountConfig{
		"no user":              {Credential: "x"},
		"no source":            {User: "a@example.org"},
		"two sources":          {User: "a@example.org", Credential: "x", PasswordFile: "/x"},
		"credential with path": {User: "a@example.org", Credential: "../etc/passwd"},
		"missing credential":   {User: "a@example.org", Credential: "nope"},
		"empty credential":     {User: "a@example.org", Credential: "empty"},
		"unset variable":       {User: "a@example.org", PasswordEnv: "TOOL_TEST_UNSET_PW"},
		"missing file":         {User: "a@example.org", PasswordFile: filepath.Join(creds, "nope")},
	}
	for name, a := range cases {
		if _, err := ResolveAccounts([]AccountConfig{a}, creds); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

func TestErrorsNeverContainThePassword(t *testing.T) {
	creds := t.TempDir()
	writeFile(t, creds, "tool-a", "hunter2-secret")
	_, err := ResolveAccounts([]AccountConfig{
		{User: "a@example.org", Credential: "tool-a"},
		{User: "b@example.org", Credential: "tool-a", PasswordEnv: "X"},
	}, creds)
	if err == nil || strings.Contains(err.Error(), "hunter2") {
		t.Errorf("got %v", err)
	}
}

func TestAccountFromEnv(t *testing.T) {
	t.Setenv("TOOL_TEST_USER", "a@example.org")
	t.Setenv("TOOL_TEST_PW", "secret\n")
	a, err := AccountFromEnv("TOOL_TEST_USER", "TOOL_TEST_PW")
	if err != nil || a.Auth != BasicAuth("a@example.org", "secret") {
		t.Errorf("%+v %v", a, err)
	}
	t.Setenv("TOOL_TEST_PW", "")
	if _, err := AccountFromEnv("TOOL_TEST_USER", "TOOL_TEST_PW"); err == nil {
		t.Error("no password should be an error")
	}
}

func TestLoadConfigEmbedded(t *testing.T) {
	dir := t.TempDir()
	type toolConfig struct {
		Config
		Folder string `json:"folder"`
	}
	path := writeFile(t, dir, "c.json", `{
	  "url": "https://mail.example.org",
	  "apiBase": "http://127.0.0.1:8080",
	  "folder": "Snooze",
	  "accounts": [{"user": "a@example.org", "credential": "tool-a"}]
	}`)
	var c toolConfig
	if err := LoadConfig(path, &c); err != nil {
		t.Fatal(err)
	}
	if c.URL != "https://mail.example.org" || c.APIBase != "http://127.0.0.1:8080" || c.Folder != "Snooze" ||
		len(c.Accounts) != 1 || c.Accounts[0].Credential != "tool-a" {
		t.Errorf("%+v", c)
	}

	bad := writeFile(t, dir, "bad.json", `{"url": "https://mail.example.org", "acounts": []}`)
	if err := LoadConfig(bad, &c); err == nil || !strings.Contains(err.Error(), "acounts") {
		t.Errorf("a misspelt option should be named, got %v", err)
	}
	if err := LoadConfig(filepath.Join(dir, "none.json"), &c); err == nil {
		t.Error("a missing file should be an error")
	}
}
