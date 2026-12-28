// SPDX-License-Identifier: AGPL-3.0-or-later

// Command anarchy is the single binary of anarchy. The subcommand is chosen
// before anything else runs (design 2), so e.g. `api` never loads the code
// paths or credentials of `core`.
package main

import (
	"fmt"
	"io"
	"os"
	"runtime"
	"sort"
	"strings"

	"github.com/al-maisan/anarchy/internal/buildinfo"
)

// command runs one subcommand and returns the process exit code.
type command func(args []string, stdout, stderr io.Writer) int

// commands lists the subcommands. Each later one (check, …) is added
// here by the issue that implements it.
var commands = map[string]command{
	"version": runVersion,
	"api":     runAPI,
	"check":   runCheck,
	"resume":  runResume,
	"migrate": runMigrate,
	"cancel":  runCancel,
	"nomail":  runNoMail,
	"tenant":  runTenant,
	"core":    runCore,
	"warm":    runWarm,
}

const (
	exitOK    = 0
	exitUsage = 2
	exitRoot  = 3
)

// geteuid is os.Geteuid; tests replace it.
var geteuid = os.Geteuid

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		usage(stderr)
		return exitUsage
	}
	cmd, ok := commands[args[0]]
	if !ok {
		fmt.Fprintln(stderr, "anarchy: unknown subcommand")
		usage(stderr)
		return exitUsage
	}
	// No subcommand but version runs as root (design 3.12): root starts
	// the CLI through anarchyctl as anarchy-core, so no root-owned file
	// appears in core's state; the services have their own users.
	if args[0] != "version" && geteuid() == 0 {
		fmt.Fprintln(stderr, "anarchy: refusing to run as root; use anarchyctl")
		return exitRoot
	}
	return cmd(args[1:], stdout, stderr)
}

func usage(w io.Writer) {
	names := make([]string, 0, len(commands))
	for n := range commands {
		names = append(names, n)
	}
	sort.Strings(names)
	fmt.Fprintf(w, "usage: anarchy <subcommand> [args]\nsubcommands: %s\n", strings.Join(names, ", "))
}

func runVersion(args []string, stdout, stderr io.Writer) int {
	if len(args) != 0 {
		fmt.Fprintln(stderr, "usage: anarchy version")
		return exitUsage
	}
	fmt.Fprintf(stdout, "anarchy %s, %s\n", buildinfo.Get(), runtime.Version())
	return exitOK
}
