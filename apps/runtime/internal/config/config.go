// Package config resolves a node's data directory and settings.
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
)

// DefaultListen is loopback-only on purpose: the API has no authentication until
// pairing lands, so it must not be reachable from the network.
const DefaultListen = "127.0.0.1:7340"

// DefaultPeerListen is the node-to-node listener. It is reachable from the network on
// purpose: every connection is mutually authenticated TLS, and only members of this
// node's network (or holders of a valid invite) are served.
const DefaultPeerListen = "0.0.0.0:7341"

// Config is a node's settings. It's stored as config.json in the data directory;
// command-line flags override it.
type Config struct {
	// DataDir holds the node key, knowledge base and config. Not stored in the file.
	DataDir string `json:"-"`
	// Name is a human-friendly node name. Defaults to the hostname.
	Name string `json:"name,omitempty"`
	// Listen is the local API address (surfaces, CLI).
	Listen string `json:"listen,omitempty"`
	// PeerListen is the node-to-node listener address.
	PeerListen string `json:"peer_listen,omitempty"`
	// Advertise overrides the peer addresses this node publishes to the network.
	Advertise []string `json:"advertise,omitempty"`
	// RelayURL is the relay used when peers can't reach each other directly (e.g.
	// "https://relay.example.com"). If unset, the relay from the invite this node
	// joined with is used; a node that founds a network without one has no relay.
	RelayURL string `json:"relay_url,omitempty"`
	// DisableLAN turns off LAN discovery (multicast beacons on 239.255.73.41:7342).
	DisableLAN bool `json:"disable_lan,omitempty"`

	// DefaultModel is the model new agent sessions use, as provider:model
	// (default anthropic:claude-opus-5-5).
	DefaultModel string `json:"default_model,omitempty"`
	// Effort is the reasoning effort passed to models: low, medium, high (default),
	// xhigh or max.
	Effort string `json:"effort,omitempty"`
	// Providers adds or overrides model providers by name. Built in: anthropic,
	// openai, openrouter, ollama and lmstudio.
	Providers map[string]Provider `json:"providers,omitempty"`
	// WorkDir is where agent sessions start (default: the user's home directory).
	WorkDir string `json:"workdir,omitempty"`
	// Policy overrides which tools run without asking: lists of tool-name patterns.
	Policy Policy `json:"policy,omitempty"`
	// Capabilities adds to the capabilities this node detects (os:..., arch:..., and
	// commands like docker or git on the PATH). Specialists list what they require.
	Capabilities []string `json:"capabilities,omitempty"`
	// RouterModel, if set, picks a specialist for new sessions that don't @mention one,
	// and helps pick who takes board posts (a small, fast model is enough).
	RouterModel string `json:"router_model,omitempty"`
	// MaxRunningSessions is how many sessions may be working before this node refuses
	// board work (default 4; -1 for no limit). Work addressed to the node or its
	// specialists always starts.
	MaxRunningSessions int `json:"max_running_sessions,omitempty"`
	// RunbookModel distills runbooks from sessions (default: the session's model).
	RunbookModel string `json:"runbook_model,omitempty"`
	// DisableAutoRunbooks stops distilling runbooks after turns that changed something
	// (they can still be distilled on request).
	DisableAutoRunbooks bool `json:"disable_auto_runbooks,omitempty"`
	// DisableRemoteSessions refuses agent sessions started by other nodes.
	DisableRemoteSessions bool `json:"disable_remote_sessions,omitempty"`
	// RemotePolicy tightens the policy for sessions other nodes start here (it can't
	// loosen it), e.g. {"deny": ["shell"]}.
	RemotePolicy Policy `json:"remote_policy,omitempty"`
	// HarnessHost is the harness-host program, which runs sessions on external
	// harnesses, Claude Code and Codex (default: teletype-harness-host on the PATH or next
	// to teletype; TELETYPE_HARNESS_HOST overrides). A .ts or .js file runs with node.
	HarnessHost string `json:"harness_host,omitempty"`
	// HarnessCLIs overrides where each harness's CLI is, e.g. {"claude-code":
	// "/opt/bin/claude", "codex": "/opt/bin/codex"} (default: found on the PATH).
	HarnessCLIs map[string]string `json:"harness_clis,omitempty"`
	// HarnessAuth is how the harness CLIs sign in: "login" (the default) uses each
	// CLI's own sign-in, which can be a Claude or ChatGPT subscription, and hides
	// ANTHROPIC_API_KEY and OPENAI_API_KEY from them; "api_key" passes those through.
	HarnessAuth string `json:"harness_auth,omitempty"`
	// DisablePush stops this node sending push notifications to paired phones when a
	// tool call waits for approval.
	DisablePush bool `json:"disable_push,omitempty"`
	// PushURL overrides the Expo push endpoint the notifications go to.
	PushURL string `json:"push_url,omitempty"`
	// DisableAutoUpdate stops a node that runs as a service (`teletype service
	// install`) from installing new releases by itself. It still says when one is out.
	DisableAutoUpdate bool `json:"disable_auto_update,omitempty"`
	// DisableUpdateCheck stops checking for new releases at all.
	DisableUpdateCheck bool `json:"disable_update_check,omitempty"`
	// UpdateRepo is the GitHub repository releases come from, as owner/name
	// (default ascii-computer/teletype; TELETYPE_REPO overrides).
	UpdateRepo string `json:"update_repo,omitempty"`
}

// Provider configures a model provider.
type Provider struct {
	// Type is "anthropic" or "openai" (any OpenAI-compatible Chat Completions API).
	Type string `json:"type"`
	// BaseURL is the API root, e.g. http://127.0.0.1:11434/v1.
	BaseURL string `json:"base_url,omitempty"`
	// APIKeyEnv names the environment variable holding the API key. Keys are never
	// stored in config.json.
	APIKeyEnv string `json:"api_key_env,omitempty"`
}

// Policy lists tool-name patterns ("shell", "fs_*", "*") that are allowed, need
// approval, or are denied. Deny beats ask beats allow.
type Policy struct {
	Allow []string `json:"allow,omitempty"`
	Ask   []string `json:"ask,omitempty"`
	Deny  []string `json:"deny,omitempty"`
}

// AgentDBPath is the node-local agent session database.
func (c *Config) AgentDBPath() string { return filepath.Join(c.DataDir, "agent.db") }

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
	if c.PeerListen == "" {
		c.PeerListen = DefaultPeerListen
	}
	switch c.HarnessAuth {
	case "", "login", "api_key":
	default:
		return nil, fmt.Errorf("config.json: harness_auth %q: want \"login\" or \"api_key\"", c.HarnessAuth)
	}
	return c, nil
}

// CheckRelayURL validates a relay URL: http(s) or ws(s), with a host.
func CheckRelayURL(raw string) error {
	if raw == "" {
		return nil
	}
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("relay url %q: %w", raw, err)
	}
	switch u.Scheme {
	case "https", "wss", "http", "ws":
	default:
		return fmt.Errorf("relay url %q: scheme must be https, wss, http or ws", raw)
	}
	if u.Host == "" || u.RawQuery != "" || u.Fragment != "" || u.User != nil {
		return fmt.Errorf("relay url %q: want scheme://host[:port][/path]", raw)
	}
	return nil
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
