// Package update finds, downloads and installs TELETYPE releases from GitHub.
//
// A release has one archive per platform (teletype_<os>_<arch>.tar.gz, or .zip on
// Windows) and a checksums.txt listing each archive's SHA-256. Archives are flat:
// the teletype binary, teletypew.exe on Windows, and teletype-harness-host.mjs.
package update

import (
	"archive/tar"
	"archive/zip"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// DefaultRepo is where releases are published.
const DefaultRepo = "ascii-computer/teletype"

// MaxArchive bounds a download.
const MaxArchive = 200 << 20

// Files are the names an archive may contain; anything else is ignored.
var Files = []string{"teletype", "teletype.exe", "teletypew.exe", "teletype-harness-host.mjs"}

// ErrNoRelease means the repository has no published release yet.
var ErrNoRelease = errors.New("no release published yet")

// Client talks to GitHub.
type Client struct {
	// Repo is owner/name (default DefaultRepo).
	Repo string
	// API is the GitHub API root (default https://api.github.com).
	API string
	// Download is the root release assets are served from (default https://github.com).
	Download string
	HTTP     *http.Client
}

func (c *Client) repo() string {
	if c.Repo != "" {
		return c.Repo
	}
	return DefaultRepo
}

func (c *Client) http() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return &http.Client{Timeout: 10 * time.Minute}
}

func (c *Client) get(ctx context.Context, url string, max int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "teletype-updater")
	res, err := c.http().Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusNotFound {
		return nil, fmt.Errorf("%s: %w", url, os.ErrNotExist)
	}
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s: %s", url, res.Status)
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > max {
		return nil, fmt.Errorf("%s: larger than %d bytes", url, max)
	}
	return body, nil
}

// Latest returns the newest release's tag, e.g. "v0.4.1".
func (c *Client) Latest(ctx context.Context) (string, error) {
	api := c.API
	if api == "" {
		api = "https://api.github.com"
	}
	body, err := c.get(ctx, fmt.Sprintf("%s/repos/%s/releases/latest", strings.TrimRight(api, "/"), c.repo()), 1<<20)
	if errors.Is(err, os.ErrNotExist) {
		return "", ErrNoRelease
	}
	if err != nil {
		return "", err
	}
	var rel struct {
		TagName string `json:"tag_name"`
	}
	if err := json.Unmarshal(body, &rel); err != nil {
		return "", fmt.Errorf("latest release: %w", err)
	}
	if _, ok := parse(rel.TagName); !ok {
		return "", fmt.Errorf("latest release has an odd tag %q", rel.TagName)
	}
	return rel.TagName, nil
}

// AssetName is the archive for a platform.
func AssetName(goos, goarch string) string {
	if goos == "windows" {
		return fmt.Sprintf("teletype_%s_%s.zip", goos, goarch)
	}
	return fmt.Sprintf("teletype_%s_%s.tar.gz", goos, goarch)
}

// Fetch downloads the release's archive for this platform, checks it against the
// release's checksums.txt and returns the files in it.
func (c *Client) Fetch(ctx context.Context, tag string) (map[string][]byte, error) {
	dl := c.Download
	if dl == "" {
		dl = "https://github.com"
	}
	base := fmt.Sprintf("%s/%s/releases/download/%s/", strings.TrimRight(dl, "/"), c.repo(), tag)
	name := AssetName(runtime.GOOS, runtime.GOARCH)
	sums, err := c.get(ctx, base+"checksums.txt", 1<<20)
	if err != nil {
		return nil, err
	}
	want, ok := Checksums(sums)[name]
	if !ok {
		return nil, fmt.Errorf("release %s has no build for %s/%s", tag, runtime.GOOS, runtime.GOARCH)
	}
	archive, err := c.get(ctx, base+name, MaxArchive)
	if err != nil {
		return nil, err
	}
	got := sha256.Sum256(archive)
	if hex.EncodeToString(got[:]) != want {
		return nil, fmt.Errorf("%s: checksum mismatch; not installing it", name)
	}
	return Extract(name, archive)
}

// Checksums parses a sha256sum-style file: "<hex>  <name>" per line.
func Checksums(b []byte) map[string]string {
	out := map[string]string{}
	sc := bufio.NewScanner(bytes.NewReader(b))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) == 2 && len(f[0]) == 64 {
			out[strings.TrimPrefix(f[1], "*")] = strings.ToLower(f[0])
		}
	}
	return out
}

func wanted(name string) bool {
	for _, f := range Files {
		if name == f {
			return true
		}
	}
	return false
}

