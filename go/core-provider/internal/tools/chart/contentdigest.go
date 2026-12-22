package chart

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"strings"
)

// ContentDigest is the sha256 ("sha256:<hex>") over every regular file under dir in fsys: each file's
// path relative to dir, in the filesystem's lexical walk order, and the sha256 of its bytes (core-provider#984).
//
// It is a digest of the chart's FILES, not of the archive they came in: tar headers, modification times,
// compression and the registry's manifest do not enter it, so a mirror, a re-packaged archive or the
// same chart from an https repository and from an OCI registry give the same value, and a chart from a
// source with no manifest digest has one. Two charts with one changed byte in any file differ.
//
// An error is returned for a file that cannot be read: a partial digest is never returned, because a
// digest of "the files that could be read" would compare equal to nothing and, worse, could compare
// equal to another partial one.
func ContentDigest(fsys fs.FS, dir string) (string, error) {
	h := sha256.New()
	err := fs.WalkDir(fsys, dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		b, err := fs.ReadFile(fsys, p)
		if err != nil {
			return fmt.Errorf("reading %s: %w", p, err)
		}
		rel := strings.TrimPrefix(strings.TrimPrefix(p, dir), "/")
		sum := sha256.Sum256(b)
		// The length prefix makes the framing unambiguous: no choice of names can make two different
		// file sets write the same byte stream.
		fmt.Fprintf(h, "%d:%s:%x\n", len(rel), rel, sum)
		return nil
	})
	if err != nil {
		return "", err
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil)), nil
}
