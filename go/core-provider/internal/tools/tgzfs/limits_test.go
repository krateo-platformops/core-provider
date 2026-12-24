package tgzfs

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"io/fs"
	"strings"
	"testing"
)

type packed struct {
	name string
	size int
	dir  bool
}

func archive(t *testing.T, files ...packed) []byte {
	t.Helper()
	var b bytes.Buffer
	gz := gzip.NewWriter(&b)
	tw := tar.NewWriter(gz)
	for _, f := range files {
		h := &tar.Header{Name: f.name, Mode: 0o644, Size: int64(f.size), Typeflag: tar.TypeReg}
		if f.dir {
			h.Typeflag, h.Mode = tar.TypeDir, 0o755
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(bytes.Repeat([]byte("x"), f.size)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// Each limit, exactly at it and one over it.
func TestLimits(t *testing.T) {
	l := limits{total: 100, file: 60, entries: 3, path: 20}
	for _, c := range []struct {
		name  string
		files []packed
		want  string // "" = accepted
	}{
		{"one file at the file limit", []packed{{name: "c/a", size: 60}}, ""},
		{"one file over it", []packed{{name: "c/a", size: 61}}, `"c/a" has 61 bytes`},
		{"all files at the total limit", []packed{{name: "c/a", size: 60}, {name: "c/b", size: 40}}, ""},
		{"all files over it, none over its own", []packed{{name: "c/a", size: 60}, {name: "c/b", size: 41}}, "more than 100 bytes together"},
		{"entries at the limit", []packed{{name: "c/a"}, {name: "c/b"}, {name: "c/d"}}, ""},
		{"entries over it, all empty", []packed{{name: "c/a"}, {name: "c/b"}, {name: "c/d"}, {name: "c/e"}}, "more than 3 entries"},
		{"directories count as entries", []packed{{name: "c/", dir: true}, {name: "c/x/", dir: true}, {name: "c/y/", dir: true}, {name: "c/a"}}, "more than 3 entries"},
		{"entries that are skipped count too", []packed{{name: "./", dir: true}, {name: "./", dir: true}, {name: "./", dir: true}, {name: "c/a"}}, "more than 3 entries"},
		{"a name at the limit", []packed{{name: "c/" + strings.Repeat("a", 18)}}, ""},
		{"a name over it", []packed{{name: "c/" + strings.Repeat("a", 19)}}, "a name of 21 bytes"},
	} {
		t.Run(c.name, func(t *testing.T) {
			fsys, err := newLimited(bytes.NewReader(archive(t, c.files...)), l)
			if c.want == "" {
				if err != nil {
					t.Fatalf("refused: %v", err)
				}
				for _, f := range c.files {
					b, err := fs.ReadFile(fsys, f.name)
					if err != nil || len(b) != f.size {
						t.Fatalf("%s: %d bytes, %v; want %d", f.name, len(b), err, f.size)
					}
				}
				return
			}
			if !errors.Is(err, ErrTooLarge) || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("got %v, want ErrTooLarge with %q", err, c.want)
			}
		})
	}
}

// New applies the limits, not only newLimited.
func TestNewIsLimited(t *testing.T) {
	if _, err := New(bytes.NewReader(archive(t, packed{name: "c/a", size: 5<<20 + 1}))); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("a file of 5 MiB and one byte: %v", err)
	}
	if _, err := New(bytes.NewReader(archive(t, packed{name: "c/a", size: 5 << 20}))); err != nil {
		t.Fatalf("a file of exactly 5 MiB: %v", err)
	}
}

// A header may claim any size. The archive ends right after it, so nothing but the claim is there.
func TestClaimedSizeReservesNothing(t *testing.T) {
	var b bytes.Buffer
	gz := gzip.NewWriter(&b)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{Name: "c/a", Mode: 0o644, Size: 1 << 40, Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil { // tw stays open: closing it would report the missing content
		t.Fatal(err)
	}
	if _, err := New(bytes.NewReader(b.Bytes())); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("a claim of 1 TiB: %v", err)
	}
	// Within the limit but not there: the read ends early.
	wide := defaultLimits
	wide.total, wide.file = 1<<41, 1<<41
	if _, err := newLimited(bytes.NewReader(b.Bytes()), wide); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("a claim nothing backs: %v", err)
	}
}
