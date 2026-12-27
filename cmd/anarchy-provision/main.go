// SPDX-License-Identifier: AGPL-3.0-or-later

// Command anarchy-provision is anarchy's root helper (design 2, 3.17): the
// tenant commands that write the root-owned tenant list, tenant files and
// credentials and Radicale's users file, and the live probe.
// anarchyctl starts it as root in its own sandbox (unit
// anarchy-provision-<pid>.service, examples/systemd); it refuses any other user.
//
//	anarchy-provision tenant add <name> [--existing-user <user> [--calendar <user>/<collection>]]
//	anarchy-provision tenant add <full name> --resume
//	anarchy-provision tenant show <name>
//	anarchy-provision tenant set <name>    (the new tenant file on stdin)
//	anarchy-provision probe                (the live probe; anarchyctl check runs it)
package main

import (
	"crypto/rand"
	"fmt"
	"io"
	"os"
	"os/user"
	"strconv"
	"time"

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
	// lockWait + provision.RunLimit stays under the unit's RuntimeMaxSec=10min
	// (examples/scripts/anarchyctl), so a late waiter is not killed mid-run.
	lockWait = 4 * time.Minute
	getenv   = os.Getenv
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
       anarchy-provision tenant add <full name> --resume
       anarchy-provision tenant show <name>
       anarchy-provision tenant set <name> < file
       anarchy-provision probe`

func main() {
	os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

func run(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	var verb, name string
	var rest []string
	switch {
	case len(args) == 1 && args[0] == "probe":
		verb = "probe"
	case len(args) >= 3 && args[0] == "tenant":
		verb, name, rest = args[1], args[2], args[3:]
	default:
		fmt.Fprintln(stderr, usage)
		return exitUsage
	}
	var ruser, calendar string
	switch {
	case verb == "probe":
	case verb == "add" && len(rest) == 1 && rest[0] == "--resume":
		verb = "resume"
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
		fmt.Fprintln(stderr, "anarchy-provision: run as root, through anarchyctl (unit anarchy-provision-<pid>.service with its drop-in)")
		return exitUser
	}
	gid, err := coreGid()
	if err != nil {
		fmt.Fprintln(stderr, "anarchy-provision: group anarchy-core:", err)
		return exitFail
	}
	e := &provision.Env{Etc: etcDir, Gid: gid, Rand: rand.Reader, Out: stdout, Log: stderr, LockWait: lockWait}
	switch verb {
	case "probe":
		err = e.Probe()
	case "resume":
		err = e.Resume(name)
	case "add":
		err = e.Add(name, ruser, calendar)
	case "show":
		err = e.Show(name)
	default:
		err = e.Set(name, stdin)
	}
	if err != nil {
		label := map[string]string{"probe": "probe", "resume": "tenant add --resume"}[verb]
		if label == "" {
			label = "tenant " + verb
		}
		fmt.Fprintf(stderr, "anarchy-provision: %s: %v\n", label, err)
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
