package boot

import (
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/filipecabaco/snowglobe/internal/docker"
	"github.com/filipecabaco/snowglobe/internal/native"
	"github.com/filipecabaco/snowglobe/internal/oci"
)

// The boot layer, for every build: nothing runs at build time (Docker, when there is one, only
// builds the Dockerfile).
//
// The kernel, everything built in (it mounts the root filesystem over 9p itself, with no initramfs
// and no modules), comes prebuilt as an archive (Kernel); everything else is files snowglobe writes (Files). The guest
// starts with BusyBox's init, getty and udhcpc, which every Alpine image has: an inittab, and a
// script doing what a service manager's boot services would (mounts, hostname, loopback, the
// network and its CA when the site has one), in a fraction of OpenRC's time.

//go:embed kernel.Dockerfile
var kernelDockerfile []byte

// SerialShell is what getty starts on ttyS0: the root shell jobs are typed into. Its terminal
// doesn't echo, so BusyBox's ash reads each line as it comes (canonical mode) rather than with
// its line editor, which at every prompt asks the terminal where its cursor is (ESC[6n) and,
// with no answer before the next line comes, sleeps 20 ms before running it: every job paid it
// whenever the snapshot found the shell at its prompt (results-exclave-2026-11.md). Nothing is
// lost: jobs are typed by the host, not a person, and the nonce a job's launcher is typed isn't
// echoed back either. No history file: the line editor would append each line to it, a write to
// the root filesystem before every job.
const SerialShell = `#!/bin/sh
stty -echo 2>/dev/null
export HISTFILE=/dev/null
exec /bin/sh
`

// EnvFiles is what a site with no kernel has of the boot layer: the image's environment in
// /etc/snowglobe/env, which a job sources (a job runs beside the program, in a shell of its own).
func EnvFiles(console Console) []oci.File {
	return []oci.File{
		{Name: "etc/snowglobe", Dir: true, Mode: 0o755},
		{Name: "etc/snowglobe/env", Mode: 0o644, Data: []byte(Env(console))},
	}
}

// Files is the boot layer's files, for an image whose app runs as console describes.
func Files(console Console, network string, caPEM []byte) []oci.File {
	init := `#!/bin/sh
# What a service manager's boot services would do, with BusyBox alone
mount -t proc proc /proc
mount -t sysfs sysfs /sys
mount -t devtmpfs devtmpfs /dev 2>/dev/null
mkdir -p /dev/pts /dev/shm /run
mount -t devpts -o gid=5,mode=620 devpts /dev/pts
mount -t tmpfs -o mode=1777 shm /dev/shm
mount -t tmpfs -o mode=755 run /run
# cgroup v2, which a job's limits are made of (a kernel built without it has no /sys/fs/cgroup):
# the controllers handed down and the jobs' cgroup made once, here, so a job asking for limits
# only writes them (the job launcher reuses sgjob while it is empty)
if mount -t cgroup2 cgroup2 /sys/fs/cgroup 2>/dev/null; then
  for c in memory cpu pids; do echo "+$c" >/sys/fs/cgroup/cgroup.subtree_control 2>/dev/null; done
  mkdir /sys/fs/cgroup/sgjob && echo 1 >/sys/fs/cgroup/sgjob/memory.oom.group 2>/dev/null
fi
hostname -F /etc/hostname
ip link set lo up
`
	files := []oci.File{
		{Name: "dev", Dir: true, Mode: 0o755},
		{Name: "dev/pts", Dir: true, Mode: 0o755},
		{Name: "dev/shm", Dir: true, Mode: 0o1777},
		{Name: "etc/hostname", Data: []byte("snowglobe\n"), Mode: 0o644},
		{Name: "etc/resolv.conf", Data: nil, Mode: 0o644},
		// hvc0 (virtio console) is what the browser shows: it runs the app. ttyS0 (serial) gets a
		// root shell that the snapshot uses for housekeeping, and jobs are typed into
		{Name: "etc/inittab", Mode: 0o644, Data: []byte(`::sysinit:/usr/local/sbin/snowglobe-init
ttyS0::respawn:/sbin/getty -n -i -l /usr/local/sbin/snowglobe-shell -L 115200 ttyS0 vt100
hvc0::respawn:/sbin/getty -n -i -l /usr/local/bin/snowglobe-login -L 115200 hvc0 xterm-256color
::shutdown:/bin/umount -a -r
`)},
		{Name: "usr/local/bin/snowglobe-login", Mode: 0o755, Data: []byte(`#!/bin/sh
# As a login would: a login shell's environment, then the app
export HOME=/root USER=root LOGNAME=root SHELL=/bin/sh
export PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin
cd /root 2>/dev/null
[ -f /etc/profile ] && . /etc/profile
exec /usr/local/bin/snowglobe-console
`)},
		{Name: "usr/local/sbin/snowglobe-shell", Mode: 0o755, Data: []byte(SerialShell)},
		{Name: "usr/local/bin/snowglobe-console", Mode: 0o755, Data: []byte(Script(console))},
		{Name: "etc/snowglobe", Dir: true, Mode: 0o755},
		{Name: "etc/snowglobe/env", Mode: 0o644, Data: []byte(Env(console))},
	}
	if network != "none" {
		// DHCP on the virtio NIC, which armless answers; HTTPS is terminated by armless's web relay
		// with certificates from a CA made for this build: trusted in the system bundle and by the
		// runtimes that keep their own (Node, Python's requests, Java)
		init += `modprobe virtio_net 2>/dev/null
ip link set eth0 up
udhcpc -i eth0 -q -t 10 -s /usr/share/udhcpc/default.script >/dev/null 2>&1
if [ ! -e /etc/ssl/certs/.snowglobe-sandbox ]; then
  mkdir -p /etc/ssl/certs
  cat /` + caFile + ` >> /` + caBundle + `
  touch /etc/ssl/certs/.snowglobe-sandbox
  command -v keytool >/dev/null && keytool -importcert -noprompt -cacerts -storepass changeit \
    -alias snowglobe-sandbox -file /usr/local/share/ca-certificates/snowglobe-sandbox.crt >/dev/null 2>&1
fi
`
		files = append(files,
			oci.File{Name: caFile, Mode: 0o644, Data: caPEM},
			oci.File{Name: "etc/profile.d/snowglobe-ca.sh", Mode: 0o644, Data: []byte(
				"export " + strings.Join(trustEnv, "\nexport ") + "\n")})
	}
	files = append(files, oci.File{Name: "usr/local/sbin/snowglobe-init", Mode: 0o755, Data: []byte(init)})
	return files
}

