package instance

import (
	"archive/tar"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/filipecabaco/snowglobe/internal/control"
	"github.com/filipecabaco/snowglobe/internal/daemon"
)

// Jobs on a running native instance, over its control socket: files in, a command run on the
// guest's serial root shell (whatever the app is), its output, exit status and out/ back. What
// `snowglobe sh`, `snowglobe cp` and `snowglobe mcp` are made of.

// JobRequest is a job: files written into its workspace, the command, its environment.
type JobRequest = control.JobRequest

// JobResult is what a job left: its exit status (nil: out of time, or the instance stopped), output
// and out/. Out of time or stopped, Killed says the guest killed everything the command started.
type JobResult = control.JobResult

// Job runs a job on the native instance called name.
func Job(name string, req JobRequest) (*JobResult, error) {
	return job(name, req, false)
}

// forkOnlySh is the error for what a --fork instance can't do: there is no machine that lasts
// from one command to the next to copy files into, join or keep an agent's work on.
func forkOnlySh(name string) error {
	return fmt.Errorf("%s runs each command in a fresh copy of its machine (--fork): snowglobe sh is all it takes", name)
}

// job runs a job on the native instance called name; on a --fork one only when fresh says each
// job standing alone is what the caller wants.
func job(name string, req JobRequest, fresh bool) (*JobResult, error) {
	st, _, ok := loadNative(name)
	if !ok {
		// A machine of the daemon's (snowglobe up), through its API
		if d, found := daemon.Find(); found {
			res, err := d.Job(name, req)
			if !daemon.NotFound(err) {
				return res, err
			}
			// A service: one of its replicas (started, if it is at zero)
			if res, err = d.ServiceJob(name, req); !daemon.NotFound(err) {
				return res, err
			}
		}
		if inContainer(name) {
			return nil, fmt.Errorf("%s runs in a container: jobs, sh, cp and mcp need a native instance (--runtime native)", name)
		}
		return nil, fmt.Errorf("no instance called %s (snowglobe ps lists them)", name)
	}
	if st.Fork && !fresh {
		return nil, forkOnlySh(name)
	}
	return control.Job(st.Socket, name, req)
}

// Shell runs a command on a native instance's shell and prints its output, ending with its exit
// status; as JSON ({"exit", "output"}) when asked.
func Shell(name, command string, asJSON bool, timeout float64) error {
	res, err := job(name, JobRequest{Cmd: command, Timeout: timeout, Home: true}, true)
	if err != nil {
		return err
	}
	code := ExitMaxRuntime // out of time, as timeout(1) says it
	if res.Cancelled {
		code = ExitStopped
	}
	if res.Status != nil {
		code = *res.Status
	}
	if asJSON {
		out, _ := json.Marshal(map[string]any{"exit": code, "timed_out": res.TimedOut, "killed": res.Killed, "output": string(res.Output)})
		fmt.Println(string(out))
	} else {
		_, _ = os.Stdout.Write(res.Output)
	}
	if code != 0 {
		return ExitError{Code: code}
	}
	return nil
}

// Copy copies between this machine and a native instance: "name:/guest/path" on one side.
// Files and directories, either way.
func Copy(src, dst string) error {
	srcName, srcPath, srcGuest := guestPath(src)
	dstName, dstPath, dstGuest := guestPath(dst)
	switch {
	case srcGuest == dstGuest:
		return errors.New("cp: one side is name:/path in an instance, the other a path here")
	case dstGuest:
		return put(dstName, src, dstPath)
	default:
		return get(srcName, srcPath, dst)
	}
}

// guestPath reads "name:/path" (an absolute path, so a local "C:..." or "./a:b" isn't one).
func guestPath(s string) (name, p string, ok bool) {
	name, p, found := strings.Cut(s, ":")
	if !found || name == "" || !strings.HasPrefix(p, "/") || strings.ContainsAny(name, "/\\") {
		return "", "", false
	}
	return name, p, true
}

func put(name, local, guest string) error {
	st, err := os.Stat(local)
	if err != nil {
		return err
	}
	q := shellQuote(guest)
	if !st.IsDir() {
		data, err := os.ReadFile(local)
		if err != nil {
			return err
		}
		// Into an existing directory, under its own name; else as that path
		cmd := fmt.Sprintf(`d=%s; [ -d "$d" ] && d="$d"/%s; mkdir -p "$(dirname "$d")" && cp payload "$d" && chmod %o "$d"`,
			q, shellQuote(filepath.Base(local)), st.Mode().Perm())
		return jobOK(name, JobRequest{Files: map[string][]byte{"payload": data}, Cmd: cmd})
	}
	var buf bytes.Buffer
	if err := tarDir(local, &buf); err != nil {
		return err
	}
	return jobOK(name, JobRequest{
		Files: map[string][]byte{"payload.tar": buf.Bytes()},
		Cmd:   fmt.Sprintf(`mkdir -p %s && tar -xf payload.tar -C %s`, q, q),
	})
}

