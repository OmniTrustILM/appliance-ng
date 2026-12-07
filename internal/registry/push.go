package registry

import (
	"context"
	"fmt"
	"log/slog"
	"strings"

	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote"

	"github.com/OmniTrustILM/appliance-ng/internal/bundle"
	"github.com/OmniTrustILM/appliance-ng/internal/release"
	"github.com/OmniTrustILM/appliance-ng/internal/secureboot"
)

// annotationRefName names, in a bundle index, the reference an image was built from.
const annotationRefName = "org.opencontainers.image.ref.name"

// Source is a verified bundle.
type Source interface {
	Images() ([]bundle.Image, error)
	Index() (v1.ImageIndex, error)
}

// PushBundle pushes the images of the verified bundle b into the registry, each under its upstream name by its digest
// alone, and then the bundle index as appliance/<kind>:<version>-<arch>. A load creates no upstream tag, so a workload
// pulling one is not moved to the bundle's image. Blobs the registry already holds are skipped, so a push that failed
// can be repeated. progress, if set, is told the bytes of images pushed and the total.
func (c *Client) PushBundle(ctx context.Context, b Source, md bundle.Metadata, progress func(done, total int64)) error {
	images, err := b.Images()
	if err != nil {
		return err
	}
	targets, err := c.targets(images)
	if err != nil {
		return err
	}
	repo, err := c.repository(bundleRepository(md.Kind))
	if err != nil {
		return err
	}
	var total int64
	for _, im := range images {
		total += im.Ref.Size
	}
	var done int64
	for i, im := range images {
		report := func(n int64) {
			if progress != nil {
				progress(done+min(n, im.Ref.Size), total)
			}
		}
		if err := c.pushImage(ctx, targets[i], im.Image, report); err != nil {
			return fmt.Errorf("push image %s: %w", im.Ref.Ref, err)
		}
		done += im.Ref.Size
		report(0)
		slog.InfoContext(ctx, "pushed bundle image", "ref", im.Ref.Ref, "digest", im.Ref.Digest)
	}
	index, err := b.Index()
	if err != nil {
		return err
	}
	tag := md.Version + "-" + md.Arch
	if err := remote.WriteIndex(repo.Tag(tag), index, c.options(ctx)...); err != nil {
		return fmt.Errorf("push bundle %s %s: %w", md.Kind, tag, err)
	}
	slog.InfoContext(ctx, "pushed bundle", "kind", md.Kind, "bundle", tag)
	return nil
}

// BundleIndex returns the index of the bundle of kind tagged tag, <version>-<arch>, in the registry, which reads
// the bundle's images from the registry as they are used. A manager reads it from another voting node's registry to
// fill its own with PushBundle.
func (c *Client) BundleIndex(ctx context.Context, kind, tag string) (v1.ImageIndex, error) {
	repo, err := c.repository(bundleRepository(kind))
	if err != nil {
		return nil, err
	}
	index, err := remote.Index(repo.Tag(tag), c.options(ctx)...)
	if err != nil {
		return nil, fmt.Errorf("read bundle %s %s from %s: %w", kind, tag, c.host, err)
	}
	return index, nil
}

// targets returns the reference by digest under its upstream name of each image, so that a bad reference is refused
// before anything is pushed.
func (c *Client) targets(images []bundle.Image) ([]name.Digest, error) {
	refs := make([]name.Digest, 0, len(images))
	for _, im := range images {
		ref, _, err := c.imageRefs(im.Ref)
		if err != nil {
			return nil, err
		}
		refs = append(refs, ref)
	}
	return refs, nil
}

// pushImage pushes img as ref; report is told the bytes written of the image.
func (c *Client) pushImage(ctx context.Context, ref name.Digest, img v1.Image, report func(written int64)) error {
	updates := make(chan v1.Update, 16)
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		for u := range updates {
			if u.Error == nil {
				report(u.Complete)
			}
		}
	}()
	err := remote.Write(ref, img, append(c.options(ctx), remote.WithProgress(updates))...)
	<-finished
	return err
}

// splitRef splits an image reference as release.yaml writes it, [<host>/]<path>[:<tag>][@<digest>], into the repository
// and the tag. The repository is the name in the registry, as containerd resolves it (release.Repository), under the
// registry host's mirror path.
func splitRef(ref string) (repo, tag string, err error) {
	repo, _, _ = strings.Cut(ref, "@")
	if i := strings.LastIndex(repo, ":"); i > strings.LastIndex(repo, "/") {
		repo, tag = repo[:i], repo[i+1:]
	}
	if repo != "" {
		repo = release.Repository(repo)
	}
	host, path, _ := strings.Cut(repo, "/")
	if host == "" || path == "" || strings.HasSuffix(path, "/") {
		return "", "", fmt.Errorf("the image reference %q has no repository", ref)
	}
	return release.MirrorPath(host) + "/" + path, tag, nil
}

