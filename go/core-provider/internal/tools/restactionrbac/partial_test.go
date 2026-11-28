package restactionrbac

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

// vendored is testdata/unresolved-reasons.json: snowplow's go/snowplow/api/rbac/unresolved-reasons.json
// at ContractSnowplowTag.
type vendored struct {
	Reasons []struct {
		Reason    string `json:"reason"`
		Retryable bool   `json:"retryable"`
	} `json:"reasons"`
}

func loadVendored(t *testing.T) vendored {
	t.Helper()
	raw, err := os.ReadFile("testdata/unresolved-reasons.json")
	if err != nil {
		t.Fatal(err)
	}
	var v vendored
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	if len(v.Reasons) == 0 {
		t.Fatal("the vendored contract lists no reasons: the coverage check below would pass over nothing")
	}
	return v
}

// The contract pin. Every token snowplow's file lists at ContractSnowplowTag has a case in
// ClassifyReason, with the same retryable flag, and ClassifyReason knows no token the file does not
// list. A token added by a later snowplow fails here at the re-vendoring, rather than falling into a
// default as "the stage's own fault" or, worse, "will heal".
func TestUnresolvedReasonsCoverTheVendoredContract(t *testing.T) {
	v := loadVendored(t)
	readme, err := os.ReadFile("testdata/README.md")
	if err != nil || !strings.Contains(string(readme), ContractSnowplowTag) {
		t.Errorf("testdata/README.md must name the vendored tag %q (err=%v)", ContractSnowplowTag, err)
	}
	inFile := map[string]bool{}
	retryableCount := 0
	for _, r := range v.Reasons {
		inFile[r.Reason] = true
		retryable, known := ClassifyReason(r.Reason)
		if !known {
			t.Errorf("snowplow %s lists %q and ClassifyReason has no case for it", ContractSnowplowTag, r.Reason)
			continue
		}
		if retryable != r.Retryable || ReasonRetryable(r.Reason) != r.Retryable {
			t.Errorf("%q: snowplow says retryable=%v, the code treats it as retryable=%v", r.Reason, r.Retryable, retryable)
		}
		if r.Retryable {
			retryableCount++
		}
	}
	if len(v.Reasons) != 15 || retryableCount != 1 {
		t.Errorf("control: the vendored file has %d tokens (15 expected) and %d retryable (1 expected)", len(v.Reasons), retryableCount)
	}
	// The other direction: a token the code handles that the pinned file does not list is stale.
	for _, tok := range []string{"discoveryFailed", "unrenderedTemplate", "cyclicDependency", "stageDataInResourcesFrom"} {
		if !inFile[tok] {
			t.Errorf("control: %q is missing from the vendored file", tok)
		}
	}
	if _, known := ClassifyReason("aTokenFromTheFuture"); known {
		t.Error("an unlisted token must read as unknown")
	}
	if ReasonRetryable("aTokenFromTheFuture") {
		t.Error("an unknown token must NOT read as retryable")
	}
}

func answer(t *testing.T, code int, body string) error {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(code)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	_, err := New(srv.URL).Inspect(t.Context(), Params{APIRefName: "ra", APIRefNamespace: "ns"})
	return err
}

// A 1.12.81+ 422 carries the decoded partial read-set: rows in a 200's shape, and each stage with its
// token. The prose message is not kept.
func TestInspect_422BodyIsDecodedIntoAPartialReadSet(t *testing.T) {
	err := answer(t, 422, `{"restaction":{"name":"ra","namespace":"ns"},
	  "readSet":[{"version":"v1","resource":"pods","namespace":"a","verb":"list"},{"version":"v1","resource":"secrets","verb":"get","namespaceUnknown":true}],
	  "unresolved":[{"stage":"zeta","reason":"discoveryFailed","message":"prose"},{"stage":"alpha","reason":"unrenderedTemplate","message":"prose"}]}`)
	e, ok := AsError(err)
	if !ok || e.Cause != CauseStageUnresolvable || e.Status != 422 {
		t.Fatalf("err = %v, want StageUnresolvable/422", err)
	}
	p, ok := PartialOf(err)
	if !ok || len(p.Rows) != 2 || p.Rows[0].Resource != "pods" || !p.Rows[1].NamespaceUnknown {
		t.Fatalf("partial = %+v", p)
	}
	if len(p.Unresolved) != 2 || p.Unresolved[0] != (UnresolvedStage{"alpha", "unrenderedTemplate"}) || p.Unresolved[1] != (UnresolvedStage{"zeta", "discoveryFailed"}) {
		t.Errorf("unresolved = %+v, want sorted by stage", p.Unresolved)
	}
	retry, fatal := p.Retryable()
	if len(retry) != 1 || retry[0].Stage != "zeta" || len(fatal) != 1 || fatal[0].Stage != "alpha" {
		t.Errorf("retryable=%v fatal=%v", retry, fatal)
	}
}

// snowplow < 1.12.81 answers a 422 with a prose body: it must not decode as the shape, so the caller
// sees today's behaviour exactly (StageUnresolvable, ErrIncomplete, no rows).
func TestInspect_AnOlder422ProseBodyIsNotAPartialReadSet(t *testing.T) {
	for name, body := range map[string]string{
		"prose":                   "stage detail cannot be enumerated: unrendered template",
		"empty":                   "",
		"a json string":           `"stage detail cannot be enumerated"`,
		"json without unresolved": `{"readSet":[{"version":"v1","resource":"pods","verb":"list"}]}`,
		"empty unresolved":        `{"readSet":[],"unresolved":[]}`,
		"entry without a token":   `{"readSet":[],"unresolved":[{"stage":"x"}]}`,
		"a Status object":         `{"kind":"Status","reason":"Invalid","message":"x"}`,
		"truncated":               `{"readSet":[],"unresolved":[{"stage":"x","reason":"unrend`,
	} {
		t.Run(name, func(t *testing.T) {
			err := answer(t, 422, body)
			if e, ok := AsError(err); !ok || e.Cause != CauseStageUnresolvable || e.Partial != nil {
				t.Fatalf("err = %v, want StageUnresolvable with no partial read-set", err)
			}
			if _, ok := PartialOf(err); ok {
				t.Error("PartialOf must be false")
			}
		})
	}
}

// Only a 422 carries a partial read-set: the same body on another status is not one.
func TestInspect_OnlyA422CarriesAPartialReadSet(t *testing.T) {
	body := `{"readSet":[],"unresolved":[{"stage":"x","reason":"unrenderedTemplate"}]}`
	for _, code := range []int{400, 401, 403, 404, 500, 503} {
		if _, ok := PartialOf(answer(t, code, body)); ok {
			t.Errorf("status %d produced a partial read-set", code)
		}
	}
}

// A 422 larger than the old 64 KiB read bound still decodes: a cut body would read as a prose answer.
func TestInspect_ALarge422StillDecodes(t *testing.T) {
	var rows []Resource
	for i := 0; i < 2000; i++ {
		rows = append(rows, Resource{Version: "v1", Resource: "configmaps", Namespace: "some-namespace", Name: strings.Repeat("n", 40) + string(rune('a'+i%26)), Verb: "get"})
	}
	b, _ := json.Marshal(map[string]any{"readSet": rows, "unresolved": []UnresolvedStage{{"x", "unrenderedTemplate"}}})
	if len(b) < 128*1024 {
		t.Fatalf("control: body is %d bytes, want more than 64 KiB", len(b))
	}
	p, ok := PartialOf(answer(t, 422, string(b)))
	if !ok || len(p.Rows) != 2000 {
		t.Fatalf("partial = %v ok=%v", p != nil, ok)
	}
}
