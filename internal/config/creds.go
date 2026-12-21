// SPDX-License-Identifier: AGPL-3.0-or-later

package config

import (
	"errors"
	"fmt"
	"io"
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
//	master.<epoch>        32 bytes each; the highest epoch is the current one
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
	masterRe  = regexp.MustCompile(`^master\.([1-9][0-9]{0,8})$`)
	serviceRe = regexp.MustCompile(`^radicale_svc_([a-z0-9_-]{3,64})$`)
)

func readCred(dir, name string) ([]byte, error) {
	f, err := os.OpenFile(filepath.Join(dir, name), os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, fmt.Errorf("credential %s: %w", name, err)
	}
	defer f.Close()
	if fi, err := f.Stat(); err != nil || !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("credential %s: not a regular file", name)
	}
	b, err := io.ReadAll(io.LimitReader(f, 4097))
	if err != nil || len(b) > 4096 {
		return nil, fmt.Errorf("credential %s: unreadable or too large", name)
	}
	return b, nil
}

func key(dir, name string) ([]byte, error) {
	b, err := readCred(dir, name)
	if err == nil && len(b) != keySize {
		err = fmt.Errorf("credential %s: want exactly %d bytes", name, keySize)
	}
	return b, err
}

func line(dir, name string) (string, error) {
	b, err := readCred(dir, name)
	if err != nil {
		return "", err
	}
	s := strings.TrimSuffix(string(b), "\n")
	if s == "" || strings.ContainsAny(s, "\r\n\x00") {
		return "", fmt.Errorf("credential %s: want one non-empty line", name)
	}
	return s, nil
}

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
			epoch, _ := strconv.Atoi(m[1])
			if c.Masters[epoch], err = key(dir, n); err != nil {
				return nil, err
			}
			c.Current = max(c.Current, epoch)
		case s != nil:
			if c.Service[s[1]], err = line(dir, n); err != nil {
				return nil, err
			}
		case n == "nomail.key" || n == "sync.key" || n == "smtp.user" || n == "smtp.password":
		default:
			return nil, fmt.Errorf("credentials: unknown file %q", n)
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

// LoadAPISyncKey reads anarchy-api's only credential, sync.key. anarchy-api
// reads no config file and no other credential (design 2, 3.4).
func LoadAPISyncKey(dir string) ([]byte, error) {
	return key(dir, "sync.key")
}
