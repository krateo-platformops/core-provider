package compositiondefinitions

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"syscall"
	"time"

	compositiondefinitionsv1alpha1 "github.com/krateo-platformops/core-provider/apis/compositiondefinitions/v1alpha1"
	"github.com/krateo-platformops/core-provider/internal/cdreason"
	"github.com/krateo-platformops/plumbing/helm/getter"
	rtv1 "github.com/krateo-platformops/provider-runtime/apis/common/v1"
	"github.com/krateo-platformops/provider-runtime/pkg/logging"
	"github.com/krateo-platformops/provider-runtime/pkg/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"oras.land/oras-go/v2/registry/remote/errcode"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// #773: a chart-fetch failure that a retry would cure must not turn a healthy definition
// Ready=False/Unavailable for the ~80 s until the next Observe (measured on krateo-057: three single
// ghcr.io timeouts in one afternoon, each failing the umbrella Installer's rollup through the cdc).
//
// A RETRYABLE failure keeps the definition's Ready and asks to be observed again within
// chartFetchRetryAfter; the run is recorded on status.chartFetch so a restart does not restart the
// clock. Past chartFetchMaxFailures failures in a row, or chartFetchWindow since the first, the failure
// is treated as a chart that cannot be read (#649): Ready=False/Unavailable. A NON-retryable failure
// (credentials, a missing chart, an invalid one) is Unavailable at once, as before.
const (
	chartFetchMaxFailures = 3
	chartFetchWindow      = 2 * time.Minute
	// chartFetchRetryAfter is how soon a held definition is observed again.
	chartFetchRetryAfter = 15 * time.Second
)

// retryableChartFetch reports whether err is a chart-fetch failure that a later attempt can cure, read
// from the error chain and nothing else. UNKNOWN errors are NOT retryable: they keep the immediate
// Unavailable of #649, which is the safe answer for an error nobody classified.
//
// Typed evidence, in the order it is read:
//
//   - getter.ErrChartNotFound and getter.ErrUnauthorized (plumbing >= v1.128.0, errors.Is) are read
//     FIRST and are never retryable: the registry or repository answered, and the answer is "no such
//     chart/version" or "not allowed". They cover http 404 and 401/403, the OCI equivalents and error
//     codes, a missing tag, and an index.yaml that loads but has no entry for the chart name or the
//     requested version. A version absent from the index is therefore ChartUnreadable by EVIDENCE
//     (ErrChartNotFound), no longer by the unknown default above; the default stays the answer only for
//     an error nobody classified. Transient causes (5xx, 429, timeouts, DNS, connection errors) never
//     match either sentinel.
//   - getter.ErrProvenance: see the arm below.
//   - an oras errcode.ErrorResponse (every OCI registry answer, plumbing helm/getter/oci.go) carries
//     the HTTP status: 5xx and 429 retry, every other status (401, 403, 404, ...) does not. It decides
//     alone, because the transport error below can wrap it.
//   - a *getter.HTTPStatusError (plumbing >= v1.120.0: the plain-https chart .tgz, index.yaml and .prov
//     getter, for any non-200 answer) carries the HTTP status too: 5xx and 429 retry, every other status
//     does not. It decides alone, like the registry answer above.
//   - context.DeadlineExceeded, which the getter's http.Client timeout and the caller's deadline both
//     satisfy through errors.Is.
//   - a net.Error that reports Timeout (this covers a *net.DNSError that timed out and a *url.Error
//     whose Timeout is true).
//   - a *net.DNSError that IsTemporary (SERVFAIL); a name that does not exist is not.
//   - syscall.ECONNREFUSED and syscall.ECONNRESET through errors.Is.
//
// The status and network arms are the fallback for an error that carries no sentinel (a getter older
// than v1.128.0, a status the sentinels do not name, a transport error).
func retryableChartFetch(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) {
		return false
	}
	if errors.Is(err, getter.ErrChartNotFound) || errors.Is(err, getter.ErrUnauthorized) {
		return false
	}
	// A failed provenance check (getter.ErrProvenance) is NOT a missing chart: plumbing guarantees it
	// matches neither sentinel above (the chart is present, only its .prov could not be fetched or did
	// not verify), so it is judged by the cause it wraps. The plain-https .prov fetch wraps the
	// *getter.HTTPStatusError with %w and a transport failure likewise: 5xx, 429, timeouts and
	// connection errors are a registry or network having a bad moment and retry; a 404/401/403 .prov, a
	// signature by no key in the keyring and a chart that does not match the signed sha256 do not (a
	// retry returns the same answer). The OCI provenance layer formats its error with %v, dropping the
	// type on purpose, so nothing typed is left to read there and it is not retryable. Kept as its own
	// arm so that no reordering can send it to the not-found verdict, and so that its reading stays
	// pinned by a test.
	if errors.Is(err, getter.ErrProvenance) {
		return retryableByTransport(err)
	}
	return retryableByTransport(err)
}

