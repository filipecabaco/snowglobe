// Package learn makes extenders (armless's: what runs of a program compiled, for every machine that
// runs the same build of it) from sites and the programs that train them.
package learn

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/filipecabaco/snowglobe/internal/build"
)

// ProgramsDir is the directory of a source that holds its training programs, unless told another.
const ProgramsDir = "learn"

// Options are what to learn from.
type Options struct {
	// Sources: directories with a Dockerfile and images (built for this, and thrown away), built
	// sites, and extenders
	Sources []string
	// Out is the extender: added to, if there is one
	Out  string
	Name string
	// Programs is a directory of training programs, each an executable file (a script starts with
	// its #! line). Empty: the source's own learn/, if it has one
	Programs string
	// Run are commands to train with too, run in the directory of the programs
	Run []string
	// Build are the settings the sources that aren't built sites are built with
	Build build.Options
	// VM is the snowglobe-vm to run
	VM      string
	Version string
}

// Learn makes the extender. Each program runs in a machine of its own, from the site's snapshot, as
// a visitor's first command would; one that fails fails it all, rather than teach less in silence.
func Learn(o Options) error {
	tmp, err := os.MkdirTemp("", "snowglobe-learn-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	from := []string{}
	for i, source := range o.Sources {
		if st, err := os.Stat(source); err == nil && !st.IsDir() && strings.HasSuffix(source, ".ext") {
			from = append(from, source)
			continue
		}
		work := filepath.Join(tmp, strconv.Itoa(i))
		if err := os.Mkdir(work, 0o755); err != nil {
			return err
		}
		site := source
		if _, err := os.Stat(filepath.Join(source, "run.json")); err != nil {
			site = filepath.Join(work, "site")
			b := o.Build
			b.Source, b.Out = source, site
			if err := build.Run(b, o.Version); err != nil {
				return err
			}
		}
		from = append(from, site)
		taught, err := o.train(source, site, work)
		if err != nil {
			return err
		}
		if taught != "" {
			from = append(from, taught)
		}
	}
	args := []string{"learn", "--out", o.Out}
	if o.Name != "" {
		args = append(args, "--name", o.Name)
	}
	cmd := exec.CommandContext(context.Background(), o.VM, append(args, from...)...)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	return cmd.Run()
}

// train runs the source's programs on its site: the extender of what they compiled, or "" with none.
func (o Options) train(source, site, work string) (string, error) {
	programs := o.Programs
	if programs == "" {
		if dir := filepath.Join(source, ProgramsDir); isDir(dir) {
			programs = dir
		}
	}
	commands, err := commandsOf(programs)
	if err != nil {
		return "", err
	}
	commands = append(commands, o.Run...)
	if len(commands) == 0 {
		return "", nil
	}
	taught := filepath.Join(work, "taught.ext")
	for _, c := range commands {
		fmt.Printf("    learning from: %s\n", c)
		// A copy of its own each: a program may write files
		dir, err := os.MkdirTemp(work, "programs-")
		if err != nil {
			return "", err
		}
		if programs != "" {
			if err := os.CopyFS(dir, os.DirFS(programs)); err != nil {
				return "", err
			}
		}
		cmd := exec.CommandContext(context.Background(), o.VM, "run", site, "--workspace", dir, "--cmd", c, "--learn", taught)
		// Compiled by the JIT, which is what is learned, never run in hardware; and with a cache of
		// its own, so the same programs teach the same whatever ran here before
		cmd.Env = append(os.Environ(), "ARMLESS_HV=0", "ARMLESS_JIT=", "SNOWGLOBE_CACHE="+filepath.Join(work, "cache"))
		if out, err := cmd.CombinedOutput(); err != nil {
			return "", fmt.Errorf("%s: %w\n%s", c, err, tail(out))
		}
	}
	if _, err := os.Stat(taught); err != nil {
		return "", errors.New("the programs ran, but nothing was learned: does the site have the JIT off?")
	}
	return taught, nil
}

// commandsOf are the commands that run the programs of a directory: its files, in order.
func commandsOf(dir string) ([]string, error) {
	if dir == "" {
		return nil, nil
	}
	files, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var commands []string
	for _, f := range files {
		info, err := f.Info()
		if err != nil {
			return nil, err
		}
		// What isn't executable is the programs' data
		if info.Mode().IsRegular() && info.Mode()&0o111 != 0 {
			commands = append(commands, quote("./"+f.Name()))
		}
	}
	if len(commands) == 0 {
		return nil, fmt.Errorf("%s has no program: an executable file (chmod +x), or a script with a #! line", dir)
	}
	return commands, nil
}

// quote is s as a word of a shell command.
func quote(s string) string {
	if !strings.ContainsFunc(s, func(r rune) bool {
		return !strings.ContainsRune("./-_", r) && (r < '0' || r > '9') && (r < 'a' || r > 'z') && (r < 'A' || r > 'Z')
	}) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func isDir(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.IsDir()
}

// tail is the end of a program's output: enough to see why it failed.
func tail(out []byte) string {
	const most = 2000
	s := strings.TrimSpace(string(out))
	if len(s) > most {
		s = "..." + s[len(s)-most:]
	}
	return s
}
