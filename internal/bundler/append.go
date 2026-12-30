package bundler

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"

	"github.com/chainguard-dev/terraform-provider-imagetest/internal/registrytransport"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"
)

type MutateOpts struct {
	RemoteOptions []remote.Option
	ImageMutators []func(base v1.Image) (v1.Image, error)
}

// mutateAttempts bounds how often Mutate retries after a context error
// that is not its caller's (see Mutate).
const mutateAttempts = 3

// Mutate pushes base with opts.ImageMutators applied to each of its images
// into target, and returns the pushed reference.
//
// opts.RemoteOptions usually reuse the provider's shared puller and pusher
// (remote.Reuse). Those set up each repository's reader and writer, and
// upload each blob, once for every caller at the same time: when the
// context of the caller that runs that setup or upload ends, every other
// caller waiting on it gets the same context error, and the failed reader,
// writer or upload is dropped. So Mutate tries again, up to mutateAttempts
// times in all, while its own context is live and the failure is a context
// error. Every step is idempotent: reads, and pushes by digest.
//
// Its error names each URL without its query
// (registrytransport.RedactURLQueries): net/http's *url.Error quotes a
// redirect's destination whole, a signed URL's signature included, when
// the transport refuses to follow it.
func Mutate(ctx context.Context, base name.Reference, target name.Repository, opts MutateOpts) (name.Reference, error) {
	for attempt := 1; ; attempt++ {
		ref, err := mutateOnce(ctx, base, target, opts)
		if err == nil || attempt == mutateAttempts || ctx.Err() != nil || !isContextError(err) {
			return ref, registrytransport.RedactURLQueries(err)
		}
	}
}

// isContextError reports whether err is a context's cancellation or
// deadline. A network timeout (a dial, TLS handshake or response header
// timeout) also matches context.DeadlineExceeded with errors.Is, but is no
// context's error and is not retried, so the deadline is matched by its
// type: the error a context gives once its deadline passes.
func isContextError(err error) bool {
	return errors.Is(err, context.Canceled) || errors.As(err, reflect.New(deadlineType).Interface())
}

// deadlineType is the type of context.DeadlineExceeded, which is unexported.
var deadlineType = reflect.TypeOf(context.DeadlineExceeded)

func mutateOnce(ctx context.Context, base name.Reference, target name.Repository, opts MutateOpts) (name.Reference, error) {
	// A fresh slice: opts.RemoteOptions is the provider's, shared by every
	// resource it configures, and appending to it in place could overwrite
	// another bundle's context in spare capacity.
	ropts := append(slices.Clip(opts.RemoteOptions), remote.WithContext(ctx))

	desc, err := remote.Get(base, ropts...)
	if err != nil {
		return nil, fmt.Errorf("failed to get image: %w", err)
	}

	if desc.MediaType.IsIndex() {
		baseidx, err := desc.ImageIndex()
		if err != nil {
			return nil, fmt.Errorf("failed to get image index: %w", err)
		}

		var midx v1.ImageIndex = empty.Index

		mfst, err := baseidx.IndexManifest()
		if err != nil {
			return nil, fmt.Errorf("failed to get index manifest: %w", err)
		}

		for _, m := range mfst.Manifests {
			img, err := baseidx.Image(m.Digest)
			if err != nil {
				return nil, fmt.Errorf("failed to load image: %w", err)
			}

			for _, mutator := range opts.ImageMutators {
				img, err = mutator(img)
				if err != nil {
					return nil, fmt.Errorf("failed to mutate image: %w", err)
				}
			}

			dig, err := img.Digest()
			if err != nil {
				return nil, fmt.Errorf("failed to get digest: %w", err)
			}

			if err := remote.Write(target.Digest(dig.String()), img, ropts...); err != nil {
				return nil, fmt.Errorf("failed to push image: %w", err)
			}

			midx = mutate.AppendManifests(midx, mutate.IndexAddendum{
				Add:          img,
				MediaType:    m.MediaType,
				URLs:         m.URLs,
				Annotations:  m.Annotations,
				Platform:     m.Platform,
				ArtifactType: m.ArtifactType,
			})
		}

		dig, err := midx.Digest()
		if err != nil {
			return nil, fmt.Errorf("failed to get index digest: %w", err)
		}

		ref := target.Digest(dig.String())
		if err := remote.WriteIndex(ref, midx, ropts...); err != nil {
			return nil, fmt.Errorf("failed to push index: %w", err)
		}

		return ref, nil

	} else if desc.MediaType.IsImage() {
		img, err := remote.Image(base, ropts...)
		if err != nil {
			return nil, fmt.Errorf("failed to get image: %w", err)
		}

		for _, mutator := range opts.ImageMutators {
			img, err = mutator(img)
			if err != nil {
				return nil, fmt.Errorf("failed to mutate image: %w", err)
			}
		}

		mdig, err := img.Digest()
		if err != nil {
			return nil, fmt.Errorf("failed to get digest: %w", err)
		}

		ref := target.Digest(mdig.String())
		if err := remote.Write(ref, img, ropts...); err != nil {
			return nil, fmt.Errorf("failed to push image: %w", err)
		}

		return ref, nil
	}

	return nil, fmt.Errorf("reference [%s] uses an unsupported media type: [%s]", base.String(), desc.MediaType)
}
