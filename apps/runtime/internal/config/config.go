// Package config resolves a node's data directory and settings.
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"runtime"
)

// DefaultListen is loopback-only on purpose: the API has no authentication until
// pairing lands, so it must not be reachable from the network.
const DefaultListen = "127.0.0.1:7340"

// Config is a node's settings. It's stored as config.json in the data directory;
// command-line flags override it.
type Config struct {
	// DataDir holds the node key, knowledge base and config. Not stored in the file.
	DataDir string `json:"-"`
	// Name is a human-friendly node name. Defaults to the hostname.
	Name string `json:"name,omitempty"`
	// Listen is the API address.
	Listen string `json:"listen,omitempty"`
}

// KeyPath is where the node's identity is stored.
func (c *Config) KeyPath() string { return filepath.Join(c.DataDir, "node.key") }

// KBPath is the knowledge base database.
func (c *Config) KBPath() string { return filepath.Join(c.DataDir, "kb.db") }

// DefaultDataDir returns the per-user data directory: %LOCALAPPDATA%\teletype on
// Windows, ~/Library/Application Support/teletype on macOS, and
// $XDG_DATA_HOME/teletype (default ~/.local/share/teletype) elsewhere.
// TELETYPE_DATA_DIR overrides all of them.
func DefaultDataDir() (string, error) {
	if d := os.Getenv("TELETYPE_DATA_DIR"); d != "" {
		return d, nil
	}
	switch runtime.GOOS {
	case "windows":
		if d := os.Getenv("LOCALAPPDATA"); d != "" {
			return filepath.Join(d, "teletype"), nil
		}
	case "darwin":
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		return filepath.Join(home, "Library", "Application Support", "teletype"), nil
	}
	if d := os.Getenv("XDG_DATA_HOME"); d != "" {
		return filepath.Join(d, "teletype"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".local", "share", "teletype"), nil
}

// Load reads config.json from dataDir (if present) and fills in defaults.
func Load(dataDir string) (*Config, error) {
	c := &Config{DataDir: dataDir}
	data, err := os.ReadFile(filepath.Join(dataDir, "config.json"))
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return nil, err
	default:
		if err := json.Unmarshal(data, c); err != nil {
			return nil, fmt.Errorf("config.json: %w", err)
		}
	}
	if c.Name == "" {
		c.Name, _ = os.Hostname()
	}
	if c.Listen == "" {
		c.Listen = DefaultListen
	}
	return c, nil
}

// CheckListen refuses non-loopback addresses. Remote access arrives with pairing and
// end-to-end encrypted routes; until then, exposing the unauthenticated API would let
// anyone on the network write to the knowledge base.
func CheckListen(addr string) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("listen address %q: %w", addr, err)
	}
	if host == "localhost" {
		return nil
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("listen address %q is not loopback; remote access requires pairing, which isn't implemented yet", addr)
	}
	return nil
}
