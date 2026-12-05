package composition

import (
	"fmt"
	"os"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/krateo-platformops/composition-dynamic-controller/internal/conditionreason"
)

// releasedClasses records the class (the parent verdict, docs/ready-reasons.md's `parent verdict`
// column) every released reason carried when its release shipped. conditionreason's
// TestReleasedReasonsAreStillListed keys on condition/status/reason/writer and Since, so it cannot see
// a row whose class changed: a consumer that vendors the class (installer's gates, the portal's
// classifier) would read the new one with no diff to point at. This file is what the class is checked
// against.
//
// The mechanism, names and file shape are core-provider's internal/cdreason (releasedclasses_test.go).
// The check lives HERE and not in internal/conditionreason because the class is computed by the rollup
// (krateoReady), which this package owns and conditionreason cannot import.
const releasedClasses = "../conditionreason/testdata/released-classes.txt"

// releasedReasonsFile is conditionreason's record of the reasons a release carried.
const releasedReasonsFile = "../conditionreason/testdata/released-reasons.txt"

const releasedClassesHeader = `# The class (parent verdict) of every released reason, one per line: condition/status/reason/writer, a tab,
# and the class the reason had in its last release. Read by TestReleasedClassesAreUnchanged.
# A released row whose class in Table differs from the one recorded here fails the test unless the row's
# Doc names the change: Reclassified{In: <release or Unreleased>, From: <the recorded class>}. That makes a
# reclassification visible in the diff of the change that does it, and deliberate. The release that ships
# it rewrites the class here (UPDATE_READY_REASONS=1 go test ./internal/composition/ -run
# TestReleasedClassesAreUnchanged, docs/release.md) and appends the classes of the newly released reasons.
`

