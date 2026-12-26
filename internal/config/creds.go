// SPDX-License-Identifier: AGPL-3.0-or-later

package config

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
)

// Credentials are the secrets of anarchy-core, from the systemd credential
// directory ($CREDENTIALS_DIRECTORY, LoadCredential=). File names:
//
//	master_<epoch>        32 bytes each; the highest epoch is the current one
//	                      (LoadCredential=master:<dir> loads a directory
//	                      with one file per epoch, named by its number)
//	nomail.key            32 bytes, the never-mail key (not rotated)
//	sync.key              32 bytes, shared with anarchy-api
//	smtp.user             one line
//	smtp.password         one line
//	radicale_svc_<user>   one line, the service password of a Radicale user
//	                      (LoadCredential=radicale:<dir> loads a directory
//	                      with files svc_<user>)
//
// Any other file is refused. Values are never logged.
type Credentials struct {
	Masters      map[int][]byte
	Current      int
	NoMail       []byte
	Sync         []byte
	SMTPUser     string
	SMTPPassword string
	Service      map[string]string // Radicale user → service password
}

const keySize = 32

var (
	masterRe  = regexp.MustCompile(`^master_([1-9][0-9]{0,8})$`)
	serviceRe = regexp.MustCompile(`^radicale_svc_([a-z0-9_-]{3,64})$`)
)

// ServiceError is a service password file that does not load. Its text
// names the file, and so the tenant: an operator command prints it as it
// is; core's log, which never names a tenant (design 3.14), prints the
// tenant's label and Err.
type ServiceError struct {
	User string // the Radicale user, a tenant name
	Err  error  // what is wrong; it names neither the tenant nor a path
}

func (e *ServiceError) Error() string {
	return "credential radicale_svc_" + e.User + ": " + fmt.Sprint(e.Err)
}

func (e *ServiceError) Unwrap() error { return e.Err }

// UnknownFileError is a file in the credentials directory that is no
// credential. Its name is the operator's and can hold a tenant name (a
// mis-named service password file): an operator command prints it as it
// is; core's log prints a fixed text.
type UnknownFileError struct{ Name string }

func (e *UnknownFileError) Error() string { return fmt.Sprintf("credentials: unknown file %q", e.Name) }

// readCred reads one credential file. Its errors name neither the file
// nor its path (the callers add the name): a file name can hold a tenant
// name.
func readCred(dir, name string) ([]byte, error) {
	f, err := os.OpenFile(filepath.Join(dir, name), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		if pe, ok := errors.AsType[*fs.PathError](err); ok {
			return nil, fmt.Errorf("cannot open: %w", pe.Err) // the cause without the path
		}
		return nil, errors.New("cannot open")
	}
	defer f.Close()
	if fi, err := f.Stat(); err != nil || !fi.Mode().IsRegular() {
		return nil, errors.New("not a regular file")
	}
	b, err := io.ReadAll(io.LimitReader(f, 4097))
	if err != nil || len(b) > 4096 {
		return nil, errors.New("unreadable or too large")
	}
	return b, nil
}

// keyOf is the 32-byte key in b.
func keyOf(b []byte, err error) ([]byte, error) {
	if err == nil && len(b) != keySize {
		err = fmt.Errorf("want exactly %d bytes", keySize)
	}
	return b, err
}

// lineOf is the one line in b.
func lineOf(b []byte, err error) (string, error) {
	if err != nil {
		return "", err
	}
	s := strings.TrimSuffix(string(b), "\n")
	if s == "" || strings.ContainsAny(s, "\r\n\x00") {
		return "", errors.New("want one non-empty line")
	}
	return s, nil
}

func key(dir, name string) ([]byte, error) {
	b, err := keyOf(readCred(dir, name))
	if err != nil {
		return nil, fmt.Errorf("credential %s: %w", name, err)
	}
	return b, nil
}

func line(dir, name string) (string, error) {
	s, err := lineOf(readCred(dir, name))
	if err != nil {
		return "", fmt.Errorf("credential %s: %w", name, err)
	}
	return s, nil
}

// NoMailKey reads only the never-mail key: core needs it for a tenant's
// label when the other credentials do not load.
func NoMailKey(dir string) ([]byte, error) { return key(dir, "nomail.key") }

// LoadCoreCredentials reads anarchy-core's credentials. replaceAll is true
// while the record of `anarchyctl keys replace-all` exists; then four master
// keys are allowed instead of three (design 3.13).
func LoadCoreCredentials(dir string, replaceAll bool) (*Credentials, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("credentials: %w", err)
	}
	c := &Credentials{Masters: map[int][]byte{}, Service: map[string]string{}}
	have := map[string]bool{}
	for _, e := range entries {
		n := e.Name()
		have[n] = true
		switch m, s := masterRe.FindStringSubmatch(n), serviceRe.FindStringSubmatch(n); {
		case m != nil:
			epoch, _ := strconv.Atoi(m[1]) // masterRe: at most 9 digits
			if c.Masters[epoch], err = key(dir, n); err != nil {
				return nil, err
			}
			c.Current = max(c.Current, epoch)
		case s != nil:
			if c.Service[s[1]], err = lineOf(readCred(dir, n)); err != nil {
				return nil, &ServiceError{User: s[1], Err: err}
			}
		case n == "nomail.key" || n == "sync.key" || n == "smtp.user" || n == "smtp.password":
		default:
			return nil, &UnknownFileError{Name: n}
		}
	}
	for _, n := range []string{"nomail.key", "sync.key", "smtp.user", "smtp.password"} {
		if !have[n] {
			return nil, fmt.Errorf("credentials: %s is missing", n)
		}
	}
	limit := 3
	if replaceAll {
		limit = 4
	}
	switch {
	case len(c.Masters) == 0:
		return nil, errors.New("credentials: no master key")
	case len(c.Masters) > limit:
		return nil, fmt.Errorf("credentials: %d master keys, at most %d", len(c.Masters), limit)
	}
	if c.NoMail, err = key(dir, "nomail.key"); err != nil {
		return nil, err
	}
	if c.Sync, err = key(dir, "sync.key"); err != nil {
		return nil, err
	}
	if c.SMTPUser, err = line(dir, "smtp.user"); err != nil {
		return nil, err
	}
	if c.SMTPPassword, err = line(dir, "smtp.password"); err != nil {
		return nil, err
	}
	return c, nil
}

// Epochs returns the master key epochs, oldest first.
func (c *Credentials) Epochs() []int {
	var e []int
	for n := range c.Masters {
		e = append(e, n)
	}
	sort.Ints(e)
	return e
}
