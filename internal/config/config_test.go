package config

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func noEnv(string) string { return "" }

func TestResolveOrder(t *testing.T) {
	env := map[string]string{}
	getenv := func(k string) string { return env[k] }
	f := File{Endpoint: "https://file", Token: "file-token", OrganizationID: "file-org"}

	s := Resolve("", "", getenv, File{})
	if s.Endpoint != DefaultEndpoint || s.Token != "" {
		t.Errorf("defaults: %+v", s)
	}
	s = Resolve("", "", getenv, f)
	if s.Endpoint != "https://file" || s.Token != "file-token" || s.OrganizationID != "file-org" {
		t.Errorf("file: %+v", s)
	}
	env[EnvEndpoint], env[EnvToken], env[EnvOrg] = "https://env", "env-token", "env-org"
	s = Resolve("", "", getenv, f)
	if s.Endpoint != "https://env" || s.Token != "env-token" || s.OrganizationID != "env-org" {
		t.Errorf("env: %+v", s)
	}
	s = Resolve("https://flag", "flag-org", getenv, f)
	if s.Endpoint != "https://flag" || s.OrganizationID != "flag-org" {
		t.Errorf("flags: %+v", s)
	}
}

func TestSaveLoadRoundTripAndMode(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "config.json")
	want := File{Endpoint: "https://x", Token: "t", OrganizationID: "o"}
	if err := Save(path, want); err != nil {
		t.Fatal(err)
	}
	got, err := Load(path)
	if err != nil || got != want {
		t.Fatalf("Load = %+v, %v", got, err)
	}
	if runtime.GOOS == "windows" {
		return
	}
	if st, _ := os.Stat(path); st.Mode().Perm() != 0o600 {
		t.Errorf("mode %04o", st.Mode().Perm())
	}
	if st, _ := os.Stat(filepath.Dir(path)); st.Mode().Perm() != 0o700 {
		t.Errorf("dir mode %04o", st.Mode().Perm())
	}
}

