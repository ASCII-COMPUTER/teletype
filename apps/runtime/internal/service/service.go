// Package service runs the node in the background as the current user, started at
// login and kept running: a systemd user unit on Linux, a launchd agent on macOS, and
// a Run registry value starting the windowless teletypew.exe on Windows. None of
// these need administrator rights.
package service

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

const (
	// Unit is the systemd user unit.
	Unit = "teletype.service"
	// Label is the launchd agent's label.
	Label = "computer.ascii.teletype"
	// RunKey and RunValue are where Windows keeps the command it starts at login.
	RunKey   = `HKCU\Software\Microsoft\Windows\CurrentVersion\Run`
	RunValue = "TELETYPE"
	// BackgroundExe is the Windows build without a console window.
	BackgroundExe = "teletypew.exe"
)

// Spec is what the service runs.
type Spec struct {
	// Exe is the binary: teletype, or teletypew.exe on Windows.
	Exe string
	// Args follow it, starting with "daemon".
	Args []string
	// Path is the PATH the daemon gets, so it finds node, claude and codex the way the
	// installing shell did (systemd and launchd otherwise use a minimal one).
	Path string
	// LogDir holds output the daemon can't log itself, like crashes (launchd).
	LogDir string
}

// Manager installs and controls the service. The zero value works for the current
// user and platform; tests replace the fields.
type Manager struct {
	GOOS string
	Home string
	// ConfigHome is $XDG_CONFIG_HOME (Linux).
	ConfigHome string
	UID        int
	// Run runs a command and returns its combined output.
	Run func(name string, args ...string) ([]byte, error)
	// Detach starts a program in the background (Windows).
	Detach func(exe string, args []string) error
}

// New returns a Manager for this machine.
func New() *Manager {
	home, _ := os.UserHomeDir()
	return &Manager{
		GOOS:       runtime.GOOS,
		Home:       home,
		ConfigHome: os.Getenv("XDG_CONFIG_HOME"),
		UID:        os.Getuid(),
		Run: func(name string, args ...string) ([]byte, error) {
			return exec.Command(name, args...).CombinedOutput()
		},
		Detach: Detach,
	}
}

// ErrUnsupported means this platform has no service support.
var ErrUnsupported = errors.New("running as a service isn't supported on this platform; run `teletype daemon` yourself")

func (m *Manager) run(name string, args ...string) error {
	out, err := m.Run(name, args...)
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if msg == "" {
			msg = err.Error()
		}
		return fmt.Errorf("%s %s: %s", name, strings.Join(args, " "), msg)
	}
	return nil
}

// File is the unit or plist the service is defined by ("" on Windows).
func (m *Manager) File() string {
	switch m.GOOS {
	case "linux":
		dir := m.ConfigHome
		if dir == "" {
			dir = filepath.Join(m.Home, ".config")
		}
		return filepath.Join(dir, "systemd", "user", Unit)
	case "darwin":
		return filepath.Join(m.Home, "Library", "LaunchAgents", Label+".plist")
	}
	return ""
}

func (m *Manager) domain() string { return "gui/" + strconv.Itoa(m.UID) }

// Installed reports whether the service is set up.
func (m *Manager) Installed() bool {
	switch m.GOOS {
	case "linux", "darwin":
		_, err := os.Stat(m.File())
		return err == nil
	case "windows":
		_, err := m.Run("reg", "query", RunKey, "/v", RunValue)
		return err == nil
	}
	return false
}

// Install sets the service up and starts it, replacing an earlier install. It
// returns hints worth showing the user.
func (m *Manager) Install(s Spec) (hints []string, err error) {
	switch m.GOOS {
	case "linux":
		if err := writeFile(m.File(), SystemdUnit(s)); err != nil {
			return nil, err
		}
		for _, args := range [][]string{{"daemon-reload"}, {"enable", Unit}, {"restart", Unit}} {
			if err := m.run("systemctl", append([]string{"--user"}, args...)...); err != nil {
				return nil, err
			}
		}
		user := os.Getenv("USER")
		if out, err := m.Run("loginctl", "show-user", user, "--property=Linger"); err == nil && strings.TrimSpace(string(out)) == "Linger=no" {
			hints = append(hints, "It runs while you're logged in. To keep it running after you log out (on a server, say), run: sudo loginctl enable-linger "+user)
		}
		return hints, nil
	case "darwin":
		if err := writeFile(m.File(), LaunchdPlist(s)); err != nil {
			return nil, err
		}
		_, _ = m.Run("launchctl", "bootout", m.domain()+"/"+Label)
		return nil, m.run("launchctl", "bootstrap", m.domain(), m.File())
	case "windows":
		if err := m.run("reg", "add", RunKey, "/v", RunValue, "/t", "REG_SZ", "/d", WindowsCommand(s), "/f"); err != nil {
			return nil, err
		}
		_ = m.Stop()
		return nil, m.Detach(s.Exe, s.Args)
	}
	return nil, ErrUnsupported
}

