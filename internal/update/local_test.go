package update_test

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote"

	"github.com/OmniTrustILM/appliance-ng/internal/bundle"
	"github.com/OmniTrustILM/appliance-ng/internal/registry"
	"github.com/OmniTrustILM/appliance-ng/internal/release"
	"github.com/OmniTrustILM/appliance-ng/internal/update"
)

// peerOf is the registry of e's node as another voting node reads it: anonymously.
func peerOf(e *env) update.Peer {
	return registry.New(e.zotHost, e.zotPool, "", "")
}

// copyBundle copies the bundle directory of kind and tag from the leader to the follower, as the copier does.
func copyBundle(t *testing.T, leader, follower *env, kind, tag string) string {
	t.Helper()
	dst := filepath.Join(follower.dir, kind, tag)
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.CopyFS(dst, os.DirFS(filepath.Join(leader.dir, kind, tag))); err != nil {
		t.Fatal(err)
	}
	return dst
}

// TestFollowerLoadsItsZotFromCopiedBundle fills a follower's zot with a bundle whose files the leader copied to it,
// reading its images from a voting node's zot that holds it, and leaves a bundle its zot holds alone.
func TestFollowerLoadsItsZotFromCopiedBundle(t *testing.T) {
	leader, follower, other := newEnv(t), newEnv(t), newEnv(t)
	if _, err := leader.loader().Load(t.Context(), release.BundlePlatform, leader.upload(leader.build(leader.platform("1.1.0", "2.20.0")))); err != nil {
		t.Fatal(err)
	}
	dir := copyBundle(t, leader, follower, release.BundlePlatform, "1.1.0-amd64")
	// The first voting node's zot lacks the bundle too.
	follower.peers = []update.Peer{peerOf(other), peerOf(leader)}
	l := follower.loader()

	if err := l.LoadLocal(t.Context(), dir); err != nil {
		t.Fatal(err)
	}
	if got := follower.zotBundles(release.BundlePlatform); !slices.Equal(got, []string{"1.1.0-amd64"}) {
		t.Errorf("follower's zot bundles %v, want the copied one", got)
	}
	got, want := follower.zotRepositories(), leader.zotRepositories()
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("follower's zot repositories %v, want the leader's %v", got, want)
	}
	follower.peers = nil
	if err := l.LoadLocal(t.Context(), dir); err != nil {
		t.Errorf("LoadLocal of a bundle the zot holds: %v, want nothing to do", err)
	}
	if follower.audit.last().Action != "" || follower.appliance().Status.Updates != nil {
		t.Error("a local load is recorded; only the leader's load is")
	}
}

func TestLoadLocalFailsWithoutAVotingNodeThatHoldsTheBundle(t *testing.T) {
	leader, follower, other := newEnv(t), newEnv(t), newEnv(t)
	if _, err := leader.loader().Load(t.Context(), release.BundleSystem, leader.upload(leader.build(leader.system("1.1.0")))); err != nil {
		t.Fatal(err)
	}
	dir := copyBundle(t, leader, follower, release.BundleSystem, "1.1.0-amd64")
	follower.peers = []update.Peer{peerOf(other)}
	if err := follower.loader().LoadLocal(t.Context(), dir); err == nil || !strings.Contains(err.Error(), "1.1.0-amd64") {
		t.Errorf("LoadLocal = %v, want an error naming the bundle", err)
	}
	if got := follower.zotBundles(release.BundleSystem); len(got) != 0 {
		t.Errorf("follower's zot bundles %v, want none", got)
	}
	if err := follower.loader().LoadLocal(t.Context(), filepath.Join(follower.dir, "missing")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("LoadLocal of a directory without a bundle = %v, want not found", err)
	}
}

