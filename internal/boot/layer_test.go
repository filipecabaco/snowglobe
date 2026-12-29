package boot

import (
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/filipecabaco/snowglobe/internal/oci"
)

func TestFilesBootWithBusyBox(t *testing.T) {
	byName := func(network string) map[string]string {
		m := map[string]string{}
		for _, f := range Files(Console{Command: "'python3'", Workdir: "/root", Env: []string{"LANG=C.UTF-8"}}, network, []byte("CA")) {
			m[f.Name] = string(f.Data)
		}
		return m
	}
	off := byName("none")
	if !strings.Contains(off["etc/inittab"], "::sysinit:/usr/local/sbin/snowglobe-init") ||
		!strings.Contains(off["etc/inittab"], "hvc0::respawn:") || !strings.Contains(off["etc/inittab"], "ttyS0::respawn:") {
		t.Fatalf("inittab: %q", off["etc/inittab"])
	}
	// The serial shell jobs are typed into: no echo (no line editor, which sleeps 20 ms after a
	// line when the terminal hasn't answered its cursor query) and no history file
	if !strings.Contains(off["etc/inittab"], "ttyS0::respawn:/sbin/getty -n -i -l /usr/local/sbin/snowglobe-shell ") {
		t.Fatalf("ttyS0's shell: %q", off["etc/inittab"])
	}
	if sh := off["usr/local/sbin/snowglobe-shell"]; !strings.Contains(sh, "stty -echo") || !strings.Contains(sh, "HISTFILE=/dev/null") || !strings.HasSuffix(sh, "exec /bin/sh\n") {
		t.Fatalf("snowglobe-shell: %q", sh)
	}
	if !strings.Contains(off["usr/local/bin/snowglobe-console"], "exec 'python3'") {
		t.Fatalf("console: %q", off["usr/local/bin/snowglobe-console"])
	}
	if off["etc/snowglobe/env"] != "export LANG='C.UTF-8'\n" {
		t.Fatalf("env: %q", off["etc/snowglobe/env"])
	}
	if strings.Contains(off["usr/local/sbin/snowglobe-init"], "udhcpc") || off["usr/local/share/ca-certificates/snowglobe-sandbox.crt"] != "" {
		t.Fatal("a site without a network gets one")
	}
	on := byName("fetch")
	if !strings.Contains(on["usr/local/sbin/snowglobe-init"], "udhcpc -i eth0") || on["usr/local/share/ca-certificates/snowglobe-sandbox.crt"] != "CA" {
		t.Fatal("a site with a network lacks DHCP or its CA")
	}
	if !strings.Contains(on["etc/profile.d/snowglobe-ca.sh"], "NODE_EXTRA_CA_CERTS") {
		t.Fatal("the runtimes that keep their own CAs aren't told")
	}
}

// With no kernel no init adds the CA to the image's: it is there from the start.
func TestAGuestWithNoKernelTrustsTheCA(t *testing.T) {
	for bundle, want := range map[string]string{"": "CA", "ROOTS": "ROOTS\nCA", "ROOTS\n": "ROOTS\nCA"} {
		base := oci.FilesLayer([]oci.File{{Name: caBundle, Mode: 0o644, Data: []byte(bundle)}})
		err := oci.Flatten([]oci.Layer{base}, func(under oci.Tree) ([]oci.File, error) {
			files, err := TrustFiles(under, []byte("CA"))
			if err != nil || len(files) != 2 || files[0].Name != caFile || string(files[0].Data) != "CA" ||
				files[1].Name != caBundle || string(files[1].Data) != want {
				t.Errorf("over %q: %+v %v", bundle, files, err)
			}
			return files, err
		}, t.TempDir(), io.Discard)
		if err != nil {
			t.Fatal(err)
		}
	}
	env := TrustEnv([]string{"A=b", "SSL_CERT_FILE=/mine"})
	if !slices.Equal(env, []string{"A=b", "SSL_CERT_FILE=/mine", trustEnv[1], trustEnv[2]}) {
		t.Errorf("env: %q", env)
	}
}
