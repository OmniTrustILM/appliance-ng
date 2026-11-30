package peer

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// memStore is a follower's copies in memory; paths outside "backups/" are refused. received, when set, runs once a
// replacing body has arrived, before its commit.
type memStore struct {
	mu       sync.Mutex
	files    map[string][]byte
	received func()
}

func (m *memStore) List() ([]File, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []File
	for p, b := range m.files {
		out = append(out, File{Path: p, Size: int64(len(b)), SHA256: fmt.Sprint(len(b))})
	}
	slices.SortFunc(out, func(a, b File) int { return strings.Compare(a.Path, b.Path) })
	return out, nil
}

func (m *memStore) Replace(path string, body io.Reader, keep bool, commit Commit) error {
	if !strings.HasPrefix(path, "backups/") || strings.Contains(path, "..") {
		return ErrPath
	}
	b, err := io.ReadAll(body)
	if err != nil {
		return err
	}
	if m.received != nil {
		m.received()
	}
	return commit(func() error {
		m.mu.Lock()
		defer m.mu.Unlock()
		if keep {
			m.files[path+".kept"] = m.files[path]
		}
		m.files[path] = b
		return nil
	})
}

func (m *memStore) Append(path string, offset int64, body io.Reader, commit Commit) error {
	b, err := io.ReadAll(body)
	if err != nil {
		return err
	}
	return commit(func() error {
		m.mu.Lock()
		defer m.mu.Unlock()
		if int64(len(m.files[path])) != offset {
			return ErrOffset
		}
		m.files[path] = append(m.files[path], b...)
		return nil
	})
}

func (m *memStore) Remove(path string, commit Commit) error {
	if path == "broken" {
		return errors.New("disk failed")
	}
	return commit(func() error {
		m.mu.Lock()
		defer m.mu.Unlock()
		delete(m.files, path)
		return nil
	})
}

// fileServer starts a follower's peer listener on loopback serving store, with the leader at leaderAddr and the read
// and write timeouts timeout, none when zero.
func fileServer(t *testing.T, ca *testCA, store FileStore, leading func() bool, leaderAddr string, timeout time.Duration) int {
	t.Helper()
	leader := func(context.Context) (string, error) { return leaderAddr, nil }
	return fileServerOn(t, ca, Files(quiet, store, leading, followUnless(leading), leader, leader), timeout)
}

// followUnless runs a commit unless leading reports that this manager leads, as the lease does.
func followUnless(leading func() bool) func(func() error) error {
	return func(commit func() error) error {
		if leading() {
			return ErrNotFollower
		}
		return commit()
	}
}

