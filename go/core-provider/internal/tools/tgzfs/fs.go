package tgzfs

import (
	"archive/tar"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path"
	"sort"
	"strings"
	"time"
)

type tarfs struct {
	entries     map[string]fs.DirEntry
	rootEntries []fs.DirEntry
	rootEntry   fs.DirEntry
}

// ErrTooLarge is returned, wrapped, for an archive over one of the limits below.
var ErrTooLarge = errors.New("chart archive over the limit")

// limits bound what an archive may unpack to: everything is kept in memory, and the size of the
// download says nothing about it.
type limits struct {
	total   int64 // content of all files together
	file    int64 // content of one file
	entries int   // entries of any kind: each costs memory, an empty one too
	path    int   // bytes in one entry's name: a folder is created for every level of it
}

// defaultLimits are helm's own for a chart archive (v3.22.2, pkg/chart/loader: MaxDecompressedChartSize,
// MaxDecompressedFileSize, MaxChartTarEntryCount), so a chart helm accepts is accepted here. helm has none
// for the name; 4096 is Linux's PATH_MAX.
var defaultLimits = limits{total: 300 << 20, file: 5 << 20, entries: 50000, path: 4096}

// New creates a new tgz fs.FS from r. An archive over defaultLimits is refused with ErrTooLarge.
func New(r io.Reader) (fs.FS, error) {
	return newLimited(r, defaultLimits)
}

func newLimited(r io.Reader, l limits) (fs.FS, error) {
	zip, err := gzip.NewReader(r)
	if err != nil {
		return nil, err
	}

	tr := tar.NewReader(zip)
	tfs := &tarfs{make(map[string]fs.DirEntry), make([]fs.DirEntry, 0, 10), nil}

	remaining := l.total
	for n := 1; ; n++ {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}

		if n > l.entries {
			return nil, fmt.Errorf("%w: more than %d entries", ErrTooLarge, l.entries)
		}
		if len(h.Name) > l.path {
			return nil, fmt.Errorf("%w: entry %d has a name of %d bytes, the most is %d", ErrTooLarge, n, len(h.Name), l.path)
		}

		name := path.Clean(h.Name)
		if name == "." {
			continue
		}

		if h.Size > l.file {
			return nil, fmt.Errorf("%w: %q has %d bytes, the most for one file is %d", ErrTooLarge, name, h.Size, l.file)
		}
		if h.Size > remaining {
			return nil, fmt.Errorf("%w: its files have more than %d bytes together", ErrTooLarge, l.total)
		}
		// The tar reader ends at h.Size. The size is only what the header claims, so no memory is
		// reserved for it: what is kept is what was read.
		b, err := io.ReadAll(tr)
		if err != nil {
			return nil, err
		}
		remaining -= int64(len(b))

		e := &entry{h, b, nil}

		tfs.append(name, e)
	}

	return tfs, nil
}

func (tfs *tarfs) append(name string, e fs.DirEntry) {
	tfs.entries[name] = e

	dir := path.Dir(name)

	if dir == "." {
		tfs.rootEntries = append(tfs.rootEntries, e)
		return
	}

	if parent, ok := tfs.entries[dir]; ok {
		parent := parent.(entries)
		parent.append(e)
		return
	}

	parent := &fakeDirEntry{path.Base(dir), nil}

	tfs.append(dir, parent)

	parent.append(e)
}

var _ fs.FS = &tarfs{}

func (tfs *tarfs) Open(name string) (fs.File, error) {
	if name == "." {
		if tfs.rootEntry == nil {
			return &rootFile{tfs: tfs}, nil
		}
		return newFile(tfs.rootEntry), nil
	}

	e, err := tfs.get(name, "open")
	if err != nil {
		return nil, err
	}

	return newFile(e), nil
}

var _ fs.ReadDirFS = &tarfs{}

func (tfs *tarfs) ReadDir(name string) ([]fs.DirEntry, error) {
	if name == "." {
		return tfs.rootEntries, nil
	}

	e, err := tfs.get(name, "readdir")
	if err != nil {
		return nil, err
	}

	if !e.IsDir() {
		return nil, newErrNotDir("readdir", name)
	}

	entries := e.(entries).get()

	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })

	return entries, nil
}

var _ fs.ReadFileFS = &tarfs{}