// TagImages tags each image the registry holds by its digest under its upstream name with the tag of its reference,
// so that a workload pulling that tag through the registry mirror gets the image. It tags nothing unless the registry
// holds every image, and fails with the registry's not-found error then. Tagging again changes nothing.
func (c *Client) TagImages(ctx context.Context, images []bundle.ImageRef) error {
	tags := make([]name.Tag, 0, len(images))
	descs := make([]*remote.Descriptor, 0, len(images))
	for _, im := range images {
		ref, tag, err := c.imageRefs(im)
		if err != nil {
			return err
		}
		desc, err := remote.Get(ref, c.options(ctx)...)
		if err != nil {
			return fmt.Errorf("image %s: %w", im.Ref, err)
		}
		tags, descs = append(tags, tag), append(descs, desc)
	}
	for i, tag := range tags {
		if tag.TagStr() == "" {
			continue
		}
		if err := remote.Tag(tag, descs[i], c.options(ctx)...); err != nil {
			return fmt.Errorf("tag image %s: %w", images[i].Ref, err)
		}
		slog.InfoContext(ctx, "tagged bundle image", "ref", images[i].Ref, "digest", images[i].Digest)
	}
	return nil
}

// TaggedImages returns the images whose upstream tag the registry holds pointing at the image, as TagImages tags
// them; images without a tag are left out.
func (c *Client) TaggedImages(ctx context.Context, images []bundle.ImageRef) ([]bundle.ImageRef, error) {
	var tagged []bundle.ImageRef
	for _, im := range images {
		_, tag, err := c.imageRefs(im)
		if err != nil {
			return nil, err
		}
		if tag.TagStr() == "" {
			continue
		}
		desc, err := remote.Head(tag, c.options(ctx)...)
		switch {
		case isNotFound(err):
		case err != nil:
			return nil, fmt.Errorf("image %s: %w", im.Ref, err)
		case desc.Digest.String() == im.Digest:
			tagged = append(tagged, im)
		}
	}
	return tagged, nil
}

// imageRefs returns the reference by digest of im in the registry and its upstream tag, empty when its reference
// names none.
func (c *Client) imageRefs(im bundle.ImageRef) (name.Digest, name.Tag, error) {
	path, tag, err := splitRef(im.Ref)
	if err != nil {
		return name.Digest{}, name.Tag{}, err
	}
	repo, err := c.repository(path)
	if err != nil {
		return name.Digest{}, name.Tag{}, err
	}
	digest, err := v1.NewHash(im.Digest)
	if err != nil {
		return name.Digest{}, name.Tag{}, fmt.Errorf("image %s: %w", im.Ref, err)
	}
	var t name.Tag
	if tag != "" {
		t = repo.Tag(tag)
	}
	return repo.Digest(digest.String()), t, nil
}

// HasImage reports whether the registry holds the tag of the image reference ref under its upstream name, as a pull
// through the registry mirror asks for it.
func (c *Client) HasImage(ctx context.Context, ref string) (bool, error) {
	path, tag, err := splitRef(ref)
	if err != nil {
		return false, err
	}
	if tag == "" {
		return false, fmt.Errorf("the image reference %q has no tag", ref)
	}
	repo, err := c.repository(path)
	if err != nil {
		return false, err
	}
	_, err = remote.Head(repo.Tag(tag), c.options(ctx)...)
	switch {
	case isNotFound(err):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("image %s: %w", ref, err)
	}
	return true, nil
}

// CheckStaged refuses, with secureboot.ErrNotSigned, the installer image im of the registry unless its boot binaries
// are signed by a certificate whose fingerprint is among enrolled. The binary being checked is kept in scratch, a
// writable directory.
func (c *Client) CheckStaged(ctx context.Context, im bundle.ImageRef, enrolled []string, scratch string) error {
	ref, _, err := c.imageRefs(im)
	if err != nil {
		return err
	}
	return secureboot.CheckStaged(ctx, ref.String(), enrolled, secureboot.WithRegistry(c.options(ctx)...),
		secureboot.WithScratchDir(scratch))
}
