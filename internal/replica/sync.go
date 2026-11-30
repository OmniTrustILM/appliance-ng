package replica

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"strings"
	"sync"
	"time"

	"github.com/OmniTrustILM/appliance-ng/internal/peer"
)

// Every is how often the leader compares its files with every follower's and copies what a follower lacks: audit
// entries reach the followers within it.
const Every = 5 * time.Second

// ErrFenced stops a copy or a removal of a manager that does not hold a fresh lease.
var ErrFenced = errors.New("this manager no longer leads; the copy is left to the new leader")

// Peer reaches the copies of the other voting nodes' managers, each by its node's address.
type Peer interface {
	List(ctx context.Context, addr string) ([]peer.File, error)
	Replace(ctx context.Context, addr, path string, body io.Reader, size int64, keep bool) error
	Append(ctx context.Context, addr, path string, offset int64, body io.Reader, size int64) error
	Remove(ctx context.Context, addr, path string) error
}

// Copier copies the leader's set of files to the other voting nodes: a follower that was away is caught up on its
// return, a file this leader removes is removed from the followers that answer, and the followers whose copies are
// behind are reported. A follower's file the leader never held, such as a backup taken while the leader was away, is
// never removed; neither is one whose removal the follower missed.
type Copier struct {
	Files *Set
	Peer  Peer
	// Nodes returns the voting nodes; Self is the name of this manager's Kubernetes node, which is not copied to.
	Nodes func(context.Context) ([]peer.Node, error)
	Self  string
	// Check fails unless this manager holds a fresh lease; it is asked right before every copy and removal.
	Check func() error
	// Report records, by host name, whether each follower's copies are behind.
	Report func(ctx context.Context, behind map[string]bool) error
	Log    *slog.Logger
	// Every is how often Run compares; zero is Every.
	Every time.Duration

	mu sync.Mutex
	// locks keeps one copy at a time per follower address.
	locks    map[string]*sync.Mutex
	reported map[string]bool
	// held is the paths this leader held at its last round; nil before its first.
	held map[string]bool
}

