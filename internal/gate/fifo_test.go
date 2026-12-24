// SPDX-License-Identifier: AGPL-3.0-or-later

package gate

import (
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// A FIFO where a file is read is refused at once, not waited on: the open
// uses O_NONBLOCK and the type check comes before any read.
func TestReadRefusesFIFO(t *testing.T) {
	p := filepath.Join(t.TempDir(), "gate.conf")
	if err := syscall.Mkfifo(p, 0o600); err != nil {
		t.Fatal(err)
	}
	within(t, func() error { _, err := readFile(filepath.Dir(p), filepath.Base(p)); return err }, "regular file")
}

func within(t *testing.T, f func() error, want string) {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- f() }()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("got %v, want %q", err, want)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("blocked on a FIFO")
	}
}
