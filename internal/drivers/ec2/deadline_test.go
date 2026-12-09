package ec2

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"maps"
	"mime"
	"mime/multipart"
	"net/mail"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var testNow = time.Date(2026, 12, 8, 13, 0, 0, 0, time.UTC)

func TestRunDeadline(t *testing.T) {
	ctxDeadline := testNow.Add(30 * time.Minute)
	withDeadline := func(t *testing.T) context.Context {
		ctx, cancel := context.WithDeadline(t.Context(), ctxDeadline)
		t.Cleanup(cancel)
		return ctx
	}
	noDeadline := func(t *testing.T) context.Context { return t.Context() }

	tests := []struct {
		name      string
		ctx       func(*testing.T) context.Context
		cg        string
		want      time.Time
		wantKnown bool
	}{
		{name: "nothing known", ctx: noDeadline, want: testNow.Add(defaultLifetime)},
		{name: "unparsable CG_DEADLINE", ctx: noDeadline, cg: "soon", want: testNow.Add(defaultLifetime)},
		{name: "resource timeout plus teardown", ctx: withDeadline, want: ctxDeadline.Add(teardownGrace), wantKnown: true},
		{name: "CG_DEADLINE alone", ctx: noDeadline, cg: "2026-12-08T14:30:00Z", want: testNow.Add(90 * time.Minute), wantKnown: true},
		{name: "CG_DEADLINE first", ctx: withDeadline, cg: "2026-12-08T13:20:00Z", want: testNow.Add(20 * time.Minute), wantKnown: true},
		{name: "resource timeout first", ctx: withDeadline, cg: "2026-12-08T15:00:00Z", want: ctxDeadline.Add(teardownGrace), wantKnown: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, known := runDeadline(tc.ctx(t), testNow, tc.cg)
			assert.True(t, tc.want.Equal(got), "deadline = %s, want %s", got, tc.want)
			assert.Equal(t, tc.wantKnown, known)
		})
	}
}

// TestSetDeadlineKeptInstances checks that an instance teardown may keep for
// debugging neither powers itself off nor gets an expiry sooner than
// defaultLifetime, while a torn-down one ends at the run's deadline.
func TestSetDeadlineKeptInstances(t *testing.T) {
	soon := "2026-12-08T14:00:00Z" // 1h after testNow
	longCtx := func(t *testing.T) context.Context {
		ctx, cancel := context.WithDeadline(t.Context(), testNow.Add(4*time.Hour))
		t.Cleanup(cancel)
		return ctx
	}
	tests := []struct {
		name          string
		cfg           Config
		ctx           func(*testing.T) context.Context
		cg            string
		wantDeadline  time.Time
		wantTerminate bool
	}{
		{name: "torn down", cg: soon, wantDeadline: testNow.Add(time.Hour), wantTerminate: true},
		{name: "no deadline known", wantDeadline: testNow.Add(defaultLifetime)},
		{name: "IMAGETEST_SKIP_TEARDOWN, short run", cfg: Config{SkipTeardown: true}, cg: soon, wantDeadline: testNow.Add(defaultLifetime)},
		{name: "IMAGETEST_SKIP_TEARDOWN_ON_FAILURE, short run", cfg: Config{SkipTeardownOnFailure: true}, cg: soon, wantDeadline: testNow.Add(defaultLifetime)},
		{name: "IMAGETEST_SKIP_TEARDOWN, long run", cfg: Config{SkipTeardown: true}, ctx: longCtx, wantDeadline: testNow.Add(4*time.Hour + teardownGrace)},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			if tc.ctx != nil {
				ctx = tc.ctx(t)
			}
			d := &driver{cfg: tc.cfg}
			d.setDeadline(ctx, testNow, tc.cg)
			assert.True(t, tc.wantDeadline.Equal(d.deadline), "deadline = %s, want %s", d.deadline, tc.wantDeadline)
			assert.Equal(t, tc.wantTerminate, d.selfTerminate)
		})
	}
}

// part is one part of the user data cloud-init would see.
type part struct {
	header mail.Header
	body   string
}

