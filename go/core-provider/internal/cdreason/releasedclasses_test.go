package cdreason

import (
	"fmt"
	"os"
	"sort"
	"strings"
	"testing"
)

// releasedClasses records the class (the parent verdict, docs/cd-ready-reasons.json's `verdict`) every
// released reason carried when its release shipped. TestReleasedReasonsAreStillListed keys on
// condition/status/reason/writer and Since, so it cannot see a row whose class changed: a consumer
// that vendors the class (installer's gates, the portal's classifier) would read the new one with no
// diff to point at. This file is what the class is checked against.
const releasedClasses = "testdata/released-classes.txt"

const releasedClassesHeader = `# The class (parent verdict) of every released reason, one per line: condition/status/reason/writer, a tab,
# and the class the reason had in its last release. Read by TestReleasedClassesAreUnchanged.
# A released row whose class in Table differs from the one recorded here fails the test unless the row's
# Doc names the change: Reclassified{In: <release or Unreleased>, From: <the recorded class>}. That makes a
# reclassification (the Unavailable split, step 3) visible in the diff of the change that does it, and
# deliberate. The release that ships it rewrites the class here (TestReasonTablesAreReleaseReady with
# UPDATE_READY_REASONS=1, docs/release.md) and appends the classes of the newly released reasons.
`

func readReleasedClasses(t *testing.T) (map[string]Verdict, []string) {
	t.Helper()
	raw, err := os.ReadFile(releasedClasses)
	if err != nil {
		if os.IsNotExist(err) && os.Getenv("UPDATE_READY_REASONS") == "1" {
			return map[string]Verdict{}, nil
		}
		t.Fatalf("%v (run with UPDATE_READY_REASONS=1 to create it)", err)
	}
	classes := map[string]Verdict{}
	var order []string
	for i, line := range strings.Split(string(raw), "\n") {
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "\t")
		if !ok || v == "" {
			t.Fatalf("%s:%d: want <key>\\t<class>, got %q", releasedClasses, i+1, line)
		}
		if _, dup := classes[k]; dup {
			t.Fatalf("%s:%d: %s listed twice", releasedClasses, i+1, k)
		}
		classes[k] = Verdict(v)
		order = append(order, k)
	}
	return classes, order
}

