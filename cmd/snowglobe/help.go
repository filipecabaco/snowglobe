package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"slices"
	"strings"
)

// synopsis is what the usage says of a command ("build", "service add"): its lines, or those of
// its first word, and for build its flags too. Empty for a command the usage doesn't have.
func synopsis(cmd string) string {
	lines := strings.Split(usage, "\n")
	flags := slices.Index(lines, "Build flags:")
	for name := cmd; name != ""; {
		var out []string
		in := false
		for _, l := range lines[:flags] {
			switch rest, ok := strings.CutPrefix(l, "  snowglobe "); {
			case ok:
				in = strings.HasPrefix(rest+" ", name+" ")
			case !strings.HasPrefix(l, "    "):
				in = false
			}
			if in {
				out = append(out, l)
			}
		}
		if len(out) > 0 {
			if name == "build" {
				end := slices.IndexFunc(lines[flags:], func(l string) bool { return l == "" })
				out = append(append(out, ""), lines[flags:flags+end]...)
			}
			return "Usage:\n" + strings.Join(out, "\n") + "\n"
		}
		i := strings.LastIndex(name, " ")
		name = name[:max(i, 0)]
	}
	return ""
}

// askedHelp is the command args ask for the help of, or "": -h, --help or help before any "--".
// What follows exec, sh and submit's first word is the guest's command, flags and all, and what
// follows vm is snowglobe-vm's.
func askedHelp(args []string) string {
	cmd, rest := args[0], args[1:]
	words := func(rest []string) string {
		name := cmd
		if len(rest) > 0 && !strings.HasPrefix(rest[0], "-") && synopsis(cmd+" "+rest[0]) != synopsis(cmd) {
			name += " " + rest[0]
		}
		return name
	}
	switch cmd {
	case "vm", "help", "-h", "--help":
		return ""
	case "exec", "sh", "submit":
		rest = rest[:min(len(rest), 1)]
	}
	for _, a := range rest {
		switch a {
		case "--":
			return ""
		case "-h", "-help", "--help":
			return words(args[1:])
		}
	}
	return ""
}

// usageError is a command line that doesn't parse: printed with its command's synopsis.
type usageError struct {
	err error
	cmd string
}

func (e usageError) Error() string { return e.err.Error() }
func (e usageError) Unwrap() error { return e.err }

// colored says whether what goes to f may carry colour codes: a terminal, unless NO_COLOR.
func colored(f *os.File) bool {
	fi, err := f.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0 && os.Getenv("NO_COLOR") == ""
}

// fail prints err, and for a command line that doesn't parse how the command goes, and returns
// the exit status.
func fail(err error) int {
	if errors.Is(err, flag.ErrHelp) {
		if e, ok := errors.AsType[usageError](err); ok {
			fmt.Print(synopsis(e.cmd))
			return 0
		}
	}
	prefix := "error:"
	if colored(os.Stderr) {
		prefix = "\033[31merror:\033[0m"
	}
	fmt.Fprintf(os.Stderr, "%s %v\n", prefix, err)
	if e, ok := errors.AsType[usageError](err); ok {
		fmt.Fprint(os.Stderr, "\n"+synopsis(e.cmd))
	}
	return 1
}
