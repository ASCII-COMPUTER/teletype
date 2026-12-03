// Package version reports the build version.
package version

import "runtime/debug"

// Version is set at release build time with
// -ldflags "-X github.com/ascii-computer/teletype/apps/runtime/internal/version.Version=v1.2.3".
var Version = ""

// String returns the release version, or a dev version derived from VCS info.
func String() string {
	if Version != "" {
		return Version
	}
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return "dev"
	}
	rev, dirty := "", false
	for _, s := range info.Settings {
		switch s.Key {
		case "vcs.revision":
			rev = s.Value
		case "vcs.modified":
			dirty = s.Value == "true"
		}
	}
	if rev == "" {
		return "dev"
	}
	if len(rev) > 12 {
		rev = rev[:12]
	}
	if dirty {
		rev += "-dirty"
	}
	return "dev-" + rev
}
