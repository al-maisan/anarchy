// SPDX-License-Identifier: AGPL-3.0-or-later

package syncapi

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// The counter file is core state: a FIFO is refused at once, a symlink at
// the counter or at its temp name is never followed (its target stays),
// and a file over 32 bytes is refused.
func TestCounterFiles(t *testing.T) {
	next := func(p string) error {
		done := make(chan error, 1)
		go func() { _, err := NewCounter(p).Next(); done <- err }()
		select {
		case err := <-done:
			return err
		case <-time.After(5 * time.Second):
			t.Fatal("blocked on the counter file")
			return nil
		}
	}
	dir := t.TempDir()
	target := filepath.Join(dir, "target")
	if err := os.WriteFile(target, []byte("keep\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	keep := func() {
		t.Helper()
		if b, _ := os.ReadFile(target); string(b) != "keep\n" {
			t.Fatalf("symlink target changed: %q", b)
		}
	}

	fifo := filepath.Join(dir, "fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := next(fifo); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Errorf("FIFO: %v", err)
	}

	link := filepath.Join(dir, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if err := next(link); !errors.Is(err, syscall.ELOOP) {
		t.Errorf("symlinked counter: %v, want ELOOP (not followed)", err)
	}
	keep()

	// A symlink at the temp name is removed, not written through.
	c := filepath.Join(dir, "counter")
	if err := os.Symlink(target, c+".tmp"); err != nil {
		t.Fatal(err)
	}
	if err := next(c); err != nil {
		t.Fatalf("with a planted temp symlink: %v", err)
	}
	keep()
	if fi, err := os.Lstat(c); err != nil || !fi.Mode().IsRegular() {
		t.Errorf("counter not a regular file: %v", err)
	}

	big := filepath.Join(dir, "big")
	if err := os.WriteFile(big, []byte(strings.Repeat("1", 33)), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := next(big); err == nil || !strings.Contains(err.Error(), "too large") {
		t.Errorf("33 bytes: %v", err)
	}
}
