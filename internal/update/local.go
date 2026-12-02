package update

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"path/filepath"
	"slices"
	"sync"
	"time"

	v1 "github.com/google/go-containerregistry/pkg/v1"

	"github.com/OmniTrustILM/appliance-ng/internal/bundle"
	"github.com/OmniTrustILM/appliance-ng/internal/release"
)

// LocalEvery is how often every manager loads the bundles it holds into its node's registry.
const LocalEvery = time.Minute

// PeerTimeout bounds how long a load or an update waits for the other voting nodes' registries to serve the bundle.
const PeerTimeout = 10 * time.Minute

// peerPoll is how often a load or an update asks the other voting nodes' registries whether they serve the bundle.
const peerPoll = 10 * time.Second

// Peer is the registry of another voting node.
type Peer interface {
	// BundleIndex returns the index of the bundle of kind tagged tag, whose images it reads as they are used.
	BundleIndex(ctx context.Context, kind, tag string) (v1.ImageIndex, error)
	// TaggedImages returns the images whose upstream tag points at them.
	TaggedImages(ctx context.Context, images []bundle.ImageRef) ([]bundle.ImageRef, error)
	// Bundles lists the bundles of kind the registry serves as their tags.
	Bundles(ctx context.Context, kind string) ([]string, error)
}

// errNoRegistry is the registry of the manager's node that does not answer, as while it starts.
var errNoRegistry = errors.New("the node's registry does not answer")

