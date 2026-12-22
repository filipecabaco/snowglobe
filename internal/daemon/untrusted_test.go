package daemon

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/filipecabaco/snowglobe/internal/control"
)

// A state.json that can't be read is never saved over: everything it keeps would be gone
func TestAStateFileThatDoesntParseStopsTheDaemon(t *testing.T) {
	dir := shortTemp(t)
	path := filepath.Join(dir, "state.json")
	broken := []byte(`{"templates":{"t1":`)
	if err := os.WriteFile(path, broken, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := New(Options{Dir: dir, VM: os.Args[0], Logf: t.Logf}); err == nil || !strings.Contains(err.Error(), "state.json") {
		t.Fatalf("started over a broken state: %v", err)
	}
	if got, _ := os.ReadFile(path); !bytes.Equal(got, broken) {
		t.Errorf("state.json was written: %q", got)
	}
}

func TestTwoSnapshotsOfOneNameAtOnceAreOne(t *testing.T) {
	t.Setenv("SNOWGLOBE_FAKE_VM", "serve")
	d := startDaemon(t, shortTemp(t), Options{})
	defer d.stop(t)
	if _, err := d.c.AddTemplate(AddTemplate{Site: fakeSite(t), Name: "t"}); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.c.RemoveTemplate("t") }()
	_, _ = d.c.Up(Up{Template: "t", Name: "a"})
	_, _ = d.c.Job("a", control.JobRequest{Cmd: "x"})

	var wg sync.WaitGroup
	errs := make([]error, 8)
	for i := range errs {
		wg.Go(func() {
			_, errs[i] = d.c.Snapshot("a", "same")
		})
	}
	wg.Wait()
	saved := 0
	for _, err := range errs {
		if err == nil {
			saved++
		} else if statusOf(err) != 409 {
			t.Error(err)
		}
	}
	if saved != 1 {
		t.Errorf("%d saves of one name", saved)
	}
}

// Another host's build pulls from public addresses only, unless the daemon says otherwise
func TestARemoteBuildIsHeldToPublicAddresses(t *testing.T) {
	t.Setenv("SNOWGLOBE_FAKE_VM", "serve")
	t.Setenv("SNOWGLOBE_FAKE_BUILD", "1")
	src := t.TempDir()
	for _, private := range []bool{false, true} {
		self, _ := os.Executable()
		d := startDaemon(t, shortTemp(t), Options{Snowglobe: self, dockerThere: func() bool { return true }, Remote: Policy{SiteRoots: []string{src}, Private: private}})
		for _, remote := range []bool{false, true} {
			c, err := NewClient("unix://"+filepath.Join(d.dir, "daemon.sock"), "")
			if err != nil {
				t.Fatal(err)
			}
			if remote {
				c.ForRemote()
			}
			b, err := c.StartBuild(BuildRequest{Name: fmt.Sprintf("app-%v", remote), Source: src})
			if err != nil {
				t.Fatal(err)
			}
			waitBuild(t, d, b.ID)
			log, _ := d.c.BuildLog(b.ID, 0)
			if got, want := strings.Contains(log, "public addresses only"), remote && !private; got != want {
				t.Errorf("remote %v, private allowed %v: held %v\n%s", remote, private, got, log)
			}
		}
		_ = d.c.RemoveTemplate("app-false")
		_ = d.c.RemoveTemplate("app-true")
		d.stop(t)
	}
}
