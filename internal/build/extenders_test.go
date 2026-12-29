package build

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/filipecabaco/snowglobe/internal/oci"
)

// A site's extenders, from files, URLs or its image, go to the snapshot to be merged, and the page
// and run.json say the site has them
func TestRunBuildsWithExtenders(t *testing.T) {
	const ext = extenderMagic + "..."
	file := filepath.Join(t.TempDir(), "python.ext")
	mustWrite(t, file, []byte(ext), 0o644)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/musl.ext" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(ext))
	}))
	defer srv.Close()

	build := func(t *testing.T, labels map[string]string, extenders ...string) (out, calls string, err error) {
		t.Helper()
		buildEnv(t)
		log := fakeBuildDocker(t, savedImage(t, "arm64", labels))
		out = filepath.Join(t.TempDir(), "dist")
		err = Run(Options{Source: "alpine", Out: out, Memory: 128, Extenders: extenders}, "dev")
		data, _ := os.ReadFile(log)
		return out, string(data), err
	}
	says := func(t *testing.T, out string, want bool) {
		t.Helper()
		page, _ := os.ReadFile(filepath.Join(out, "index.html"))
		run, _ := os.ReadFile(filepath.Join(out, "run.json"))
		if strings.Contains(string(page), "extenders.bin") != want || strings.Contains(string(run), `"extenders": true`) != want {
			t.Errorf("the page and run.json say the site has extenders: want %v", want)
		}
	}

	t.Run("a file and a URL", func(t *testing.T) {
		out, calls, err := build(t, nil, file, srv.URL+"/musl.ext")
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(calls, "--extender extender-0.in --extender extender-1.in") {
			t.Errorf("docker calls:\n%s", calls)
		}
		if left, _ := filepath.Glob(filepath.Join(out, "system", "*.in")); left != nil {
			t.Errorf("left behind: %v", left)
		}
		says(t, out, true)
	})
	t.Run("none", func(t *testing.T) {
		out, calls, err := build(t, nil)
		if err != nil || strings.Contains(calls, "--extender") {
			t.Fatalf("%v\n%s", err, calls)
		}
		says(t, out, false)
	})
	for name, tc := range map[string]struct {
		label, flag, want string
	}{
		"a page that isn't there":     {flag: srv.URL + "/nope.ext", want: "404"},
		"a file that isn't there":     {flag: file + "x", want: "no such file"},
		"a file that isn't one":       {label: `["/etc/motd"]`, want: "not an extender"},
		"a file not in the image":     {label: `["/none.ext"]`, want: "no such file in the image"},
		"a label that names a URL":    {label: `["` + srv.URL + `/musl.ext"]`, want: "not an absolute path in the image"},
		"a label that isn't an array": {label: `/etc/motd`, want: "JSON array"},
		"a label's path that climbs":  {label: `["../python.ext"]`, want: "not an absolute path in the image"},
		"a label with a host's path":  {label: `["` + file + `"]`, want: "no such file in the image"},
	} {
		t.Run(name, func(t *testing.T) {
			var labels map[string]string
			if tc.label != "" {
				labels = map[string]string{"snowglobe.extender": tc.label}
			}
			var flags []string
			if tc.flag != "" {
				flags = []string{tc.flag}
			}
			if _, _, err := build(t, labels, flags...); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("got %v, want %q", err, tc.want)
			}
		})
	}
}

func TestAnExtenderIsReadFromTheImage(t *testing.T) {
	small := []byte(extenderMagic + "python")
	big := make([]byte, 5<<20) // stored in chunks
	for i := range big {
		big[i] = byte(i * i >> 9)
	}
	image := &oci.Image{Layers: []oci.Layer{oci.FilesLayer([]oci.File{
		{Name: "usr/share/python.ext", Mode: 0o644, Data: small},
		{Name: "usr/share/big.ext", Mode: 0o644, Data: big},
	})}}
	fs, err := flattenRootfs(image, nil, t.TempDir(), false)
	if err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string][]byte{"/usr/share/python.ext": small, "/usr/share/big.ext": big} {
		if data, err := readGuestFile(fs, path); err != nil || !bytes.Equal(data, want) {
			t.Errorf("%s: %d bytes, want %d: %v", path, len(data), len(want), err)
		}
	}
}
