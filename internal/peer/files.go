package peer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/OmniTrustILM/appliance-ng/internal/console"
)

// FilesPath is where a follower's peer listener receives the leader's copies of the manager's files.
const FilesPath = "/peer/v1/files"

// stallTimeout ends a copy to a peer that has neither sent nor accepted a byte for this long, on both ends: a paused
// manager still accepts connections, and a copy that progresses takes as long as it needs.
var stallTimeout = time.Minute

var (
	// ErrPath refuses a path that is not one of the copied files.
	ErrPath = errors.New("the path is not one of the copied files")
	// ErrOffset refuses an append at an offset where the file does not end.
	ErrOffset = errors.New("the file does not end at the offset")
	// ErrAnswered marks the failure a peer answered with, as opposed to a peer that could not be reached.
	ErrAnswered = errors.New("the peer answered with a failure")
	// ErrNotFollower refuses a copy on a manager that leads, or from a peer that is not the leader.
	ErrNotFollower = errors.New("only the leader copies files to a follower")
)

// Commit runs apply, the step that makes a received copy part of the files, or refuses it with ErrNotFollower.
type Commit func(apply func() error) error

// File is one copied file: its path under the data directory, with slashes, its size and its SHA-256 in hex.
type File struct {
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

// FileStore keeps a follower's copies of the files; each change takes effect through its commit.
type FileStore interface {
	List() ([]File, error)
	// Replace writes the file path whole from body; keep first moves the file there aside, out of the copied files.
	Replace(path string, body io.Reader, keep bool, commit Commit) error
	// Append adds body to the file path, which must end at offset.
	Append(path string, offset int64, body io.Reader, commit Commit) error
	Remove(path string, commit Commit) error
}

// Files returns the handler of FilesPath, which lists, writes and removes the files in store, only while this
// manager does not lead and only for the leader, whose address leader returns. A copy takes as long as it keeps
// sending, in place of the server's timeouts. following runs the commit of each change unless this manager leads,
// keeping it from taking the lead meanwhile; right before, the sender is checked again against freshLeader, which
// reads the Lease past the cache and refuses one that expired.
func Files(log *slog.Logger, store FileStore, leading func() bool, following func(func() error) error, leader, freshLeader func(context.Context) (string, error)) http.Handler {
	return console.StreamDeadlines(stallTimeout, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if leading() || !fromLeader(r, leader) {
			http.Error(w, ErrNotFollower.Error(), http.StatusForbidden)
			return
		}
		commit := func(apply func() error) error {
			return following(func() error {
				if !fromLeader(r, freshLeader) {
					return ErrNotFollower
				}
				return apply()
			})
		}
		path, named := strings.CutPrefix(r.URL.Path, FilesPath+"/")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == FilesPath:
			listFiles(w, store)
		case r.Method == http.MethodPut && named:
			writeFile(w, r, store, path, commit)
		case r.Method == http.MethodDelete && named:
			fileResult(w, store.Remove(path, commit))
		default:
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		if r.Method != http.MethodGet {
			log.Debug("file copy received", "method", r.Method, "path", path)
		}
	}))
}

// fromLeader reports whether r comes from the leader's address.
func fromLeader(r *http.Request, leader func(context.Context) (string, error)) bool {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return false
	}
	addr, err := leader(r.Context())
	return err == nil && addr == host
}

