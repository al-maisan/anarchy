// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/al-maisan/anarchy/internal/provision"
)

// Bad command lines are refused with the usage before anything else;
// so is every user but root, and nothing is created.
func TestRunRefused(t *testing.T) {
	etc := t.TempDir()
	old, oldEuid, oldGid := etcDir, geteuid, coreGid
	t.Cleanup(func() { etcDir, geteuid, coreGid = old, oldEuid, oldGid })
	etcDir = etc
	calls := 0
	coreGid = func() (int, error) { calls++; return os.Getgid(), nil }
	for _, c := range []struct {
		args []string
		code int
		want string
	}{
		{nil, exitUsage, "usage:"},
		{[]string{"tenant"}, exitUsage, "usage:"},
		{[]string{"tenant", "add"}, exitUsage, "usage:"},
		{[]string{"tenants", "add", "ben"}, exitUsage, "usage:"},
		{[]string{"tenant", "delete", "ben"}, exitUsage, "usage:"},
		{[]string{"tenant", "show", "ben", "x"}, exitUsage, "usage:"},
		{[]string{"tenant", "set", "ben", "x"}, exitUsage, "usage:"},
		{[]string{"tenant", "add", "ben", "--existing-user"}, exitUsage, "usage:"},
		{[]string{"tenant", "add", "ben", "--existing-user=op_1"}, exitUsage, "usage:"},
		{[]string{"tenant", "add", "ben", "-existing-user", "op_1"}, exitUsage, "usage:"},
		{[]string{"tenant", "add", "ben", "--existing-user", "op_1", "--existing-user", "op_2"}, exitUsage, "usage:"},
		{[]string{"tenant", "add", "ben", "--calendar", "op_1/c"}, exitUsage, "usage:"},
		{[]string{"tenant", "add", "ben", "--calendar", "op_1/c", "--calendar", "op_1/d", "--existing-user", "op_1"}, exitUsage, "usage:"},
		{[]string{"tenant", "add", "ben", "--remove-account", "x"}, exitUsage, "usage:"},
		{[]string{"probe", "x"}, exitUsage, "usage:"},
		{[]string{"tenant", "probe"}, exitUsage, "usage:"},
		{[]string{"tenant", "add", "ben-a1b2c3", "--resume", "x"}, exitUsage, "usage:"},
		{[]string{"tenant", "add", "ben-a1b2c3", "--resume", "--existing-user", "op_1"}, exitUsage, "usage:"},
		{[]string{"tenant", "add", "ben-a1b2c3", "--Resume"}, exitUsage, "usage:"},
		{[]string{"probe"}, exitUser, "run as root"},
		{[]string{"tenant", "add", "ben-a1b2c3", "--resume"}, exitUser, "run as root"},
		{[]string{"tenant", "add", "ben"}, exitUser, "run as root"},
		{[]string{"tenant", "show", "ben"}, exitUser, "run as root"},
		{[]string{"tenant", "set", "ben"}, exitUser, "run as root"},
	} {
		geteuid = func() int { return 1000 }
		var out, errb bytes.Buffer
		if code := run(c.args, strings.NewReader(""), &out, &errb); code != c.code || !strings.Contains(errb.String(), c.want) || out.Len() != 0 {
			t.Errorf("%q: exit %d, stderr %q", c.args, code, errb.String())
		}
	}
	// Root without the unit's marker (no drop-in, no sandbox): refused.
	geteuid = func() int { return 0 }
	for _, env := range []string{"", "anarchy-cli", "anarchy-provision "} {
		t.Setenv("ANARCHY_UNIT", env)
		var out, errb bytes.Buffer
		if code := run([]string{"tenant", "show", "ben"}, nil, &out, &errb); code != exitUser || !strings.Contains(errb.String(), "unit anarchy-provision-<pid>.service with its drop-in") {
			t.Errorf("marker %q: exit %d, stderr %q", env, code, errb.String())
		}
	}
	if calls != 0 {
		t.Error("work began before the checks")
	}
	if es, _ := os.ReadDir(etc); len(es) != 0 {
		t.Errorf("created %v", es)
	}
}

func TestRunAsRoot(t *testing.T) {
	old, oldEuid, oldGid := etcDir, geteuid, coreGid
	t.Cleanup(func() { etcDir, geteuid, coreGid = old, oldEuid, oldGid })
	etcDir = t.TempDir()
	geteuid = func() int { return 0 }
	t.Setenv("ANARCHY_UNIT", "anarchy-provision")
	coreGid = func() (int, error) { return 0, errors.New("no such group") }
	var out, errb bytes.Buffer
	if code := run([]string{"tenant", "show", "ben-a1b2c3"}, nil, &out, &errb); code != exitFail || !strings.Contains(errb.String(), "group anarchy-core: no such group") {
		t.Errorf("exit %d, stderr %q", code, errb.String())
	}
	// Errors of the work come back under the verb, exit 1.
	coreGid = func() (int, error) { return os.Getgid(), nil }
	errb.Reset()
	if code := run([]string{"tenant", "show", "ben-a1b2c3"}, nil, &out, &errb); code != exitFail || !strings.Contains(errb.String(), "anarchy-provision: tenant show: main config") {
		t.Errorf("exit %d, stderr %q", code, errb.String())
	}
	if _, err := os.Stat(filepath.Join(etcDir, "tenants.list")); err == nil {
		t.Error("show wrote the list")
	}
}

func TestAddFlags(t *testing.T) {
	for _, c := range []struct {
		in        []string
		user, cal string
		ok        bool
	}{
		{nil, "", "", true},
		{[]string{"--existing-user", "op_1"}, "op_1", "", true},
		{[]string{"--existing-user", "op_1", "--calendar", "op_1/c"}, "op_1", "op_1/c", true},
		{[]string{"--calendar", "op_1/c", "--existing-user", "op_1"}, "op_1", "op_1/c", true},
		{[]string{"--existing-user", ""}, "", "", false},
		{[]string{"--calendar", ""}, "", "", false},
		{[]string{"--existing-user", "", "--calendar", "x/c"}, "", "", false},
	} {
		u, cal, ok := addFlags(c.in)
		if ok != c.ok || ok && (u != c.user || cal != c.cal) {
			t.Errorf("%q: %q %q %v", c.in, u, cal, ok)
		}
	}
}

// A run that waited for the lock as long as allowed still has its whole
// CalDAV budget before the unit's RuntimeMaxSec (examples/scripts/anarchyctl).
func TestLockWaitFitsUnit(t *testing.T) {
	b, err := os.ReadFile("../../examples/scripts/anarchyctl")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`RuntimeMaxSec=(\d+)min`).FindSubmatch(b)
	if m == nil {
		t.Fatal("anarchyctl sets no RuntimeMaxSec=<n>min")
	}
	n, _ := strconv.Atoi(string(m[1]))
	if lockWait+provision.RunLimit >= time.Duration(n)*time.Minute {
		t.Errorf("lockWait %v + RunLimit %v is not under RuntimeMaxSec %dmin", lockWait, provision.RunLimit, n)
	}
}
