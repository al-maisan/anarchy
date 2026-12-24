// SPDX-License-Identifier: AGPL-3.0-or-later

package config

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
	p := filepath.Join(t.TempDir(), "anna-k7q2x9.toml")
	if err := syscall.Mkfifo(p, 0o600); err != nil {
		t.Fatal(err)
	}
	within(t, func() error { _, err := readFile(p); return err }, "regular file")
	// The same open path holds for credentials.
	cd := t.TempDir()
	if err := syscall.Mkfifo(filepath.Join(cd, "master_1"), 0o600); err != nil {
		t.Fatal(err)
	}
	within(t, func() error { _, err := readCred(cd, "master_1"); return err }, "not a regular file")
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