// Uninstall stops the service and removes it.
func (m *Manager) Uninstall() error {
	switch m.GOOS {
	case "linux":
		_, _ = m.Run("systemctl", "--user", "disable", "--now", Unit)
		if err := os.Remove(m.File()); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		_, _ = m.Run("systemctl", "--user", "daemon-reload")
		return nil
	case "darwin":
		_, _ = m.Run("launchctl", "bootout", m.domain()+"/"+Label)
		if err := os.Remove(m.File()); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	case "windows":
		_, _ = m.Run("reg", "delete", RunKey, "/v", RunValue, "/f")
		return m.Stop()
	}
	return ErrUnsupported
}

// Start starts the installed service.
func (m *Manager) Start() error {
	switch m.GOOS {
	case "linux":
		return m.run("systemctl", "--user", "start", Unit)
	case "darwin":
		if _, err := m.Run("launchctl", "print", m.domain()+"/"+Label); err == nil {
			return m.run("launchctl", "kickstart", m.domain()+"/"+Label)
		}
		return m.run("launchctl", "bootstrap", m.domain(), m.File())
	case "windows":
		out, err := m.Run("reg", "query", RunKey, "/v", RunValue)
		if err != nil {
			return errors.New("the service isn't installed; run `teletype service install`")
		}
		exe, args, err := ParseWindowsCommand(regValue(string(out)))
		if err != nil {
			return err
		}
		return m.Detach(exe, args)
	}
	return ErrUnsupported
}

// Stop stops the service until it's started again (or until the next login).
func (m *Manager) Stop() error {
	switch m.GOOS {
	case "linux":
		return m.run("systemctl", "--user", "stop", Unit)
	case "darwin":
		_, _ = m.Run("launchctl", "bootout", m.domain()+"/"+Label)
		return nil
	case "windows":
		// Only the background build runs as teletypew.exe, so this never stops a node
		// running in a terminal. Not running isn't an error.
		out, err := m.Run("taskkill", "/F", "/IM", BackgroundExe)
		if err != nil && !strings.Contains(string(out), "not found") {
			return fmt.Errorf("taskkill: %s", strings.TrimSpace(string(out)))
		}
		time.Sleep(500 * time.Millisecond) // let Windows release the files and ports
		return nil
	}
	return ErrUnsupported
}

// Restart restarts the service, e.g. to run a newly installed binary.
func (m *Manager) Restart() error {
	switch m.GOOS {
	case "linux":
		return m.run("systemctl", "--user", "restart", Unit)
	case "darwin":
		if _, err := m.Run("launchctl", "print", m.domain()+"/"+Label); err != nil {
			return m.Start()
		}
		return m.run("launchctl", "kickstart", "-k", m.domain()+"/"+Label)
	case "windows":
		if err := m.Stop(); err != nil {
			return err
		}
		return m.Start()
	}
	return ErrUnsupported
}

// LogHint says where to look for logs beyond the daemon's own log file.
func (m *Manager) LogHint() string {
	if m.GOOS == "linux" {
		return "journalctl --user -u " + Unit
	}
	return ""
}

func writeFile(path, content string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(content), 0o644)
}

// regValue pulls the data out of `reg query` output:
// "    TELETYPE    REG_SZ    <data>".
func regValue(out string) string {
	for _, line := range strings.Split(out, "\n") {
		if _, data, ok := strings.Cut(line, "REG_SZ"); ok {
			return strings.TrimSpace(data)
		}
	}
	return ""
}
