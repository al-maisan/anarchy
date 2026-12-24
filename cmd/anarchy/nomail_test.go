// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/al-maisan/anarchy/internal/core"
	"github.com/al-maisan/anarchy/internal/keys"
)

// putNoMail writes the never-mail list of state with the addresses,
// hashed with coreEnv's key, and returns the file's bytes.
func putNoMail(t *testing.T, state string, addrs ...string) []byte {
	t.Helper()
	nm, err := keys.NewNoMail([]byte(strings.Repeat("k", 32)))
	if err != nil {
		t.Fatal(err)
	}
	hs := []string{}
	for _, a := range addrs {
		hs = append(hs, nm.ListHash(a))
	}
	b, _ := json.Marshal(map[string][]string{"hashes": hs})
	if err := os.WriteFile(filepath.Join(state, "nomail.json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
	return b
}

// feed makes s the stdin of the next runNoMail.
func feed(t *testing.T, s string) {
	t.Helper()
	old := stdin
	stdin = strings.NewReader(s)
	t.Cleanup(func() { stdin = old })
}

func readNoMail(t *testing.T, state string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(state, "nomail.json"))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// nomail --remove takes the address off under any spelling, keeps the
// other entries and never prints the address.
func TestNoMailCommand(t *testing.T) {
	_, _, state := coreEnv(t)
	putNoMail(t, state, "guest@gmail.com", "other@example.net")
	want := putNoMail(t, state, "other@example.net")
	putNoMail(t, state, "guest@gmail.com", "other@example.net")
	var out, errb bytes.Buffer
	feed(t, "G.uest+x@GoogleMail.com\n")
	if code := runNoMail([]string{"--remove", "-"}, &out, &errb); code != exitOK ||
		!strings.Contains(out.String(), "is off the never-mail list") {
		t.Fatalf("code %d, out %q, err %q", code, out.String(), errb.String())
	}
	if got := readNoMail(t, state); !bytes.Equal(got, want) {
		t.Errorf("list %s, want %s", got, want)
	}
	if s := strings.ToLower(out.String() + errb.String()); strings.Contains(s, "g.uest") || strings.Contains(s, "googlemail") {
		t.Errorf("the address is printed: %q", s)
	}
}

// endless is a reader that never ends; n counts the bytes read.
type endless struct{ n int }

func (e *endless) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = 'g'
	}
	e.n += len(p)
	if e.n > 1<<20 {
		return len(p), errors.New("read past the cap")
	}
	return len(p), nil
}

// The address line on stdin: each refusal by its rule, the input never
// printed; at most one LF, only at the end.
func TestReadAddress(t *testing.T) {
	const a = "guest@example.net"
	for _, in := range []string{a, a + "\n", strings.Repeat("g", 242) + "@example.net\n"} {
		if got, err := readAddress(strings.NewReader(in)); err != nil || got != strings.TrimSuffix(in, "\n") {
			t.Errorf("%q: %q %v", in, got, err)
		}
	}
	for _, c := range []struct{ in, rule string }{
		{"", "empty"}, {"\n", "empty"}, {"\n\n", "more than one line"},
		{a + "\n\n", "more than one line"}, {a + "\n" + a, "more than one line"}, {a + "\n" + a + "\n", "more than one line"},
		{"\n" + a, "more than one line"}, {a + "\r\n", "control character"}, {a + "\r", "control character"},
		{"gu\x00est@example.net", "control character"}, {a + "\x00", "control character"}, {"gu\test@example.net", "control character"},
		{"gu\x7fest@example.net", "control character"}, {"gu\x1best@example.net", "control character"},
		{strings.Repeat("g", 243) + "@example.net\n", "longer than 255 bytes"},
		{strings.Repeat("g", 243) + "@example.net", "not one bare email address"},
		{strings.Repeat("g", 1<<20), "longer than 255 bytes"},
		{"guest", "not one bare email address"}, {" " + a, "not one bare email address"}, {a + " ", "not one bare email address"},
		{"Guest <" + a + ">", "not one bare email address"}, {"<" + a + ">", "not one bare email address"},
		{"guest@localhost", "not one bare email address"}, {"guest@127.0.0.1", "not one bare email address"},
		{"guest@[127.0.0.1]", "not one bare email address"}, {"guest@exämple.net", "not one bare email address"},
		{"\xff@example.net", "not one bare email address"}, {"\"g u\"@example.net", "not one bare email address"},
		{a + "," + a, "not one bare email address"},
	} {
		got, err := readAddress(strings.NewReader(c.in))
		if got != "" || err == nil || err.Error() != c.rule {
			t.Errorf("%q: %q %v, want %q", c.in, got, err, c.rule)
		}
	}
	// An endless stdin: read only up to the cap, then refused.
	r := &endless{}
	if _, err := readAddress(r); err == nil || err.Error() != "longer than 255 bytes" || r.n > maxAddrLine+1 {
		t.Errorf("endless stdin: %v, %d bytes read", err, r.n)
	}
	if _, err := readAddress(iotest.ErrReader(errors.New(a))); err == nil || strings.Contains(err.Error(), a) {
		t.Errorf("read error: %v", err)
	}
}

