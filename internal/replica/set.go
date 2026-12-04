// Package replica copies the manager's files from the leader to the other voting nodes, so that any of them can take
// over with the audit log, the local backups and the loaded bundles.
package replica

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/OmniTrustILM/appliance-ng/internal/audit"
	"github.com/OmniTrustILM/appliance-ng/internal/backup"
	"github.com/OmniTrustILM/appliance-ng/internal/bundle"
	"github.com/OmniTrustILM/appliance-ng/internal/peer"
)

const (
	// backupsDir and bundlesDir, under the data directory, keep the local backups and the loaded bundles.
	backupsDir = "backups"
	bundlesDir = "bundles"
	// tempPrefix starts the name of a copy being received.
	tempPrefix = ".replica-"
	// keptSuffix and the time follow the name of an append-only file moved aside before a whole copy replaced it.
	keptSuffix = ".diverged-"
	fileMode   = 0o600
	dirMode    = 0o700
)

// kind is how a file is copied.
type kind int

const (
	// writeOnce files are sent whole and replaced when their digest differs.
	writeOnce kind = iota
	// appendOnly files are sent from the end of the follower's copy when it is a prefix of the leader's.
	appendOnly
)

// kindOf returns how the file at the slash-separated path rel under the data directory is copied, or ErrPath when it
// is none of the copied files: the audit files, a local backup or a file of a loaded bundle. Hidden names, such as
// partial bundles and copies being received, are not copied.
func kindOf(rel string) (kind, error) {
	if !fs.ValidPath(rel) || rel == "." {
		return 0, peer.ErrPath
	}
	parts := strings.Split(rel, "/")
	if slices.ContainsFunc(parts, hidden) {
		return 0, peer.ErrPath
	}
	switch {
	case len(parts) == 1 && audit.IsFile(parts[0]):
		return appendOnly, nil
	case len(parts) == 2 && parts[0] == backupsDir && !backup.Partial(parts[1]):
		return writeOnce, nil
	case len(parts) > 1 && parts[0] == bundlesDir:
		return writeOnce, nil
	}
	return 0, peer.ErrPath
}

func hidden(name string) bool { return strings.HasPrefix(name, ".") }

// Set is the copied files in a data directory: the audit files (append-only), the local backups and the files of the
// loaded bundles (write-once). Uploads and restores are not copied. The leader lists and reads its set; a follower
// receives the leader's copies into its own, refusing any path outside the copied files.
type Set struct {
	dir string

	mu sync.Mutex
	// digests caches the digest of each file by its size and modification time: bundles are large.
	digests map[string]digest
}

type digest struct {
	size    int64
	modTime time.Time
	sum     string
}

// NewSet returns the Set for the data directory dir.
func NewSet(dir string) *Set {
	return &Set{dir: dir, digests: map[string]digest{}}
}

// Path returns the slash-separated path under the data directory of the file at name on this node.
func (s *Set) Path(name string) (string, error) {
	rel, err := filepath.Rel(s.dir, name)
	if err != nil || !filepath.IsLocal(rel) {
		return "", fmt.Errorf("%w: %s is outside the data directory", peer.ErrPath, name)
	}
	return filepath.ToSlash(rel), nil
}

// List returns the copied files, ordered by path but for the metadata of each bundle, which marks the bundle complete
// and comes after the other files of its directory, so that it is copied last.
func (s *Set) List() ([]peer.File, error) {
	return s.ListContext(context.Background())
}

// ListContext returns the copied files as List does, failing with ctx's error once it ends: hashing a large file that
// is not cached yet takes long.
func (s *Set) ListContext(ctx context.Context) ([]peer.File, error) {
	var files []peer.File
	err := s.walk(func(rel string, _ fs.DirEntry) error {
		if _, err := kindOf(rel); err != nil {
			return nil
		}
		f, err := s.file(ctx, rel)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		files = append(files, f)
		return err
	})
	slices.SortStableFunc(files, func(a, b peer.File) int { return strings.Compare(listKey(a.Path), listKey(b.Path)) })
	return files, err
}

