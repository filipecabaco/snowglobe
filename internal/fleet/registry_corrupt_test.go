package fleet

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

// A fleets.json that doesn't parse is an error, not an empty list: saved over, it would drop
// every fleet it names
func TestAFleetsFileThatDoesntParseIsNeverSavedOver(t *testing.T) {
	dir := t.TempDir()
	reg := NewRegistry(dir)
	broken := []byte(`[{"name": "web", "file": "/fleets/web/snowglobe.toml"`) // cut short
	if err := os.WriteFile(filepath.Join(dir, "fleets.json"), broken, 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := reg.Write("api", "[templates.py]\nsite = \"/sites/py\"\n"); err == nil {
		t.Error("a fleet was added over a fleets.json that doesn't parse")
	}
	if err := reg.Forget("web"); err == nil {
		t.Error("a fleet was forgotten from a fleets.json that doesn't parse")
	}
	if _, err := reg.Fleets(newFake(), anyBuild); err == nil {
		t.Error("the fleets of a fleets.json that doesn't parse were listed")
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "fleets.json")); !bytes.Equal(got, broken) {
		t.Errorf("fleets.json was written: %q", got)
	}

	// No fleets.json yet is no fleets, as before
	fresh := NewRegistry(t.TempDir())
	if fs, err := fresh.Fleets(newFake(), anyBuild); err != nil || len(fs) != 0 {
		t.Errorf("a new registry: %v, %v", fs, err)
	}
}