// KeepLocal loads each bundle of the manager's arch stored in the loader's directory with LoadLocal, at once and then
// every LocalEvery until ctx ends. It runs on every manager: a follower holds the copies of the leader's bundles.
func (l *Loader) KeepLocal(ctx context.Context) error {
	ticker := time.NewTicker(LocalEvery)
	defer ticker.Stop()
	for {
		l.loadStored(ctx)
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

// loadStored loads each stored bundle of the manager's arch with LoadLocal, and then, on a follower, prunes its node's
// registry to the stored bundles. It holds the shared admission, so that it never puts back a bundle a load on the
// leader just pruned from the registry, and waits for the next time while a long operation runs. A bundle whose copy
// has no metadata yet, and a registry that does not answer yet, are tried again next time.
func (l *Loader) loadStored(ctx context.Context) {
	unhold, err := l.deps.Admission.Hold()
	if err != nil {
		l.deps.Log.Debug("the stored bundles wait for a long operation to end")
		return
	}
	defer unhold()
	for _, kind := range storedKinds {
		for _, t := range l.storedTags(kind) {
			if _, ok := tagVersion(t, l.deps.Arch); ok {
				l.loadStoredBundle(ctx, kind, t)
			}
		}
	}
	l.pruneToStored(ctx)
}

// storedKinds are the kinds of the bundles every manager loads into its node's registry.
var storedKinds = []string{release.BundleSystem, release.BundlePlatform}

// loadStoredBundle loads the stored bundle t of kind with LoadLocal. A failure is a warning once until the bundle
// loads; the same failure each time after, and one cut off as the manager stops, is logged at debug level.
func (l *Loader) loadStoredBundle(ctx context.Context, kind, t string) {
	err := l.LoadLocal(ctx, filepath.Join(l.deps.Dir, kind, t))
	switch {
	case err == nil:
		delete(l.warned, kind+"/"+t)
	case ctx.Err() != nil:
		l.deps.Log.Debug("stopped loading a stored bundle as the manager stops", "kind", kind, "bundle", t,
			"error", err)
	case errors.Is(err, fs.ErrNotExist) || errors.Is(err, errNoRegistry):
		l.deps.Log.Debug("a stored bundle is not loaded into the node's registry yet", "kind", kind, "bundle", t,
			"error", err)
	case l.warned[kind+"/"+t]:
		l.deps.Log.Debug("a stored bundle is still not loaded into the node's registry", "kind", kind, "bundle", t,
			"error", err)
	default:
		l.warned[kind+"/"+t] = true
		l.deps.Log.Warn("could not load a stored bundle into the node's registry; it is tried again every minute",
			"kind", kind, "bundle", t, "error", err)
	}
}

// pruneToStored prunes the registry of a follower's node to the bundles whose copies the node holds: the leader's
// bundle directories, copied, are what every node's registry keeps. A kind without copies is left alone.
func (l *Loader) pruneToStored(ctx context.Context) {
	if l.deps.Leader == nil {
		return
	}
	if leader, err := l.deps.Leader(ctx); err != nil || leader == nil {
		return
	}
	reg, err := l.deps.Registry(ctx)
	if err != nil {
		l.deps.Log.Debug("the node's registry is pruned once it answers", "error", err)
		return
	}
	for _, kind := range storedKinds {
		stored := l.storedTags(kind)
		if len(stored) == 0 {
			continue
		}
		if err := reg.Prune(ctx, kind, stored); err != nil {
			l.deps.Log.Debug("could not prune the node's registry; it is tried again", "kind", kind, "failure", reasonOf(err))
		}
	}
}

// awaitPeers waits, up to PeerTimeout, until the registry of every other voting node that answers serves the bundle
// md, which each node loads from its copy of the bundle's directory. A node that does not answer, or does not serve
// the bundle in time, is a warning and loads it later; it fails nothing.
func (l *Loader) awaitPeers(ctx context.Context, md bundle.Metadata) {
	t := tag(md.Version, md.Arch)
	w := peerWait{peers: l.deps.Peers, timeout: l.deps.PeerTimeout, poll: l.deps.PeerPoll, log: l.deps.Log}
	w.await(ctx, func(ctx context.Context, p Peer) (bool, error) {
		held, err := p.Bundles(ctx, md.Kind)
		return slices.Contains(held, t), err
	}, "a voting node's registry does not serve the loaded bundle yet; it loads it later",
		"kind", md.Kind, "version", md.Version)
}

// peerWait waits for the registries of the other voting nodes, which peers returns, asking each every poll for up to
// timeout.
type peerWait struct {
	peers         func(ctx context.Context) ([]Peer, error)
	timeout, poll time.Duration
	log           *slog.Logger
}

// await waits until ready reports that each registry that answers holds what is waited for. A registry that does
// not answer, or is not ready in time, is a warning with msg and args; it fails nothing.
func (w peerWait) await(ctx context.Context, ready func(context.Context, Peer) (bool, error), msg string, args ...any) {
	if w.peers == nil {
		return
	}
	peers, err := w.peers(ctx)
	if err != nil {
		w.log.Warn("could not find the other voting nodes to await their registries", "error", err)
		return
	}
	ctx, cancel := context.WithTimeout(ctx, w.timeout)
	defer cancel()
	var wg sync.WaitGroup
	for _, p := range peers {
		wg.Go(func() {
			if err := w.awaitOne(ctx, p, ready); err != nil {
				w.log.Warn(msg, slices.Concat(args, []any{"error", err})...)
			}
		})
	}
	wg.Wait()
}

// awaitOne asks p every poll until ready reports it ready; it fails at once when p does not answer.
func (w peerWait) awaitOne(ctx context.Context, p Peer, ready func(context.Context, Peer) (bool, error)) error {
	for {
		ok, err := ready(ctx, p)
		if err != nil {
			return err
		}
		if ok {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("not ready in time: %w", ctx.Err())
		case <-time.After(w.poll):
		}
	}
}

// LoadLocal pushes the bundle stored in dir into the registry of the manager's node unless it holds it already,
// reading the bundle's images from the registry of another voting node that holds it, and then tags the images the
// leader's registry tags under their upstream names, as an update on the leader tags them, so that a pod on this node
// pulls such a tag offline. The bundle was verified when it was loaded; each image is read by the digest its stored
// metadata lists.
func (l *Loader) LoadLocal(ctx context.Context, dir string) error {
	md, err := readMetadata(dir)
	if err != nil {
		return err
	}
	reg, err := l.deps.Registry(ctx)
	if err != nil {
		return fmt.Errorf("%w: %w", errNoRegistry, err)
	}
	held, err := reg.Bundles(ctx, md.Kind)
	if err != nil {
		return fmt.Errorf("%w: %w", errNoRegistry, err)
	}
	if !slices.Contains(held, tag(md.Version, md.Arch)) {
		if err := l.pushFromPeers(ctx, reg, md); err != nil {
			return err
		}
	}
	return l.tagAsLeader(ctx, reg, md)
}

// pushFromPeers pushes the bundle md into reg, reading it from the first other voting node's registry that holds it.
func (l *Loader) pushFromPeers(ctx context.Context, reg Registry, md *bundle.Metadata) error {
	var peers []Peer
	if l.deps.Peers != nil {
		var err error
		if peers, err = l.deps.Peers(ctx); err != nil {
			return fmt.Errorf("find the other voting nodes: %w", err)
		}
	}
	t := tag(md.Version, md.Arch)
	var errs []error
	for _, p := range peers {
		index, err := p.BundleIndex(ctx, md.Kind, t)
		if err == nil {
			err = reg.PushBundle(ctx, remoteSource{index: index, md: *md}, *md, nil)
		}
		if err == nil {
			l.deps.Log.Info("loaded a stored bundle into the node's registry", "kind", md.Kind, "version", md.Version)
			return nil
		}
		errs = append(errs, err)
	}
	missing := fmt.Errorf("no other voting node's registry serves the %s bundle %s", md.Kind, t)
	return errors.Join(append([]error{missing}, errs...)...)
}

// tagAsLeader tags in reg the images of md that the leader's registry tags and reg does not yet.
func (l *Loader) tagAsLeader(ctx context.Context, reg Registry, md *bundle.Metadata) error {
	if l.deps.Leader == nil {
		return nil
	}
	leader, err := l.deps.Leader(ctx)
	if err != nil || leader == nil {
		return err
	}
	want, err := leader.TaggedImages(ctx, md.Images)
	if err != nil {
		return fmt.Errorf("read the leader's tags: %w", err)
	}
	have, err := reg.TaggedImages(ctx, want)
	if err != nil {
		return fmt.Errorf("%w: %w", errNoRegistry, err)
	}
	missing := slices.DeleteFunc(want, func(im bundle.ImageRef) bool { return slices.Contains(have, im) })
	if len(missing) == 0 {
		return nil
	}
	if err := reg.TagImages(ctx, missing); err != nil {
		return fmt.Errorf("tag the images the leader tags: %w", err)
	}
	l.deps.Log.Info("tagged a stored bundle's images as the leader tags them", "kind", md.Kind, "version", md.Version,
		"images", len(missing))
	return nil
}
