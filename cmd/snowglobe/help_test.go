package main

import (
	"strings"
	"testing"
)

func TestHelpIsTheCommandsOwnAndNeedsNothing(t *testing.T) {
	isolated(t)
	for args, want := range map[string]string{
		"build -h":                "snowglobe build <dockerfile dir | image>",
		"build alpine --help":     "--build-arg",
		"template --help":         "snowglobe template add",
		"snapshot save -h":        "snowglobe snapshot save <machine>",
		"service add x -help":     "snowglobe service add <name>",
		"ports check -h":          "snowglobe ports check <port>",
		"stop -h":                 "snowglobe stop <name>",
		"ps --help":               "snowglobe ps",
		"sh --help":               "snowglobe sh <name>",
		"help up":                 "snowglobe up <template>",
		"help service add":        "snowglobe service add <name>",
		"ui -h":                   "snowglobe ui [--port 7777]",
		"daemon stop --help":      "snowglobe daemon stop",
		"supervisor add x -h":     "snowglobe supervisor add <name>",
		"template ls --help":      "snowglobe template add",
		"health service x --help": "snowglobe health service",
	} {
		code, out, errOut := cli(t, strings.Fields(args)...)
		if code != 0 || errOut != "" || !strings.HasPrefix(out, "Usage:\n") || !strings.Contains(out, want) || strings.Count(out, "\n") > 90 {
			t.Errorf("snowglobe %s: exit %d, %q %q", args, code, out, errOut)
		}
	}
	// The guest command's own flags are not ours
	if code, _, errOut := cli(t, "exec", "web", "ls", "-h"); code != 1 || !strings.Contains(errOut, "no instance called web") {
		t.Errorf("exec's command: %d %q", code, errOut)
	}
}

func TestABadFlagIsSaidOnceWithItsCommandsSynopsis(t *testing.T) {
	isolated(t)
	for _, args := range [][]string{{"build", "--bogus", "x"}, {"up", "--bogus"}, {"ps", "--bogus"}, {"build"}} {
		code, out, errOut := cli(t, args...)
		// (Piped, so without colour)
		if code != 1 || out != "" || !strings.HasPrefix(errOut, "error: ") || strings.Count(errOut, "error:") != 1 ||
			!strings.Contains(errOut, "Usage:\n  snowglobe "+args[0]) || strings.Contains(errOut, "snowglobe serve [dir]") {
			t.Errorf("snowglobe %v: exit %d, %q %q", args, code, out, errOut)
		}
	}
}
