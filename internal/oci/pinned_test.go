package oci

import (
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestAPinnedDigestIsChecked(t *testing.T) {
	cfg := []byte(`{"Architecture":"arm64"}`)
	manifest := fmt.Appendf(nil, `{"config":{"digest":"sha256:%x"},"layers":[]}`, sha256.Sum256(cfg))
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/manifests/") {
			_, _ = w.Write(manifest)
			return
		}
		_, _ = w.Write(cfg)
	}))
	defer s.Close()
	c := &client{http: http.DefaultClient, base: s.URL + "/v2/x"}
	right := fmt.Sprintf("sha256:%x", sha256.Sum256(manifest))
	if _, err := c.pull("x@"+right, right); err != nil {
		t.Fatal(err)
	}
	wrong := "sha256:" + strings.Repeat("0", 64)
	if _, err := c.pull("x@"+wrong, wrong); err == nil || !strings.Contains(err.Error(), "doesn't match its digest") {
		t.Errorf("another manifest than the one pinned: %v", err)
	}
}

func TestAPublicOnlyPullReachesNoPrivateAddress(t *testing.T) {
	t.Setenv(PublicOnlyEnv, "1")
	if _, err := Pull("127.0.0.1:1/x:latest"); err == nil || !strings.Contains(err.Error(), "isn't a public address") {
		t.Errorf("got %v", err)
	}
}
