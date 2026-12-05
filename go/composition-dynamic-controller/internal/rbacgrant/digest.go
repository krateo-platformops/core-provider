package rbacgrant

import (
	"crypto/sha256"
	"encoding/hex"
	"strconv"
)

// Inputs are the eight inputs of the grant digest, in the order the contract page fixes
// (docs/design/rbac-grant-contract.md, "The digest"). The granter computes the same digest from the same
// eight, and a difference reads a correct grant as stale forever, so this is pinned to the page's golden
// vectors by TestDigestMatchesTheDocumentsVectors.
//
// A change of the composition's values bumps its generation, so it changes the digest and forces a regrant
// before an upgrade proceeds.
type Inputs struct {
	CompositionUID        string
	CompositionGeneration int64
	ReleaseName           string
	DefinitionUID         string
	DefinitionGeneration  int64
	ChartURL              string
	ChartVersion          string
	// ChartDigest is spec.chart.digest; "" when unset (the line is still present).
	ChartDigest string
}

// FieldNames is the inputs' names, in order.
func FieldNames() []string {
	return []string{"compositionUID", "compositionGeneration", "releaseName", "definitionUID", "definitionGeneration", "chartURL", "chartVersion", "chartDigest"}
}

// Digest is the lowercase hexadecimal SHA-256 of the canonical preimage: one line "<name>=<value>\n" per
// input, in the declared order (the last line too), integers in decimal, no quoting or trimming.
func Digest(in Inputs) string {
	pre := "compositionUID=" + in.CompositionUID + "\n" +
		"compositionGeneration=" + strconv.FormatInt(in.CompositionGeneration, 10) + "\n" +
		"releaseName=" + in.ReleaseName + "\n" +
		"definitionUID=" + in.DefinitionUID + "\n" +
		"definitionGeneration=" + strconv.FormatInt(in.DefinitionGeneration, 10) + "\n" +
		"chartURL=" + in.ChartURL + "\n" +
		"chartVersion=" + in.ChartVersion + "\n" +
		"chartDigest=" + in.ChartDigest + "\n"
	sum := sha256.Sum256([]byte(pre))
	return hex.EncodeToString(sum[:])
}
