package ec2

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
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
	// deadline. It is also the imagetest:expires value an instance kept for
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
// lose the timer. systemd-run reaches PID 1 directly, so it works this early
// in boot, before D-Bus or logind are up.
const deadlineBoothook = `#cloud-boothook
#!/bin/sh
# terraform-provider-imagetest: power off, and so terminate, at the deadline
# of the test run that launched this instance, in case that run dies before
# its own teardown.
deadline=%d
left=$((deadline - $(date +%%s)))
[ "$left" -gt 0 ] || left=1
if command -v systemd-run >/dev/null 2>&1 &&
  systemd-run --unit=imagetest-deadline --on-active="${left}s" --timer-property=AccuracySec=1s systemctl poweroff; then
  exit 0
fi
nohup sh -c "sleep $left; poweroff" >/dev/null 2>&1 &
`

// userDataWithDeadline returns the user data to launch with: userData, which
// is base64 encoded like Config.UserData and may be empty, combined with
// deadlineBoothook into one multipart message, base64 encoded.
//
// cloud-init reads each part the way it would read it as the whole user
// data, so the caller's part is unchanged: a cloud-config, a script or a MIME
// message of its own, which becomes a nested multipart. Gzipped user data is
// unpacked first and the result is gzipped again. A message over EC2's limit
// is gzipped too, since cloud-init unpacks gzipped user data.
func userDataWithDeadline(userData string, deadline time.Time) (string, error) {
	raw, err := base64.StdEncoding.DecodeString(userData)
	if err != nil {
		return "", fmt.Errorf("decoding user data: %w", err)
	}
	gzipped := isGzip(raw)
	if gzipped {
		if raw, err = gunzip(raw); err != nil {
			return "", fmt.Errorf("unpacking gzipped user data: %w", err)
		}
	}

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

	if len(raw) > 0 {
		header, content, err := userDataPart(raw)
		if err != nil {
			return "", err
		}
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
	if gzipped || len(out) > maxUserDataBytes {
		if out, err = gzipBytes(out); err != nil {
			return "", err
		}
	}
	if len(out) > maxUserDataBytes {
		return "", fmt.Errorf("user data is %d bytes with the deadline boothook, over EC2's %d byte limit", len(out), maxUserDataBytes)
	}
	return base64.StdEncoding.EncodeToString(out), nil
}

// userDataPart returns the caller's user data as a part of the combined
// message. cloud-init treats user data as MIME when "mime-version:" appears
// in its first 4096 bytes; such a message keeps its own headers, so a
// multipart one stays multipart. Anything else gets text/x-not-multipart,
// the type cloud-init gives user data that is not MIME, so it detects the
// format from the first line as before.
func userDataPart(raw []byte) (textproto.MIMEHeader, []byte, error) {
	head := raw[:min(len(raw), 4096)]
	if !bytes.Contains(bytes.ToLower(head), []byte("mime-version:")) {
		return textproto.MIMEHeader{"Content-Type": {"text/x-not-multipart"}}, raw, nil
	}
	m, err := mail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		return nil, nil, fmt.Errorf("parsing MIME user data: %w", err)
	}
	content, err := io.ReadAll(m.Body)
	if err != nil {
		return nil, nil, fmt.Errorf("reading MIME user data: %w", err)
	}
	header := make(textproto.MIMEHeader, len(m.Header))
	for k, v := range m.Header {
		if strings.EqualFold(k, "MIME-Version") {
			continue
		}
		header[k] = v
	}
	return header, content, nil
}

func isGzip(b []byte) bool { return len(b) > 2 && b[0] == 0x1f && b[1] == 0x8b }

func gunzip(b []byte) ([]byte, error) {
	r, err := gzip.NewReader(bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	defer r.Close()
	// The cap stops a gzip bomb from filling memory; real user data
	// unpacks to far less.
	const maxUnpacked = 64 * maxUserDataBytes
	out, err := io.ReadAll(io.LimitReader(r, maxUnpacked+1))
	if err != nil {
		return nil, err
	}
	if len(out) > maxUnpacked {
		return nil, fmt.Errorf("unpacks to over %d bytes", maxUnpacked)
	}
	return out, nil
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
