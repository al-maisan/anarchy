// SPDX-License-Identifier: AGPL-3.0-or-later

// Package gate is the private-word gate (design 7): a pre-push hook and a
// check of PR and issue texts. Nothing private lives in the repo; the word
// list, the expected identities, the signing key and the module path are
// read from a config directory outside it.
package gate

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"unicode/utf8"
)

// Config is the checked content of the config directory:
//
//	private-words  regexes (RE2 syntax), one per line, matched without case;
//	               empty lines and lines starting with # are ignored
//	identity       "Name <email>" per line; line 1 is the maintainer, more
//	               lines are other identities allowed to author or commit
//	signing-key    the fingerprint (40 hex digits) commits and tags must be
//	               signed with
//	module         the Go module path, github.com/<account>/<repo>
//
// Each file must be a regular file (not a symlink) of mode 600.
type Config struct {
	Patterns   []*regexp.Regexp
	Fixed      []string // lower case: account, name parts, email
	Identities []string
	Name       string
	Key        string // upper-case hex
	Module     string
	copyright  *regexp.Regexp
}

// DefaultDir is $ANARCHY_GATE_DIR or ~/.config/anarchy.
func DefaultDir() (string, error) {
	if d := os.Getenv("ANARCHY_GATE_DIR"); d != "" {
		return d, nil
	}
	h, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(h, ".config", "anarchy"), nil
}

var (
	identityRe = regexp.MustCompile(`^[^<>\n]+ <[^<>\s@]+@[^<>\s]+>$`)
	keyRe      = regexp.MustCompile(`^[0-9A-F]{40}$`)
	moduleRe   = regexp.MustCompile(`^github\.com/([A-Za-z0-9-]+)/[A-Za-z0-9._-]+$`)
)

// readFile reads one config file after the checks above. O_NOFOLLOW and
// fstat on the open file leave no gap for a swap between check and read.
func readFile(dir, name string) (string, error) {
	p := filepath.Join(dir, name)
	f, err := os.OpenFile(p, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return "", fmt.Errorf("%s: cannot open (missing or a symlink?); run scripts/setup-hooks.sh", p)
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return "", fmt.Errorf("%s: %w", p, err)
	}
	if !fi.Mode().IsRegular() {
		return "", fmt.Errorf("%s: not a regular file", p)
	}
	if perm := fi.Mode().Perm(); perm != 0o600 {
		return "", fmt.Errorf("%s: mode %o, want 600", p, perm)
	}
	b, err := io.ReadAll(io.LimitReader(f, 1<<20))
	if err != nil {
		return "", fmt.Errorf("%s: %w", p, err)
	}
	if !utf8.Valid(b) {
		return "", fmt.Errorf("%s: not valid UTF-8", p)
	}
	return string(b), nil
}

// Load reads and checks the config in dir. Any problem is an error: the
// gate refuses rather than runs with less protection.
func Load(dir string) (*Config, error) {
	files := map[string]string{}
	for _, n := range []string{"private-words", "identity", "signing-key", "module"} {
		s, err := readFile(dir, n)
		if err != nil {
			return nil, err
		}
		files[n] = s
	}
	c := &Config{}

	for i, l := range strings.Split(files["private-words"], "\n") {
		l = strings.TrimSuffix(l, "\r")
		if t := strings.TrimSpace(l); t == "" || strings.HasPrefix(t, "#") {
			continue
		}
		// Normalized like the text, so a pattern saved in NFD still matches.
		re, err := regexp.Compile("(?i)" + Normalize(l))
		if err != nil {
			return nil, fmt.Errorf("private-words line %d: invalid pattern", i+1)
		}
		c.Patterns = append(c.Patterns, re)
	}
	if len(c.Patterns) == 0 {
		return nil, errors.New("private-words holds no pattern")
	}

	for _, l := range strings.Split(files["identity"], "\n") {
		if l = strings.TrimSpace(l); l == "" {
			continue
		}
		if !identityRe.MatchString(l) {
			return nil, errors.New("identity: a line is not 'Name <email>'")
		}
		c.Identities = append(c.Identities, l)
	}
	if len(c.Identities) == 0 {
		return nil, errors.New("identity is empty")
	}
	first := c.Identities[0]
	i := strings.LastIndex(first, " <")
	c.Name = first[:i]
	email := strings.TrimSuffix(first[i+2:], ">")

	c.Key = strings.ToUpper(strings.Join(strings.Fields(files["signing-key"]), ""))
	if !keyRe.MatchString(c.Key) {
		return nil, errors.New("signing-key is not a 40-digit fingerprint")
	}

	c.Module = strings.TrimSpace(files["module"])
	m := moduleRe.FindStringSubmatch(c.Module)
	if m == nil {
		return nil, errors.New("module is not a github.com module path")
	}

	c.Fixed = append(c.Fixed, strings.ToLower(Normalize(m[1])))
	for _, p := range strings.Fields(c.Name) {
		if len([]rune(p)) >= 2 {
			c.Fixed = append(c.Fixed, strings.ToLower(Normalize(p)))
		}
	}
	c.Fixed = append(c.Fixed, strings.ToLower(Normalize(email)))
	c.copyright = regexp.MustCompile(`Copyright \(C\) [0-9]{4}(-[0-9]{4})? ` + regexp.QuoteMeta(Normalize(c.Name)))
	return c, nil
}

// IdentityOK reports whether "Name <email>" is an allowed identity.
func (c *Config) IdentityOK(ident string) bool {
	for _, i := range c.Identities {
		if i == ident {
			return true
		}
	}
	return false
}