// fileServerOn starts a follower's peer listener on loopback serving files, with the read and write timeouts
// timeout, none when zero.
func fileServerOn(t *testing.T, ca *testCA, files http.Handler, timeout time.Duration) int {
	t.Helper()
	id := identity(t, followerNode, ca.secret(t, followerNode, CommonName, "127.0.0.1"))
	srv := httptest.NewUnstartedServer(files)
	srv.Config.ReadTimeout, srv.Config.WriteTimeout = timeout, timeout
	srv.TLS = id.ServerConfig(func(context.Context) ([]netip.Addr, error) { return []netip.Addr{mustAddr("127.0.0.1")}, nil })
	srv.StartTLS()
	t.Cleanup(srv.Close)
	_, port, err := net.SplitHostPort(srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	p, err := strconv.Atoi(port)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// fileClient returns the leader's file client to the follower's listener on port.
func fileClient(t *testing.T, ca *testCA, port int) *FileClient {
	t.Helper()
	c := NewFileClient(identity(t, leaderNode, ca.secret(t, leaderNode, CommonName, "127.0.0.1")))
	c.port = port
	return c
}

// TestFilesCopiedByLeader lists, replaces, appends to and removes a follower's files over mutual TLS, and passes the
// follower's refusals back.
func TestFilesCopiedByLeader(t *testing.T) {
	ca := newCA(t)
	store := &memStore{files: map[string][]byte{"backups/old": []byte("old")}}
	c := fileClient(t, ca, fileServer(t, ca, store, never, "127.0.0.1", 0))
	ctx := context.Background()

	if err := c.Replace(ctx, "127.0.0.1", "backups/new file", strings.NewReader("ab"), 2, false); err != nil {
		t.Fatal(err)
	}
	if err := c.Append(ctx, "127.0.0.1", "backups/new file", 2, strings.NewReader("cd"), 2); err != nil {
		t.Fatal(err)
	}
	if err := c.Remove(ctx, "127.0.0.1", "backups/old"); err != nil {
		t.Fatal(err)
	}
	files, err := c.List(ctx, "127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	if want := []File{{Path: "backups/new file", Size: 4, SHA256: "4"}}; !slices.Equal(files, want) {
		t.Errorf("files %v, want %v", files, want)
	}
	if got := string(store.files["backups/new file"]); got != "abcd" {
		t.Errorf("content %q", got)
	}

	if err := c.Replace(ctx, "127.0.0.1", "backups/new file", strings.NewReader("ef"), 2, true); err != nil {
		t.Fatal(err)
	}
	if kept, got := string(store.files["backups/new file.kept"]), string(store.files["backups/new file"]); kept != "abcd" || got != "ef" {
		t.Errorf("kept %q, replaced %q", kept, got)
	}
	if err := c.Append(ctx, "127.0.0.1", "backups/new file", 1, strings.NewReader("x"), 1); !errors.Is(err, ErrOffset) {
		t.Errorf("append at a wrong offset: %v", err)
	}
	if err := c.Replace(ctx, "127.0.0.1", "restore/x", strings.NewReader("x"), 1, false); !errors.Is(err, ErrPath) {
		t.Errorf("replace outside: %v", err)
	}
	if err := c.Remove(ctx, "127.0.0.1", "broken"); err == nil || errors.Is(err, ErrPath) {
		t.Errorf("failed removal: %v", err)
	}
}

// slowReader is a body of n bytes that sends one byte after each wait of gap.
type slowReader struct {
	n   int
	gap time.Duration
}

func (s *slowReader) Read(p []byte) (int, error) {
	if s.n == 0 {
		return 0, io.EOF
	}
	time.Sleep(s.gap)
	s.n--
	p[0] = 'x'
	return 1, nil
}

// TestFilesCopyAsLongAsItProgresses copies a file whose body takes longer than the server's timeouts and the stall
// timeout as long as each byte comes within the stall timeout, and drops a copy that stalls for longer.
func TestFilesCopyAsLongAsItProgresses(t *testing.T) {
	before := stallTimeout
	stallTimeout = 300 * time.Millisecond
	t.Cleanup(func() { stallTimeout = before })
	ca := newCA(t)
	store := &memStore{files: map[string][]byte{}}
	c := fileClient(t, ca, fileServer(t, ca, store, never, "127.0.0.1", 200*time.Millisecond))
	ctx := context.Background()

	start := time.Now()
	if err := c.Replace(ctx, "127.0.0.1", "backups/slow", &slowReader{n: 20, gap: 50 * time.Millisecond}, 20, false); err != nil {
		t.Fatalf("a slow copy that progresses failed after %v: %v", time.Since(start), err)
	}
	if got := len(store.files["backups/slow"]); got != 20 {
		t.Errorf("copied %d bytes, want 20", got)
	}
	if err := c.Append(ctx, "127.0.0.1", "backups/slow", 20, &slowReader{n: 1, gap: time.Second}, 1); err == nil {
		t.Error("a copy that stalls longer than the stall timeout succeeded")
	}
}

// TestFilesOnlyFromLeader refuses copies on a manager that leads and from a peer that is not the leader, and
// answers bad requests without touching the files.
func TestFilesOnlyFromLeader(t *testing.T) {
	ca := newCA(t)
	ctx := context.Background()
	for name, port := range map[string]int{
		"leading":    fileServer(t, ca, &memStore{files: map[string][]byte{}}, always, "127.0.0.1", 0),
		"not leader": fileServer(t, ca, &memStore{files: map[string][]byte{}}, never, "10.0.1.11", 0),
	} {
		c := fileClient(t, ca, port)
		if _, err := c.List(ctx, "127.0.0.1"); err == nil || !strings.Contains(err.Error(), "403") {
			t.Errorf("%s: list %v", name, err)
		}
		if err := c.Replace(ctx, "127.0.0.1", "backups/x", strings.NewReader("x"), 1, false); err == nil {
			t.Errorf("%s: replace accepted", name)
		}
	}

	store := &memStore{files: map[string][]byte{}}
	leader := func(context.Context) (string, error) { return "192.0.2.1", nil }
	h := Files(quiet, store, never, followUnless(never), leader, leader)
	for _, r := range []*http.Request{
		httptest.NewRequest(http.MethodPut, FilesPath+"/backups/x?offset=-1", bytes.NewReader(nil)),
		httptest.NewRequest(http.MethodPost, FilesPath, nil),
		httptest.NewRequest(http.MethodGet, FilesPath+"/backups/x", nil),
	} {
		r.RemoteAddr = "192.0.2.1:4000"
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != http.StatusBadRequest && w.Code != http.StatusNotFound {
			t.Errorf("%s %s: %d", r.Method, r.URL, w.Code)
		}
	}
	r := httptest.NewRequest(http.MethodGet, FilesPath, nil)
	r.RemoteAddr = "not an address"
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusForbidden || len(store.files) != 0 {
		t.Errorf("request without an address: %d, files %v", w.Code, store.files)
	}
}

// TestFilesRefuseACopyOnceTheLeadChanged checks the sender again right before a copy commits: a copy received while
// this manager took the lead, while another manager became the leader, or once the sender's Lease expired while the
// cache still names it, changes nothing.
func TestFilesRefuseACopyOnceTheLeadChanged(t *testing.T) {
	ca := newCA(t)
	var leads, expired atomic.Bool
	var leaderAddr atomic.Value
	leaderAddr.Store("127.0.0.1")
	store := &memStore{files: map[string][]byte{"backups/x": []byte("kept")}}
	leading := leads.Load
	leader := func(context.Context) (string, error) { return leaderAddr.Load().(string), nil }
	fresh := func(ctx context.Context) (string, error) {
		if expired.Load() {
			return "", ErrNoLeader
		}
		return leader(ctx)
	}
	c := fileClient(t, ca, fileServerOn(t, ca, Files(quiet, store, leading, followUnless(leading), leader, fresh), 0))
	ctx := context.Background()

	for name, flip := range map[string]func(){
		"this manager leads":    func() { leads.Store(true) },
		"another manager leads": func() { leaderAddr.Store("10.0.1.13") },
		"the Lease expired":     func() { expired.Store(true) },
	} {
		leads.Store(false)
		expired.Store(false)
		leaderAddr.Store("127.0.0.1")
		store.received = flip
		if err := c.Replace(ctx, "127.0.0.1", "backups/x", strings.NewReader("old"), 3, false); err == nil || !strings.Contains(err.Error(), "403") {
			t.Errorf("%s: replace %v, want it refused", name, err)
		}
		if got := string(store.files["backups/x"]); got != "kept" {
			t.Errorf("%s: file %q, want it unchanged", name, got)
		}
	}
}
