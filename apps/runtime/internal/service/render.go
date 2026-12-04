package service

import (
	"errors"
	"path/filepath"
	"strings"
)

// SystemdUnit renders the systemd user unit.
func SystemdUnit(s Spec) string {
	var b strings.Builder
	b.WriteString("[Unit]\nDescription=TELETYPE node\nAfter=network-online.target\nWants=network-online.target\n\n[Service]\n")
	b.WriteString("ExecStart=" + systemdQuote(s.Exe))
	for _, a := range s.Args {
		b.WriteString(" " + systemdQuote(a))
	}
	b.WriteString("\n")
	if s.Path != "" {
		b.WriteString("Environment=" + systemdQuote("PATH="+s.Path) + "\n")
	}
	b.WriteString("Restart=always\nRestartSec=3\n\n[Install]\nWantedBy=default.target\n")
	return b.String()
}

// systemdQuote quotes a word for ExecStart= or Environment=: inside double quotes,
// backslash and quote are escaped, % is a specifier and $ a variable.
func systemdQuote(s string) string {
	s = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "%", "%%", "$", "$$").Replace(s)
	return `"` + s + `"`
}

// LaunchdPlist renders the launchd agent.
func LaunchdPlist(s Spec) string {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key>
  <string>` + Label + `</string>
  <key>ProgramArguments</key>
  <array>
`)
	for _, a := range append([]string{s.Exe}, s.Args...) {
		b.WriteString("    <string>" + xmlEscape(a) + "</string>\n")
	}
	b.WriteString("  </array>\n")
	if s.Path != "" {
		b.WriteString("  <key>EnvironmentVariables</key>\n  <dict>\n    <key>PATH</key>\n    <string>" + xmlEscape(s.Path) + "</string>\n  </dict>\n")
	}
	b.WriteString("  <key>RunAtLoad</key>\n  <true/>\n  <key>KeepAlive</key>\n  <true/>\n  <key>ProcessType</key>\n  <string>Background</string>\n")
	if s.LogDir != "" {
		out := xmlEscape(filepath.Join(s.LogDir, "daemon.out.log"))
		b.WriteString("  <key>StandardOutPath</key>\n  <string>" + out + "</string>\n  <key>StandardErrorPath</key>\n  <string>" + out + "</string>\n")
	}
	b.WriteString("</dict>\n</plist>\n")
	return b.String()
}

func xmlEscape(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;", "'", "&apos;").Replace(s)
}

// WindowsCommand renders the command line stored in the Run key. Every word is
// quoted; Windows paths can't contain a double quote, so no escaping is needed.
func WindowsCommand(s Spec) string {
	words := make([]string, 0, len(s.Args)+1)
	for _, w := range append([]string{s.Exe}, s.Args...) {
		words = append(words, `"`+w+`"`)
	}
	return strings.Join(words, " ")
}

// ParseWindowsCommand reverses WindowsCommand.
func ParseWindowsCommand(cmd string) (exe string, args []string, err error) {
	var words []string
	rest := strings.TrimSpace(cmd)
	for rest != "" {
		if rest[0] == '"' {
			end := strings.IndexByte(rest[1:], '"')
			if end < 0 {
				return "", nil, errors.New("the service command has an unmatched quote")
			}
			words = append(words, rest[1:1+end])
			rest = strings.TrimSpace(rest[2+end:])
			continue
		}
		word, after, _ := strings.Cut(rest, " ")
		words = append(words, word)
		rest = strings.TrimSpace(after)
	}
	if len(words) == 0 {
		return "", nil, errors.New("the service command is empty")
	}
	return words[0], words[1:], nil
}
