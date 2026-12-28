// Package dockerauthtest sets up Docker credential helpers for tests.
package dockerauthtest

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

// Config points Docker's config at a new directory holding config.json
// with cfg, HOME at an empty one, and Podman's auth files away, for the
// rest of the test.
func Config(t *testing.T, cfg map[string]any) {
	t.Helper()
	dir := t.TempDir()
	b, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config.json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DOCKER_CONFIG", dir)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("XDG_RUNTIME_DIR", "")
	t.Setenv("REGISTRY_AUTH_FILE", "")
	t.Setenv("DOCKER_AUTH_CONFIG", "")
}

// Helper installs docker-credential-<name> on PATH for the rest of the
// test, as a shell script with body.
func Helper(t *testing.T, name, body string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "docker-credential-"+name), []byte("#!/bin/sh\n"+body+"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// StallingHelper makes Docker's config name a credential helper for
// registry that never answers, as one stalled fetching a token does. It
// returns a function that gives the helper's process ID, and false if the
// helper never got as far as writing it. The helper is killed at the end
// of the test if it still runs.
func StallingHelper(t *testing.T, registry string) (started func() (pid int, ok bool)) {
	t.Helper()
	pidFile := filepath.Join(t.TempDir(), "pid")
	Helper(t, "imagetest-stall", "echo $$ > "+pidFile+".tmp && mv "+pidFile+".tmp "+pidFile+"\nexec sleep 300")
	Config(t, map[string]any{"credHelpers": map[string]string{registry: "imagetest-stall"}})
	read := func() (int, bool) {
		b, err := os.ReadFile(pidFile)
		if err != nil {
			return 0, false
		}
		n, err := strconv.Atoi(strings.TrimSpace(string(b)))
		return n, err == nil
	}
	t.Cleanup(func() {
		if n, ok := read(); ok {
			_ = syscall.Kill(n, syscall.SIGKILL)
		}
	})
	return read
}

// StillRunning reports whether the helper StallingHelper's started
// reports still runs. A helper killed before it wrote its process ID
// doesn't.
func StillRunning(started func() (int, bool)) (pid int, running bool) {
	pid, ok := started()
	return pid, ok && Running(pid)
}

// Running reports whether process pid still runs.
func Running(pid int) bool {
	return !errors.Is(syscall.Kill(pid, 0), syscall.ESRCH)
}
