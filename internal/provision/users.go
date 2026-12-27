// SPDX-License-Identifier: AGPL-3.0-or-later

package provision

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"

	"github.com/al-maisan/anarchy/internal/core"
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
	b, _, err := readUsers(path)
	if err != nil {
		return nil, err
	}
	return ParseUsers(b)
}

// usersTries bounds the restarts of an edit when the file changed between
// the read and the rename (a hand edit, design 3.17).
const usersTries = 5

// beforeRename is a seam for tests: a hand edit at the worst moment.
var beforeRename func()

// usersEdit is one applied edit of the users file, with the old copy
// (root only) to put back if the test login fails.
type usersEdit struct {
	path, backup string
	uid, gid     int
	mode         os.FileMode
}

// editUsers replaces, adds or removes only the lines of the logins in set
// (login → user:hash line, "" removes it) and keeps every other byte. The
// new file is written next to the old one (temp, fsync, rename) with the
// owner, group and mode of the old one, and must parse before the rename.
// Just before the rename the old file's size, time stamp and inode are
// compared with what was read; on a change it starts again.
func editUsers(path string, set map[string]string) (*usersEdit, error) {
	dir, base := filepath.Dir(path), filepath.Base(path)
	for range usersTries {
		b, st, err := readUsers(path)
		if err != nil {
			return nil, err
		}
		if _, err := ParseUsers(b); err != nil {
			return nil, err
		}
		nb := rewriteUsers(b, set)
		if _, err := ParseUsers(nb); err != nil {
			return nil, fmt.Errorf("users file after the edit: %w", err)
		}
		ed := &usersEdit{path: path, backup: filepath.Join(dir, "."+base+".anarchy-old"),
			uid: int(st.Uid), gid: int(st.Gid), mode: os.FileMode(st.Mode).Perm()}
		// The old copy holds every hash: root only.
		if err := core.WriteAtomic(dir, filepath.Base(ed.backup), b, 0o600, -1); err != nil {
			return nil, fmt.Errorf("users file: old copy: %w", err)
		}
		changed, err := replaceIfSame(path, nb, st, ed)
		if err != nil {
			ed.done()
			return nil, err
		}
		if changed {
			return ed, nil
		}
		ed.done()
	}
	return nil, fmt.Errorf("users file: changed during %d tries; try again", usersTries)
}

// readUsers reads the users file and its stat from the same descriptor.
func readUsers(path string) ([]byte, *syscall.Stat_t, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, fmt.Errorf("users file: %w", err)
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		return nil, nil, fmt.Errorf("users file %s: not a regular file", path)
	}
	b, err := io.ReadAll(io.LimitReader(f, maxUsers+1))
	if err != nil {
		return nil, nil, fmt.Errorf("users file: %w", err)
	}
	if len(b) > maxUsers {
		return nil, nil, fmt.Errorf("users file %s: larger than %d bytes", path, maxUsers)
	}
	return b, fi.Sys().(*syscall.Stat_t), nil
}

// replaceIfSame writes nb to a temp file with the old file's owner, group
// and mode and renames it over path, unless path changed since st was
// taken; then it reports false and leaves path as it is.
func replaceIfSame(path string, nb []byte, st *syscall.Stat_t, ed *usersEdit) (bool, error) {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".anarchy-tmp-*")
	if err != nil {
		return false, fmt.Errorf("users file: %w", err)
	}
	ok := false
	defer func() {
		if !ok {
			_ = os.Remove(tmp.Name()) // the error that stopped the edit is returned
		}
	}()
	// Mode first: after the chown root no longer owns the file, and the
	// sandbox has no CAP_FOWNER.
	err = tmp.Chmod(ed.mode)
	if err == nil {
		err = tmp.Chown(ed.uid, ed.gid)
	}
	if err == nil {
		_, err = tmp.Write(nb)
	}
	if err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return false, fmt.Errorf("users file: %w", err)
	}
	if beforeRename != nil {
		beforeRename()
	}
	var now syscall.Stat_t
	if err := syscall.Lstat(path, &now); err != nil {
		return false, fmt.Errorf("users file: %w", err)
	}
	if now.Size != st.Size || now.Mtim != st.Mtim || now.Ino != st.Ino || now.Dev != st.Dev {
		return false, nil // a hand edit came in: read again
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return false, fmt.Errorf("users file: %w", err)
	}
	ok = true
	return true, syncDir(dir)
}

// restore puts the old copy back with the old owner, group and mode.
func (ed *usersEdit) restore() error {
	f, err := os.OpenFile(ed.backup, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	err = f.Chmod(ed.mode) // mode first, as in replaceIfSame
	if err == nil {
		err = f.Chown(ed.uid, ed.gid)
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(ed.backup, ed.path)
	}
	if err != nil {
		return fmt.Errorf("users file: putting the old copy back: %w", err)
	}
	return syncDir(filepath.Dir(ed.path))
}

// done deletes the old copy.
func (ed *usersEdit) done() { _ = os.Remove(ed.backup) } // a leftover is root-only and replaced by the next edit

// rewriteUsers applies set to the lines of b; lines of other logins,
// comments and blank lines stay as they are. New lines go at the end, in
// sorted order.
func rewriteUsers(b []byte, set map[string]string) []byte {
	seen := map[string]bool{}
	var out []byte
	lines := strings.Split(string(b), "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	for _, l := range lines {
		login, _, isUser := strings.Cut(l, ":")
		if repl, ok := set[login]; isUser && l != "" && l[0] != '#' && ok {
			seen[login] = true
			if repl == "" {
				continue
			}
			l = repl
		}
		out = append(append(out, l...), '\n')
	}
	keys := make([]string, 0, len(set))
	for k := range set {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if !seen[k] && set[k] != "" {
			out = append(append(out, set[k]...), '\n')
		}
	}
	return out
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	err = d.Sync()
	if cerr := d.Close(); err == nil {
		err = cerr
	}
	return err
}