// parseUserData reads user data the way cloud-init does: gunzip if it is
// gzipped, then MIME. It returns the top-level parts.
func parseUserData(t *testing.T, userData string) (gzipped bool, parts []part) {
	t.Helper()
	raw := []byte(userData)
	if len(raw) > 2 && raw[0] == 0x1f && raw[1] == 0x8b {
		gzipped = true
		r, err := gzip.NewReader(bytes.NewReader(raw))
		require.NoError(t, err)
		raw, err = io.ReadAll(r)
		require.NoError(t, err)
	}
	msg, err := mail.ReadMessage(bytes.NewReader(raw))
	require.NoError(t, err)
	assert.Equal(t, "1.0", msg.Header.Get("MIME-Version"))
	mt, params, err := mime.ParseMediaType(msg.Header.Get("Content-Type"))
	require.NoError(t, err)
	require.Equal(t, "multipart/mixed", mt)

	r := multipart.NewReader(msg.Body, params["boundary"])
	for {
		p, err := r.NextRawPart()
		if errors.Is(err, io.EOF) {
			break
		}
		require.NoError(t, err)
		b, err := io.ReadAll(p)
		require.NoError(t, err)
		parts = append(parts, part{header: mail.Header(p.Header), body: string(b)})
	}
	return gzipped, parts
}

func assertBoothook(t *testing.T, p part, deadline time.Time) {
	t.Helper()
	assert.Equal(t, `text/cloud-boothook; charset="us-ascii"`, p.header.Get("Content-Type"))
	assert.True(t, strings.HasPrefix(p.body, "#cloud-boothook\n#!/bin/sh\n"), "boothook starts %q", p.body[:min(40, len(p.body))])
	assert.Contains(t, p.body, "deadline="+strconv.FormatInt(deadline.Unix(), 10)+"\n")
}

func TestUserDataWithDeadline(t *testing.T) {
	deadline := testNow.Add(45 * time.Minute)

	t.Run("no user data", func(t *testing.T) {
		t.Parallel()
		out, err := userDataWithDeadline("", deadline)
		require.NoError(t, err)
		gz, parts := parseUserData(t, out)
		assert.False(t, gz)
		require.Len(t, parts, 1)
		assertBoothook(t, parts[0], deadline)
	})

	t.Run("cloud-config kept as is", func(t *testing.T) {
		t.Parallel()
		cc := "#cloud-config\nbootcmd:\n  - echo hi\npackages: [docker.io]\n"
		out, err := userDataWithDeadline(cc, deadline)
		require.NoError(t, err)
		_, parts := parseUserData(t, out)
		require.Len(t, parts, 2)
		assertBoothook(t, parts[0], deadline)
		assert.Equal(t, "text/x-not-multipart", parts[1].header.Get("Content-Type"))
		assert.Equal(t, cc, parts[1].body)
	})

	// A cloud-config that only mentions the header is not MIME: cloud-init's
	// lenient parser still reads it as a cloud-config.
	t.Run("cloud-config mentioning mime-version", func(t *testing.T) {
		t.Parallel()
		cc := "#cloud-config\nwrite_files:\n  - path: /etc/msg\n    content: |\n      MIME-Version: 1.0\n"
		out, err := userDataWithDeadline(cc, deadline)
		require.NoError(t, err)
		_, parts := parseUserData(t, out)
		require.Len(t, parts, 2)
		assert.Equal(t, "text/x-not-multipart", parts[1].header.Get("Content-Type"))
		assert.Equal(t, cc, parts[1].body)
	})

	t.Run("MIME user data nested whole", func(t *testing.T) {
		t.Parallel()
		user := "Content-Type: multipart/mixed; boundary=\"XYZ\"\r\nMIME-Version: 1.0\r\n\r\n" +
			"--XYZ\r\nContent-Type: text/x-shellscript\r\n\r\n#!/bin/sh\necho one\r\n" +
			"--XYZ\r\nContent-Type: text/cloud-config\r\n\r\n#cloud-config\npackages: [jq]\r\n" +
			"--XYZ--\r\n"
		out, err := userDataWithDeadline(user, deadline)
		require.NoError(t, err)
		_, parts := parseUserData(t, out)
		require.Len(t, parts, 2)
		assertBoothook(t, parts[0], deadline)

		mt, params, err := mime.ParseMediaType(parts[1].header.Get("Content-Type"))
		require.NoError(t, err)
		assert.Equal(t, "multipart/mixed", mt)
		r := multipart.NewReader(strings.NewReader(parts[1].body), params["boundary"])
		var types, bodies []string
		for {
			p, err := r.NextPart()
			if errors.Is(err, io.EOF) {
				break
			}
			require.NoError(t, err)
			b, err := io.ReadAll(p)
			require.NoError(t, err)
			types = append(types, p.Header.Get("Content-Type"))
			bodies = append(bodies, string(b))
		}
		assert.Equal(t, []string{"text/x-shellscript", "text/cloud-config"}, types)
		assert.Equal(t, []string{"#!/bin/sh\necho one", "#cloud-config\npackages: [jq]"}, bodies)
	})

	t.Run("over the limit gets gzipped", func(t *testing.T) {
		t.Parallel()
		script := "#!/bin/sh\n" + strings.Repeat("echo padding padding padding\n", 600)
		require.Greater(t, len(script), maxUserDataBytes)
		out, err := userDataWithDeadline(script, deadline)
		require.NoError(t, err)
		gzipped, parts := parseUserData(t, out)
		assert.True(t, gzipped)
		require.Len(t, parts, 2)
		assert.Equal(t, script, parts[1].body)
	})

	t.Run("too large even gzipped", func(t *testing.T) {
		t.Parallel()
		noise := make([]byte, 2*maxUserDataBytes)
		_, err := rand.Read(noise)
		require.NoError(t, err)
		_, err = userDataWithDeadline(base64.StdEncoding.EncodeToString(noise), deadline)
		assert.ErrorContains(t, err, "over EC2's")
	})
}