// bundleMarker reports whether rel is the metadata of a bundle, which a bundle directory is complete with.
func bundleMarker(rel string) bool {
	return strings.HasPrefix(rel, bundlesDir+"/") && path.Base(rel) == bundle.MetadataFile
}

// listKey orders rel in List: its path, with a bundle's metadata after every other name of its directory.
func listKey(rel string) string {
	if bundleMarker(rel) {
		return path.Dir(rel) + "/\xff"
	}
	return rel
}

// Clean removes the copies a restart cut off while they were received.
func (s *Set) Clean() error {
	return s.walk(func(rel string, d fs.DirEntry) error {
		if !strings.HasPrefix(d.Name(), tempPrefix) {
			return nil
		}
		return os.Remove(filepath.Join(s.dir, filepath.FromSlash(rel)))
	})
}

// walk calls fn with every regular file of the trees of the copied files; a missing data directory has none. A
// directory that cannot be read, such as one removed meanwhile, fails the walk, which would otherwise be incomplete.
func (s *Set) walk(fn func(rel string, d fs.DirEntry) error) error {
	return filepath.WalkDir(s.dir, func(name string, d fs.DirEntry, err error) error {
		if err != nil {
			if name == s.dir && errors.Is(err, fs.ErrNotExist) {
				return fs.SkipDir
			}
			return err
		}
		rel, err := s.Path(name)
		switch {
		case err != nil:
			return err
		case d.IsDir():
			return enter(rel)
		case !d.Type().IsRegular():
			return nil
		}
		return fn(rel, d)
	})
}

// enter returns nil for a directory to walk, the data directory and the trees of the backups and bundles, and
// fs.SkipDir for any other.
func enter(rel string) error {
	if rel == "." {
		return nil
	}
	top, _, _ := strings.Cut(rel, "/")
	if (top == backupsDir || top == bundlesDir) && !slices.ContainsFunc(strings.Split(rel, "/"), hidden) {
		return nil
	}
	return fs.SkipDir
}

// file returns the file rel with its digest, from the cache while its size and modification time are unchanged.
func (s *Set) file(ctx context.Context, rel string) (peer.File, error) {
	f, err := os.Open(filepath.Join(s.dir, filepath.FromSlash(rel)))
	if err != nil {
		return peer.File{}, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return peer.File{}, err
	}
	s.mu.Lock()
	cached, ok := s.digests[rel]
	s.mu.Unlock()
	if ok && cached.size == info.Size() && cached.modTime.Equal(info.ModTime()) {
		return peer.File{Path: rel, Size: cached.size, SHA256: cached.sum}, nil
	}
	sum, err := hashPrefix(ctx, f, info.Size())
	if err != nil {
		return peer.File{}, err
	}
	s.mu.Lock()
	s.digests[rel] = digest{size: info.Size(), modTime: info.ModTime(), sum: sum}
	s.mu.Unlock()
	return peer.File{Path: rel, Size: info.Size(), SHA256: sum}, nil
}

// prefixSum returns the digest of the first n bytes of the file rel.
func (s *Set) prefixSum(ctx context.Context, rel string, n int64) (string, error) {
	f, err := s.open(rel)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	return hashPrefix(ctx, f, n)
}

// open opens the file rel to send it.
func (s *Set) open(rel string) (*os.File, error) {
	return os.Open(filepath.Join(s.dir, filepath.FromSlash(rel)))
}

