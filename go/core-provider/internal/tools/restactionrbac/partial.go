package restactionrbac

import (
	"encoding/json"
	"errors"
	"sort"
)

// ContractSnowplowTag is the snowplow release whose GET /rbac 422 contract this package implements.
// It is the ONE place the tag is named: testdata/unresolved-reasons.json is that tag's
// go/snowplow/api/rbac/unresolved-reasons.json (see testdata/README.md), and a bump is this constant
// plus re-vendoring that file. TestUnresolvedReasonsCoverTheVendoredContract fails when the file holds
// a token reasonRetryable does not handle, or the other way round.
const ContractSnowplowTag = "1.12.82"

// UnresolvedStage is one api[] stage snowplow could not enumerate: its name and the stable token.
// snowplow's prose `message` is deliberately not decoded: it may change and is never switched on.
type UnresolvedStage struct {
	Stage  string `json:"stage"`
	Reason string `json:"reason"`
}

// Partial is the body of a snowplow >= 1.12.81 422: Rows are the rows of the stages that were
// enumerated, in exactly a 200's row shape; Unresolved are the stages that were not.
//
// snowplow's own words: "do not grant from a 422's readSet as though it were whole". A caller may
// grant Rows only ADD-ONLY: nothing it already granted may be pruned or narrowed while any stage is
// unresolved, because the missing stage's rows may be in what is already there.
type Partial struct {
	Rows       []Resource
	Unresolved []UnresolvedStage
}

// Retryable splits the unresolved stages by whether their reason is retryable (snowplow's own flag:
// only discoveryFailed, which says nothing about the stage). A token this build does not know is
// treated as NOT retryable: naming a stage is the safe error, assuming it will heal is not.
func (p *Partial) Retryable() (retryable, fatal []UnresolvedStage) {
	for _, u := range p.Unresolved {
		if ReasonRetryable(u.Reason) {
			retryable = append(retryable, u)
		} else {
			fatal = append(fatal, u)
		}
	}
	return retryable, fatal
}

// ClassifyReason says whether reason is in the contract this build was written against (known) and,
// if so, whether a later identical request can succeed with no change to the RESTAction
// (retryable). Every token in snowplow's closed set has a case, so that adding one is a deliberate
// edit: TestUnresolvedReasonsCoverTheVendoredContract fails on a token without one.
func ClassifyReason(reason string) (retryable, known bool) {
	switch reason {
	case "discoveryFailed":
		return true, true
	case "stageDataInResourcesFrom",
		"resourceNotServed",
		"noRequestPath",
		"unrenderedTemplate",
		"pathNotAsServed",
		"pathValueRefused",
		"jqPathError",
		"jqPayloadError",
		"jqHeaderError",
		"templatedResource",
		"noStaticResource",
		"notEnumerablePath",
		"unknownDependency",
		"cyclicDependency":
		return false, true
	}
	return false, false
}

// ReasonRetryable is ClassifyReason's retryable half. A token this build does not know is NOT
// retryable: naming a stage is the safe error, assuming it will heal is not.
func ReasonRetryable(reason string) bool {
	retryable, _ := ClassifyReason(reason)
	return retryable
}

// decodePartial reads a 422 body. It returns nil unless the body is the JSON shape with at least one
// well-formed unresolved entry: a prose body (snowplow < 1.12.81), a JSON body without `unresolved`
// and a body cut short all read as "no partial read-set", which is today's behaviour exactly.
func decodePartial(body []byte) *Partial {
	var b struct {
		ReadSet    []Resource        `json:"readSet"`
		Unresolved []UnresolvedStage `json:"unresolved"`
	}
	if json.Unmarshal(body, &b) != nil || len(b.Unresolved) == 0 {
		return nil
	}
	for _, u := range b.Unresolved {
		if u.Stage == "" || u.Reason == "" {
			return nil
		}
	}
	sort.SliceStable(b.Unresolved, func(i, j int) bool {
		a, c := b.Unresolved[i], b.Unresolved[j]
		return a.Stage+"\x00"+a.Reason < c.Stage+"\x00"+c.Reason
	})
	return &Partial{Rows: b.ReadSet, Unresolved: b.Unresolved}
}

// PartialOf returns the partial read-set inside err, if err is a 422 that carried one.
func PartialOf(err error) (*Partial, bool) {
	var e *Error
	if errors.As(err, &e) && e.Partial != nil {
		return e.Partial, true
	}
	return nil, false
}
