package service

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

type fakeRunner struct {
	calls []string
	fail  map[string][]byte // command prefix → output of a failing run
	out   map[string][]byte // command prefix → output of a successful run
}

func (f *fakeRunner) run(name string, args ...string) ([]byte, error) {
	call := strings.Join(append([]string{name}, args...), " ")
	f.calls = append(f.calls, call)
	for prefix, out := range f.fail {
		if strings.HasPrefix(call, prefix) {
			return out, errors.New("exit status 1")
		}
	}
	for prefix, out := range f.out {
		if strings.HasPrefix(call, prefix) {
			return out, nil
		}
	}
	return nil, nil
}

func spec() Spec {
	return Spec{Exe: "/home/u/.local/bin/teletype", Args: []string{"daemon", "--service", "--log-file", "/home/u/logs/50% $HOME.log"}, Path: "/usr/bin:/home/u/.local/bin"}
}

func TestSystemd(t *testing.T) {
	unit := SystemdUnit(spec())
	for _, want := range []string{
		`ExecStart="/home/u/.local/bin/teletype" "daemon" "--service" "--log-file" "/home/u/logs/50%% $$HOME.log"`,
		`Environment="PATH=/usr/bin:/home/u/.local/bin"`,
		"Restart=always",
		"WantedBy=default.target",
	} {
		if !strings.Contains(unit, want) {
			t.Errorf("unit lacks %q:\n%s", want, unit)
		}
	}

	home := t.TempDir()
	f := &fakeRunner{out: map[string][]byte{"loginctl": []byte("Linger=no\n")}}
	m := &Manager{GOOS: "linux", Home: home, Run: f.run}
	if m.Installed() {
		t.Fatal("installed before Install")
	}
	hints, err := m.Install(spec())
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(home, ".config", "systemd", "user", Unit)); string(b) != unit {
		t.Fatalf("unit file = %q", b)
	}
	want := []string{"systemctl --user daemon-reload", "systemctl --user enable teletype.service", "systemctl --user restart teletype.service"}
	if !reflect.DeepEqual(f.calls[:3], want) {
		t.Fatalf("calls = %v", f.calls)
	}
	if len(hints) != 1 || !strings.Contains(hints[0], "enable-linger") {
		t.Errorf("hints = %v", hints)
	}
	if !m.Installed() {
		t.Fatal("not installed after Install")
	}
	if err := m.Uninstall(); err != nil {
		t.Fatal(err)
	}
	if m.Installed() {
		t.Fatal("still installed")
	}

	f.fail = map[string][]byte{"systemctl --user restart": []byte("Failed to connect to bus")}
	if _, err := m.Install(spec()); err == nil || !strings.Contains(err.Error(), "Failed to connect to bus") {
		t.Fatalf("err = %v", err)
	}
}

func TestLaunchd(t *testing.T) {
	s := spec()
	s.Exe = "/Users/u/bin/teletype & co"
	s.LogDir = "/Users/u/Library/Logs/teletype"
	plist := LaunchdPlist(s)
	for _, want := range []string{
		"<string>" + Label + "</string>",
		"<string>/Users/u/bin/teletype &amp; co</string>",
		"<string>--service</string>",
		"<key>KeepAlive</key>\n  <true/>",
		"<string>" + filepath.Join(s.LogDir, "daemon.out.log") + "</string>",
	} {
		if !strings.Contains(plist, want) {
			t.Errorf("plist lacks %q:\n%s", want, plist)
		}
	}

	home := t.TempDir()
	f := &fakeRunner{fail: map[string][]byte{"launchctl print": nil}}
	m := &Manager{GOOS: "darwin", Home: home, UID: 501, Run: f.run}
	if _, err := m.Install(s); err != nil {
		t.Fatal(err)
	}
	plistPath := filepath.Join(home, "Library", "LaunchAgents", Label+".plist")
	want := []string{"launchctl bootout gui/501/" + Label, "launchctl bootstrap gui/501 " + plistPath}
	if !reflect.DeepEqual(f.calls, want) {
		t.Fatalf("calls = %v", f.calls)
	}
	f.calls = nil
	// Not loaded (print fails): restart loads it.
	if err := m.Restart(); err != nil {
		t.Fatal(err)
	}
	if f.calls[len(f.calls)-1] != "launchctl bootstrap gui/501 "+plistPath {
		t.Fatalf("calls = %v", f.calls)
	}
	f.calls, f.fail = nil, nil
	if err := m.Restart(); err != nil {
		t.Fatal(err)
	}
	if f.calls[len(f.calls)-1] != "launchctl kickstart -k gui/501/"+Label {
		t.Fatalf("calls = %v", f.calls)
	}
}

func TestWindows(t *testing.T) {
	s := Spec{Exe: `C:\Users\A B\AppData\Local\Programs\teletype\teletypew.exe`, Args: []string{"daemon", "--service", "--log-file", `C:\Users\A B\AppData\Local\teletype\logs\daemon.log`}}
	cmd := WindowsCommand(s)
	exe, args, err := ParseWindowsCommand(cmd)
	if err != nil || exe != s.Exe || !reflect.DeepEqual(args, s.Args) {
		t.Fatalf("round trip: %q %q %v", exe, args, err)
	}

	f := &fakeRunner{
		fail: map[string][]byte{"taskkill": []byte(`ERROR: The process "teletypew.exe" not found.`)},
		out:  map[string][]byte{"reg query": []byte("\r\nHKEY_CURRENT_USER\\...\\Run\r\n    TELETYPE    REG_SZ    " + cmd + "\r\n\r\n")},
	}
	var started []string
	m := &Manager{GOOS: "windows", Run: f.run, Detach: func(exe string, args []string) error {
		started = append([]string{exe}, args...)
		return nil
	}}
	if _, err := m.Install(s); err != nil {
		t.Fatal(err)
	}
	if f.calls[0] != `reg add `+RunKey+` /v TELETYPE /t REG_SZ /d `+cmd+` /f` {
		t.Fatalf("calls = %v", f.calls)
	}
	if !reflect.DeepEqual(started, append([]string{s.Exe}, s.Args...)) {
		t.Fatalf("started %v", started)
	}
	started = nil
	if err := m.Restart(); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(started, append([]string{s.Exe}, s.Args...)) {
		t.Fatalf("restart started %v", started)
	}
	if !m.Installed() {
		t.Fatal("not installed")
	}

	// taskkill failing for another reason is reported.
	f.fail = map[string][]byte{"taskkill": []byte("ERROR: Access is denied.")}
	if err := m.Stop(); err == nil {
		t.Fatal("Stop hid an error")
	}
}

func TestUnsupported(t *testing.T) {
	m := &Manager{GOOS: "plan9", Run: (&fakeRunner{}).run}
	if _, err := m.Install(spec()); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("err = %v", err)
	}
}
