// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/al-maisan/anarchy/internal/coreapp"
	"github.com/al-maisan/anarchy/internal/fields"
)

// stdin is os.Stdin; tests replace it.
var stdin io.Reader = os.Stdin

// maxAddrLine is the longest address line: an address (fields.Address:
// at most 254 bytes) and one LF.
const maxAddrLine = 254 + 1

// runNoMail is `anarchy nomail --remove -` (design 3.18): it reads one
// address from stdin, never from an argument (argv shows in sudo's log,
// the process list, the unit's ExecStart and shell history), then under
// core's lock takes it off the never-mail list (its keyed hash, so every
// spelling of it). The address is never printed. Started by root through
// anarchyctl, as anarchy-core.
func runNoMail(args []string, stdout, stderr io.Writer) int {
	if len(args) != 2 || args[0] != "--remove" || args[1] != "-" {
		io.WriteString(stderr, "usage: printf '%s\\n' \"$address\" | anarchy nomail --remove - (the address on stdin, never as an argument)\n")
		return exitUsage
	}
	// Read before the lock: a slow stdin must not hold core's lock.
	addr, err := readAddress(stdin)
	if err != nil {
		fmt.Fprintln(stderr, "anarchy nomail: stdin:", err)
		return exitUsage
	}
	return withLock("nomail", stderr, func(state string) error {
		app, err := cliCore(state)
		if err != nil {
			return err
		}
		switch ok, err := coreapp.RemoveNoMail(state, app.NoMail, addr); {
		case err != nil:
			return fmt.Errorf("never-mail list: %w", err)
		case !ok:
			return errors.New("the address is not on the never-mail list; nothing changed")
		}
		fmt.Fprintln(stdout, "anarchy nomail: the address (every spelling of it) is off the never-mail list; guest mails to it go out again")
		return nil
	})
}

// readAddress reads one address line, to the end of r: at most
// maxAddrLine bytes, one optional LF at the end, no other control
// character (CR, NUL, ...), not empty, then fields.Address (only a bare
// address can be on the list: intake refuses any other). Its errors never
// hold the input.
func readAddress(r io.Reader) (string, error) {
	b, err := io.ReadAll(io.LimitReader(r, maxAddrLine+1))
	switch {
	case err != nil:
		return "", errors.New("unreadable")
	case len(b) > maxAddrLine:
		return "", fmt.Errorf("longer than %d bytes", maxAddrLine)
	}
	b = bytes.TrimSuffix(b, []byte("\n"))
	switch {
	case len(b) == 0:
		return "", errors.New("empty")
	case bytes.IndexByte(b, '\n') >= 0:
		return "", errors.New("more than one line")
	case bytes.ContainsFunc(b, func(r rune) bool { return r < 0x20 || r == 0x7f }):
		return "", errors.New("control character")
	case fields.Address(string(b)) != nil:
		return "", errors.New("not one bare email address")
	}
	return string(b), nil
}
