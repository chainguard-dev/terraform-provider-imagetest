package sshhost

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync/atomic"
	"time"

	"github.com/chainguard-dev/clog"
	cerrdefs "github.com/containerd/errdefs"
	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	ggcrv1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
	"github.com/moby/moby/api/types/jsonstream"
	"github.com/moby/moby/client"
)

// loadedTagPrefix starts the tag a by-digest image is loaded under. A
// loaded image has no RepoDigests, so the daemon can't find it by digest;
// the tag carries the digest instead, e.g.
// registry.example/repo:imagetest-sha256-<hex>.
const loadedTagPrefix = "imagetest-"

// loadedName returns the name ref has in the host's daemon once it is
// loaded: a tag as given, and a digest as a tag that carries the digest.
func loadedName(ref name.Reference) name.Tag {
	switch r := ref.(type) {
	case name.Tag:
		return r
	case name.Digest:
		return r.Context().Tag(loadedTagPrefix + strings.ReplaceAll(r.DigestStr(), ":", "-"))
	default:
		return ref.Context().Tag(loadedTagPrefix + ref.Identifier())
	}
}

// containerImage returns the name a test container is created from.
func (h *Host) containerImage(ref name.Reference) string {
	if h.LoadImagesOverSSH {
		return loadedName(ref).String()
	}
	return ref.String()
}

// loadImage copies ref into the host's daemon over the Docker tunnel. It
// reads the image from its registry with the caller's keychain, for the
// daemon's own platform, so no registry credential reaches the host. When
// the daemon already has the image under its loaded name, with an ID that
// is the image's config or manifest digest, nothing is sent. Otherwise the
// image goes over as a docker-save tarball, streamed as it is read, and the
// bytes sent and the time taken are logged.
func loadImage(ctx context.Context, cli *client.Client, ref name.Reference) error {
	log := clog.FromContext(ctx)

	platform, err := daemonPlatform(ctx, cli)
	if err != nil {
		return err
	}

	img, err := remote.Image(ref,
		remote.WithContext(ctx),
		remote.WithAuthFromKeychain(authn.DefaultKeychain),
		remote.WithPlatform(platform),
	)
	if err != nil {
		return fmt.Errorf("reading %s from its registry: %w", ref, err)
	}
	configDigest, err := img.ConfigName()
	if err != nil {
		return fmt.Errorf("reading %s config digest: %w", ref, err)
	}
	manifestDigest, err := img.Digest()
	if err != nil {
		return fmt.Errorf("reading %s manifest digest: %w", ref, err)
	}

	tag := loadedName(ref)
	present, err := hasImage(ctx, cli, tag, configDigest, manifestDigest)
	if err != nil {
		return err
	}
	if present {
		log.Info("image already on the host, not loading", "image", ref.String(), "loaded_as", tag.String(), "digest", manifestDigest.String())
		return nil
	}

	start := time.Now()
	sent, err := streamLoad(ctx, cli, tag, img)
	elapsed := time.Since(start)
	if err != nil {
		log.Warn("image load failed", "image", ref.String(), "bytes", sent, "duration", elapsed.String(), "error", err)
		return err
	}

	// Check the result rather than trust the stream: an image under the
	// loaded name with another ID means the load did not take.
	present, err = hasImage(ctx, cli, tag, configDigest, manifestDigest)
	if err != nil {
		return err
	}
	if !present {
		return fmt.Errorf("loaded %s as %s, but the daemon has no image with digest %s or %s under that name", ref, tag, configDigest, manifestDigest)
	}

	log.Info("loaded image over ssh",
		"image", ref.String(),
		"loaded_as", tag.String(),
		"digest", manifestDigest.String(),
		"platform", platform.String(),
		"bytes", sent,
		"duration", elapsed.String(),
		"mib_per_second", fmt.Sprintf("%.1f", float64(sent)/(1<<20)/max(elapsed.Seconds(), 0.001)),
	)
	return nil
}

// daemonPlatform returns the OS and architecture the daemon runs on, the
// platform an image is read for. The daemon would select the same one from
// a multi-arch index on a pull.
func daemonPlatform(ctx context.Context, cli *client.Client) (ggcrv1.Platform, error) {
	v, err := cli.ServerVersion(ctx, client.ServerVersionOptions{})
	if err != nil {
		return ggcrv1.Platform{}, fmt.Errorf("reading the daemon's platform: %w", err)
	}
	if v.Os == "" || v.Arch == "" {
		return ggcrv1.Platform{}, fmt.Errorf("the daemon reports no platform (os %q, arch %q)", v.Os, v.Arch)
	}
	return ggcrv1.Platform{OS: v.Os, Architecture: v.Arch}, nil
}

// hasImage reports whether the daemon has an image named tag whose ID is
// one of digests. The classic image store's ID is the config digest; the
// containerd image store's is the manifest digest. A different ID under the
// name is not the image, and it is loaded again.
func hasImage(ctx context.Context, cli *client.Client, tag name.Tag, digests ...ggcrv1.Hash) (bool, error) {
	res, err := cli.ImageInspect(ctx, tag.String())
	if cerrdefs.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("inspecting %s on the host: %w", tag, err)
	}
	for _, d := range digests {
		if res.ID == d.String() {
			return true, nil
		}
	}
	clog.FromContext(ctx).Info("image on the host has another ID, loading it again", "image", tag.String(), "id", res.ID)
	return false, nil
}

// streamLoad writes img as a docker-save tarball tagged tag into the
// daemon's ImageLoad, without staging it on disk, and returns the bytes
// sent. Layers are read from the registry as the tarball is written.
func streamLoad(ctx context.Context, cli *client.Client, tag name.Tag, img ggcrv1.Image) (int64, error) {
	pr, pw := io.Pipe()
	body := &countingReader{r: pr}

	written := make(chan error, 1)
	go func() {
		err := tarball.Write(tag, img, pw)
		_ = pw.CloseWithError(err)
		written <- err
	}()

	loadErr := func() error {
		res, err := cli.ImageLoad(ctx, body, client.ImageLoadWithQuiet(true))
		if err != nil {
			return fmt.Errorf("loading %s on the host: %w", tag, err)
		}
		defer res.Close()
		return loadStreamError(res)
	}()

	// Unblock the writer if the daemon stopped reading, then wait for it.
	_ = pr.CloseWithError(errors.Join(loadErr, errors.New("image load ended")))
	writeErr := <-written

	sent := body.n.Load()
	if loadErr != nil {
		return sent, loadErr
	}
	if writeErr != nil {
		return sent, fmt.Errorf("writing %s for the load: %w", tag, writeErr)
	}
	return sent, nil
}

// loadStreamError reads the ImageLoad response stream to its end and
// returns the first error it reports. The API answers a load with 200 and
// reports failures, such as a truncated tarball, as messages in the stream.
func loadStreamError(r io.Reader) error {
	dec := json.NewDecoder(bufio.NewReader(r))
	for {
		var m jsonstream.Message
		if err := dec.Decode(&m); errors.Is(err, io.EOF) {
			return nil
		} else if err != nil {
			return fmt.Errorf("reading the image load response: %w", err)
		}
		if m.Error != nil {
			return fmt.Errorf("image load: %w", m.Error)
		}
	}
}

// countingReader counts the bytes read through it.
type countingReader struct {
	r io.Reader
	n atomic.Int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n.Add(int64(n))
	return n, err
}
