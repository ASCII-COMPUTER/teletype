package update

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestNewer(t *testing.T) {
	cases := []struct {
		latest, current string
		want            bool
	}{
		{"v0.2.0", "v0.1.9", true},
		{"v0.10.0", "v0.9.0", true},
		{"v1.0.0", "v1.0.0", false},
		{"v1.0.0", "v1.0.1", false},
		{"v1.0.0", "v1.0.0-rc.1", true},
		{"v1.0.0-rc.2", "v1.0.0-rc.1", true},
		{"v1.0.0-rc.1", "v1.0.0", false},
		{"v9.9.9", "dev-0123456789ab", false},
		{"v9.9.9", "dev", false},
		{"garbage", "v0.1.0", false},
		{"", "v0.1.0", false},
	}
	for _, c := range cases {
		if got := Newer(c.latest, c.current); got != c.want {
			t.Errorf("Newer(%q, %q) = %v, want %v", c.latest, c.current, got, c.want)
		}
	}
	if IsRelease("dev-abc") || !IsRelease("v0.1.0") {
		t.Error("IsRelease")
	}
}

func TestChecksums(t *testing.T) {
	sum := strings.Repeat("ab", 32)
	got := Checksums([]byte(sum + "  teletype_linux_amd64.tar.gz\n" + strings.ToUpper(sum) + " *teletype_windows_amd64.zip\nnot a line\n"))
	if got["teletype_linux_amd64.tar.gz"] != sum || got["teletype_windows_amd64.zip"] != sum || len(got) != 2 {
		t.Fatalf("got %v", got)
	}
}

func targz(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for name, body := range files {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o755, Size: int64(len(body)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		_, _ = tw.Write([]byte(body))
	}
	_ = tw.Close()
	_ = gz.Close()
	return buf.Bytes()
}

func zipped(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, body := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write([]byte(body))
	}
	_ = zw.Close()
	return buf.Bytes()
}

func archive(t *testing.T, files map[string]string) (string, []byte) {
	name := AssetName(runtime.GOOS, runtime.GOARCH)
	if runtime.GOOS == "windows" {
		return name, zipped(t, files)
	}
	return name, targz(t, files)
}

func TestExtract(t *testing.T) {
	files := map[string]string{
		"teletype":                  "bin",
		"teletype-harness-host.mjs": "js",
		"../evil":                   "x",
		"sub/teletype":              "x",
		"README.txt":                "x",
	}
	for _, name := range []string{"a.tar.gz", "a.zip"} {
		var b []byte
		if strings.HasSuffix(name, ".zip") {
			b = zipped(t, files)
		} else {
			b = targz(t, files)
		}
		got, err := Extract(name, b)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 2 || string(got["teletype"]) != "bin" || string(got["teletype-harness-host.mjs"]) != "js" {
			t.Errorf("%s: got %v", name, got)
		}
	}
	if _, err := Extract("a.zip", zipped(t, map[string]string{"teletype-harness-host.mjs": "js"})); err == nil {
		t.Error("an archive without the binary was accepted")
	}
}

// fakeGitHub serves one release, v0.2.0, with this platform's archive.
func fakeGitHub(t *testing.T, files map[string]string, corrupt bool) *Client {
	t.Helper()
	name, arch := archive(t, files)
	sum := sha256.Sum256(arch)
	if corrupt {
		sum[0] ^= 1
	}
	sums := fmt.Sprintf("%s  %s\n", hex.EncodeToString(sum[:]), name)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /repos/acme/tt/releases/latest", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"tag_name":"v0.2.0","name":"v0.2.0"}`))
	})
	mux.HandleFunc("GET /acme/tt/releases/download/v0.2.0/checksums.txt", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(sums))
	})
	mux.HandleFunc("GET /acme/tt/releases/download/v0.2.0/"+name, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(arch)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return &Client{Repo: "acme/tt", API: srv.URL, Download: srv.URL}
}

func binName() string {
	if runtime.GOOS == "windows" {
		return "teletype.exe"
	}
	return "teletype"
}

