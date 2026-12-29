package build

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"

	"github.com/klauspost/compress/zstd"

	"github.com/filipecabaco/snowglobe/internal/oci"
	"github.com/filipecabaco/snowglobe/internal/tools"
)

// The guest of a site with the GPU gets armless's Vulkan driver, so programs find the GPU as they
// would on any computer, through the Vulkan loader their distribution has. It is a library of the
// guest's, so it is built for the guest's C library, and it goes in with the image's files: a page
// restores the machine the build saved, where it is too late to add any.

// icd names the driver to the guest's Vulkan loader (armless's vulkan/guest/armless.json).
const icd = `{
  "file_format_version": "1.0.0",
  "ICD": { "library_path": "/usr/lib/libvulkan_armless.so", "api_version": "1.2.0" }
}
`

// guestLibc is the C library of the programs in a guest that has these files, as the driver's
// builds are named; "" with neither (its programs are static, and can load no driver). As armless's
// Board::guest_libc: glibc by its library and not its loader, which Alpine images add for programs
// built for glibc.
func guestLibc(has func(name string) bool) string {
	if slices.ContainsFunc([]string{
		"usr/lib/aarch64-linux-gnu/libc.so.6", "lib/aarch64-linux-gnu/libc.so.6",
		"usr/lib64/libc.so.6", "lib64/libc.so.6", "usr/lib/libc.so.6", "lib/libc.so.6",
	}, has) {
		return "gnu"
	}
	if slices.ContainsFunc([]string{"lib/ld-musl-aarch64.so.1", "usr/lib/ld-musl-aarch64.so.1"}, has) {
		return "musl"
	}
	return ""
}

// vulkanDriver is the driver's files for the guest whose other files has tells of, out of armless's
// page files in dir.
func vulkanDriver(dir string, has func(name string) bool) ([]oci.File, error) {
	libc := guestLibc(has)
	if libc == "" {
		return nil, nil
	}
	name := "armless-vulkan-" + libc + ".so.zst"
	packed, err := os.ReadFile(filepath.Join(dir, name))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("gpu: this armless release has no %s (set %s to a newer armless's page files)", name, tools.ArmlessWebEnv)
	}
	if err != nil {
		return nil, err
	}
	d, err := zstd.NewReader(nil)
	if err != nil {
		return nil, err
	}
	defer d.Close()
	lib, err := d.DecodeAll(packed, nil)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	files := []oci.File{
		{Name: "usr/lib/libvulkan_armless.so", Mode: 0o755, Data: lib},
		{Name: "usr/share/vulkan/icd.d/armless.json", Mode: 0o644, Data: []byte(icd)},
	}
	// Its license and those of what is compiled into it go where it goes
	for from, to := range map[string]string{"LICENSE": "LICENSE", "armless-vulkan-licenses.txt": "THIRD-PARTY"} {
		text, err := os.ReadFile(filepath.Join(dir, from))
		if err != nil {
			return nil, err
		}
		files = append(files, oci.File{Name: "usr/share/licenses/armless-vulkan/" + to, Mode: 0o644, Data: text})
	}
	return files, nil
}

// pruneDrivers takes the drivers out of the site's armless/: its guest's is among the guest's files.
func pruneDrivers(dir string) error {
	drivers, err := filepath.Glob(filepath.Join(dir, "armless-vulkan-*"))
	if err != nil {
		return err
	}
	for _, f := range drivers {
		if err := os.Remove(f); err != nil {
			return err
		}
	}
	return nil
}