// boothookScript renders deadlineBoothook as cloud-init runs it: without its
// #cloud-boothook marker line, which cloud-init strips.
func boothookScript(t *testing.T, deadline time.Time) string {
	t.Helper()
	script := fmt.Sprintf(deadlineBoothook, deadline.Unix())
	_, script, ok := strings.Cut(script, "\n")
	require.True(t, ok)
	path := filepath.Join(t.TempDir(), "boothook.sh")
	require.NoError(t, os.WriteFile(path, []byte(script), 0o600))
	return path
}

// stubPath returns a directory for PATH holding the real tools the boothook
// needs and the given stubs, each a shell script body.
func stubPath(t *testing.T, stubs map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for _, tool := range []string{"sh", "date", "nohup"} {
		p, err := exec.LookPath(tool)
		if err != nil {
			t.Skipf("%s not found: %v", tool, err)
		}
		require.NoError(t, os.Symlink(p, filepath.Join(dir, tool)))
	}
	for name, body := range stubs {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+body+"\n"), 0o700)) //nolint:gosec // an executable stub
	}
	return dir
}

func runBoothook(t *testing.T, script, path string) {
	t.Helper()
	sh := filepath.Join(path, "sh")
	cmd := exec.CommandContext(t.Context(), sh, script)
	cmd.Env = []string{"PATH=" + path}
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "boothook output: %s", out)
}

// waitForFile returns path's contents once it has some, failing after 5s.
func waitForFile(t *testing.T, path string) string {
	t.Helper()
	var b []byte
	require.Eventually(t, func() bool {
		var err error
		b, err = os.ReadFile(path)
		return err == nil && len(b) > 0
	}, 5*time.Second, 20*time.Millisecond, "%s never written", path)
	return string(b)
}

