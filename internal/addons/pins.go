package addons

import (
	"bytes"
	"fmt"
	"io/fs"
	"path"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// Pinned returns fsys with each digest in pins replaced, in the add-on manifests, by the digest it maps to. A pod
// then references the image manifest of the node's arch rather than the index the release pins, which a registry
// filled from a bundle of one arch does not hold.
func Pinned(fsys fs.FS, pins map[string]string) fs.FS {
	if len(pins) == 0 {
		return fsys
	}
	pairs := make([]string, 0, 2*len(pins))
	for from, to := range pins {
		pairs = append(pairs, "@"+from, "@"+to)
	}
	return pinnedFS{FS: fsys, pins: strings.NewReplacer(pairs...)}
}

type pinnedFS struct {
	fs.FS
	pins *strings.Replacer
}

func (p pinnedFS) ReadFile(name string) ([]byte, error) {
	data, err := fs.ReadFile(p.FS, name)
	if err != nil || path.Ext(name) != ".yaml" {
		return data, err
	}
	return []byte(p.pins.Replace(string(data))), nil
}

func (p pinnedFS) Open(name string) (fs.File, error) {
	return openManifest(p.FS, name, p.ReadFile)
}

// openManifest opens the file name of fsys, a manifest with the contents read gives it.
func openManifest(fsys fs.FS, name string, read func(name string) ([]byte, error)) (fs.File, error) {
	if path.Ext(name) != ".yaml" {
		return fsys.Open(name)
	}
	data, err := read(name)
	if err != nil {
		return nil, err
	}
	return openData(fsys, name, data)
}

// openData opens the file name of fsys with data as its contents.
func openData(fsys fs.FS, name string, data []byte) (fs.File, error) {
	info, err := fs.Stat(fsys, name)
	if err != nil {
		return nil, err
	}
	return &pinnedFile{Reader: bytes.NewReader(data), info: pinnedInfo{FileInfo: info, size: int64(len(data))}}, nil
}

// pinnedFile is a read-only add-on manifest with its digests replaced.
type pinnedFile struct {
	*bytes.Reader
	info pinnedInfo
}

func (f *pinnedFile) Stat() (fs.FileInfo, error) { return f.info, nil }
func (f *pinnedFile) Close() error               { return nil }

// pinnedInfo is the file information of the original manifest with the size of the pinned one.
type pinnedInfo struct {
	fs.FileInfo
	size int64
}

func (i pinnedInfo) Size() int64 { return i.size }

// Replaced returns fsys with the file name holding data instead.
func Replaced(fsys fs.FS, name string, data []byte) fs.FS {
	return replacedFS{FS: fsys, name: name, data: data}
}

type replacedFS struct {
	fs.FS
	name string
	data []byte
}

func (r replacedFS) ReadFile(name string) ([]byte, error) {
	if name != r.name {
		return fs.ReadFile(r.FS, name)
	}
	return r.data, nil
}

func (r replacedFS) Open(name string) (fs.File, error) {
	if name != r.name {
		return r.FS.Open(name)
	}
	return openData(r.FS, name, r.data)
}

// Patch changes the object of Kind named Namespace/Name in the add-on manifests; Apply is given the decoded object.
type Patch struct {
	Kind, Namespace, Name string
	Apply                 func(obj map[string]any) error
}

// Patched returns fsys with each patch applied to the object of the add-on manifests it names. A manifest without
// such an object is served unchanged.
func Patched(fsys fs.FS, patches []Patch) fs.FS {
	if len(patches) == 0 {
		return fsys
	}
	return patchedFS{FS: fsys, patches: patches}
}

type patchedFS struct {
	fs.FS
	patches []Patch
}

func (p patchedFS) ReadFile(name string) ([]byte, error) {
	data, err := fs.ReadFile(p.FS, name)
	if err != nil || path.Ext(name) != ".yaml" {
		return data, err
	}
	data, err = transform(data, p.patch)
	if err != nil {
		return nil, fmt.Errorf("patch %s: %w", name, err)
	}
	return data, nil
}

func (p patchedFS) Open(name string) (fs.File, error) {
	return openManifest(p.FS, name, p.ReadFile)
}

// patch applies the patches that name u to it and reports whether there were any.
func (p patchedFS) patch(u *unstructured.Unstructured) (bool, error) {
	patched := false
	for _, patch := range p.patches {
		if u.GetKind() != patch.Kind || u.GetNamespace() != patch.Namespace || u.GetName() != patch.Name {
			continue
		}
		if err := patch.Apply(u.Object); err != nil {
			return false, fmt.Errorf("%s %s/%s: %w", patch.Kind, patch.Namespace, patch.Name, err)
		}
		patched = true
	}
	return patched, nil
}