func listFiles(w http.ResponseWriter, store FileStore) {
	files, err := store.List()
	if err != nil {
		fileResult(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(files)
}

// writeFile appends the body to the file path at the offset query, or replaces the file without one, keeping the
// file there aside with the keep query. The answer has stallTimeout once the file is written.
func writeFile(w http.ResponseWriter, r *http.Request, store FileStore, path string, commit Commit) {
	var err error
	if !r.URL.Query().Has("offset") {
		err = store.Replace(path, r.Body, r.URL.Query().Get("keep") == "true", commit)
	} else {
		offset, perr := strconv.ParseInt(r.URL.Query().Get("offset"), 10, 64)
		if perr != nil || offset < 0 {
			http.Error(w, "the offset is not a size", http.StatusBadRequest)
			return
		}
		err = store.Append(path, offset, r.Body, commit)
	}
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(stallTimeout))
	fileResult(w, err)
}

func fileResult(w http.ResponseWriter, err error) {
	switch {
	case err == nil:
		w.WriteHeader(http.StatusNoContent)
	case errors.Is(err, ErrPath):
		http.Error(w, ErrPath.Error(), http.StatusBadRequest)
	case errors.Is(err, ErrOffset):
		http.Error(w, ErrOffset.Error(), http.StatusConflict)
	case errors.Is(err, ErrNotFollower):
		http.Error(w, ErrNotFollower.Error(), http.StatusForbidden)
	default:
		http.Error(w, "the file could not be written", http.StatusInternalServerError)
	}
}

// FileClient copies files to the peer listeners of the followers with the node's peer certificate.
type FileClient struct {
	client *http.Client
	scheme string
	port   int
}

// NewFileClient returns a FileClient that connects with the peer identity id.
func NewFileClient(id *Identity) *FileClient {
	dial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := id.dialTLS(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		return stallConn{Conn: conn}, nil
	}
	return &FileClient{
		client: &http.Client{Transport: &http.Transport{DialTLSContext: dial, IdleConnTimeout: idleTimeout, MaxIdleConnsPerHost: 2}},
		scheme: "https",
		port:   Port,
	}
}

// List returns the files the follower at addr holds.
func (c *FileClient) List(ctx context.Context, addr string) ([]File, error) {
	resp, err := c.do(ctx, http.MethodGet, addr, "", nil, -1, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	var files []File
	if err := json.NewDecoder(resp.Body).Decode(&files); err != nil {
		return nil, fmt.Errorf("read the files of the peer at %s: %w", addr, err)
	}
	return files, nil
}

// Replace writes the file path of the follower at addr whole from body, of size bytes; keep has the follower move
// its file aside first.
func (c *FileClient) Replace(ctx context.Context, addr, path string, body io.Reader, size int64, keep bool) error {
	var query url.Values
	if keep {
		query = url.Values{"keep": {"true"}}
	}
	return c.send(ctx, http.MethodPut, addr, path, body, size, query)
}

// Append adds body, of size bytes, to the file path of the follower at addr, which ends at offset.
func (c *FileClient) Append(ctx context.Context, addr, path string, offset int64, body io.Reader, size int64) error {
	return c.send(ctx, http.MethodPut, addr, path, body, size, url.Values{"offset": {strconv.FormatInt(offset, 10)}})
}

// Remove removes the file path of the follower at addr.
func (c *FileClient) Remove(ctx context.Context, addr, path string) error {
	return c.send(ctx, http.MethodDelete, addr, path, nil, 0, nil)
}

func (c *FileClient) send(ctx context.Context, method, addr, path string, body io.Reader, size int64, query url.Values) error {
	resp, err := c.do(ctx, method, addr, path, body, size, query)
	if err != nil {
		return err
	}
	return resp.Body.Close()
}

// do sends a request for the file path, or the list without one, to the follower at addr and returns its successful
// response.
func (c *FileClient) do(ctx context.Context, method, addr, path string, body io.Reader, size int64, query url.Values) (*http.Response, error) {
	u := &url.URL{Scheme: c.scheme, Host: net.JoinHostPort(addr, strconv.Itoa(c.port)), Path: FilesPath, RawQuery: query.Encode()}
	if path != "" {
		u.Path += "/" + path
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), body)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.ContentLength = size
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode/100 != 2 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		_ = resp.Body.Close()
		err := fmt.Errorf("%w: %s %s on the peer at %s: %s: %s", ErrAnswered, method, u.Path, addr, resp.Status,
			strings.TrimSpace(string(msg)))
		switch resp.StatusCode {
		case http.StatusBadRequest:
			err = errors.Join(ErrPath, err)
		case http.StatusConflict:
			err = errors.Join(ErrOffset, err)
		}
		return nil, err
	}
	return resp, nil
}

// stallConn is a connection that fails once neither a read nor a write has made progress for stallTimeout: each
// read and write moves both deadlines on, as the transport reads the answer while the request is still sent.
type stallConn struct {
	net.Conn
}

func (c stallConn) Read(p []byte) (int, error) {
	_ = c.SetDeadline(time.Now().Add(stallTimeout))
	return c.Conn.Read(p)
}

func (c stallConn) Write(p []byte) (int, error) {
	_ = c.SetDeadline(time.Now().Add(stallTimeout))
	return c.Conn.Write(p)
}
