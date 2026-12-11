// Package config reads and writes the CLI's settings file and resolves each
// setting from, in order: a command-line flag, an environment variable, the
// settings file, then the built-in default.
//
// The file holds an API token, so it is written with mode 0600 inside a 0700
// directory, and a file that others can read is refused rather than used.
package config

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// DefaultEndpoint is the production API.
const DefaultEndpoint = "https://api.norkeel.com"

// Environment variables, the same names the Terraform provider reads.
const (
	EnvToken    = "NORKEEL_API_TOKEN"
	EnvEndpoint = "NORKEEL_ENDPOINT"
	EnvOrg      = "NORKEEL_ORGANIZATION_ID"
	EnvConfig   = "NORKEEL_CONFIG"
)

// File is the on-disk settings file.
type File struct {
	Endpoint       string `json:"endpoint,omitempty"`
	Token          string `json:"token,omitempty"`
	OrganizationID string `json:"organization_id,omitempty"`
}

// Path returns the settings file's path: $NORKEEL_CONFIG, or
// <user config dir>/norkeel/config.json.
func Path(getenv func(string) string) (string, error) {
	if p := getenv(EnvConfig); p != "" {
		return p, nil
	}
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("cannot find the user config directory: %w", err)
	}
	return filepath.Join(dir, "norkeel", "config.json"), nil
}

// Load reads the settings file. A missing file is an empty File, not an error.
func Load(path string) (File, error) {
	var f File
	st, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return f, nil
	}
	if err != nil {
		return f, err
	}
	// Windows has no Unix permission bits to check.
	if runtime.GOOS != "windows" && st.Mode().Perm()&0o077 != 0 {
		return f, fmt.Errorf("%s holds an API token but others can read it (mode %04o); run: chmod 600 %s", path, st.Mode().Perm(), path)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return f, err
	}
	if err := json.Unmarshal(b, &f); err != nil {
		return f, fmt.Errorf("%s is not valid JSON: %w", path, err)
	}
	return f, nil
}

// Save writes the settings file with mode 0600, replacing it atomically.
func Save(path string, f File) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return err
	}
	return WritePrivate(path, append(b, '\n'))
}

// WritePrivate replaces path with data, readable by the owner only (0600).
// It writes a temporary file in the same directory and renames it, so a
// reader never sees a half-written file and the data is never briefly
// world-readable under the umask.
func WritePrivate(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".norkeel-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) // no-op once renamed
	if err := tmp.Chmod(0o600); err != nil && runtime.GOOS != "windows" {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// Settings are the resolved values one command runs with.
type Settings struct {
	Endpoint       string
	Token          string
	OrganizationID string
	// TokenSource says where the token came from, for `auth status`.
	TokenSource string
	// SavedEndpoint is set when the settings file holds a token for another
	// endpoint than the one resolved, which is therefore not used.
	SavedEndpoint string
}

// Resolve picks each setting from flag, environment, file, then default.
//
// The saved token and organization belong to the endpoint they were saved
// with: when --endpoint or the environment points elsewhere they are not
// used, so a production token is never sent to another API by accident.
func Resolve(flagEndpoint, flagOrg string, getenv func(string) string, f File) Settings {
	saved := cmp.Or(f.Endpoint, DefaultEndpoint)
	s := Settings{Endpoint: cmp.Or(flagEndpoint, getenv(EnvEndpoint), saved)}
	if !SameEndpoint(s.Endpoint, saved) {
		if f.Token != "" {
			s.SavedEndpoint = saved
		}
		f.Token, f.OrganizationID = "", ""
	}
	s.OrganizationID = cmp.Or(flagOrg, getenv(EnvOrg), f.OrganizationID)
	switch {
	case getenv(EnvToken) != "":
		s.Token, s.TokenSource = getenv(EnvToken), "the "+EnvToken+" environment variable"
	case f.Token != "":
		s.Token, s.TokenSource = f.Token, "the settings file"
	}
	return s
}

// SameEndpoint reports whether two API base URLs are the same, ignoring a
// trailing slash.
func SameEndpoint(a, b string) bool {
	return strings.TrimRight(a, "/") == strings.TrimRight(b, "/")
}