// retryableByTransport reads the HTTP status and the network error out of the chain.
func retryableByTransport(err error) bool {
	var resp *errcode.ErrorResponse
	if errors.As(err, &resp) {
		return resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= http.StatusInternalServerError
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var httpErr *getter.HTTPStatusError
	if errors.As(err, &httpErr) {
		return httpErr.StatusCode == http.StatusTooManyRequests || httpErr.StatusCode >= http.StatusInternalServerError
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) && (dnsErr.IsTimeout || dnsErr.IsTemporary) {
		return true
	}
	return errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.ECONNRESET)
}

// chartUnreadableCondition is the Ready the chart-read failure cause is written as, once the grace has
// not held it. A failure a retry would cure (retryableChartFetch) that is past its grace of 3 failures
// or 2 minutes stays Unavailable, which now means transient; one that no retry cures (401, 403, 404, an
// invalid chart, or an error nobody classified) is ChartUnreadable, a failure, at once. The message
// names the cause in both.
func chartUnreadableCondition(cause error) rtv1.Condition {
	msg := fmt.Sprintf("chart could not be read: %v", cause)
	if retryableChartFetch(cause) {
		return cdreason.Unavailable.WithMessage(msg)
	}
	return cdreason.ChartUnreadable.WithMessage(msg)
}

// now is the controller's clock, injectable so a test moves it.
func (e *external) now() time.Time {
	if e.clock != nil {
		return e.clock()
	}
	return time.Now()
}

// clearChartFetch ends the run: the chart was read, or failed in a way that is not a retry's to cure.
// It also drops the requeue a held pass asked for, which the normal pass would otherwise leave behind
// as a past time (the poll hook would read it as "now").
func (e *external) clearChartFetch(cr *compositiondefinitionsv1alpha1.CompositionDefinition) {
	if cr.Status.ChartFetch == nil {
		return
	}
	cr.Status.ChartFetch = nil
	e.requeue.set(client.ObjectKeyFromObject(cr), time.Time{})
}

// holdsForChartFetch records cause in the run and says whether Ready stays as it was for this pass.
//
// Only a definition that has already reconciled is held (hasGVK): one that never did has no Ready worth
// keeping, and the #713 refusal handles it. A definition being deleted never is: its teardown must not
// wait on a retry, and it leaves the run untouched. An unresolved create handshake is not held either.
func (e *external) holdsForChartFetch(cr *compositiondefinitionsv1alpha1.CompositionDefinition, cause error, hasGVK bool, log logging.Logger) bool {
	if meta.WasDeleted(cr) {
		return false
	}
	if !retryableChartFetch(cause) {
		e.clearChartFetch(cr)
		return false
	}
	now := e.now()
	run := cr.Status.ChartFetch
	if run == nil {
		run = &compositiondefinitionsv1alpha1.ChartFetchStatus{FirstFailureAt: metav1.NewTime(now)}
	}
	run.ConsecutiveFailures++
	cr.Status.ChartFetch = run

	held := hasGVK && !meta.ExternalCreateIncomplete(cr) &&
		run.ConsecutiveFailures < chartFetchMaxFailures &&
		now.Sub(run.FirstFailureAt.Time) < chartFetchWindow
	if !held {
		log.Info("Retryable chart-fetch failure past its grace; Ready goes Unavailable",
			"consecutiveFailures", run.ConsecutiveFailures, "firstFailureAt", run.FirstFailureAt.Time, "error", cause.Error())
		e.requeue.set(client.ObjectKeyFromObject(cr), time.Time{})
		return false
	}
	log.Info("Retryable chart-fetch failure; keeping Ready and observing again soon",
		"consecutiveFailures", run.ConsecutiveFailures, "firstFailureAt", run.FirstFailureAt.Time,
		"retryAfter", chartFetchRetryAfter.String(), "error", cause.Error())
	e.requeue.set(client.ObjectKeyFromObject(cr), now.Add(chartFetchRetryAfter))
	return true
}
