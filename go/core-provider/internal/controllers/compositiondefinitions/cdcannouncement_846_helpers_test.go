package compositiondefinitions

import (
	"fmt"

	chartpkg "github.com/krateo-platformops/core-provider/internal/tools/chart"
	"github.com/krateo-platformops/plumbing/helm/getter"
)

func chartDigestMismatchForTest() error {
	return fmt.Errorf("getting chart info: %w", &chartpkg.DigestMismatchError{Want: gateDigest, Err: fmt.Errorf("%w: manifest hashes to sha256:ff", getter.ErrDigestMismatch)})
}

func chartVersionMismatchForTest() error {
	return fmt.Errorf("reading chart: %w", &chartpkg.VersionMismatchError{Digest: gateDigest, Want: "1.0.0", Got: "1.0.1"})
}