// What nomail --remove refuses, each by its rule: the list is left as it
// was and the address is never printed.
func TestNoMailCommandRefused(t *testing.T) {
	const a = "guest@example.net"
	quiet := func(name, s string, args []string) { // args[1] is the address
		t.Helper()
		if len(args) > 1 && strings.Contains(args[1], "@") && strings.Contains(s, strings.TrimSpace(args[1])) {
			t.Errorf("%s: the address is printed: %q", name, s)
		}
	}
	// Any other form, an address as an argument included: usage, stdin
	// not read.
	for _, args := range [][]string{nil, {"--remove"}, {a}, {"--remove", a}, {"--remove", "-", a}, {"--remove", "-", "-"},
		{"--add", "-"}, {"--remove=-"}, {"-remove", "-"}, {"--remove", "--"}, {"--remove", ""}, {"--remove", " -"}, {"-", "--remove"}} {
		feed(t, a+"\n")
		var out, errb bytes.Buffer
		if code := runNoMail(args, &out, &errb); code != exitUsage || !strings.Contains(errb.String(), "never as an argument") {
			t.Errorf("%q: code %d, err %q", args, code, errb.String())
		}
		quiet("usage", out.String()+errb.String(), args)
		if n, _ := stdin.(*strings.Reader); n.Len() == 0 {
			t.Errorf("%q: stdin read", args)
		}
	}

	_, creds, state := coreEnv(t)
	refused := func(name, part string) {
		t.Helper()
		before, _ := os.ReadFile(filepath.Join(state, "nomail.json"))
		var out, errb bytes.Buffer
		feed(t, a+"\n")
		if code := runNoMail([]string{"--remove", "-"}, &out, &errb); code != 1 || !strings.Contains(errb.String(), part) || out.Len() != 0 {
			t.Errorf("%s: code %d, out %q, err %q, want %q", name, code, out.String(), errb.String(), part)
		}
		if after, _ := os.ReadFile(filepath.Join(state, "nomail.json")); !bytes.Equal(before, after) {
			t.Errorf("%s: the list changed", name)
		}
		quiet(name, out.String()+errb.String(), []string{"-", a})
	}

	refused("no list", "not on the never-mail list; nothing changed")
	if _, err := os.Stat(filepath.Join(state, "nomail.json")); !os.IsNotExist(err) {
		t.Errorf("no list: a list was written: %v", err)
	}
	putNoMail(t, state, "other@example.net")
	refused("not on the list", "not on the never-mail list; nothing changed")
	putNoMail(t, state, "other@example.net", a)

	unlock, err := core.Lock(filepath.Join(state, "lock"))
	if err != nil {
		t.Fatal(err)
	}
	refused("lock held", "core lock held")
	// A bad line is refused before the lock is tried.
	for in, rule := range map[string]string{"": "empty", a + "\r\n": "control character", "secret-" + a + "\n" + a + "\n": "more than one line"} {
		feed(t, in)
		var out, errb bytes.Buffer
		if code := runNoMail([]string{"--remove", "-"}, &out, &errb); code != exitUsage || out.Len() != 0 ||
			errb.String() != "anarchy nomail: stdin: "+rule+"\n" {
			t.Errorf("%q: code %d, err %q, want %q", in, code, errb.String(), rule)
		}
	}
	unlock()

	t.Setenv("CREDENTIALS_DIRECTORY", "rel")
	refused("relative credentials", "CREDENTIALS_DIRECTORY must be an absolute path")
	t.Setenv("CREDENTIALS_DIRECTORY", creds)

	key, _ := os.ReadFile(filepath.Join(creds, "nomail.key"))
	os.Remove(filepath.Join(creds, "nomail.key"))
	refused("key missing", "nomail.key is missing")
	os.WriteFile(filepath.Join(creds, "nomail.key"), key[:31], 0o600)
	refused("key short", "nomail.key: want exactly 32 bytes")
	os.WriteFile(filepath.Join(creds, "nomail.key"), key, 0o600)

	os.WriteFile(filepath.Join(state, "nomail.json"), []byte(`{"hashes":["xyz"]}`), 0o600)
	refused("malformed list", "nomail.json is malformed")
	os.Symlink("nomail.json", filepath.Join(state, "nomail-link"))
	os.Rename(filepath.Join(state, "nomail-link"), filepath.Join(state, "nomail.json"))
	refused("symlinked list", "too many levels of symbolic links")
}
