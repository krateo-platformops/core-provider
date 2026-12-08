//go:build envtest

package composition

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"k8s.io/client-go/rest"
)

// depWrites858 records every request that is not a GET and names a Deployment, whoever sends it
// (the handler's helm, the test's own client): method, path, response code, and the resourceVersion
// and generation the response carries, under the pass marker the test set when it was sent.
// core-provider#858: the 826 control once found the Deployment at generation 2 before the test's own
// spec change. managedFields cannot name the writer (every client in this binary has the same
// manager), a request log can. It is read only when a control fails.
type depWrites858 struct {
	mu   sync.Mutex
	pass string
	rows []string
	t0   time.Time
}

// jsonCfg858 is cfg for the typed client with JSON bodies, which the recorder reads for the
// resourceVersion and generation (the typed client's default is protobuf).
func jsonCfg858(cfg *rest.Config) *rest.Config {
	c := rest.CopyConfig(cfg)
	c.ContentType = "application/json"
	c.AcceptContentTypes = "application/json"
	return c
}

func (d *depWrites858) mark(pass string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.pass = pass
	d.rows = append(d.rows, fmt.Sprintf("%8dms ---- pass: %s", time.Since(d.t0).Milliseconds(), pass))
}

func (d *depWrites858) String() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return "Deployment write requests (core-provider#858):\n  " + strings.Join(d.rows, "\n  ")
}

type depWritesRT858 struct {
	d    *depWrites858
	next http.RoundTripper
}

func (r depWritesRT858) RoundTrip(q *http.Request) (*http.Response, error) {
	resp, err := r.next.RoundTrip(q)
	if q.Method == http.MethodGet || q.Method == http.MethodHead || !strings.Contains(q.URL.Path, "/deployments") {
		return resp, err
	}
	row := fmt.Sprintf("%8dms %s %s", time.Since(r.d.t0).Milliseconds(), q.Method, q.URL.Path)
	if err != nil {
		row += " transport error: " + err.Error()
	} else {
		row += fmt.Sprintf(" -> %d", resp.StatusCode)
		if b, rerr := io.ReadAll(resp.Body); rerr == nil {
			_ = resp.Body.Close()
			resp.Body = io.NopCloser(bytes.NewReader(b))
			var o struct {
				Metadata struct {
					ResourceVersion string `json:"resourceVersion"`
					Generation      int64  `json:"generation"`
				} `json:"metadata"`
			}
			if json.Unmarshal(b, &o) == nil && o.Metadata.ResourceVersion != "" {
				row += fmt.Sprintf(" rv=%s gen=%d", o.Metadata.ResourceVersion, o.Metadata.Generation)
			}
		}
	}
	r.d.mu.Lock()
	r.d.rows = append(r.d.rows, row+" (pass: "+r.d.pass+")")
	r.d.mu.Unlock()
	return resp, err
}

// The control for the recorder: a failing control prints it, so it must be able to see the writes a
// run is known to make. install826 creates the Deployment (one POST, generation 1) and
// setDepStatus826 writes its status (one PUT to /status); nothing else may write it before the test's
// own spec change.
func TestEnvtest_858_TheRecorderNamesEveryDeploymentWrite(t *testing.T) {
	e := start636(t)
	tl := &tl826{}
	a, ctx := e.arm826(t, "wg858", tl)
	a.install826(ctx, tl)
	a.setDepStatus826(true)
	out := e.depWrites.String()
	t.Log("\n" + out)
	for _, want := range []string{
		"POST /apis/apps/v1/namespaces/wg858/deployments -> 201 rv=",
		"gen=1 (pass: install826: Create)",
		"PUT /apis/apps/v1/namespaces/wg858/deployments/web/status -> 200 rv=",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("the recorder did not see %q", want)
		}
	}
	if n := strings.Count(out, " POST ") + strings.Count(out, " PUT ") + strings.Count(out, " PATCH "); n != 2 {
		t.Errorf("want exactly 2 Deployment writes (create, status), recorded %d", n)
	}
}
