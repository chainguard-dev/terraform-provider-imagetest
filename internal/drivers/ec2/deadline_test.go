package ec2

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net/mail"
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

func TestSetDeadlineKeptInstances(t *testing.T) {
	const cg = "2026-12-08T14:00:00Z"
	for name, tc := range map[string]struct {
		cfg  Config
		cg   string
		want bool
	}{
		"torn down":                          {cg: cg, want: true},
		"IMAGETEST_SKIP_TEARDOWN":            {cfg: Config{SkipTeardown: true}, cg: cg},
		"IMAGETEST_SKIP_TEARDOWN_ON_FAILURE": {cfg: Config{SkipTeardownOnFailure: true}, cg: cg},
		"no deadline known":                  {},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			d := &driver{cfg: tc.cfg}
			d.setDeadline(t.Context(), testNow, tc.cg)
			assert.Equal(t, tc.want, d.selfTerminate)
			assert.False(t, d.deadline.IsZero())
		})
	}
}

// part is one part of the user data cloud-init would see.
type part struct {
	header mail.Header
	body   string
}

// parseUserData decodes user data the way EC2 and cloud-init do: base64,
// then gzip if it is gzipped, then MIME. It returns the top-level parts.
func parseUserData(t *testing.T, userData string) (gzipped bool, parts []part) {
	t.Helper()
	raw, err := base64.StdEncoding.DecodeString(userData)
	require.NoError(t, err)
	if isGzip(raw) {
		gzipped = true
		raw, err = gunzip(raw)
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

func b64(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }

func assertBoothook(t *testing.T, p part, deadline time.Time) {
	t.Helper()
	assert.Equal(t, `text/cloud-boothook; charset="us-ascii"`, p.header.Get("Content-Type"))
	assert.True(t, strings.HasPrefix(p.body, "#cloud-boothook\n#!/bin/sh\n"), "boothook starts %q", p.body[:min(40, len(p.body))])
	assert.Contains(t, p.body, "deadline="+strconv.FormatInt(deadline.Unix(), 10)+"\n")
	assert.Contains(t, p.body, "systemctl poweroff")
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
		out, err := userDataWithDeadline(b64(cc), deadline)
		require.NoError(t, err)
		_, parts := parseUserData(t, out)
		require.Len(t, parts, 2)
		assertBoothook(t, parts[0], deadline)
		assert.Equal(t, "text/x-not-multipart", parts[1].header.Get("Content-Type"))
		assert.Equal(t, cc, parts[1].body)
	})

	t.Run("MIME user data nested whole", func(t *testing.T) {
		t.Parallel()
		user := "Content-Type: multipart/mixed; boundary=\"XYZ\"\r\nMIME-Version: 1.0\r\n\r\n" +
			"--XYZ\r\nContent-Type: text/x-shellscript\r\n\r\n#!/bin/sh\necho one\r\n" +
			"--XYZ\r\nContent-Type: text/cloud-config\r\n\r\n#cloud-config\npackages: [jq]\r\n" +
			"--XYZ--\r\n"
		out, err := userDataWithDeadline(b64(user), deadline)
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

	t.Run("gzipped user data stays gzipped", func(t *testing.T) {
		t.Parallel()
		cc := "#cloud-config\npackages: [docker.io]\n"
		gz, err := gzipBytes([]byte(cc))
		require.NoError(t, err)
		out, err := userDataWithDeadline(base64.StdEncoding.EncodeToString(gz), deadline)
		require.NoError(t, err)
		gzipped, parts := parseUserData(t, out)
		assert.True(t, gzipped)
		require.Len(t, parts, 2)
		assertBoothook(t, parts[0], deadline)
		assert.Equal(t, cc, parts[1].body)
	})

	t.Run("over the limit gets gzipped", func(t *testing.T) {
		t.Parallel()
		script := "#!/bin/sh\n" + strings.Repeat("echo padding padding padding\n", 600)
		require.Greater(t, len(script), maxUserDataBytes)
		out, err := userDataWithDeadline(b64(script), deadline)
		require.NoError(t, err)
		gzipped, parts := parseUserData(t, out)
		assert.True(t, gzipped)
		require.Len(t, parts, 2)
		assert.Equal(t, script, parts[1].body)
	})

	t.Run("too large even gzipped", func(t *testing.T) {
		t.Parallel()
		noise := make([]byte, maxUserDataBytes)
		_, err := rand.Read(noise)
		require.NoError(t, err)
		_, err = userDataWithDeadline(base64.StdEncoding.EncodeToString(noise), deadline)
		assert.ErrorContains(t, err, "over EC2's")
	})

	t.Run("not base64", func(t *testing.T) {
		t.Parallel()
		_, err := userDataWithDeadline("#cloud-config", deadline)
		assert.ErrorContains(t, err, "decoding user data")
	})
}

func TestRunInputShutdownBehavior(t *testing.T) {
	for _, terminate := range []bool{false, true} {
		t.Run(strconv.FormatBool(terminate), func(t *testing.T) {
			t.Parallel()
			in := (&instance{ami: "ami-1", subnetID: "subnet-1", securityGroupID: "sg-1", keyName: "k", userData: "dGVzdA==", terminateOnStop: terminate}).runInput()
			want := types.ShutdownBehavior("")
			if terminate {
				want = types.ShutdownBehaviorTerminate
			}
			assert.Equal(t, want, in.InstanceInitiatedShutdownBehavior)
			assert.Equal(t, "dGVzdA==", aws.ToString(in.UserData))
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
