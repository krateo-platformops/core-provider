package chartinspector

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
)

// The cdc names itself to chart-inspector on the wire (ForQueryParam), so chart-inspector can put
// it in the User-Agent of the API requests it makes for this render. The query string is the
// interface, so the test reads the query string. The literal "for" is a contract with
// chart-inspector and is pinned here and there.
func TestResources_SendsItsIdentityAsFor(t *testing.T) {
	if ForQueryParam != "for" {
		t.Fatalf("ForQueryParam = %q; chart-inspector reads the literal \"for\"", ForQueryParam)
	}
	t.Cleanup(func() { SetCallerIdentity("", "") })

	var gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotQuery = r.URL.RawQuery
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[]`))
	}))
	defer srv.Close()

	params := Parameters{
		CompositionName: "a", CompositionNamespace: "b", CompositionVersion: "v1",
		CompositionResource: "cs", CompositionDefinitionName: "d",
		CompositionDefinitionNamespace: "e", ReleaseName: "r",
	}
	ci := NewChartInspector(srv.URL)

	SetCallerIdentity("mariadb-v0-3-28-controller", "2.13.149")
	if _, err := ci.Resources(context.Background(), params); err != nil {
		t.Fatal(err)
	}
	if got := decodedFor(gotQuery); got != "mariadb-v0-3-28-controller/2.13.149" {
		t.Errorf("for = %q on the wire %q", got, gotQuery)
	}

	// CONTROL: no identity, no parameter (chart-inspector then reads "unknown").
	SetCallerIdentity("", "2.13.149")
	if _, err := ci.Resources(context.Background(), params); err != nil {
		t.Fatal(err)
	}
	if got := decodedFor(gotQuery); got != "" {
		t.Errorf("for = %q sent without a deployment name; want it omitted. wire %q", got, gotQuery)
	}
}

// decodedFor is the percent-decoded value of "for"; the package queryValue does not decode.
func decodedFor(rawQuery string) string {
	v, _ := url.ParseQuery(rawQuery)
	return v.Get("for")
}
