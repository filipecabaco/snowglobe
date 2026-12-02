package daemon

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// An upload succeeds with where the site went: an answer that doesn't say (not JSON, or no site
// in it) is an error, not an upload to an empty path
func TestAnUploadsAnswerMustNameItsSite(t *testing.T) {
	site := t.TempDir()
	if err := os.WriteFile(filepath.Join(site, "run.json"), []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ answer, want, err string }{
		{answer: `{"site": "/daemon/sites/abc"}`, want: "/daemon/sites/abc"},
		{answer: `ok`, err: "names no site"},
		{answer: `{}`, err: "names no site"},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			_, _ = io.WriteString(w, tc.answer)
		}))
		c, err := NewClient(srv.URL, "")
		if err != nil {
			t.Fatal(err)
		}
		got, err := c.Upload(site)
		srv.Close()
		switch {
		case tc.err == "" && (err != nil || got != tc.want):
			t.Errorf("answer %s: %q, %v", tc.answer, got, err)
		case tc.err != "" && (err == nil || !strings.Contains(err.Error(), tc.err)):
			t.Errorf("answer %s: %q, %v; want an error saying %q", tc.answer, got, err, tc.err)
		}
	}
}