// Extract returns the known files in a .tar.gz or .zip archive. Paths with
// directories are ignored, so an archive can't write outside the install directory.
func Extract(name string, archive []byte) (map[string][]byte, error) {
	files := map[string][]byte{}
	if strings.HasSuffix(name, ".zip") {
		zr, err := zip.NewReader(bytes.NewReader(archive), int64(len(archive)))
		if err != nil {
			return nil, err
		}
		for _, f := range zr.File {
			if !wanted(f.Name) {
				continue
			}
			rc, err := f.Open()
			if err != nil {
				return nil, err
			}
			b, err := io.ReadAll(io.LimitReader(rc, MaxArchive))
			rc.Close()
			if err != nil {
				return nil, err
			}
			files[f.Name] = b
		}
	} else {
		gz, err := gzip.NewReader(bytes.NewReader(archive))
		if err != nil {
			return nil, err
		}
		tr := tar.NewReader(gz)
		for {
			h, err := tr.Next()
			if err == io.EOF {
				break
			}
			if err != nil {
				return nil, err
			}
			if h.Typeflag != tar.TypeReg || !wanted(h.Name) {
				continue
			}
			b, err := io.ReadAll(io.LimitReader(tr, MaxArchive))
			if err != nil {
				return nil, err
			}
			files[h.Name] = b
		}
	}
	if files["teletype"] == nil && files["teletype.exe"] == nil {
		return nil, fmt.Errorf("%s has no teletype binary", name)
	}
	return files, nil
}

// Install writes files into dir, replacing what's there. A running program can't be
// overwritten on Windows but can be renamed, so each old file is moved aside to
// name.old first (Cleanup removes those later) and restored if anything fails.
func Install(dir string, files map[string][]byte) error {
	type swap struct {
		path  string
		moved bool
	}
	var done []swap
	rollback := func() {
		for i := len(done) - 1; i >= 0; i-- {
			s := done[i]
			_ = os.Remove(s.path)
			if s.moved {
				_ = os.Rename(s.path+".old", s.path)
			}
		}
	}
	for _, name := range Files {
		b, ok := files[name]
		if !ok {
			continue
		}
		path := filepath.Join(dir, name)
		tmp := path + ".new"
		if err := os.WriteFile(tmp, b, 0o755); err != nil {
			rollback()
			return err
		}
		_ = os.Remove(path + ".old")
		moved := false
		if _, err := os.Stat(path); err == nil {
			if err := os.Rename(path, path+".old"); err != nil {
				_ = os.Remove(tmp)
				rollback()
				return err
			}
			moved = true
		}
		if err := os.Rename(tmp, path); err != nil {
			if moved {
				_ = os.Rename(path+".old", path)
			}
			_ = os.Remove(tmp)
			rollback()
			return err
		}
		done = append(done, swap{path, moved})
	}
	for _, s := range done {
		_ = os.Remove(s.path + ".old") // fails for a running .exe on Windows; Cleanup gets it
	}
	return nil
}

// Cleanup removes files left behind by an earlier Install.
func Cleanup(dir string) {
	for _, name := range Files {
		_ = os.Remove(filepath.Join(dir, name+".old"))
		_ = os.Remove(filepath.Join(dir, name+".new"))
	}
}

// InstallDir is the directory the running binary is in.
func InstallDir() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	if p, err := filepath.EvalSymlinks(exe); err == nil {
		exe = p
	}
	return filepath.Dir(exe), nil
}

// IsRelease reports whether v is a release version (vX.Y.Z), not a dev build.
func IsRelease(v string) bool {
	_, ok := parse(v)
	return ok
}

// Newer reports whether release latest is newer than current. A dev build is never
// out of date.
func Newer(latest, current string) bool {
	l, ok1 := parse(latest)
	c, ok2 := parse(current)
	if !ok1 || !ok2 {
		return false
	}
	for i := range 3 {
		if l.n[i] != c.n[i] {
			return l.n[i] > c.n[i]
		}
	}
	// 1.2.0 beats 1.2.0-rc.1; prereleases compare as strings.
	switch {
	case l.pre == c.pre:
		return false
	case l.pre == "":
		return true
	case c.pre == "":
		return false
	}
	return l.pre > c.pre
}

type semver struct {
	n   [3]int
	pre string
}

func parse(v string) (semver, bool) {
	var s semver
	v, ok := strings.CutPrefix(v, "v")
	if !ok {
		return s, false
	}
	v, s.pre, _ = strings.Cut(v, "-")
	parts := strings.Split(v, ".")
	if len(parts) != 3 {
		return s, false
	}
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return s, false
		}
		s.n[i] = n
	}
	return s, true
}
