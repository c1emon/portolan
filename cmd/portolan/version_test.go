package main

import (
	"bytes"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestVersionCommand(t *testing.T) {
	for _, want := range []string{"dev", "v0.5.0"} {
		t.Run(want, func(t *testing.T) {
			dir := t.TempDir()
			bin := filepath.Join(dir, "portolan")
			args := []string{"build", "-o", bin}
			if want != "dev" {
				args = append(args, "-ldflags", "-X main.version="+want)
			}
			if out, err := exec.CommandContext(t.Context(), "go", append(args, ".")...).CombinedOutput(); err != nil {
				t.Fatalf("build: %v: %s", err, out)
			}
			cmd := exec.CommandContext(t.Context(), bin, "version")
			cmd.Dir = dir
			cmd.Env = []string{}
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			out, err := cmd.Output()
			if err != nil || stderr.Len() != 0 || string(out) != "portolan "+want+"\n" {
				t.Fatalf("version: %q, %v", out, err)
			}
		})
	}
}
