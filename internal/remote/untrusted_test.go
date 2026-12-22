package remote

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"
)

// A server's bad moment is not a build without the file: nothing is cached as complete
func TestAServerErrorOnAnOptionalFileIsNotCached(t *testing.T) {
	fail := true
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/run.json", "/index.html", "/system/state.bin.zst":
			_, _ = w.Write([]byte(`{}`))
		case "/system/filesystem.json":
			_, _ = w.Write([]byte(`{"fsroot":[],"version":3,"size":0}`))
		case "/system/user.bin":
			if fail {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			_, _ = w.Write([]byte("u"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer s.Close()
	dir := t.TempDir()
	if err := mirror(http.DefaultClient, s.URL, dir); err == nil || !strings.Contains(err.Error(), "503") {
		t.Fatalf("a 503: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, ".complete")); err == nil {
		t.Fatal("cached as complete")
	}
	fail = false
	if err := mirror(http.DefaultClient, s.URL, dir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "system", "user.bin")); err != nil {
		t.Fatal(err)
	}
}

func TestATarballThatUnpacksToTooMuchIsRefused(t *testing.T) {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	data := make([]byte, 4<<20)
	for _, name := range []string{"run.json", "system/zeros"} {
		if err := tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Size: int64(len(data)), Mode: 0o644}); err != nil {
			t.Fatal(err)
		}
		_, _ = tw.Write(data)
	}
	_ = tw.Close()
	_ = gz.Close()

	defer func(v int64) { expansionAllowed = v }(expansionAllowed)
	expansionAllowed = 1 << 20
	err := Extract(bytes.NewReader(buf.Bytes()), "s.tar.gz", t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "decompression bomb") {
		t.Errorf("a bomb: %v", err)
	}
	expansionAllowed = 1 << 30
	if err := Extract(bytes.NewReader(buf.Bytes()), "s.tar.gz", t.TempDir()); err != nil {
		t.Errorf("under what the ratio counts from: %v", err)
	}
	defer func(v int) { maxEntries = v }(maxEntries)
	maxEntries = 1
	if err := Extract(bytes.NewReader(buf.Bytes()), "s.tar.gz", t.TempDir()); err == nil || !strings.Contains(err.Error(), "entries") {
		t.Errorf("too many entries: %v", err)
	}
}

// A zstd tarball is read by the decoder's goroutines while what it unpacked is weighed against it
func TestAZstdTarballUnpacks(t *testing.T) {
	data := make([]byte, 16<<20)
	_, _ = rand.Read(data)
	var buf bytes.Buffer
	zw, err := zstd.NewWriter(&buf)
	if err != nil {
		t.Fatal(err)
	}
	tw := tar.NewWriter(zw)
	for _, name := range []string{"run.json", "system/state.bin.zst"} {
		if err := tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Size: int64(len(data)), Mode: 0o644}); err != nil {
			t.Fatal(err)
		}
		_, _ = tw.Write(data)
	}
	_ = tw.Close()
	_ = zw.Close()
	old := expansionAllowed
	expansionAllowed = 1 << 20
	defer func() { expansionAllowed = old }()
	dir := t.TempDir()
	if err := Extract(&buf, "site.tar.zst", dir); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "system", "state.bin.zst")); !bytes.Equal(got, data) {
		t.Error("not what was packed")
	}
}
