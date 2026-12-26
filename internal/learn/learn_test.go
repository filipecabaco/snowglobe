package learn

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func write(t *testing.T, name, data string, perm os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte(data), perm); err != nil {
		t.Fatal(err)
	}
}

// fakeVM is a snowglobe-vm that logs its arguments and what its workspace holds: a run teaches its
// --learn file, unless its command has "fail" in it.
func fakeVM(t *testing.T) (vm, log string) {
	t.Helper()
	dir := t.TempDir()
	vm, log = filepath.Join(dir, "vm"), filepath.Join(dir, "log")
	write(t, vm, `#!/bin/sh
echo "$* HV=$ARMLESS_HV" >> '`+log+`'
[ "$1" = run ] || exit 0
[ -f "$4/data.txt" ] && echo "with data" >> '`+log+`'
echo used > "$4/data.txt"
case "$6" in *fail*) echo "no module named numpy"; exit 3 ;; esac
echo learned >> "$8"
`, 0o755)
	return vm, log
}

// A built site, with programs beside it
func builtSite(t *testing.T) string {
	t.Helper()
	site := t.TempDir()
	write(t, filepath.Join(site, "run.json"), "{}", 0o644)
	return site
}

func TestLearnRunsEachProgramOnItsOwnAndMergesWhatTheyTaught(t *testing.T) {
	vm, log := fakeVM(t)
	site, programs := builtSite(t), t.TempDir()
	write(t, filepath.Join(programs, "b.py"), "#!/usr/bin/env python3", 0o755)
	write(t, filepath.Join(programs, "it's a.sh"), "#!/bin/sh", 0o755)
	write(t, filepath.Join(programs, "data.txt"), "data", 0o644) // not a program
	write(t, filepath.Join(programs, "lib", "c.py"), "", 0o755)  // nor what a directory holds
	other := filepath.Join(t.TempDir(), "musl.ext")
	write(t, other, "", 0o644)

	err := Learn(Options{Sources: []string{site, other}, Out: "out.ext", Name: "python", Programs: programs, Run: []string{"python3 -V"}, VM: vm})
	if err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(log)
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	var commands []string
	for _, l := range lines {
		if strings.HasPrefix(l, "run ") {
			if !strings.HasPrefix(l, "run "+site+" --workspace ") || !strings.HasSuffix(l, "HV=0") {
				t.Errorf("a run: %s", l)
			}
			commands = append(commands, l[strings.Index(l, "--cmd ")+6:strings.Index(l, " --learn")])
		}
	}
	if got := strings.Join(commands, "|"); got != `./b.py|'./it'\''s a.sh'|python3 -V` {
		t.Errorf("ran %s", got)
	}
	// Each had its own copy of the programs' files: theirs aren't written to
	if n := strings.Count(string(data), "with data"); n != 3 {
		t.Errorf("%d runs had the data", n)
	}
	if got, _ := os.ReadFile(filepath.Join(programs, "data.txt")); string(got) != "data" {
		t.Errorf("a run wrote to the programs: %q", got)
	}
	last := lines[len(lines)-1]
	if !strings.HasPrefix(last, "learn --out out.ext --name python "+site+" ") || !strings.Contains(last, "taught.ext "+other) {
		t.Errorf("the last call: %s", last)
	}
}

func TestLearnTakesTheProgramsBesideASource(t *testing.T) {
	vm, log := fakeVM(t)
	site := builtSite(t)
	write(t, filepath.Join(site, ProgramsDir, "a.sh"), "#!/bin/sh", 0o755)
	if err := Learn(Options{Sources: []string{site}, Out: "out.ext", VM: vm}); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(log); !strings.Contains(string(data), "--cmd ./a.sh ") {
		t.Errorf("%s", data)
	}
	// With none, what the site's build compiled is all there is
	if err := os.Remove(log); err != nil {
		t.Fatal(err)
	}
	plain := builtSite(t)
	if err := Learn(Options{Sources: []string{plain}, Out: "out.ext", VM: vm}); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(log); !strings.HasPrefix(string(data), "learn --out out.ext "+plain+" HV") {
		t.Errorf("%s", data)
	}
}

func TestLearnStopsAtAProgramThatFailsAndADirectoryWithNone(t *testing.T) {
	vm, log := fakeVM(t)
	err := Learn(Options{Sources: []string{builtSite(t)}, Out: "out.ext", Run: []string{"./fail"}, VM: vm})
	if err == nil || !strings.Contains(err.Error(), "./fail: exit status 3") || !strings.Contains(err.Error(), "no module named numpy") {
		t.Errorf("got %v", err)
	}
	if data, _ := os.ReadFile(log); strings.Contains(string(data), "learn --out") {
		t.Error("an extender was made all the same")
	}
	programs := t.TempDir()
	write(t, filepath.Join(programs, "a.py"), "", 0o644)
	err = Learn(Options{Sources: []string{builtSite(t)}, Out: "out.ext", Programs: programs, VM: vm})
	if err == nil || !strings.Contains(err.Error(), "chmod +x") {
		t.Errorf("got %v", err)
	}
}
