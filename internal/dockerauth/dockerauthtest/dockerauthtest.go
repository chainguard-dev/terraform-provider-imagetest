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
	read := PIDFile(t, "IMAGETEST_STALL_PID")
	Helper(t, "imagetest-stall", `echo $$ > "$IMAGETEST_STALL_PID.tmp" && mv "$IMAGETEST_STALL_PID.tmp" "$IMAGETEST_STALL_PID"
exec sleep 300`)
	Config(t, map[string]any{"credHelpers": map[string]string{registry: "imagetest-stall"}})
	return read
}

// PIDFile sets the environment variable env, for the rest of the test, to
// a new file's path, which a helper writes a process ID to. It returns a
// function that gives that process ID, and false if none was written yet.
// The process is killed at the end of the test if it still runs.
func PIDFile(t *testing.T, env string) (read func() (pid int, ok bool)) {
	t.Helper()
	pidFile := filepath.Join(t.TempDir(), "pid")
	t.Setenv(env, pidFile)
	read = func() (int, bool) {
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

// StillRunning reports whether the process started reports still runs.
// It fails the test if started reports no process ID: a helper that never
// recorded one can't be shown to have stopped.
func StillRunning(t *testing.T, started func() (int, bool)) (pid int, running bool) {
	t.Helper()
	pid, ok := started()
	if !ok {
		t.Fatal("the credential helper never recorded its process ID")
	}
	return pid, Running(pid)
}

// Running reports whether process pid still runs. A process that has
// exited but that its parent hasn't reaped yet (a zombie, as a killed
// orphan stays in a container whose PID 1 doesn't reap) still answers
// signal 0; on Linux its state in /proc says it no longer runs.
func Running(pid int) bool {
	if errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
		return false
	}
	if b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat"); err == nil {
		// The state follows the command name, which is in parentheses and
		// may hold any byte, ')' included.
		st := string(b)
		if i := strings.LastIndexByte(st, ')'); i >= 0 && i+2 < len(st) {
			switch st[i+2] {
			case 'Z', 'X':
				return false
			}
		}
	}
	return true
}
