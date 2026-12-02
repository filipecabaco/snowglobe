package build

import "testing"

// A local build compresses its snapshot fast; CI, which builds the sites that are published,
// small; --compress over either
func TestTheSnapshotIsCompressedFastLocallyAndSmallInCI(t *testing.T) {
	t.Setenv("CI", "")
	for compress, want := range map[string]int{"": 3, "fast": 3, "small": 19} {
		if got, err := zstdLevel(compress); err != nil || got != want {
			t.Errorf("--compress %q: %d, %v; want %d", compress, got, err, want)
		}
	}
	t.Setenv("CI", "true")
	if got, _ := zstdLevel(""); got != 19 {
		t.Errorf("in CI: %d, want 19", got)
	}
	if got, _ := zstdLevel("fast"); got != 3 {
		t.Errorf("in CI with --compress fast: %d, want 3", got)
	}
	if _, err := zstdLevel("tiny"); err == nil {
		t.Error("--compress tiny was taken")
	}
}
