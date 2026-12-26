// SPDX-License-Identifier: AGPL-3.0-or-later

// Command anarchy-provision is anarchy's root helper (design 2, 3.17): the
// tenant commands that write the root-owned tenant list and tenant files.
// anarchyctl starts it as root in its own sandbox (unit
// anarchy-provision.service, examples/systemd); it refuses any other user.
//
//	anarchy-provision tenant add <name> [--existing-user <user> [--calendar <user>/<collection>]]
//	anarchy-provision tenant show <name>
//	anarchy-provision tenant set <name>    (the new tenant file on stdin)
package main

import (
	"crypto/rand"
	"fmt"
	"io"
	"os"
	"os/user"
	"strconv"

	"github.com/al-maisan/anarchy/internal/provision"
)

const (
	exitOK    = 0
	exitFail  = 1
	exitUsage = 2
	exitUser  = 3
)

// Seams for tests.
var (
	etcDir  = "/etc/anarchy"
	geteuid = os.Geteuid
	getenv  = os.Getenv
	// coreGid is the group of anarchy-core, which reads the files written.
	coreGid = func() (int, error) {
		g, err := user.LookupGroup("anarchy-core")
		if err != nil {
			return 0, err
		}
		return strconv.Atoi(g.Gid)
	}
)

const usage = `usage: anarchy-provision tenant add <name> [--existing-user <user> [--calendar <user>/<collection>]]
       anarchy-provision tenant show <name>
       anarchy-provision tenant set <name> < file`

func main() {
	os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

func run(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) < 3 || args[0] != "tenant" {
		fmt.Fprintln(stderr, usage)
		return exitUsage
	}
	verb, name, rest := args[1], args[2], args[3:]
	var ruser, calendar string
	switch {
	case verb == "add":
		var ok bool
		if ruser, calendar, ok = addFlags(rest); !ok {
			fmt.Fprintln(stderr, usage)
			return exitUsage
		}
	case (verb == "show" || verb == "set") && len(rest) == 0:
	default:
		fmt.Fprintln(stderr, usage)
		return exitUsage
	}
	// The marker comes from the unit's drop-in: without the drop-in there
	// is no sandbox, so the helper fails closed.
	if geteuid() != 0 || getenv("ANARCHY_UNIT") != "anarchy-provision" {
		fmt.Fprintln(stderr, "anarchy-provision: run as root, through anarchyctl (unit anarchy-provision.service with its drop-in)")
		return exitUser
	}
	gid, err := coreGid()
	if err != nil {
		fmt.Fprintln(stderr, "anarchy-provision: group anarchy-core:", err)
		return exitFail
	}
	e := &provision.Env{Etc: etcDir, Gid: gid, Rand: rand.Reader, Out: stdout}
	switch verb {
	case "add":
		err = e.Add(name, ruser, calendar)
	case "show":
		err = e.Show(name)
	default:
		err = e.Set(name, stdin)
	}
	if err != nil {
		fmt.Fprintf(stderr, "anarchy-provision: tenant %s: %v\n", verb, err)
		return exitFail
	}
	return exitOK
}

// addFlags parses the options of add: each at most once, exactly as
// written, with a value that is not empty, --calendar only with
// --existing-user. The values are checked by Add.
func addFlags(a []string) (user, calendar string, ok bool) {
	seen := map[string]bool{}
	for len(a) > 0 {
		if len(a) < 2 || seen[a[0]] || a[1] == "" {
			return "", "", false
		}
		switch a[0] {
		case "--existing-user":
			user = a[1]
		case "--calendar":
			calendar = a[1]
		default:
			return "", "", false
		}
		seen[a[0]] = true
		a = a[2:]
	}
	return user, calendar, calendar == "" || seen["--existing-user"]
}