// What comes back is the guest's to choose, a file or a tree of them, whatever was asked for: so
// everything is written at the destination the user named, or under it as the guest path's own
// name. A tree goes into a directory that is there already only when both have one name (a copy
// run again) or the guest path ends in / or /. (its contents); else, as cp -r, it goes inside.
func get(name, guest, local string) error {
	q := shellQuote(guest)
	res, err := Job(name, JobRequest{Cmd: fmt.Sprintf(
		`if [ -d %s ]; then tar -cf out/dir.tar -C %s .; else cp %s out/file; fi`, q, q, q)})
	if err != nil {
		return err
	}
	if res.Status == nil || *res.Status != 0 {
		return fmt.Errorf("cp %s:%s: %s", name, guest, strings.TrimSpace(string(res.Output)))
	}
	if data, ok := res.Out["file"]; ok {
		if st, err := os.Stat(local); err == nil && st.IsDir() {
			local = filepath.Join(local, path.Base(guest))
			if err := notALink(local); err != nil {
				return err
			}
		}
		return os.WriteFile(local, data, 0o644)
	}
	data, ok := res.Out["dir.tar"]
	if !ok {
		return fmt.Errorf("cp %s:%s: nothing came back", name, guest)
	}
	dest := treeDestination(guest, local)
	if dest != local {
		if err := notALink(dest); err != nil {
			return err
		}
	}
	return untar(bytes.NewReader(data), dest)
}

// notALink refuses a symlink at p, a name in a directory the user copies into: one that an earlier
// copy from the guest left there leads where the guest chose.
func notALink(p string) error {
	if st, err := os.Lstat(p); err == nil && st.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%s is a symlink: not writing through it", p)
	}
	return nil
}

// treeDestination is where a directory copied out of the guest is unpacked (see get).
func treeDestination(guest, local string) string {
	if st, err := os.Stat(local); err != nil || !st.IsDir() {
		return local
	}
	if strings.HasSuffix(guest, "/") || strings.HasSuffix(guest, "/.") {
		return local
	}
	base := path.Base(path.Clean(guest))
	if base == filepath.Base(filepath.Clean(local)) || base == ".." || base == "/" {
		return local
	}
	return filepath.Join(local, base)
}

func jobOK(name string, req JobRequest) error {
	res, err := Job(name, req)
	if err != nil {
		return err
	}
	if res.Status == nil || *res.Status != 0 {
		return fmt.Errorf("%s: %s", name, strings.TrimSpace(string(res.Output)))
	}
	return nil
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func tarDir(dir string, w io.Writer) error {
	tw := tar.NewWriter(w)
	err := filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil || rel == "." {
			return err
		}
		link := ""
		if info.Mode()&os.ModeSymlink != 0 {
			if link, err = os.Readlink(p); err != nil {
				return err
			}
		}
		h, err := tar.FileInfoHeader(info, link)
		if err != nil {
			return err
		}
		h.Name = filepath.ToSlash(rel)
		if err := tw.WriteHeader(h); err != nil {
			return err
		}
		if info.Mode().IsRegular() {
			f, err := os.Open(p) //nolint:gosec // the walk reads a tree on this machine the user named, to copy it into their instance
			if err != nil {
				return err
			}
			defer func() { _ = f.Close() }()
			_, err = io.Copy(tw, f)
			return err
		}
		return nil
	})
	if err != nil {
		return err
	}
	return tw.Close()
}

// untar writes a tar into dir, refusing paths that would land outside it, symlinks included (the
// tar comes from the guest: a link to /etc followed by a file under it must not write there).
func untar(r io.Reader, dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	root, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return err
	}
	// inside checks where p's parent resolves to, before any of it is made: the deepest directory
	// there is, as what MkdirAll makes below it can't be a symlink
	inside := func(p string) error {
		parent := filepath.Dir(p)
		for {
			if _, err := os.Lstat(parent); err == nil || filepath.Dir(parent) == parent {
				break
			}
			parent = filepath.Dir(parent)
		}
		parent, err := filepath.EvalSymlinks(parent)
		if err != nil {
			return err
		}
		if parent != root && !strings.HasPrefix(parent, root+string(filepath.Separator)) {
			return fmt.Errorf("%s would land outside %s", p, dir)
		}
		return nil
	}
	tr := tar.NewReader(r)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		rel := path.Clean("/" + h.Name)[1:]
		if rel == "" {
			continue
		}
		p := filepath.Join(dir, filepath.FromSlash(rel))
		switch h.Typeflag {
		case tar.TypeDir:
			if err := inside(p); err != nil {
				return err
			}
			if err := os.MkdirAll(p, 0o755); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := inside(p); err != nil {
				return err
			}
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				return err
			}
			if err := notALink(p); err != nil {
				return err
			}
			f, err := os.OpenFile(p, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, os.FileMode(h.Mode).Perm()|0o200) //nolint:gosec // Perm keeps only the permission bits, so the narrowing loses nothing
			if err != nil {
				return err
			}
			_, err = io.Copy(f, tr) //nolint:gosec // a plain tar, not compressed: it writes what the user asked to copy out
			// A failed close (a full disk) leaves the file short: the copy didn't succeed
			if cerr := f.Close(); err == nil {
				err = cerr
			}
			if err != nil {
				return err
			}
		case tar.TypeSymlink:
			if err := inside(p); err != nil {
				return err
			}
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				return err
			}
			_ = os.Remove(p)
			if err := os.Symlink(h.Linkname, p); err != nil {
				return err
			}
		}
	}
}