func (tfs *tarfs) ReadFile(name string) ([]byte, error) {
	if name == "." {
		return nil, newErrDir("readfile", name)
	}

	e, err := tfs.get(name, "readfile")
	if err != nil {
		return nil, err
	}

	if e.IsDir() {
		return nil, newErrDir("readfile", name)
	}

	ee := e.(*entry)

	buf := make([]byte, len(ee.b))
	copy(buf, ee.b)
	return buf, nil
}

var _ fs.StatFS = &tarfs{}

func (tfs *tarfs) Stat(name string) (fs.FileInfo, error) {
	if name == "." {
		if tfs.rootEntry == nil {
			return &rootFile{tfs: tfs}, nil
		}
		return tfs.rootEntry.Info()
	}

	e, err := tfs.get(name, "stat")
	if err != nil {
		return nil, err
	}

	return e.(fileInfo).FileInfo()
}

var _ fs.GlobFS = &tarfs{}

func (tfs *tarfs) Glob(pattern string) (matches []string, _ error) {
	for name := range tfs.entries {
		match, err := path.Match(pattern, name)
		if err != nil {
			return nil, err
		}
		if match {
			matches = append(matches, name)
		}
	}
	return
}

var _ fs.SubFS = &tarfs{}

func (tfs *tarfs) Sub(dir string) (fs.FS, error) {
	if dir == "." {
		return tfs, nil
	}

	e, err := tfs.get(dir, "sub")
	if err != nil {
		return nil, err
	}

	if !e.IsDir() {
		return nil, newErrNotDir("sub", dir)
	}

	subfs := &tarfs{make(map[string]fs.DirEntry), e.(entries).get(), e}
	prefix := dir + "/"
	for name, file := range tfs.entries {
		if strings.HasPrefix(name, prefix) {
			subfs.entries[strings.TrimPrefix(name, prefix)] = file
		}
	}

	return subfs, nil
}

func (tfs *tarfs) get(name, op string) (fs.DirEntry, error) {
	if !fs.ValidPath(name) {
		return nil, &fs.PathError{Op: op, Path: name, Err: fs.ErrInvalid}
	}

	e, ok := tfs.entries[name]
	if !ok {
		return nil, &fs.PathError{Op: op, Path: name, Err: fs.ErrNotExist}
	}

	return e, nil
}

type entries interface {
	append(fs.DirEntry)
	get() []fs.DirEntry
}

type fileInfo interface {
	FileInfo() (fs.FileInfo, error)
}

type entry struct {
	h       *tar.Header
	b       []byte
	entries []fs.DirEntry
}

var _ fs.DirEntry = &entry{}

func (e *entry) Name() string {
	return e.h.FileInfo().Name()
}

func (e *entry) IsDir() bool {
	return e.h.FileInfo().IsDir()
}

func (e *entry) Type() fs.FileMode {
	return e.h.FileInfo().Mode() & fs.ModeType
}

func (e *entry) Info() (fs.FileInfo, error) {
	return e.h.FileInfo(), nil
}

var _ entries = &entry{}

func (e *entry) append(c fs.DirEntry) {
	e.entries = append(e.entries, c)
}

func (e *entry) get() []fs.DirEntry {
	return e.entries
}

var _ fileInfo = &entry{}

func (e *entry) FileInfo() (fs.FileInfo, error) {
	return e.h.FileInfo(), nil
}

type fakeDirEntry struct {
	name    string
	entries []fs.DirEntry
}

var _ fs.DirEntry = &fakeDirEntry{}

func (e *fakeDirEntry) Name() string {
	return e.name
}

func (*fakeDirEntry) IsDir() bool {
	return true
}

func (*fakeDirEntry) Type() fs.FileMode {
	return fs.ModeDir
}

func (e *fakeDirEntry) Info() (fs.FileInfo, error) {
	return e, nil
}

var _ fs.FileInfo = &fakeDirEntry{}

func (*fakeDirEntry) Mode() fs.FileMode {
	return fs.ModeDir
}

func (*fakeDirEntry) Size() int64 {
	return 0
}

func (*fakeDirEntry) ModTime() time.Time {
	return time.Time{}
}

func (*fakeDirEntry) Sys() interface{} {
	return nil
}

var _ entries = &fakeDirEntry{}

func (e *fakeDirEntry) append(c fs.DirEntry) {
	e.entries = append(e.entries, c)
}

func (e *fakeDirEntry) get() []fs.DirEntry {
	return e.entries
}

var _ fileInfo = &fakeDirEntry{}

func (e *fakeDirEntry) FileInfo() (fs.FileInfo, error) {
	return e, nil
}
