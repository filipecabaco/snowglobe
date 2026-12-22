package native

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestAReleasesAssetIsCheckedAgainstItsSums(t *testing.T) {
	sums := fmt.Sprintf("%x  good.tar.gz\n%x  bad.tar.gz\n", sha256.Sum256([]byte("vm")), sha256.Sum256([]byte("another")))
	haveSums := true
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path != "/v1.0.0/SHA256SUMS":
			_, _ = w.Write([]byte("vm"))
		case haveSums:
			_, _ = w.Write([]byte(sums))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer s.Close()
	defer func(was string) { Releases = was }(Releases)
	Releases = s.URL

	for _, name := range []string{"good.tar.gz", "attached-later.tar.gz"} {
		if data, err := Asset("v1.0.0", name); err != nil || string(data) != "vm" {
			t.Errorf("%s: %q, %v", name, data, err)
		}
	}
	if _, err := Asset("v1.0.0", "bad.tar.gz"); !errors.Is(err, ErrChecksum) {
		t.Errorf("a tampered asset: %v", err)
	}
	haveSums = false
	if _, err := Asset("v1.0.0", "good.tar.gz"); err != nil {
		t.Errorf("a release with no sums: %v", err)
	}
}
