package logfile

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRotate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "logs", "daemon.log")
	l, err := Open(path, 100)
	if err != nil {
		t.Fatal(err)
	}
	line := strings.Repeat("a", 39) + "\n" // 40 bytes
	for range 3 {
		if _, err := l.Write([]byte(line)); err != nil {
			t.Fatal(err)
		}
	}
	// The third line didn't fit: the first two went to daemon.log.1.
	if b, _ := os.ReadFile(path + ".1"); len(b) != 80 {
		t.Fatalf("rotated file has %d bytes", len(b))
	}
	if b, _ := os.ReadFile(path); len(b) != 40 {
		t.Fatalf("current file has %d bytes", len(b))
	}
	_ = l.Close()

	// Reopening a file that's already full rotates it straight away.
	_ = os.WriteFile(path, []byte(strings.Repeat("b", 150)), 0o600)
	l, err = Open(path, 100)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if b, _ := os.ReadFile(path + ".1"); len(b) != 150 {
		t.Fatalf("rotated file has %d bytes", len(b))
	}
	if st, _ := os.Stat(path); st.Size() != 0 {
		t.Fatalf("new file has %d bytes", st.Size())
	}
}