// releaseTagRe is a release tag as release-tag.yaml triggers on it: plain X.Y.Z.
var releaseTagRe = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+$`)

func classKey(r conditionreason.Reason) string {
	return r.Type() + "/" + string(r.Status()) + "/" + r.String() + "/" + string(r.Writer())
}

// readTabFile reads a "key<TAB>value" file, in order, refusing duplicates and malformed lines.
func readTabFile(t *testing.T, path string, valueOK func(string) bool) (map[string]string, []string) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) && os.Getenv("UPDATE_READY_REASONS") == "1" {
			return map[string]string{}, nil
		}
		t.Fatalf("%v (run with UPDATE_READY_REASONS=1 to create it)", err)
	}
	vals := map[string]string{}
	var order []string
	for i, line := range strings.Split(string(raw), "\n") {
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "\t")
		if !ok || v == "" || !valueOK(v) {
			t.Fatalf("%s:%d: want <key>\\t<value>, got %q", path, i+1, line)
		}
		if _, dup := vals[k]; dup {
			t.Fatalf("%s:%d: %s listed twice", path, i+1, k)
		}
		vals[k] = v
		order = append(order, k)
	}
	return vals, order
}

func readReleasedClasses(t *testing.T) (map[conditionKey]conditionreason.Verdict, []string) {
	t.Helper()
	vals, order := readTabFile(t, releasedClasses, func(string) bool { return true })
	out := map[conditionKey]conditionreason.Verdict{}
	for k, v := range vals {
		out[conditionKey(k)] = conditionreason.Verdict(v)
	}
	return out, order
}

// conditionKey is condition/status/reason/writer.
type conditionKey string

// classRow is what the check reads of a Table row: its class as the rollup computes it, and its
// Reclassified.
type classRow struct {
	class conditionreason.Verdict
	rc    *conditionreason.Reclassified
}

func classRows(t *testing.T) map[conditionKey]classRow {
	t.Helper()
	rows := map[conditionKey]classRow{}
	for _, r := range conditionreason.Table() {
		rows[conditionKey(classKey(r))] = classRow{class: conditionreason.Verdict(verdictOf(t, r)), rc: r.Reclassified()}
	}
	return rows
}

// checkReleasedClasses returns one message per released row in rows whose class differs from the
// recorded one without a Reclassified naming it, and per row recorded here that is not a released
// reason. Separate from the test so the control can feed it a reclassified row.
func checkReleasedClasses(recorded map[conditionKey]conditionreason.Verdict, rows map[conditionKey]classRow, released map[string]string) []string {
	var problems []string
	for k := range released {
		r, listed := rows[conditionKey(k)]
		if !listed {
			continue // a removal is TestReleasedReasonsAreStillListed's to report
		}
		was, ok := recorded[conditionKey(k)]
		if !ok {
			problems = append(problems, fmt.Sprintf("%s: released in %s and has no class recorded in %s", k, released[k], releasedClasses))
			continue
		}
		rc := r.rc
		switch {
		case r.class == was && rc == nil:
		case r.class == was && rc != nil && releaseTagRe.MatchString(rc.In):
			// shipped: the recorded class is the new one, and the row keeps the history of the change
		case r.class == was && rc != nil:
			problems = append(problems, fmt.Sprintf("%s: Reclassified{In: %s, From: %s} but the class is still %s: drop it, or change the class", k, rc.In, rc.From, was))
		case rc == nil:
			problems = append(problems, fmt.Sprintf("%s: the class is %q and %s records %q for a released row: a released reason's class changes only with Reclassified{In, From} on its Doc, so the change is visible and deliberate", k, r.class, releasedClasses, was))
		case rc.From != was:
			problems = append(problems, fmt.Sprintf("%s: Reclassified.From is %q and %s records %q", k, rc.From, releasedClasses, was))
		case rc.In != conditionreason.Unreleased && !releaseTagRe.MatchString(rc.In):
			problems = append(problems, fmt.Sprintf("%s: Reclassified.In %q is neither a release tag nor %q", k, rc.In, conditionreason.Unreleased))
		}
	}
	for k := range recorded {
		if _, ok := released[string(k)]; !ok {
			problems = append(problems, fmt.Sprintf("%s: a class is recorded in %s for a reason %s does not list as released", k, releasedClasses, releasedReasonsFile))
		}
	}
	sort.Strings(problems)
	return problems
}

// TestReleasedClassesAreUnchanged: the class of a released reason is what
// internal/conditionreason/testdata/released-classes.txt records, or the row says in its Doc that it
// was reclassified. CONTROL: a row whose class is changed without Reclassified is reported, one with a
// matching Reclassified is not, and one naming the wrong From is, so the check cannot pass over an
// empty or inert comparison.
//
// With UPDATE_READY_REASONS=1 it is the release step: it appends the class of every released reason
// that has none, and records the new class of a released row whose Reclassified.In is a release tag.
func TestReleasedClassesAreUnchanged(t *testing.T) {
	released, _ := readTabFile(t, releasedReasonsFile, releaseTagRe.MatchString)
	rows := classRows(t)
	recorded, order := readReleasedClasses(t)
	if os.Getenv("UPDATE_READY_REASONS") == "1" {
		var added []string
		for k := range released {
			r, listed := rows[conditionKey(k)]
			if !listed {
				continue
			}
			if _, ok := recorded[conditionKey(k)]; !ok {
				recorded[conditionKey(k)] = r.class
				added = append(added, k)
			} else if r.rc != nil && releaseTagRe.MatchString(r.rc.In) {
				recorded[conditionKey(k)] = r.class
			}
		}
		sort.Strings(added)
		var b strings.Builder
		b.WriteString(releasedClassesHeader)
		for _, k := range append(order, added...) {
			fmt.Fprintf(&b, "%s\t%s\n", k, recorded[conditionKey(k)])
		}
		if err := os.WriteFile(releasedClasses, []byte(b.String()), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	t.Logf("%d classes recorded for %d released reasons", len(recorded), len(released))
	if len(recorded) < 47 {
		t.Fatalf("control: only %d classes read from %s", len(recorded), releasedClasses)
	}
	for _, p := range checkReleasedClasses(recorded, rows, released) {
		t.Error(p)
	}

	// CONTROL: take a released Failed row (Unavailable) and present it changed.
	key := conditionKey("Ready/False/Unavailable/composition-dynamic-controller")
	base, ok := rows[key]
	if !ok {
		t.Fatalf("control: %s is not in Table", key)
	}
	if recorded[key] != base.class {
		t.Fatalf("control: %s is recorded as %q and Table says %q", key, recorded[key], base.class)
	}
	mutate := func(rc *conditionreason.Reclassified) map[conditionKey]classRow {
		out := map[conditionKey]classRow{}
		for k, v := range rows {
			out[k] = v
		}
		out[key] = classRow{class: conditionreason.Converging, rc: rc}
		return out
	}
	if got := checkReleasedClasses(recorded, mutate(nil), released); len(got) != 1 || !strings.Contains(got[0], "Reclassified{In, From}") {
		t.Errorf("control: a released row changed to converging without Reclassified is not reported once: %v", got)
	}
	if got := checkReleasedClasses(recorded, mutate(&conditionreason.Reclassified{In: conditionreason.Unreleased, From: conditionreason.Failed}), released); len(got) != 0 {
		t.Errorf("control: a reclassified row naming its recorded class is refused: %v", got)
	}
	if got := checkReleasedClasses(recorded, mutate(&conditionreason.Reclassified{In: conditionreason.Unreleased, From: conditionreason.Healthy}), released); len(got) != 1 {
		t.Errorf("control: a Reclassified naming the wrong From is not reported once: %v", got)
	}
}
