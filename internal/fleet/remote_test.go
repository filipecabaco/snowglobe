package fleet

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/filipecabaco/snowglobe/internal/daemon"
)

// fleetRoutes serves reg's routes, noting what origin each request reaches the daemon with.
func fleetRoutes(reg *Registry, policy daemon.Policy, origins *[]string) func(method, path, body, origin string) (int, string) {
	mux := http.NewServeMux()
	Routes(mux, reg, func(r *http.Request) (API, error) {
		*origins = append(*origins, r.Header.Get(daemon.OriginHeader))
		return newFake(), nil
	}, func(string, string, string) error { return nil }, policy)
	return func(method, path, body, origin string) (int, string) {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		if origin != "" {
			r.Header.Set(daemon.OriginHeader, origin)
		}
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		return w.Code, w.Body.String()
	}
}

func TestAnotherHostCannotReadOrRewriteAHostsFleetFile(t *testing.T) {
	reg := NewRegistry(t.TempDir())
	file := filepath.Join(t.TempDir(), "snowglobe.toml")
	text := "name = \"app\"\n# secret=hunter2\n"
	if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := reg.Add(file); err != nil {
		t.Fatal(err)
	}
	var origins []string
	do := fleetRoutes(reg, daemon.Policy{}, &origins)
	for _, c := range [][2]string{
		{"GET", "/v1/fleets/app"},
		{"PUT", "/v1/fleets/app"},
		{"DELETE", "/v1/fleets/app"},
		{"POST", "/v1/fleets/app/apply"},
		{"POST", "/v1/fleets/app/instances"},
		{"POST", "/v1/fleets/app/down"},
		{"DELETE", "/v1/fleets/app/instances/2"},
	} {
		code, body := do(c[0], c[1], `{"text":"name = \"app\"\n"}`, "remote")
		if code == http.StatusOK || strings.Contains(body, "hunter2") {
			t.Errorf("%s %s: %d %s", c[0], c[1], code, body)
		}
	}
	if code, body := do("GET", "/v1/fleets", "", "remote"); code != http.StatusOK || strings.Contains(body, file) {
		t.Errorf("list: %d %s", code, body)
	}
	if got, _ := os.ReadFile(file); string(got) != text {
		t.Errorf("the host's file is now %q", got)
	}
	if code, body := do("GET", "/v1/fleets/app", "", ""); code != http.StatusOK || !strings.Contains(body, "hunter2") {
		t.Errorf("this host's own: %d %s", code, body)
	}

	// Under a site root it may
	rooted := fleetRoutes(reg, daemon.Policy{SiteRoots: []string{filepath.Dir(file)}}, &origins)
	if code, body := rooted("GET", "/v1/fleets/app", "", "remote"); code != http.StatusOK || !strings.Contains(body, "hunter2") {
		t.Errorf("under a site root: %d %s", code, body)
	}
}

func TestAFleetAnotherHostWroteIsAppliedAsThatHosts(t *testing.T) {
	reg := NewRegistry(t.TempDir())
	var origins []string
	do := fleetRoutes(reg, daemon.Policy{}, &origins)
	text := `{"name":"web","text":"[templates.py]\nsite = \"/sites/py\"\n"}`
	if code, body := do("POST", "/v1/fleets", text, "remote"); code != http.StatusOK {
		t.Fatal(code, body)
	}
	applied := func() string {
		origins = nil
		do("POST", "/v1/fleets/web/apply", "", "")
		if len(origins) == 0 {
			t.Fatal("not applied")
		}
		return origins[0]
	}
	if o := applied(); o != "remote" {
		t.Errorf("applied here as %q", o)
	}
	// Written here, it is this host's
	if code, body := do("PUT", "/v1/fleets/web", `{"text":"[templates.py]\nsite = \"/sites/py\"\n"}`, ""); code != http.StatusOK {
		t.Fatal(code, body)
	}
	if o := applied(); o != "" {
		t.Errorf("after a write here, applied as %q", o)
	}
}

// Planning walks a build's directory to tell whether it changed: another host's fleet may only have
// it walk what the policy lets it build
func TestAnotherHostsFleetIsNotPlannedFromADirectoryItMayNotBuild(t *testing.T) {
	reg := NewRegistry(t.TempDir())
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "Dockerfile"), []byte("FROM alpine\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var walked []string
	old := sourceHash
	sourceHash = func(d string) string { walked = append(walked, d); return old(d) }
	t.Cleanup(func() { sourceHash = old })
	var origins []string
	do := fleetRoutes(reg, daemon.Policy{}, &origins)
	text := strconv.Quote("[templates.py]\nbuild = " + strconv.Quote(dir) + "\n")
	if code, body := do("POST", "/v1/fleets", `{"name":"web","text":`+text+`}`, "remote"); code != http.StatusOK {
		t.Fatal(code, body)
	}
	asked := []struct{ method, path, origin string }{
		{"GET", "/v1/fleets", "remote"},
		{"GET", "/v1/fleets/web", "remote"},
		{"POST", "/v1/fleets/web/apply", "remote"},
		{"POST", "/v1/fleets/web/instances", "remote"},
		// Asked here, the file is still the other host's
		{"GET", "/v1/fleets", ""},
		{"GET", "/v1/fleets/web", ""},
		{"POST", "/v1/fleets/web/apply", ""},
	}
	for _, c := range asked {
		if _, body := do(c.method, c.path, "", c.origin); !strings.Contains(body, "--site-root") {
			t.Errorf("%s %s from %q: %s", c.method, c.path, c.origin, body)
		}
	}
	if len(walked) > 0 {
		t.Errorf("walked %v", walked)
	}
	// Under a site root it is planned
	rooted := fleetRoutes(reg, daemon.Policy{SiteRoots: []string{dir}}, &origins)
	if code, body := rooted("GET", "/v1/fleets/web", "", "remote"); code != http.StatusOK || !strings.Contains(body, `"plan"`) {
		t.Errorf("under a site root: %d %s", code, body)
	}
	// Written here, it is this host's, which may build what it likes
	if code, body := do("PUT", "/v1/fleets/web", `{"text":`+text+`}`, ""); code != http.StatusOK {
		t.Fatal(code, body)
	}
	if code, body := do("GET", "/v1/fleets/web", "", ""); code != http.StatusOK || !strings.Contains(body, `"plan"`) {
		t.Errorf("this host's own: %d %s", code, body)
	}
}

func TestWritingOneFleetAtOnceKeepsOneWholeEntry(t *testing.T) {
	reg := NewRegistry(t.TempDir())
	var wg sync.WaitGroup
	errs := make([]error, 8)
	for i := range errs {
		wg.Go(func() {
			_, errs[i] = reg.write("web", "[templates.py]\nsite = \"/sites/py\"\n", false, true)
		})
	}
	wg.Wait()
	made := 0
	for _, err := range errs {
		if err == nil {
			made++
		}
	}
	es, err := reg.load()
	if err != nil || len(es) != 1 || made != 1 {
		t.Errorf("%d made it, entries %+v, %v", made, es, err)
	}
}
