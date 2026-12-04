#!/bin/sh
# Installs TELETYPE on Linux or macOS:
#
#   curl -fsSL https://github.com/ascii-computer/teletype/releases/latest/download/install.sh | sh
#
# Environment:
#   TELETYPE_VERSION      a release tag like v0.1.0 (default: the latest release)
#   TELETYPE_INSTALL_DIR  where the binaries go (default: ~/.local/bin)
#   TELETYPE_REPO         the GitHub repository releases come from
#   TELETYPE_BASE_URL     download from here instead (a mirror holding checksums.txt and the archives)
set -eu

REPO="${TELETYPE_REPO:-ascii-computer/teletype}"
VERSION="${TELETYPE_VERSION:-latest}"
BIN_DIR="${TELETYPE_INSTALL_DIR:-$HOME/.local/bin}"

say() { printf '%s\n' "$*"; }
die() { printf 'install: %s\n' "$*" >&2; exit 1; }

case "$(uname -s)" in
  Linux) os=linux ;;
  Darwin) os=darwin ;;
  *) die "unsupported OS $(uname -s); on Windows, use install.ps1" ;;
esac
case "$(uname -m)" in
  x86_64 | amd64) arch=amd64 ;;
  aarch64 | arm64) arch=arm64 ;;
  *) die "unsupported CPU $(uname -m)" ;;
esac
# An Intel shell under Rosetta on Apple silicon: install the native build.
if [ "$os" = darwin ] && [ "$arch" = amd64 ] && [ "$(sysctl -n sysctl.proc_translated 2>/dev/null || echo 0)" = 1 ]; then
  arch=arm64
fi

asset="teletype_${os}_${arch}.tar.gz"
if [ -n "${TELETYPE_BASE_URL:-}" ]; then
  base="${TELETYPE_BASE_URL%/}"
elif [ "$VERSION" = latest ]; then
  base="https://github.com/$REPO/releases/latest/download"
else
  base="https://github.com/$REPO/releases/download/$VERSION"
fi

fetch() {
  if command -v curl >/dev/null 2>&1; then
    curl -fsSL --retry 3 -o "$2" "$1"
  elif command -v wget >/dev/null 2>&1; then
    wget -q -O "$2" "$1"
  else
    die "needs curl or wget"
  fi
}

sha256() {
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum "$1" | cut -d' ' -f1
  else
    shasum -a 256 "$1" | cut -d' ' -f1
  fi
}

tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT INT TERM

say "Downloading TELETYPE ($VERSION, $os/$arch)..."
fetch "$base/checksums.txt" "$tmp/checksums.txt" || die "couldn't download $base/checksums.txt"
fetch "$base/$asset" "$tmp/$asset" || die "couldn't download $base/$asset"

want="$(grep "  $asset\$" "$tmp/checksums.txt" | cut -d' ' -f1)"
[ -n "$want" ] || die "checksums.txt doesn't list $asset"
got="$(sha256 "$tmp/$asset")"
[ "$want" = "$got" ] || die "checksum mismatch for $asset; not installing it"

mkdir -p "$tmp/x" "$BIN_DIR"
tar -xzf "$tmp/$asset" -C "$tmp/x"
for f in teletype teletype-harness-host.mjs; do
  [ -f "$tmp/x/$f" ] || die "$asset has no $f"
  # Copy beside the target, then rename: replaces a running binary safely.
  cp "$tmp/x/$f" "$BIN_DIR/.$f.new"
  mv -f "$BIN_DIR/.$f.new" "$BIN_DIR/$f"
done
chmod 755 "$BIN_DIR/teletype"

version="$("$BIN_DIR/teletype" version 2>/dev/null || echo "$VERSION")"
say "Installed TELETYPE $version in $BIN_DIR"

# A node already running as a service picks up the new binary.
if [ -f "${XDG_CONFIG_HOME:-$HOME/.config}/systemd/user/teletype.service" ] || [ -f "$HOME/Library/LaunchAgents/computer.ascii.teletype.plist" ]; then
  "$BIN_DIR/teletype" service restart || say "Restart the node with: teletype service restart"
  installed_service=1
fi

case ":$PATH:" in
  *":$BIN_DIR:"*) on_path=1 ;;
  *) on_path=0 ;;
esac

if ! command -v node >/dev/null 2>&1; then
  say ""
  say "Note: Claude Code and Codex sessions need Node.js 22 or newer (https://nodejs.org)."
fi

say ""
if [ "$on_path" = 0 ]; then
  say "Add $BIN_DIR to your PATH, e.g. in ~/.profile or ~/.zshrc:"
  say "  export PATH=\"$BIN_DIR:\$PATH\""
  say ""
fi
if [ -z "${installed_service:-}" ]; then
  say "Next:"
  say "  teletype service install   # run the node in the background, started at login"
  say "  teletype harnesses         # check Claude Code / Codex are signed in"
  say "  teletype invite            # then \`teletype join CODE\` on your next machine"
  say "  open http://127.0.0.1:7340 # the web UI"
fi
