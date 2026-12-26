// SPDX-License-Identifier: AGPL-3.0-or-later

package api

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// failAfter gives its bytes, then err.
type failAfter struct {
	b   []byte
	err error
}

func (r *failAfter) Read(p []byte) (int, error) {
	if len(r.b) == 0 {
		return 0, r.err
	}
	n := copy(p, r.b)
	r.b = r.b[n:]
	return n, nil
}

// The sync key is taken only when the input ends after exactly 32 bytes: a
// read error after byte 32 is not an end (the file may be longer).
func TestReadKey(t *testing.T) {
	const rule = "want a regular file of exactly 32 bytes"
	k := strings.Repeat("k", 32)
	for name, c := range map[string]struct {
		r  io.Reader
		ok bool
	}{
		"32 bytes":                {strings.NewReader(k), true},
		"32 bytes, then EOF":      {&failAfter{[]byte(k), io.EOF}, true},
		"empty":                   {strings.NewReader(""), false},
		"31 bytes":                {strings.NewReader(k[:31]), false},
		"33 bytes":                {strings.NewReader(k + "k"), false},
		"32 bytes, then an error": {&failAfter{[]byte(k), errors.New("read error")}, false},
		"31 bytes, then an error": {&failAfter{[]byte(k[:31]), errors.New("read error")}, false},
		"an error at once":        {&failAfter{nil, errors.New("read error")}, false},
	} {
		b, err := readKey(c.r)
		switch {
		case c.ok && (err != nil || string(b) != k):
			t.Errorf("%s: %q %v", name, b, err)
		case !c.ok && (err == nil || !strings.Contains(err.Error(), rule) || b != nil):
			t.Errorf("%s: %q %v, want the rule %q and no key", name, b, err, rule)
		}
	}
	// And from a file.
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "sync.key"), []byte(k), 0o600); err != nil {
		t.Fatal(err)
	}
	if b, err := ReadSyncKey(dir); err != nil || string(b) != k {
		t.Errorf("file: %q %v", b, err)
	}
}
