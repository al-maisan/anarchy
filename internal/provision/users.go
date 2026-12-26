// SPDX-License-Identifier: AGPL-3.0-or-later

package provision

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"strings"
	"syscall"
)

// maxUsers caps a read of Radicale's users file: 100 tenants make 200
// lines of about 80 bytes; the operator's own users fit many times over.
const maxUsers = 1 << 20

// ParseUsers parses Radicale's users file (htpasswd, one user:hash per
// line) and returns its logins, keyed in lower case, each as written. Radicale 3.5.3 skips blank
// lines and lines starting with # (after leading white space), splits at
// the first colon, refuses an empty login or hash and a repeated login,
// and may lower-case logins (lc_username). The rules here are stricter, so
// no line can mean one thing to Radicale and another here: printable ASCII
// and \n only (Python also ends lines at \r and treats more characters as
// white space than Go does), no leading white space, logins repeated even
// in another case are refused.
func ParseUsers(b []byte) (map[string]string, error) {
	users := map[string]string{}
	for i, line := range bytes.Split(b, []byte("\n")) {
		n := i + 1
		for _, c := range line {
			if c < 0x20 || c > 0x7e {
				return nil, fmt.Errorf("users file: line %d: only printable ASCII", n)
			}
		}
		switch {
		case len(line) == 0 || line[0] == '#':
			continue
		case line[0] == ' ':
			return nil, fmt.Errorf("users file: line %d: starts with a space", n)
		}
		login, hash, ok := strings.Cut(string(line), ":")
		if !ok || login == "" || hash == "" {
			return nil, fmt.Errorf("users file: line %d: want <login>:<hash>", n)
		}
		l := strings.ToLower(login)
		if _, ok := users[l]; ok {
			return nil, fmt.Errorf("users file: line %d: a login repeated (Radicale takes the first)", n)
		}
		users[l] = login
	}
	return users, nil
}

// loadUsers reads and parses the users file at path: a regular file, not
// a symlink, at most maxUsers bytes.
func loadUsers(path string) (map[string]string, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, fmt.Errorf("users file: %w", err)
	}
	defer f.Close()
	if fi, err := f.Stat(); err != nil || !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("users file %s: not a regular file", path)
	}
	b, err := io.ReadAll(io.LimitReader(f, maxUsers+1))
	if err != nil {
		return nil, fmt.Errorf("users file: %w", err)
	}
	if len(b) > maxUsers {
		return nil, fmt.Errorf("users file %s: larger than %d bytes", path, maxUsers)
	}
	return ParseUsers(b)
}
