package settings

import (
	"os"
	"path/filepath"
	"testing"
)

func TestServerURL(t *testing.T) {
	for in, want := range map[string]string{
		"results.example.org":           "https://results.example.org",
		"Results.Example.org:8443/":     "https://results.example.org:8443",
		"https://results.example.org":   "https://results.example.org",
		"localhost:5000":                "http://localhost:5000",
		"127.0.0.1:5000":                "http://127.0.0.1:5000",
		"https://localhost":             "https://localhost",
		"http://results.example.org":    "",
		"ftp://results.example.org":     "",
		"results.example.org/path":      "",
		"user@results.example.org":      "",
		"https://results.example.org?a": "",
		"":                              "",
	} {
		got, err := ServerURL(in)
		if got != want || (err == nil) != (want != "") {
			t.Errorf("ServerURL(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
}

func TestLoadAndSave(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "config.json")
	first, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if first.SourceHost != "localhost" || first.SourcePort != 50000 || first.Server != "" || first.APIKey != "" || len(first.Instance) != 32 {
		t.Errorf("defaults = %+v", first)
	}
	first.Server, first.APIKey = "https://results.example.org", "key"
	if err := Save(path, first); err != nil {
		t.Fatal(err)
	}
	if again, err := Load(path); err != nil || again != first {
		t.Errorf("loaded %+v, %v", again, err)
	}
	if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("mode = %v, %v", fi.Mode(), err)
	}
}

func TestADamagedFileDoesNotStopTheProgram(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(`{"sourcePort":1,`), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := Load(path)
	if err != nil || s.SourcePort != DefaultSourcePort || len(s.Instance) != 32 {
		t.Fatalf("loaded %+v, %v", s, err)
	}
	if _, err := os.Stat(path + ".damaged"); err != nil {
		t.Error(err)
	}
}