// hashPrefix returns the SHA-256 in hex of the first n bytes of r, failing with ctx's error once it ends.
func hashPrefix(ctx context.Context, r io.Reader, n int64) (string, error) {
	h := sha256.New()
	copied, err := io.Copy(h, io.LimitReader(untilDone(ctx, r), n))
	if err != nil {
		return "", err
	}
	if copied != n {
		return "", fmt.Errorf("the file is shorter than %d bytes", n)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// readFunc is an io.Reader made of its Read function.
type readFunc func(p []byte) (int, error)

func (f readFunc) Read(p []byte) (int, error) { return f(p) }

// untilDone reads r until ctx ends.
func untilDone(ctx context.Context, r io.Reader) io.Reader {
	return readFunc(func(p []byte) (int, error) {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		return r.Read(p)
	})
}

// Replace writes the file rel whole from body, through a hidden file renamed into place by commit once complete. With
// keep, an append-only file there is first moved aside to a name outside the copied files, so that none of its entries
// is lost.
func (s *Set) Replace(rel string, body io.Reader, keep bool, commit peer.Commit) error {
	root, k, err := s.check(rel)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	tmp, err := receive(root, rel, body)
	if err != nil {
		return err
	}
	defer func() { _ = root.Remove(tmp) }()
	return commit(func() error {
		if keep && k == appendOnly {
			kept := rel + keptSuffix + time.Now().UTC().Format("20060102T150405.000000000Z")
			if err := root.Rename(rel, kept); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
		}
		return root.Rename(tmp, rel)
	})
}

// Append adds body to the append-only file rel, which must end at offset, through a hidden file that commit adds
// once complete.
func (s *Set) Append(rel string, offset int64, body io.Reader, commit peer.Commit) error {
	root, k, err := s.check(rel)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	if k != appendOnly {
		return fmt.Errorf("%w: %s is not appended to", peer.ErrPath, rel)
	}
	tmp, err := receive(root, rel, body)
	if err != nil {
		return err
	}
	defer func() { _ = root.Remove(tmp) }()
	return commit(func() error { return appendFile(root, rel, offset, tmp) })
}

// receive writes body to a new hidden file beside rel, synced, and returns its name.
func receive(root *os.Root, rel string, body io.Reader) (string, error) {
	if err := root.MkdirAll(path.Dir(rel), dirMode); err != nil {
		return "", err
	}
	tmp := path.Join(path.Dir(rel), tempPrefix+rand.Text())
	f, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, fileMode)
	if err != nil {
		return "", err
	}
	_, err = io.Copy(f, body)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = root.Remove(tmp)
		return "", err
	}
	return tmp, nil
}

// appendFile adds the file tmp to the file rel, which must end at offset.
func appendFile(root *os.Root, rel string, offset int64, tmp string) error {
	src, err := root.Open(tmp)
	if err != nil {
		return err
	}
	defer func() { _ = src.Close() }()
	f, err := root.OpenFile(rel, os.O_WRONLY|os.O_CREATE, fileMode)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if info.Size() != offset {
		return fmt.Errorf("%w: %s ends at %d, not %d", peer.ErrOffset, rel, info.Size(), offset)
	}
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return err
	}
	if _, err := io.Copy(f, src); err != nil {
		return err
	}
	return f.Sync()
}

// Remove removes, through commit, the file rel and the directories of its tree it leaves empty.
func (s *Set) Remove(rel string, commit peer.Commit) error {
	root, _, err := s.check(rel)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	return commit(func() error {
		if err := root.Remove(rel); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		for dir := path.Dir(rel); strings.Contains(dir, "/"); dir = path.Dir(dir) {
			if root.Remove(dir) != nil {
				break
			}
		}
		return nil
	})
}

// check returns the data directory opened as a root, which no path can leave, and how rel is copied; rel must be one
// of the copied files and no part of it a symbolic link.
func (s *Set) check(rel string) (*os.Root, kind, error) {
	k, err := kindOf(rel)
	if err != nil {
		return nil, 0, err
	}
	root, err := os.OpenRoot(s.dir)
	if err != nil {
		return nil, 0, err
	}
	if err := noLinks(root, rel); err != nil {
		_ = root.Close()
		return nil, 0, err
	}
	return root, k, nil
}

// noLinks returns ErrPath when a part of rel that exists is a symbolic link.
func noLinks(root *os.Root, rel string) error {
	parts := strings.Split(rel, "/")
	for i := range parts {
		info, err := root.Lstat(path.Join(parts[:i+1]...))
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if info.Mode()&fs.ModeSymlink != 0 {
			return fmt.Errorf("%w: %s passes a symbolic link", peer.ErrPath, rel)
		}
	}
	return nil
}