// TestKeepLocalLoadsEveryStoredBundle loads each bundle of the manager's arch the follower holds a copy of, once the
// manager runs.
func TestKeepLocalLoadsEveryStoredBundle(t *testing.T) {
	leader, follower := newEnv(t), newEnv(t)
	l := leader.loader()
	for kind, s := range map[string]spec{release.BundleSystem: leader.system("1.1.0"), release.BundlePlatform: leader.platform("1.1.0", "2.20.0")} {
		if _, err := l.Load(t.Context(), kind, leader.upload(leader.build(s))); err != nil {
			t.Fatal(err)
		}
		copyBundle(t, leader, follower, kind, "1.1.0-amd64")
	}
	// A partial copy and a bundle of another arch are left alone.
	for _, d := range []string{"1.2.0-amd64", "1.1.0-arm64"} {
		if err := os.MkdirAll(filepath.Join(follower.dir, release.BundlePlatform, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	follower.peers = []update.Peer{peerOf(leader)}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error)
	go func() { done <- follower.loader().KeepLocal(ctx) }()
	loaded := func() bool {
		return len(follower.zotBundles(release.BundleSystem)) == 1 && len(follower.zotBundles(release.BundlePlatform)) == 1
	}
	for deadline := time.Now().Add(10 * time.Second); !loaded() && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{release.BundleSystem, release.BundlePlatform} {
		if got := follower.zotBundles(kind); !slices.Equal(got, []string{"1.1.0-amd64"}) {
			t.Errorf("follower's zot %s bundles %v, want the copied one", kind, got)
		}
	}
	if strings.Contains(follower.logs.String(), "level=WARN") {
		t.Errorf("warnings logged:\n%s", follower.logs)
	}
}

// stoppingPeer is a voting node's registry that stops the manager as its bundle is read.
type stoppingPeer struct {
	update.Peer
	stop context.CancelFunc
}

func (p stoppingPeer) BundleIndex(ctx context.Context, kind, tag string) (v1.ImageIndex, error) {
	p.stop()
	return p.Peer.BundleIndex(ctx, kind, tag)
}

// TestKeepLocalStopsQuietly logs no warning for a push the manager's stop cuts off.
func TestKeepLocalStopsQuietly(t *testing.T) {
	leader, follower := newEnv(t), newEnv(t)
	if _, err := leader.loader().Load(t.Context(), release.BundlePlatform, leader.upload(leader.build(leader.platform("1.1.0", "2.20.0")))); err != nil {
		t.Fatal(err)
	}
	copyBundle(t, leader, follower, release.BundlePlatform, "1.1.0-amd64")
	ctx, cancel := context.WithCancel(t.Context())
	follower.peers = []update.Peer{stoppingPeer{Peer: peerOf(leader), stop: cancel}}
	if err := follower.loader().KeepLocal(ctx); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(follower.logs.String(), "level=WARN") {
		t.Errorf("warnings logged:\n%s", follower.logs)
	}
}

// TestKeepLocalWaitsForALongOperation loads nothing while a load, a backup, a restore or an update runs on the
// manager, so that it never puts back a bundle that load prunes.
func TestKeepLocalWaitsForALongOperation(t *testing.T) {
	leader, follower := newEnv(t), newEnv(t)
	if _, err := leader.loader().Load(t.Context(), release.BundlePlatform, leader.upload(leader.build(leader.platform("1.1.0", "2.20.0")))); err != nil {
		t.Fatal(err)
	}
	copyBundle(t, leader, follower, release.BundlePlatform, "1.1.0-amd64")
	follower.peers = []update.Peer{peerOf(leader)}
	unhold, err := follower.lock.Hold()
	if err != nil {
		t.Fatal(err)
	}
	defer unhold()
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	if err := follower.loader().KeepLocal(ctx); err != nil {
		t.Fatal(err)
	}
	if got := follower.zotBundles(release.BundlePlatform); len(got) != 0 {
		t.Errorf("follower's zot bundles %v, want none while a long operation runs", got)
	}
}

// upstreamTags returns, for each image of md with a tag, the digest that tag points to in e's zot, or "" without it.
func upstreamTags(t *testing.T, e *env, md bundle.Metadata) map[string]string {
	t.Helper()
	tags := map[string]string{}
	for _, im := range md.Images {
		repo, tag, ok := strings.Cut(strings.TrimPrefix(im.Ref, sourceHost+"/"), ":")
		if !ok {
			continue
		}
		ref, err := name.NewTag(e.zotHost + "/" + release.MirrorPath(sourceHost) + "/" + repo + ":" + tag)
		if err != nil {
			t.Fatal(err)
		}
		desc, err := remote.Head(ref, remote.WithTransport(&http.Transport{TLSClientConfig: tlsConfig(e.zotPool)}))
		tags[im.Ref] = ""
		if err == nil {
			tags[im.Ref] = desc.Digest.String()
		}
	}
	return tags
}

// TestFollowerTagsWhatTheLeaderTagged gives a follower's zot the upstream tags the leader's update gave its own, for a
// bundle the follower loaded before and after the leader tagged it, so that a pod on the follower's node pulls the
// tag offline.
func TestFollowerTagsWhatTheLeaderTagged(t *testing.T) {
	leader, follower := newEnv(t), newEnv(t)
	md, err := leader.loader().Load(t.Context(), release.BundlePlatform, leader.upload(leader.build(leader.platform("1.1.0", "2.20.0"))))
	if err != nil {
		t.Fatal(err)
	}
	dir := copyBundle(t, leader, follower, release.BundlePlatform, "1.1.0-amd64")
	follower.peers, follower.leader = []update.Peer{peerOf(leader)}, peerOf(leader)
	l := follower.loader()
	if err := l.LoadLocal(t.Context(), dir); err != nil {
		t.Fatal(err)
	}
	for ref, digest := range upstreamTags(t, follower, md) {
		if digest != "" {
			t.Errorf("%s is tagged at %s before the leader tagged it", ref, digest)
		}
	}
	// The leader's platform update tags the bundle's images.
	if err := leader.zot.TagImages(t.Context(), md.Images); err != nil {
		t.Fatal(err)
	}
	if err := l.LoadLocal(t.Context(), dir); err != nil {
		t.Fatal(err)
	}
	want := upstreamTags(t, leader, md)
	if len(want) == 0 {
		t.Fatal("the bundle has no tagged image")
	}
	if got := upstreamTags(t, follower, md); !maps.Equal(got, want) {
		t.Errorf("follower's upstream tags %v, want the leader's %v", got, want)
	}
	// While this manager leads, nothing is tagged from elsewhere.
	other := newEnv(t)
	copyBundle(t, leader, other, release.BundlePlatform, "1.1.0-amd64")
	other.peers = []update.Peer{peerOf(leader)}
	if err := other.loader().LoadLocal(t.Context(), filepath.Join(other.dir, release.BundlePlatform, "1.1.0-amd64")); err != nil {
		t.Fatal(err)
	}
	for ref, digest := range upstreamTags(t, other, md) {
		if digest != "" {
			t.Errorf("the leader's own zot got %s tagged at %s from elsewhere", ref, digest)
		}
	}
}

// TestLoadAwaitsTheFollowersRegistries reports a bundle loaded only once the registry of each voting node that
// answers serves it, and warns of a voting node that does not answer without failing the load.
func TestLoadAwaitsTheFollowersRegistries(t *testing.T) {
	leader, follower := newEnv(t), newEnv(t)
	unreachable := registry.New("127.0.0.1:1", leader.zotPool, "", "")
	leader.peers = []update.Peer{peerOf(follower), unreachable}
	follower.peers = []update.Peer{peerOf(leader)}
	loaded := make(chan error, 1)
	leader.replicas = replicasFunc(func(ctx context.Context, name string) error {
		dir := copyBundle(t, leader, follower, release.BundlePlatform, filepath.Base(name))
		// The follower loads its copy a moment later, as its next round does.
		go func() {
			time.Sleep(100 * time.Millisecond)
			loaded <- follower.loader().LoadLocal(ctx, dir)
		}()
		return nil
	})
	if _, err := leader.loader().Load(t.Context(), release.BundlePlatform, leader.upload(leader.build(leader.platform("1.1.0", "2.20.0")))); err != nil {
		t.Fatal(err)
	}
	if got := follower.zotBundles(release.BundlePlatform); !slices.Equal(got, []string{"1.1.0-amd64"}) {
		t.Errorf("follower's zot bundles %v when the load is done, want the loaded one", got)
	}
	if err := <-loaded; err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(leader.logs.String(), "does not serve the loaded bundle yet"); got != 1 {
		t.Errorf("%d warnings of a registry that does not serve the bundle, want one for the unreachable node:\n%s", got, leader.logs)
	}
	if loads := leader.appliance().Status.Updates.Loaded; len(loads) != 1 {
		t.Errorf("loaded %+v, want the bundle", loads)
	}
}

// TestLoadDoesNotWaitForeverForAFollowersRegistry reports a bundle loaded after the wait for a voting node's registry
// that answers but never serves it, with a warning.
func TestLoadDoesNotWaitForeverForAFollowersRegistry(t *testing.T) {
	leader, follower := newEnv(t), newEnv(t)
	leader.peers = []update.Peer{peerOf(follower)}
	leader.peerTimeout = 200 * time.Millisecond
	if _, err := leader.loader().Load(t.Context(), release.BundleSystem, leader.upload(leader.build(leader.system("1.1.0")))); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(leader.logs.String(), "does not serve the loaded bundle yet") {
		t.Errorf("no warning of the registry that does not serve the bundle:\n%s", leader.logs)
	}
	if loads := leader.appliance().Status.Updates.Loaded; len(loads) != 1 {
		t.Errorf("loaded %+v, want the bundle", loads)
	}
}

// keepLocalUntil runs l's KeepLocal, whose first round starts at once, until done reports what the test waits for.
func keepLocalUntil(t *testing.T, l *update.Loader, done func() bool) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	finished := make(chan error)
	go func() { finished <- l.KeepLocal(ctx) }()
	for deadline := time.Now().Add(10 * time.Second); !done() && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	if err := <-finished; err != nil {
		t.Fatal(err)
	}
}

// TestFollowerPrunesItsZotToItsCopies drops from a follower's zot the bundles whose copies the leader removed.
func TestFollowerPrunesItsZotToItsCopies(t *testing.T) {
	leader, follower := newEnv(t), newEnv(t)
	l := leader.loader()
	for _, v := range []string{"1.1.0", "1.2.0"} {
		if _, err := l.Load(t.Context(), release.BundlePlatform, leader.upload(leader.build(leader.platform(v, "2.20.0")))); err != nil {
			t.Fatal(err)
		}
		copyBundle(t, leader, follower, release.BundlePlatform, v+"-amd64")
	}
	follower.peers, follower.leader = []update.Peer{peerOf(leader)}, peerOf(leader)
	f := follower.loader()
	keepLocalUntil(t, f, func() bool { return len(follower.zotBundles(release.BundlePlatform)) == 2 })
	if got := follower.zotBundles(release.BundlePlatform); len(got) != 2 {
		t.Fatalf("follower's zot bundles %v, want both copies", got)
	}
	if err := os.RemoveAll(filepath.Join(follower.dir, release.BundlePlatform, "1.1.0-amd64")); err != nil {
		t.Fatal(err)
	}
	keepLocalUntil(t, f, func() bool { return len(follower.zotBundles(release.BundlePlatform)) == 1 })
	if got := follower.zotBundles(release.BundlePlatform); !slices.Equal(got, []string{"1.2.0-amd64"}) {
		t.Errorf("follower's zot bundles %v, want the remaining copy", got)
	}
	if got := follower.zotBundles(release.BundleSystem); len(got) != 0 {
		t.Errorf("follower's zot system bundles %v, want none", got)
	}
}

// TestKeepLocalWarnsOnceOfABundleItCannotLoad warns of a stored bundle no voting node's registry serves once, not at
// every round.
func TestKeepLocalWarnsOnceOfABundleItCannotLoad(t *testing.T) {
	leader, follower, other := newEnv(t), newEnv(t), newEnv(t)
	if _, err := leader.loader().Load(t.Context(), release.BundleSystem, leader.upload(leader.build(leader.system("1.1.0")))); err != nil {
		t.Fatal(err)
	}
	copyBundle(t, leader, follower, release.BundleSystem, "1.1.0-amd64")
	follower.peers = []update.Peer{peerOf(other)}
	f := follower.loader()
	keepLocalUntil(t, f, func() bool { return strings.Contains(follower.logs.String(), "level=WARN") })
	keepLocalUntil(t, f, func() bool { return strings.Contains(follower.logs.String(), "is still not loaded") })
	if got := strings.Count(follower.logs.String(), "level=WARN"); got != 1 {
		t.Errorf("%d warnings, want one:\n%s", got, follower.logs)
	}
}
