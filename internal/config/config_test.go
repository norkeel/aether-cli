package config

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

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