// Run copies to every follower every Every until ctx ends.
func (c *Copier) Run(ctx context.Context) error {
	every := c.Every
	if every == 0 {
		every = Every
	}
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	c.held, c.reported = nil, nil
	for {
		c.round(ctx)
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

// round syncs every follower at once, removing from them the files this leader removed since its last round, and
// reports those that are behind, and this leader's own node as not behind, when that changed. Without a follower it
// only reports.
func (c *Copier) round(ctx context.Context) {
	followers, self, err := c.voters(ctx)
	if err != nil {
		c.Log.Warn("could not read the voting nodes to copy the files to", "error", err)
		return
	}
	behind := map[string]bool{}
	if self != "" {
		behind[self] = false
	}
	if len(followers) == 0 {
		// A follower that joins is caught up without removals, as on this leader's first round.
		c.held = nil
	} else if !c.syncAll(ctx, followers, behind) {
		return
	}
	if maps.Equal(behind, c.reported) {
		return
	}
	if err := c.Report(ctx, behind); err != nil {
		c.Log.Warn("could not record which voting nodes' copies are behind", "error", err)
		return
	}
	c.reported = behind
}

// syncAll syncs every follower at once, removing from them the files this leader removed since its last round, and
// records in behind whether each one is; false when the files cannot be listed.
func (c *Copier) syncAll(ctx context.Context, followers []peer.Node, behind map[string]bool) bool {
	local, err := c.Files.List()
	if err != nil {
		c.Log.Warn("could not list the files to copy", "error", err)
		return false
	}
	removed := c.removedSince(local)
	var (
		mu sync.Mutex
		wg sync.WaitGroup
	)
	for _, n := range followers {
		wg.Go(func() {
			late, err := c.sync(ctx, n.Address.String(), local, removed)
			mu.Lock()
			defer mu.Unlock()
			behind[n.HostName] = late
			if err != nil && !c.reported[n.HostName] {
				c.Log.Warn("could not copy the files to a voting node; it is caught up once it answers", "node", n.HostName,
					"error", err)
			}
		})
	}
	wg.Wait()
	return true
}

// removedSince returns the paths this leader held at its last round and no longer holds in local, and remembers
// local for the next round.
func (c *Copier) removedSince(local []peer.File) []string {
	held := make(map[string]bool, len(local))
	for _, f := range local {
		held[f.Path] = true
	}
	var removed []string
	for path := range c.held {
		if !held[path] {
			removed = append(removed, path)
		}
	}
	c.held = held
	return removed
}

// Sync brings the copies of the follower at addr to the leader's: it sends the files the follower lacks or holds
// shorter or different. It removes nothing, so a catch-up never deletes a file the leader lacks. behind reports
// whether the follower still lacks a file.
func (c *Copier) Sync(ctx context.Context, addr string) (behind bool, err error) {
	local, err := c.Files.List()
	if err != nil {
		return true, fmt.Errorf("list the files: %w", err)
	}
	return c.sync(ctx, addr, local, nil)
}

// sync sends local to the follower at addr as Sync does, then removes the paths in removed that it holds.
func (c *Copier) sync(ctx context.Context, addr string, local []peer.File, removed []string) (behind bool, err error) {
	defer c.lock(addr)()
	remote, err := c.remote(ctx, addr)
	if err != nil {
		return true, err
	}
	for _, f := range local {
		if err := c.copy(ctx, addr, f, remote); err != nil {
			return true, err
		}
	}
	for _, path := range removed {
		if _, held := remote[path]; !held {
			continue
		}
		if err := c.fence(); err != nil {
			return false, err
		}
		if err := c.Peer.Remove(ctx, addr, path); err != nil {
			return false, fmt.Errorf("remove %s from the peer at %s: %w", path, addr, err)
		}
	}
	return false, nil
}

// Await copies the file at name on this node, or every copied file under the directory name, to every voting node
// that answers, so that a backup or a bundle is reported done only once they hold it. A follower that does not
// answer is caught up by Run once it does and never fails the caller; Await fails only once this manager no longer
// leads.
func (c *Copier) Await(ctx context.Context, name string) error {
	prefix, err := c.Files.Path(name)
	if err != nil {
		return err
	}
	followers, err := c.followers(ctx)
	if err != nil || len(followers) == 0 {
		return err
	}
	files, err := c.Files.List()
	if err != nil {
		return fmt.Errorf("list the files: %w", err)
	}
	var wanted []peer.File
	for _, f := range files {
		if f.Path == prefix || strings.HasPrefix(f.Path, prefix+"/") {
			wanted = append(wanted, f)
		}
	}
	errs := make([]error, len(followers))
	var wg sync.WaitGroup
	for i, n := range followers {
		wg.Go(func() { errs[i] = c.copyAll(ctx, n, wanted) })
	}
	wg.Wait()
	return errors.Join(errs...)
}

// copyAll copies files to the follower n; only a fenced copy fails, a follower that does not answer is logged.
func (c *Copier) copyAll(ctx context.Context, n peer.Node, files []peer.File) error {
	addr := n.Address.String()
	defer c.lock(addr)()
	remote, err := c.remote(ctx, addr)
	for i := 0; err == nil && i < len(files); i++ {
		err = c.copy(ctx, addr, files[i], remote)
	}
	if errors.Is(err, ErrFenced) {
		return err
	}
	if err != nil {
		c.Log.Warn("a voting node does not hold the new file yet; it is caught up once it answers", "node", n.HostName,
			"error", err)
	}
	return nil
}

// copy sends f to the follower at addr unless remote shows it holds it: from the end of its copy for an append-only
// file whose copy is a prefix of f, else whole, keeping the follower's copy aside when it holds entries this leader
// lacks.
func (c *Copier) copy(ctx context.Context, addr string, f peer.File, remote map[string]peer.File) error {
	r, held := remote[f.Path]
	if held && r.Size == f.Size && r.SHA256 == f.SHA256 {
		return nil
	}
	offset, keep := c.mode(f, r, held)
	if keep {
		c.Log.Warn("a voting node's audit file holds entries the leader lacks; it is kept aside on that node", "peer", addr,
			"path", f.Path)
	}
	file, err := c.Files.open(f.Path)
	if err != nil {
		return fmt.Errorf("open %s: %w", f.Path, err)
	}
	defer func() { _ = file.Close() }()
	body := io.NewSectionReader(file, offset, f.Size-offset)
	if err := c.fence(); err != nil {
		return err
	}
	if offset > 0 {
		err = c.Peer.Append(ctx, addr, f.Path, offset, body, f.Size-offset)
	} else {
		err = c.Peer.Replace(ctx, addr, f.Path, body, f.Size, keep)
	}
	if err != nil {
		return fmt.Errorf("copy %s to the peer at %s: %w", f.Path, addr, err)
	}
	return nil
}

// mode returns where to send f from given r, the follower's copy if held: the end of r when f extends it, else 0, and
// whether the follower must keep r aside, an append-only copy that diverged.
func (c *Copier) mode(f, r peer.File, held bool) (offset int64, keep bool) {
	if !held {
		return 0, false
	}
	if c.extends(f, r) {
		return r.Size, false
	}
	k, _ := kindOf(f.Path)
	return 0, k == appendOnly && c.diverged(r)
}

// diverged reports whether r, a follower's copy of an append-only file, holds entries none of this leader's
// append-only files starts with, as when it is longer than the leader's file or differs from it, but not when it is
// the start of a file the leader has rotated since.
func (c *Copier) diverged(r peer.File) bool {
	local, err := c.Files.List()
	if err != nil {
		return true
	}
	for _, f := range local {
		if k, _ := kindOf(f.Path); k != appendOnly || f.Size < r.Size {
			continue
		}
		if sum, err := c.Files.prefixSum(f.Path, r.Size); err == nil && sum == r.SHA256 {
			return false
		}
	}
	return true
}

// extends reports whether f is append-only and r, the follower's copy, is a shorter prefix of it.
func (c *Copier) extends(f, r peer.File) bool {
	if k, _ := kindOf(f.Path); k != appendOnly || r.Size >= f.Size {
		return false
	}
	sum, err := c.Files.prefixSum(f.Path, r.Size)
	return err == nil && sum == r.SHA256
}

// remote returns the files the follower at addr holds, by path.
func (c *Copier) remote(ctx context.Context, addr string) (map[string]peer.File, error) {
	files, err := c.Peer.List(ctx, addr)
	if err != nil {
		return nil, fmt.Errorf("list the files of the peer at %s: %w", addr, err)
	}
	byPath := make(map[string]peer.File, len(files))
	for _, f := range files {
		byPath[f.Path] = f
	}
	return byPath, nil
}

func (c *Copier) fence() error {
	if err := c.Check(); err != nil {
		return errors.Join(ErrFenced, err)
	}
	return nil
}

// followers returns the voting nodes other than this manager's.
func (c *Copier) followers(ctx context.Context) ([]peer.Node, error) {
	followers, _, err := c.voters(ctx)
	return followers, err
}

// voters returns the voting nodes other than this manager's and the host name of this manager's, empty when it is
// not among them.
func (c *Copier) voters(ctx context.Context) (followers []peer.Node, self string, err error) {
	nodes, err := c.Nodes(ctx)
	if err != nil {
		return nil, "", err
	}
	for _, n := range nodes {
		if n.NodeName == c.Self {
			self = n.HostName
		} else {
			followers = append(followers, n)
		}
	}
	return followers, self, nil
}

// lock takes the lock of the follower at addr and returns its release.
func (c *Copier) lock(addr string) func() {
	c.mu.Lock()
	if c.locks == nil {
		c.locks = map[string]*sync.Mutex{}
	}
	l, ok := c.locks[addr]
	if !ok {
		l = &sync.Mutex{}
		c.locks[addr] = l
	}
	c.mu.Unlock()
	l.Lock()
	return l.Unlock
}
