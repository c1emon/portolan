//go:build linux || darwin

package file

import (
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestRejectFIFOWithoutWriter(t *testing.T) {
	path := filepath.Join(t.TempDir(), "services.yaml")
	if err := syscall.Mkfifo(path, 0600); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { _, err := (Reader{Path: path}).Read(); done <- err }()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "regular file") {
			t.Fatalf("unexpected FIFO result: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("reader blocked opening FIFO")
	}
}
