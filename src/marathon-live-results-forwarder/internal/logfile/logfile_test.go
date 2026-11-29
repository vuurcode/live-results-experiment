package logfile

import (
	"os"
	"path/filepath"
	"testing"
)

func TestTheLogStaysSmall(t *testing.T) {
	path := filepath.Join(t.TempDir(), "forwarder.log")
	f, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	f.max = 10
	for _, line := range []string{"first\n", "second\n", "third\n"} {
		if _, err := f.Write([]byte(line)); err != nil {
			t.Fatal(err)
		}
	}
	for name, want := range map[string]string{path: "third\n", path + ".old": "second\n"} {
		b, err := os.ReadFile(name)
		fi, serr := os.Stat(name)
		if err != nil || serr != nil || string(b) != want || fi.Mode().Perm() != 0o600 {
			t.Errorf("%s = %q, %v %v", name, b, err, serr)
		}
	}
}
