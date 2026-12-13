package jmapcore

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// AccountConfig is one account in a config file. Exactly one of Credential,
// PasswordFile and PasswordEnv names where the password is.
type AccountConfig struct {
	// User is the login name, normally the address.
	User string `json:"user"`
	// Credential is the name of a systemd credential: a file of that name in
	// $CREDENTIALS_DIRECTORY (LoadCredential= in the unit).
	Credential string `json:"credential,omitempty"`
	// PasswordFile is a file holding the password, for a run outside systemd.
	PasswordFile string `json:"passwordFile,omitempty"`
	// PasswordEnv is the name of an environment variable holding the
	// password, for a run outside systemd.
	PasswordEnv string `json:"passwordEnv,omitempty"`
}

// Config is the part of a tool's JSON config that every tool built on this
// package shares. A tool embeds it in its own config struct and decodes the
// file once.
type Config struct {
	// URL is the server (see Options.URL).
	URL string `json:"url"`
	// APIBase is Options.APIBase.
	APIBase  string          `json:"apiBase,omitempty"`
	Accounts []AccountConfig `json:"accounts"`
}

// Account is an account with its resolved login.
type Account struct {
	User string
	Auth string
}

// LoadConfig decodes the JSON file at path into into (a pointer to a Config
// or to a struct that embeds one). Unknown fields are an error, so that a
// misspelt option does not pass.
func LoadConfig(path string, into any) error {
	fh, err := os.Open(path)
	if err != nil {
		return err
	}
	defer fh.Close()
	dec := json.NewDecoder(fh)
	dec.DisallowUnknownFields()
	if err := dec.Decode(into); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}

// ResolveAccounts reads the password of each account. credentialsDir is the
// directory of systemd credentials; empty means $CREDENTIALS_DIRECTORY. No
// password is ever part of an error message.
func ResolveAccounts(cfg []AccountConfig, credentialsDir string) ([]Account, error) {
	if credentialsDir == "" {
		credentialsDir = os.Getenv("CREDENTIALS_DIRECTORY")
	}
	out := make([]Account, 0, len(cfg))
	for _, a := range cfg {
		if a.User == "" {
			return nil, errors.New("an account has no user")
		}
		sources := 0
		for _, s := range []string{a.Credential, a.PasswordFile, a.PasswordEnv} {
			if s != "" {
				sources++
			}
		}
		if sources != 1 {
			return nil, fmt.Errorf("account %s: give exactly one of credential, passwordFile and passwordEnv", a.User)
		}
		var password string
		switch {
		case a.Credential != "":
			if credentialsDir == "" {
				return nil, fmt.Errorf("account %s: credential %q needs systemd credentials (CREDENTIALS_DIRECTORY)", a.User, a.Credential)
			}
			if a.Credential != filepath.Base(a.Credential) {
				return nil, fmt.Errorf("account %s: credential name %q must not contain a path", a.User, a.Credential)
			}
			p, err := readPassword(filepath.Join(credentialsDir, a.Credential))
			if err != nil {
				return nil, fmt.Errorf("account %s: %w", a.User, err)
			}
			password = p
		case a.PasswordFile != "":
			p, err := readPassword(a.PasswordFile)
			if err != nil {
				return nil, fmt.Errorf("account %s: %w", a.User, err)
			}
			password = p
		default:
			p, ok := os.LookupEnv(a.PasswordEnv)
			if !ok || strings.TrimSpace(p) == "" {
				return nil, fmt.Errorf("account %s: environment variable %s is not set", a.User, a.PasswordEnv)
			}
			password = strings.TrimSpace(p)
		}
		out = append(out, Account{User: a.User, Auth: BasicAuth(a.User, password)})
	}
	return out, nil
}

// AccountFromEnv is one account from two environment variables, for a
// tool run by hand.
func AccountFromEnv(userVar, passwordVar string) (Account, error) {
	user, password := os.Getenv(userVar), strings.TrimSpace(os.Getenv(passwordVar))
	if user == "" || password == "" {
		return Account{}, fmt.Errorf("set %s and %s", userVar, passwordVar)
	}
	return Account{User: user, Auth: BasicAuth(user, password)}, nil
}

func readPassword(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		// The error names the file, not its content.
		return "", fmt.Errorf("cannot read %s: %w", path, errors.Unwrap(err))
	}
	p := strings.TrimSpace(string(data))
	if p == "" {
		return "", fmt.Errorf("%s is empty", path)
	}
	return p, nil
}
