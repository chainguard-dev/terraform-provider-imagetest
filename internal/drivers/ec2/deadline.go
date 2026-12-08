package ec2

import (
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"mime/multipart"
	"net/mail"
	"net/textproto"
	"os"
	"strings"
	"time"
)

const (
	// defaultLifetime bounds an instance when nothing gives the run a
	// deadline, and is the shortest imagetest:expires an instance kept for
	// debugging gets.
	defaultLifetime = 2 * time.Hour

	// teardownGrace is how long after the provider's deadline the instance
	// is still needed: on_failure diagnostics (up to 5 minutes) and the
	// teardown itself run after it.
	teardownGrace = 15 * time.Minute

	// maxUserDataBytes is EC2's limit on user data before base64 encoding.
	maxUserDataBytes = 16 * 1024
)

// runDeadline returns when the instance stops being useful to the run that
// launches it, and whether that time is known rather than defaultLifetime.
//
// CI that kills steps at CG_DEADLINE does so without a signal, so no
// teardown runs after it. A ctx deadline is the tests resource's timeout;
// the provider tears down after it, so the instance gets teardownGrace more.
func runDeadline(ctx context.Context, now time.Time, cgDeadline string) (time.Time, bool) {
	var deadline time.Time
	if d, ok := ctx.Deadline(); ok {
		deadline = d.Add(teardownGrace)
	}
	if cgDeadline != "" {
		if d, err := time.Parse(time.RFC3339, cgDeadline); err == nil && (deadline.IsZero() || d.Before(deadline)) {
			deadline = d
		}
	}
	if deadline.IsZero() {
		return now.Add(defaultLifetime), false
	}
	return deadline, true
}

// cgDeadline returns CG_DEADLINE, the RFC 3339 time at which the CI running
// this step kills it, or "" outside such CI.
func cgDeadline() string { return os.Getenv("CG_DEADLINE") }

// deadlineBoothook powers the instance off at deadline. The instance is
// launched with shutdown behavior terminate, so powering off terminates it
// and frees its network interface, which lets its subnet be deleted.
// cloud-init runs boothooks on every boot, so a reboot during setup does not
// lose the timer.
//
// On Ubuntu and Debian, cloud-init runs boothooks synchronously from a unit
// ordered before sysinit.target, so the timer must not wait for boot:
// --no-block returns without waiting for the timer's start job, and
// DefaultDependencies=no on the timer and its service drops their ordering
// after sysinit.target, so the timer arms at once and still fires if boot
// stalls. systemd-run reaches PID 1 directly, so it works before D-Bus is up.
const deadlineBoothook = `#cloud-boothook
#!/bin/sh
# terraform-provider-imagetest: power off, and so terminate, at the deadline
# of the test run that launched this instance, in case that run dies before
# its own teardown.
deadline=%d
left=$((deadline - $(date +%%s)))
[ "$left" -gt 0 ] || left=1
if command -v systemd-run >/dev/null 2>&1 &&
  systemd-run --no-block --unit=imagetest-deadline --on-active="${left}s" \
    --timer-property=AccuracySec=1s --timer-property=DefaultDependencies=no \
    --property=DefaultDependencies=no systemctl poweroff; then
  exit 0
fi
nohup sh -c "sleep $left; poweroff" >/dev/null 2>&1 &
`

// userDataWithDeadline returns the user data to launch with: userData, as
// given and possibly empty, combined with deadlineBoothook into one
// multipart message.
//
// cloud-init reads each part the way it would read it as the whole user
// data, so the caller's part is unchanged: a cloud-config, a script or a MIME
// message of its own, which becomes a nested multipart. A message over EC2's
// limit is gzipped, since cloud-init unpacks gzipped user data.
func userDataWithDeadline(userData string, deadline time.Time) (string, error) {
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)

	hook, err := mw.CreatePart(textproto.MIMEHeader{
		"Content-Type":        {`text/cloud-boothook; charset="us-ascii"`},
		"Content-Disposition": {`attachment; filename="imagetest-deadline.sh"`},
	})
	if err != nil {
		return "", err
	}
	if _, err := fmt.Fprintf(hook, deadlineBoothook, deadline.Unix()); err != nil {
		return "", err
	}

	if userData != "" {
		header, content := userDataPart([]byte(userData))
		part, err := mw.CreatePart(header)
		if err != nil {
			return "", err
		}
		if _, err := part.Write(content); err != nil {
			return "", err
		}
	}
	if err := mw.Close(); err != nil {
		return "", err
	}

	var msg bytes.Buffer
	fmt.Fprintf(&msg, "Content-Type: multipart/mixed; boundary=%q\r\nMIME-Version: 1.0\r\n\r\n", mw.Boundary())
	msg.Write(body.Bytes())

	out := msg.Bytes()
	if len(out) > maxUserDataBytes {
		if out, err = gzipBytes(out); err != nil {
			return "", err
		}
	}
	if len(out) > maxUserDataBytes {
		return "", fmt.Errorf("user data is %d bytes with the deadline boothook, over EC2's %d byte limit", len(out), maxUserDataBytes)
	}
	return string(out), nil
}

// userDataPart returns the caller's user data as a part of the combined
// message. cloud-init parses user data as MIME when "mime-version:" appears
// in its first 4096 bytes, and keeps a MIME message's own headers, so a
// multipart one stays multipart. Anything else, including a script or
// cloud-config that only mentions the string, gets text/x-not-multipart, the
// type cloud-init gives user data that is not MIME, so it detects the format
// from the first line as before.
func userDataPart(raw []byte) (textproto.MIMEHeader, []byte) {
	notMIME := textproto.MIMEHeader{"Content-Type": {"text/x-not-multipart"}}
	head := raw[:min(len(raw), 4096)]
	if !bytes.Contains(bytes.ToLower(head), []byte("mime-version:")) {
		return notMIME, raw
	}
	// Python's parser, which cloud-init uses, accepts what Go's rejects, such
	// as a "#cloud-config" first line, and treats it as plain text.
	m, err := mail.ReadMessage(bytes.NewReader(raw))
	if err != nil || m.Header.Get("MIME-Version") == "" {
		return notMIME, raw
	}
	content, err := io.ReadAll(m.Body)
	if err != nil {
		return notMIME, raw
	}
	header := make(textproto.MIMEHeader, len(m.Header))
	for k, v := range m.Header {
		if strings.EqualFold(k, "MIME-Version") {
			continue
		}
		header[k] = v
	}
	return header, content
}

func gzipBytes(b []byte) ([]byte, error) {
	var buf bytes.Buffer
	w := gzip.NewWriter(&buf)
	if _, err := w.Write(b); err != nil {
		return nil, err
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