// writeReleasedClasses writes classes in the order given, then the keys in added, sorted.
func writeReleasedClasses(t *testing.T, classes map[string]Verdict, order, added []string) {
	t.Helper()
	var b strings.Builder
	b.WriteString(releasedClassesHeader)
	for _, k := range order {
		fmt.Fprintf(&b, "%s\t%s\n", k, classes[k])
	}
	sort.Strings(added)
	for _, k := range added {
		fmt.Fprintf(&b, "%s\t%s\n", k, classes[k])
	}
	if err := os.WriteFile(releasedClasses, []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
}

// checkReleasedClasses returns one message per released row in rows whose class differs from the
// recorded one without a Reclassified naming it, and per row recorded here that is not a released
// reason. Separate from the test so the control can feed it a reclassified row.
func checkReleasedClasses(recorded map[string]Verdict, rows map[string]Reason, released map[string]string) []string {
	var problems []string
	for k := range released {
		r, listed := rows[k]
		if !listed {
			continue // a removal is TestReleasedReasonsAreStillListed's to report
		}
		was, ok := recorded[k]
		if !ok {
			problems = append(problems, fmt.Sprintf("%s: released in %s and has no class recorded in %s", k, released[k], releasedClasses))
			continue
		}
		rc := r.Reclassified()
		switch {
		case r.ParentVerdict() == was && rc == nil:
		case r.ParentVerdict() == was && rc != nil && releaseTag.MatchString(rc.In):
			// shipped: the recorded class is the new one, and the row keeps the history of the change
		case r.ParentVerdict() == was && rc != nil:
			problems = append(problems, fmt.Sprintf("%s: Reclassified{In: %s, From: %s} but the class is still %s: drop it, or change the class", k, rc.In, rc.From, was))
		case rc == nil:
			problems = append(problems, fmt.Sprintf("%s: the class is %q and %s records %q for a released row: a released reason's class changes only with Reclassified{In, From} on its Doc, so the change is visible and deliberate", k, r.ParentVerdict(), releasedClasses, was))
		case rc.From != was:
			problems = append(problems, fmt.Sprintf("%s: Reclassified.From is %q and %s records %q", k, rc.From, releasedClasses, was))
		case rc.In != Unreleased && !releaseTag.MatchString(rc.In):
			problems = append(problems, fmt.Sprintf("%s: Reclassified.In %q is neither a release tag nor %q", k, rc.In, Unreleased))
		}
	}
	for k := range recorded {
		if _, ok := released[k]; !ok {
			problems = append(problems, fmt.Sprintf("%s: a class is recorded in %s for a reason %s does not list as released", k, releasedClasses, releasedReasons))
		}
	}
	sort.Strings(problems)
	return problems
}

func tableRows() map[string]Reason {
	rows := map[string]Reason{}
	for _, r := range Table() {
		rows[reasonKey(string(r.Type()), string(r.Status()), r.String(), string(r.Writer()))] = r
	}
	return rows
}

// TestReleasedClassesAreUnchanged: the class of a released reason is what testdata/released-classes.txt
// records, or the row says in its Doc that it was reclassified. CONTROL: a row whose class is changed
// without Reclassified is reported, one with a matching Reclassified is not, and one naming the wrong
// From is, so the check cannot pass over an empty or inert comparison.
func TestReleasedClassesAreUnchanged(t *testing.T) {
	released, _ := readReleased(t)
	rows := tableRows()
	recorded, order := readReleasedClasses(t)
	if os.Getenv("UPDATE_READY_REASONS") == "1" {
		var added []string
		for k := range released {
			if _, ok := recorded[k]; !ok {
				if r, listed := rows[k]; listed {
					recorded[k] = r.ParentVerdict()
					added = append(added, k)
				}
			}
		}
		writeReleasedClasses(t, recorded, order, added)
	}
	t.Logf("%d classes recorded for %d released reasons", len(recorded), len(released))
	if len(recorded) < 52 {
		t.Fatalf("control: only %d classes read from %s", len(recorded), releasedClasses)
	}
	for _, p := range checkReleasedClasses(recorded, rows, released) {
		t.Error(p)
	}

	// CONTROL: take a released Failed row (Unavailable) and present it changed.
	key := reasonKey("Ready", "False", "Unavailable", string(WriterCoreProvider))
	base, ok := rows[key]
	if !ok {
		t.Fatalf("control: %s is not in Table", key)
	}
	if recorded[key] != base.ParentVerdict() {
		t.Fatalf("control: %s is recorded as %q and Table says %q", key, recorded[key], base.ParentVerdict())
	}
	mutate := func(rc *Reclassified) map[string]Reason {
		cp := base
		d := base.docOf()
		d.Reclassified = rc
		cp.doc = &d
		cp.verdict = Converging
		out := map[string]Reason{}
		for k, v := range rows {
			out[k] = v
		}
		out[key] = cp
		return out
	}
	if got := checkReleasedClasses(recorded, mutate(nil), released); len(got) != 1 || !strings.Contains(got[0], "Reclassified{In, From}") {
		t.Errorf("control: a released row changed to converging without Reclassified is not reported once: %v", got)
	}
	if got := checkReleasedClasses(recorded, mutate(&Reclassified{In: Unreleased, From: Failed}), released); len(got) != 0 {
		t.Errorf("control: a reclassified row naming its recorded class is refused: %v", got)
	}
	if got := checkReleasedClasses(recorded, mutate(&Reclassified{In: Unreleased, From: Healthy}), released); len(got) != 1 {
		t.Errorf("control: a Reclassified naming the wrong From is not reported once: %v", got)
	}
}