// Where a guest with a network finds the CA its HTTPS is signed with: a file of its own, and added
// to the system's bundle.
const (
	caFile   = "usr/local/share/ca-certificates/snowglobe-sandbox.crt"
	caBundle = "etc/ssl/certs/ca-certificates.crt"
)

// trustEnv tells the runtimes that keep their own CAs.
var trustEnv = []string{
	"SSL_CERT_FILE=/" + caBundle,
	"REQUESTS_CA_BUNDLE=/" + caBundle,
	"NODE_EXTRA_CA_CERTS=/" + caFile,
}

// TrustFiles is what makes a guest with no kernel, and so no init, trust the CA: the files its init
// would have written. under is the image they go over, whose own CAs stay trusted.
func TrustFiles(under oci.Tree, caPEM []byte) ([]oci.File, error) {
	at, bundle, err := under.Read(caBundle)
	if err != nil {
		return nil, err
	}
	if len(bundle) > 0 && bundle[len(bundle)-1] != '\n' {
		bundle = append(bundle, '\n')
	}
	return []oci.File{
		{Name: caFile, Mode: 0o644, Data: caPEM},
		{Name: at, Mode: 0o644, Data: append(bundle, caPEM...)},
	}, nil
}

// TrustEnv is env with trustEnv's variables, but those it sets itself.
func TrustEnv(env []string) []string {
	out := slices.Clone(env)
	for _, kv := range trustEnv {
		key, _, _ := strings.Cut(kv, "=")
		if !slices.ContainsFunc(env, func(have string) bool { return strings.HasPrefix(have, key+"=") }) {
			out = append(out, kv)
		}
	}
	return out
}

// Kernel is the archive of the kernel (boot/vmlinuz-virt, all built in: no initramfs, no modules),
// as a layer: $SNOWGLOBE_BOOT, else this release's, else
// built once with Docker and kept in the user cache.
func Kernel(version string) (string, error) {
	if p := os.Getenv("SNOWGLOBE_BOOT"); p != "" {
		return p, nil
	}
	cache, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	if after, ok := strings.CutPrefix(version, "v"); ok {
		name := "snowglobe-boot_" + after + "_arm64.tar.gz"
		dest := filepath.Join(cache, "snowglobe", "boot", name)
		if _, err := os.Stat(dest); err == nil {
			return dest, nil
		}
		// (A release without one, or out of reach: built here instead)
		data, err := native.Asset(version, name)
		if errors.Is(err, native.ErrChecksum) {
			return "", err
		}
		if err == nil {
			return dest, native.Write(dest, data)
		}
	}
	if !native.DockerAvailable() {
		return "", errors.New("no kernel for builds without Docker: use a release of snowglobe, or set SNOWGLOBE_BOOT to a snowglobe-boot archive")
	}
	sum := sha256.Sum256(kernelDockerfile)
	dest := filepath.Join(cache, "snowglobe", "boot", "built-"+hex.EncodeToString(sum[:8])+".tar.gz")
	if _, err := os.Stat(dest); err == nil {
		return dest, nil
	}
	return dest, BuildKernel(dest)
}

// BuildKernel builds the kernel archive with Docker (for a release, or a build that has no release
// to fetch one from).
func BuildKernel(dest string) error {
	dir, err := os.MkdirTemp("", "snowglobe-kernel-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	if err := os.WriteFile(filepath.Join(dir, "Dockerfile"), kernelDockerfile, 0o644); err != nil {
		return err
	}
	const tag = "snowglobe-kernel:build"
	if err := docker.Run("build", "--platform", "linux/arm64", "--tag", tag, dir); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return err
	}
	// A temporary file of its own: another build may be making the same kernel at the same time
	f, err := os.CreateTemp(filepath.Dir(dest), filepath.Base(dest)+".tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	err = docker.Stream(func(r io.Reader) error { _, err := io.Copy(f, r); return err },
		"run", "--rm", "--platform", "linux/arm64", tag,
		"tar", "-czf", "-", "-C", "/", "boot/vmlinuz-virt")
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Chmod(tmp, 0o644)
	}
	if err == nil {
		err = os.Rename(tmp, dest)
	}
	if err != nil {
		_ = os.Remove(tmp)
	}
	return err
}
