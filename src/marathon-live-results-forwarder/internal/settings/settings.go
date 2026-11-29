// Package settings is what the forwarder is configured with, kept in a file of the user.
package settings

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

const (
	// DefaultSourceHost and DefaultSourcePort are where the timing stream is expected: on the computer the forwarder runs on.
	DefaultSourceHost = "localhost"
	DefaultSourcePort = 50000
)

// Settings say where the timing stream comes from and where it goes. The server and the API key have no default.
type Settings struct {
	SourceHost string `json:"sourceHost"`
	SourcePort int    `json:"sourcePort"`
	Server     string `json:"server"` // base URL of the web server, see ServerURL
	APIKey     string `json:"apiKey"`
	// Instance identifies this installation to the server, which keeps one competition per installation. Random.
	Instance string `json:"instance"`
}

// DefaultPath is where the settings are kept when no other file is given.
func DefaultPath() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "marathon-live-results-forwarder", "config.json"), nil
}

// Load reads the settings; a file that does not exist yet gives the defaults. So does a damaged one, which is kept
// next to it, so that the program still starts. A new installation gets its identity, which is stored at once.
func Load(path string) (Settings, error) {
	defaults := Settings{SourceHost: DefaultSourceHost, SourcePort: DefaultSourcePort}
	s := defaults
	b, err := os.ReadFile(path) //nolint:gosec // the user's own settings file
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return s, err
	default:
		if err := json.Unmarshal(b, &s); err != nil {
			if rerr := os.Rename(path, path+".damaged"); rerr != nil {
				return s, errors.Join(err, rerr)
			}
			fmt.Fprintf(os.Stderr, "The settings file is damaged (%v). It is kept as %s.damaged; enter the settings again.\n", err, path)
			s = defaults // not what was read of it
		}
	}
	if s.Instance == "" {
		s.Instance = Random()
		return s, Save(path, s)
	}
	return s, nil
}

// Save writes the settings, readable by the user only: they hold the API key.
func Save(path string, s Settings) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(s, "", "  ") //nolint:gosec // the file is where the key is kept
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := writeSynced(tmp, b); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// writeSynced writes a file and waits until it is on disk, so that a power cut does not leave it empty.
func writeSynced(path string, b []byte) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600) //nolint:gosec // next to the user's own settings file
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if err == nil {
		err = f.Sync()
	}
	return errors.Join(err, f.Close())
}

// Random returns 32 random hexadecimal characters.
func Random() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b) // never fails
	return hex.EncodeToString(b)
}

// ServerURL turns what the user typed as the server, a host name with an optional port or a URL without a path, into
// a base URL. The key is only sent encrypted: plain http is for this computer alone, which is also what a host name of
// this computer without a scheme means.
func ServerURL(server string) (string, error) {
	server = strings.TrimSuffix(strings.TrimSpace(server), "/")
	if server == "" {
		return "", errors.New("enter the host name of the web server")
	}
	explicit := strings.Contains(server, "://")
	if !explicit {
		server = "https://" + server
	}
	u, err := url.Parse(server)
	if err != nil || u.Hostname() == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("the web server must be a host name, such as results.example.org")
	}
	local := IsLoopback(u.Hostname())
	if !explicit && local {
		u.Scheme = "http"
	}
	if u.Scheme != "https" && (u.Scheme != "http" || !local) {
		return "", errors.New("the web server must use https")
	}
	return u.Scheme + "://" + strings.ToLower(u.Host), nil
}

// IsLoopback reports whether a host name means this computer.
func IsLoopback(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
