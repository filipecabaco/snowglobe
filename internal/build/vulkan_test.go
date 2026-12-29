package build

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"
)

func having(names ...string) func(string) bool {
	return func(name string) bool { return slices.Contains(names, name) }
}

func TestTheGuestsLibcPicksTheDriver(t *testing.T) {
	const musl, debian = "lib/ld-musl-aarch64.so.1", "usr/lib/aarch64-linux-gnu/libc.so.6"
	for _, tc := range []struct {
		want  string
		files []string
	}{
		{"musl", []string{musl}},
		// Alpine with glibc's loader (examples/ollama), and Debian with musl's
		{"musl", []string{musl, "lib/ld-linux-aarch64.so.1", "usr/glibc/lib/libc.so.6"}},
		{"gnu", []string{musl, debian}},
		{"", []string{"bin/static"}},
	} {
		if got := guestLibc(having(tc.files...)); got != tc.want {
			t.Errorf("%v: %q, not %q", tc.files, got, tc.want)
		}
	}
}

func TestVulkanDriverFiles(t *testing.T) {
	dir := t.TempDir()
	alpine := having("lib/ld-musl-aarch64.so.1")
	if _, err := vulkanDriver(dir, alpine); err == nil || !strings.Contains(err.Error(), "SNOWGLOBE_ARMLESS_WEB") {
		t.Errorf("an armless without the driver: %v", err)
	}
	if files, err := vulkanDriver(dir, having("bin/static")); err != nil || files != nil {
		t.Errorf("a guest that can't load one gets none: %v, %v", files, err)
	}

	w, err := zstd.NewWriter(nil)
	if err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(dir, "armless-vulkan-musl.so.zst"), w.EncodeAll([]byte("\x7fELF musl"), nil), 0o644)
	mustWrite(t, filepath.Join(dir, "armless-vulkan-licenses.txt"), []byte("theirs"), 0o644)
	mustWrite(t, filepath.Join(dir, "LICENSE"), []byte("armless's"), 0o644)
	files, err := vulkanDriver(dir, alpine)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, f := range files {
		got[f.Name] = string(f.Data)
	}
	if got["usr/lib/libvulkan_armless.so"] != "\x7fELF musl" {
		t.Error("the driver isn't in the guest's /usr/lib, unpacked")
	}
	if !strings.Contains(got["usr/share/vulkan/icd.d/armless.json"], `"/usr/lib/libvulkan_armless.so"`) {
		t.Error("nothing names the driver to the loader")
	}
	if got["usr/share/licenses/armless-vulkan/LICENSE"] != "armless's" || got["usr/share/licenses/armless-vulkan/THIRD-PARTY"] != "theirs" {
		t.Error("the driver's licenses don't go with it")
	}

	if err := pruneDrivers(dir); err != nil {
		t.Fatal(err)
	}
	left, _ := os.ReadDir(dir)
	if len(left) != 1 || left[0].Name() != "LICENSE" {
		t.Errorf("the site serves %v", left)
	}
}