func TestFetchAndInstall(t *testing.T) {
	ctx := context.Background()
	c := fakeGitHub(t, map[string]string{binName(): "new binary", "teletype-harness-host.mjs": "new host"}, false)
	tag, err := c.Latest(ctx)
	if err != nil || tag != "v0.2.0" {
		t.Fatalf("Latest = %q, %v", tag, err)
	}
	files, err := c.Fetch(ctx, tag)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, binName()), []byte("old binary"), 0o755)
	_ = os.WriteFile(filepath.Join(dir, "unrelated"), []byte("keep"), 0o644)
	if err := Install(dir, files); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{binName(): "new binary", "teletype-harness-host.mjs": "new host", "unrelated": "keep"} {
		if b, _ := os.ReadFile(filepath.Join(dir, name)); string(b) != want {
			t.Errorf("%s = %q, want %q", name, b, want)
		}
	}
	if runtime.GOOS != "windows" {
		if st, _ := os.Stat(filepath.Join(dir, binName())); st.Mode()&0o100 == 0 {
			t.Errorf("binary isn't executable: %v", st.Mode())
		}
	}
	Cleanup(dir)
	entries, _ := os.ReadDir(dir)
	if len(entries) != 3 {
		t.Errorf("left behind: %v", entries)
	}

	bad := fakeGitHub(t, map[string]string{binName(): "tampered"}, true)
	if _, err := bad.Fetch(ctx, "v0.2.0"); err == nil || !strings.Contains(err.Error(), "checksum") {
		t.Fatalf("a bad checksum wasn't caught: %v", err)
	}
	if _, err := c.Fetch(ctx, "v9.9.9"); err == nil {
		t.Fatal("a missing release was fetched")
	}
}

func TestLatestWithoutReleases(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()
	c := &Client{Repo: "acme/tt", API: srv.URL}
	if _, err := c.Latest(context.Background()); err != ErrNoRelease {
		t.Fatalf("err = %v", err)
	}
}

func TestInstallRollsBack(t *testing.T) {
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "teletype"), []byte("old"), 0o755)
	// A directory where the host script goes makes the second rename fail.
	_ = os.MkdirAll(filepath.Join(dir, "teletype-harness-host.mjs.new"), 0o755)
	_ = os.WriteFile(filepath.Join(dir, "teletype-harness-host.mjs.new", "x"), nil, 0o644)
	err := Install(dir, map[string][]byte{"teletype": []byte("new"), "teletype-harness-host.mjs": []byte("js")})
	if err == nil {
		t.Fatal("Install succeeded")
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "teletype")); string(b) != "old" {
		t.Fatalf("teletype = %q after a failed install, want the old one back", b)
	}
}

func TestChecker(t *testing.T) {
	ctx := context.Background()
	c := fakeGitHub(t, map[string]string{binName(): "v2"}, false)

	notify := &Checker{Client: c, Current: "v0.1.0"}
	if notify.Check(ctx) || notify.Available() != "v0.2.0" {
		t.Fatalf("notify-only: available = %q", notify.Available())
	}

	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, binName()), []byte("v1"), 0o755)
	restarted := false
	apply := &Checker{Client: c, Current: "v0.1.0", Dir: dir, Apply: true, Restart: func() { restarted = true }}
	if !apply.Check(ctx) || !restarted {
		t.Fatal("the update wasn't applied")
	}
	if b, _ := os.ReadFile(filepath.Join(dir, binName())); string(b) != "v2" {
		t.Fatalf("binary = %q", b)
	}

	current := &Checker{Client: c, Current: "v0.2.0", Apply: true, Restart: func() { t.Error("restarted while current") }}
	if current.Check(ctx) || current.Available() != "" {
		t.Fatal("an up-to-date node updated")
	}

	// Dev builds don't check at all.
	dev := &Checker{Client: &Client{API: "http://127.0.0.1:1"}, Current: "dev-abc"}
	done := make(chan struct{})
	go func() { dev.Run(ctx); close(done) }()
	<-done
}