func TestLoadRefusesReadableByOthers(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no Unix permission bits")
	}
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(`{"token":"t"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path); err == nil || !strings.Contains(err.Error(), "chmod 600") {
		t.Fatalf("err = %v", err)
	}
}

func TestLoadMissingIsEmpty(t *testing.T) {
	f, err := Load(filepath.Join(t.TempDir(), "none.json"))
	if err != nil || f != (File{}) {
		t.Fatalf("%+v, %v", f, err)
	}
}

func TestSavedTokenOnlyForItsEndpoint(t *testing.T) {
	getenv := func(string) string { return "" }
	f := File{Endpoint: "https://api.example/", Token: "t", OrganizationID: "o"}
	if s := Resolve("https://api.example", "", getenv, f); s.Token != "t" || s.OrganizationID != "o" {
		t.Errorf("same endpoint: %+v", s)
	}
	s := Resolve("https://dev.example", "", getenv, f)
	if s.Token != "" || s.OrganizationID != "" || s.SavedEndpoint != "https://api.example/" {
		t.Errorf("other endpoint: %+v", s)
	}
	// A file without an endpoint was saved for the default one.
	if s := Resolve("", "", getenv, File{Token: "t"}); s.Token != "t" {
		t.Errorf("default endpoint: %+v", s)
	}
}

func TestPathFromEnvAndDefault(t *testing.T) {
	env := map[string]string{EnvConfig: "/custom/norkeel.json"}
	if p, err := Path(func(k string) string { return env[k] }); err != nil || p != "/custom/norkeel.json" {
		t.Fatalf("env: %q, %v", p, err)
	}
	dir := t.TempDir()
	// os.UserConfigDir reads XDG_CONFIG_HOME on Linux, HOME on macOS and
	// AppData on Windows.
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("HOME", dir)
	t.Setenv("AppData", dir)
	want, err := os.UserConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	p, err := Path(noEnv)
	if err != nil || p != filepath.Join(want, "norkeel", "config.json") {
		t.Fatalf("default: %q, %v", p, err)
	}
}

func TestPathWithoutConfigDir(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" && runtime.GOOS != "windows" {
		t.Skip("os.UserConfigDir differs here")
	}
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("HOME", "")
	t.Setenv("AppData", "")
	if _, err := Path(noEnv); err == nil || !strings.Contains(err.Error(), "user config directory") {
		t.Fatalf("err = %v", err)
	}
}

func TestLoadErrors(t *testing.T) {
	dir := t.TempDir()
	bad := filepath.Join(dir, "bad.json")
	if err := os.WriteFile(bad, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(bad); err == nil || !strings.Contains(err.Error(), "is not valid JSON") {
		t.Errorf("bad JSON: %v", err)
	}
	if runtime.GOOS == "windows" {
		return // Windows reports both cases below as "not found" or allows them.
	}
	// A path under a regular file cannot be stat'ed, and is not "missing".
	if _, err := Load(filepath.Join(bad, "config.json")); err == nil {
		t.Error("path under a file loaded as empty")
	}
	// A directory in the file's place is not readable as one.
	sub := filepath.Join(dir, "sub")
	if err := os.Mkdir(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(sub); err == nil {
		t.Error("a directory loaded as a settings file")
	}
}

func TestSaveErrors(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	// The parent "directory" is a regular file.
	if err := Save(filepath.Join(file, "config.json"), File{Token: "t"}); err == nil {
		t.Error("Save under a file succeeded")
	}
	if err := WritePrivate(filepath.Join(t.TempDir(), "missing", "kc.yaml"), []byte("x")); err == nil {
		t.Error("WritePrivate into a missing directory succeeded")
	}
}

func TestWritePrivateReplacesAndLeavesNoTempFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "kc.yaml")
	if err := os.WriteFile(path, []byte("old contents"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := WritePrivate(path, []byte("new")); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(path); string(b) != "new" {
		t.Errorf("contents = %q", b)
	}
	if runtime.GOOS != "windows" {
		if st, _ := os.Stat(path); st.Mode().Perm() != 0o600 {
			t.Errorf("mode %04o, want 0600", st.Mode().Perm())
		}
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Errorf("directory holds %d entries, want only the file", len(entries))
	}
	// Renaming over a directory fails, and the temporary file is removed.
	sub := filepath.Join(dir, "sub")
	if err := os.Mkdir(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := WritePrivate(sub, []byte("x")); err == nil {
		t.Error("WritePrivate replaced a directory")
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 2 {
		t.Errorf("a temporary file was left behind: %v", entries)
	}
}

func TestResolveDetails(t *testing.T) {
	// Without a saved token there is nothing to warn about on another endpoint.
	if s := Resolve("https://dev.example", "", noEnv, File{Endpoint: "https://api.example", OrganizationID: "o"}); s.SavedEndpoint != "" || s.OrganizationID != "" {
		t.Errorf("no saved token: %+v", s)
	}
	// The environment token is used on any endpoint, and says so.
	env := func(k string) string { return map[string]string{EnvToken: "env"}[k] }
	s := Resolve("https://dev.example", "", env, File{Token: "saved"})
	if s.Token != "env" || !strings.Contains(s.TokenSource, EnvToken) || s.SavedEndpoint != DefaultEndpoint {
		t.Errorf("env token: %+v", s)
	}
	if s := Resolve("", "", noEnv, File{Token: "saved"}); s.TokenSource != "the settings file" {
		t.Errorf("file token source: %+v", s)
	}
}

func TestSameEndpoint(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{
		{"https://api.example", "https://api.example/", true},
		{"https://api.example//", "https://api.example", true},
		{"https://api.example", "https://dev.api.example", false},
		{"https://api.example", "http://api.example", false},
	} {
		if got := SameEndpoint(c.a, c.b); got != c.want {
			t.Errorf("SameEndpoint(%q, %q) = %v", c.a, c.b, got)
		}
	}
}