// TestDeadlineBoothookSystemdRun runs the boothook with a stub systemd-run
// and checks the timer it asks for: armed without waiting on boot, with no
// default dependencies, for the time left until the deadline.
func TestDeadlineBoothookSystemdRun(t *testing.T) {
	log := filepath.Join(t.TempDir(), "calls")
	path := stubPath(t, map[string]string{
		"systemd-run": `echo "$@" >>` + log,
	})
	runBoothook(t, boothookScript(t, time.Now().Add(10*time.Minute)), path)

	args := strings.Fields(waitForFile(t, log))
	require.Len(t, args, 8, "systemd-run args: %q", args)

	// The seconds left depend on when the script ran, so check that one
	// argument by value and the rest exactly.
	v, ok := strings.CutPrefix(args[2], "--on-active=")
	require.True(t, ok, "third arg %q is not --on-active", args[2])
	left, err := strconv.Atoi(strings.TrimSuffix(v, "s"))
	require.NoError(t, err)
	assert.InDelta(t, 600, left, 5, "--on-active seconds")
	args[2] = "--on-active=<left>s"

	// Without --no-block, systemd-run waits for the job while boot waits for
	// the boothook, and boot never finishes. Without DefaultDependencies=no,
	// the timer and service are ordered after sysinit.target, which the
	// boothook runs before, so they cannot start.
	assert.Equal(t, []string{
		"--no-block",
		"--unit=imagetest-deadline",
		"--on-active=<left>s",
		"--timer-property=AccuracySec=1s",
		"--timer-property=DefaultDependencies=no",
		"--property=DefaultDependencies=no",
		"systemctl",
		"poweroff",
	}, args)
}

// TestDeadlineBoothookFallback checks that without a working systemd-run the
// boothook sleeps out the time left and then powers off, and that a deadline
// already past powers off at once.
func TestDeadlineBoothookFallback(t *testing.T) {
	tests := map[string]struct {
		stubs    map[string]string
		deadline time.Time
		wantLeft string
	}{
		"no systemd-run":      {deadline: time.Now().Add(time.Hour), wantLeft: "3600"},
		"systemd-run fails":   {stubs: map[string]string{"systemd-run": "exit 1"}, deadline: time.Now().Add(time.Hour), wantLeft: "3600"},
		"deadline is in past": {deadline: time.Now().Add(-time.Hour), wantLeft: "1"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			log := filepath.Join(t.TempDir(), "calls")
			stubs := map[string]string{
				"sleep":    `echo "sleep $1" >>` + log,
				"poweroff": `echo poweroff >>` + log,
			}
			maps.Copy(stubs, tc.stubs)
			runBoothook(t, boothookScript(t, tc.deadline), stubPath(t, stubs))

			var calls []string
			require.Eventually(t, func() bool {
				b, _ := os.ReadFile(log)
				calls = strings.Split(strings.TrimSpace(string(b)), "\n")
				return len(calls) == 2
			}, 5*time.Second, 20*time.Millisecond)
			left, ok := strings.CutPrefix(calls[0], "sleep ")
			require.True(t, ok, "first call %q", calls[0])
			n, err := strconv.Atoi(left)
			require.NoError(t, err)
			want, _ := strconv.Atoi(tc.wantLeft)
			assert.InDelta(t, want, n, 5)
			assert.Equal(t, "poweroff", calls[1])
		})
	}
}

func TestRunInputShutdownBehavior(t *testing.T) {
	for _, terminate := range []bool{false, true} {
		t.Run(strconv.FormatBool(terminate), func(t *testing.T) {
			t.Parallel()
			in := (&instance{ami: "ami-1", subnetID: "subnet-1", securityGroupID: "sg-1", keyName: "k", userData: "test", terminateOnStop: terminate}).runInput()
			want := types.ShutdownBehavior("")
			if terminate {
				want = types.ShutdownBehaviorTerminate
			}
			assert.Equal(t, want, in.InstanceInitiatedShutdownBehavior)
			assert.Equal(t, "dGVzdA==", aws.ToString(in.UserData), "user data is base64 encoded at launch")
		})
	}
}

// TestCleanupNowOutlivesCancel checks that the failed-launch subnet cleanup
// still gets a live context, with its own deadline, after Setup's context is
// cancelled.
func TestCleanupNowOutlivesCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	var ran bool
	err := cleanupNow(ctx, func(ctx context.Context) error {
		ran = true
		if err := ctx.Err(); err != nil {
			return err
		}
		if _, ok := ctx.Deadline(); !ok {
			return errors.New("cleanup context has no deadline")
		}
		return nil
	})
	require.NoError(t, err)
	assert.True(t, ran)
}
