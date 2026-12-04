package replica

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/netip"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/OmniTrustILM/appliance-ng/internal/peer"
)

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

// Voting nodes of the tests: this manager's and two followers.
const (
	selfNode   = "ilm"
	selfHost   = "ilm.example.com"
	firstAddr  = "10.0.1.12"
	firstHost  = "ilm2.example.com"
	secondAddr = "10.0.1.13"
	secondHost = "ilm3.example.com"
)

var errUnreachable = errors.New("connection refused")

// commitNow commits a received copy at once, as a follower does.
func commitNow(apply func() error) error { return apply() }

// call is a request a follower received.
type call struct {
	method, addr, path string
	offset             int64
	keep               bool
}

// network carries requests to the followers' sets in the process, as the peer listener would; a follower that is
// down refuses every request.
type network struct {
	mu        sync.Mutex
	followers map[string]*Set
	down      map[string]bool
	// fail is how many more replaces each follower answers with a failure, as with a full disk.
	fail  map[string]int
	calls []call
	// writing counts the writes inside the copier's fence; unfenced counts those that reached a follower outside it.
	writing  atomic.Int32
	unfenced int
}

func (n *network) follower(addr string) (*Set, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.down[addr] {
		return nil, errUnreachable
	}
	return n.followers[addr], nil
}

func (n *network) record(c call) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.calls = append(n.calls, c)
	if n.writing.Load() == 0 {
		n.unfenced++
	}
}

// failing reports whether the follower at addr answers this replace with a failure, counting it.
func (n *network) failing(addr string) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.fail[addr] == 0 {
		return false
	}
	n.fail[addr]--
	return true
}

func (n *network) setDown(addr string, down bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.down[addr] = down
}

func (n *network) List(_ context.Context, addr string) ([]peer.File, error) {
	s, err := n.follower(addr)
	if err != nil {
		return nil, err
	}
	return s.List()
}

func (n *network) Replace(_ context.Context, addr, path string, body io.Reader, _ int64, keep bool) error {
	s, err := n.follower(addr)
	if err != nil {
		return err
	}
	if n.failing(addr) {
		return errors.Join(peer.ErrAnswered, errors.New("500 Internal Server Error: the file could not be written"))
	}
	n.record(call{method: "replace", addr: addr, path: path, keep: keep})
	return s.Replace(path, body, keep, commitNow)
}

func (n *network) Append(_ context.Context, addr, path string, offset int64, body io.Reader, _ int64) error {
	s, err := n.follower(addr)
	if err != nil {
		return err
	}
	n.record(call{method: "append", addr: addr, path: path, offset: offset})
	return s.Append(path, offset, body, commitNow)
}

func (n *network) Remove(_ context.Context, addr, path string) error {
	s, err := n.follower(addr)
	if err != nil {
		return err
	}
	n.record(call{method: "remove", addr: addr, path: path})
	return s.Remove(path, commitNow)
}

// cluster is a leader's copier with two followers, each with its own data directory.
type cluster struct {
	leader  string
	first   string
	second  string
	net     *network
	copier  *Copier
	reports []map[string]bool
	fenced  bool
}

func newCluster(t *testing.T) *cluster {
	t.Helper()
	c := &cluster{leader: t.TempDir(), first: t.TempDir(), second: t.TempDir()}
	c.net = &network{
		followers: map[string]*Set{firstAddr: NewSet(c.first), secondAddr: NewSet(c.second)},
		down:      map[string]bool{},
		fail:      map[string]int{},
	}
	c.copier = &Copier{
		Files: NewSet(c.leader),
		Peer:  c.net,
		Nodes: func(context.Context) ([]peer.Node, error) {
			return []peer.Node{
				{HostName: selfHost, NodeName: selfNode, Address: netip.MustParseAddr("10.0.1.11")},
				{HostName: firstHost, NodeName: "ilm2", Address: netip.MustParseAddr(firstAddr)},
				{HostName: secondHost, NodeName: "ilm3", Address: netip.MustParseAddr(secondAddr)},
			}, nil
		},
		Self: selfNode,
		Fenced: func(write func() error) error {
			if c.fenced {
				return errors.New("this manager does not lead")
			}
			c.net.writing.Add(1)
			defer c.net.writing.Add(-1)
			return write()
		},
		Report: func(_ context.Context, behind map[string]bool) error {
			c.net.mu.Lock()
			defer c.net.mu.Unlock()
			c.reports = append(c.reports, behind)
			return nil
		},
		Log: quiet,
	}
	return c
}

func write(t *testing.T, dir, rel, content string) {
	t.Helper()
	name := filepath.Join(dir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(name), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// contents returns every copied file under dir with its content.
func contents(t *testing.T, dir string) map[string]string {
	t.Helper()
	files, err := NewSet(dir).List()
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, f := range files {
		data, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(f.Path)))
		if err != nil {
			t.Fatal(err)
		}
		out[f.Path] = string(data)
	}
	return out
}
