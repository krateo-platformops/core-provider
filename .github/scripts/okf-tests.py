#!/usr/bin/env python3
"""Run exactly the tests that carry an `okf-feature` attribute, per level, for the feature report.

    python3 -I .github/scripts/okf-tests.py plan                       # TSV: module, tag, package, test, features
    python3 -I .github/scripts/okf-tests.py run --module go/core-provider --tag envtest --out raw/envtest--core.json
    python3 -I .github/scripts/okf-tests.py verify --module M --tag T --pkg ./p --json FILE
    python3 -I .github/scripts/okf-tests.py coverage GROUPS-FILE...    # every planned group ran, or is excluded
    python3 -I .github/scripts/okf-tests.py selftest

Why: the feature report (feature-report.yaml, docs/features.yaml) joins test results with the feature ids the tests declare
through `t.Attr("okf-feature", "<id>")`. Running the whole suites for that would cost an hour of runners per commit and
buy nothing: a test without the attribute cannot appear in the report. The names to run are therefore READ FROM THE
SOURCE, never listed by hand: for each module, each build tag (none = unit, envtest, integration, e2e) and each package
directory, the top-level Test functions that contain the attribute.

Self-checks, each a failure of the job, not a warning:
  - `plan` finds no test at all, or finds an attribute outside a top-level Test function, or a build constraint it does
    not classify, or an `okf-feature` mention it cannot parse (a counter that reads nothing counts nothing);
  - after a run, a planned test has no pass/fail/skip event in the JSON (a -run pattern that matched nothing exits 0, and
    so does a package that stopped at a timeout before reaching the test);
  - `coverage`: a planned (module, tag, package) group that no job ran and that is not listed in EXCLUDED with its reason.

A FAILING test is not a failure of this script: it is recorded in the JSON and the report shows it. The script exits 1
only when the report would be incomplete.
"""
import json
import os
import re
import subprocess
import sys
import tempfile

# tag -> the level the report files its results under. A level is where a test RAN, not what it is called.
LEVEL = {"unit": "unit", "envtest": "envtest", "integration": "kind", "e2e": "kind"}
TAGS = ("envtest", "integration", "e2e")
# Groups that are planned (their tests carry the attribute) but that no job of feature-report.yaml runs. Anything not
# listed here and not run is an error; listing it says why it is not run.
EXCLUDED = {
    ("go/composition-dynamic-controller", "e2e", "./internal/composition"):
        "needs a kind cluster with authn and snowplow installed (hack/apiref-e2e); no job of this repository builds that",
}

FUNC = re.compile(r"^func (Test\w*)\(\s*\w+\s+\*testing\.T\s*\)\s*\{")
ATTR = re.compile(r"""\.Attr\(\s*"okf-feature"\s*,\s*"([a-z0-9-]+)"\s*\)""")
BUILD = re.compile(r"^//go:build\s+(.*)$")


class Problem(Exception):
    pass


def classify(path, text):
    """The tag a test file is compiled under: "unit" for none, else one of TAGS."""
    for line in text.splitlines():
        m = BUILD.match(line)
        if m:
            expr = m.group(1).strip()
            if expr in TAGS:
                return expr
            raise Problem(f"{path}: build constraint {expr!r} is not one of {', '.join(TAGS)}: teach okf-tests.py or retag the file")
        if line.startswith("package "):
            break
    return "unit"


def scan(path, text):
    """[(test, [feature, ...])] for one test file. Raises Problem for an attribute it cannot attribute to a Test."""
    out, current, feats = [], None, []
    for n, line in enumerate(text.splitlines(), 1):
        m = FUNC.match(line)
        if m:
            current, feats = m.group(1), []
        elif line.startswith("}") and current:
            if feats:
                out.append((current, sorted(set(feats))))
            current = None
        if "okf-feature" in line and not line.lstrip().startswith("//"):
            a = ATTR.search(line)
            if not a:
                raise Problem(f"{path}:{n}: cannot read the feature id from {line.strip()!r} (want t.Attr(\"okf-feature\", \"<id>\"))")
            if not current:
                raise Problem(f"{path}:{n}: okf-feature attribute outside a top-level Test function: the -run pattern cannot name it")
            feats.append(a.group(1))
    return out


def modules(root):
    base = os.path.join(root, "go")
    return sorted(f"go/{d}" for d in os.listdir(base) if os.path.isfile(os.path.join(base, d, "go.mod")))


def plan(root):
    """[(module, tag, pkg, test, features)] sorted; raises Problem when it finds nothing or cannot read something."""
    rows = []
    for mod in modules(root):
        for d, dirs, files in os.walk(os.path.join(root, mod)):
            dirs[:] = [x for x in dirs if x not in ("testdata", "vendor", "node_modules", ".git")]
            for f in files:
                if not f.endswith("_test.go"):
                    continue
                p = os.path.join(d, f)
                with open(p, encoding="utf-8") as fh:
                    text = fh.read()
                if "okf-feature" not in text:
                    continue
                tag = classify(p, text)
                rel = os.path.relpath(d, os.path.join(root, mod))
                pkg = "." if rel == "." else "./" + rel
                for test, feats in scan(p, text):
                    rows.append((mod, tag, pkg, test, feats))
    if not rows:
        raise Problem("no test carries an okf-feature attribute: the scan read nothing")
    names = {}
    for mod, tag, pkg, test, _ in rows:
        if (mod, pkg, test) in names and names[(mod, pkg, test)] != tag:
            raise Problem(f"{mod} {pkg}: {test} is in files with two different build tags")
        names[(mod, pkg, test)] = tag
    return sorted(rows)


def groups(rows):
    out = {}
    for mod, tag, pkg, test, _ in rows:
        out.setdefault((mod, tag, pkg), []).append(test)
    return out


def terminal(json_lines):
    """{(package, test) -> action} for every top-level test that ended."""
    seen = {}
    for line in json_lines:
        if not line.startswith("{"):
            continue
        try:
            e = json.loads(line)
        except ValueError:
            continue
        t = e.get("Test")
        if t and "/" not in t and e.get("Action") in ("pass", "fail", "skip"):
            seen[(e.get("Package", ""), t)] = e["Action"]
    return seen


def missing(tests, json_lines):
    ran = {t for (_, t) in terminal(json_lines)}
    return sorted(set(tests) - ran)


def run_group(module, tag, pkg, tests, out, timeout, root):
    pattern = "^(" + "|".join(sorted(tests)) + ")$"
    cmd = ["go", "test", "-json", "-count=1", "-timeout", timeout]
    if tag != "unit":
        cmd += ["-tags", tag]
    cmd += ["-run", pattern, pkg]
    print(f"::group::{module} {pkg} [{tag}] {len(tests)} tests", flush=True)
    lines = []
    with subprocess.Popen(cmd, cwd=os.path.join(root, module), stdout=subprocess.PIPE, text=True, errors="replace") as pr:
        for line in pr.stdout:
            out.write(line)
            lines.append(line)
            if line.startswith("{"):
                try:
                    e = json.loads(line)
                except ValueError:
                    continue
                if e.get("Action") == "output":
                    sys.stdout.write(e.get("Output", ""))
            else:
                sys.stdout.write(line)
    out.flush()
    print("::endgroup::", flush=True)
    return lines, pr.returncode


def report_results(lines, module, pkg):
    res = terminal(lines)
    failed = sorted(t for (_, t), a in res.items() if a == "fail")
    skipped = sorted(t for (_, t), a in res.items() if a == "skip")
    for t in failed:
        print(f"::warning::{module} {pkg} {t} FAILED (recorded in the report)")
    for t in skipped:
        print(f"::warning::{module} {pkg} {t} was SKIPPED: a skipped test is not counted as run")
    return len(res), len(failed), len(skipped)


def cmd_plan(a):
    rows = plan(a.root)
    for mod, tag, pkg, test, feats in rows:
        print(f"{mod}\t{tag}\t{pkg}\t{test}\t{','.join(feats)}")
    print(f"{len(rows)} tests in {len(groups(rows))} groups", file=sys.stderr)


def select(rows, module, tag, prefix):
    g = {k: v for k, v in groups(rows).items() if k[0] == module and k[1] == tag
         and (not prefix or k[2] == prefix or k[2].startswith(prefix.rstrip("/") + "/"))}
    if not g:
        raise Problem(f"no planned test for module {module}, tag {tag}, package prefix {prefix or '(any)'}: nothing to run")
    return g


def note_groups(path, g):
    with open(path + ".groups", "a", encoding="utf-8") as fh:
        for (mod, tag, pkg), tests in sorted(g.items()):
            fh.write(f"{mod}\t{tag}\t{pkg}\t{len(tests)}\n")


def cmd_run(a):
    rows = plan(a.root)
    g = select(rows, a.module, a.tag, a.pkg_prefix)
    os.makedirs(os.path.dirname(os.path.abspath(a.out)), exist_ok=True)
    problems, total = [], 0
    with open(a.out, "w", encoding="utf-8") as out:
        for (mod, tag, pkg), tests in sorted(g.items()):
            lines, rc = run_group(mod, tag, pkg, tests, out, a.timeout, a.root)
            gone = missing(tests, lines)
            if gone:
                problems.append(f"{mod} {pkg} [{tag}]: {len(gone)} of {len(tests)} planned tests have no result "
                                f"(-run matched nothing, a build failure or a timeout): {', '.join(gone[:8])}")
            n, failed, skipped = report_results(lines, mod, pkg)
            total += n
            print(f"{mod} {pkg} [{tag}]: {len(tests)} planned, {n} ended, {failed} failed, {skipped} skipped, go test exit {rc}")
    note_groups(a.out, g)
    for p in problems:
        print(f"::error::{p}")
    if total == 0 and not problems:
        problems.append("no test ended")
    return 1 if problems else 0


def cmd_verify(a):
    rows = plan(a.root)
    g = select(rows, a.module, a.tag, a.pkg)
    with open(a.json, encoding="utf-8") as fh:
        lines = fh.read().splitlines()
    bad = 0
    for (mod, tag, pkg), tests in sorted(g.items()):
        gone = missing(tests, lines)
        if gone:
            bad += 1
            print(f"::error::{mod} {pkg} [{tag}]: planned tests with no result in {a.json}: {', '.join(gone)}")
        n, _, _ = report_results(lines, mod, pkg)
        print(f"{mod} {pkg} [{tag}]: {len(tests)} planned, {n} ended")
    note_groups(a.json, g)
    return 1 if bad else 0


def cmd_coverage(a):
    rows = plan(a.root)
    ran = set()
    for f in a.files:
        with open(f, encoding="utf-8") as fh:
            for line in fh:
                if line.strip():
                    mod, tag, pkg, _ = line.rstrip("\n").split("\t")
                    ran.add((mod, tag, pkg))
    bad = 0
    for key, tests in sorted(groups(rows).items()):
        if key in ran:
            continue
        if key in EXCLUDED:
            print(f"not run, excluded: {key[0]} [{key[1]}] {key[2]} ({len(tests)} tests): {EXCLUDED[key]}")
            continue
        bad += 1
        print(f"::error::{key[0]} [{key[1]}] {key[2]}: {len(tests)} tagged tests that no job ran and that EXCLUDED does not explain")
    for key in sorted(ran - set(groups(rows))):
        bad += 1
        print(f"::error::a job ran {key} but the source has no such group")
    print(f"{len(ran)} groups ran, {len(groups(rows))} planned")
    return 1 if bad else 0


def selftest():
    src = '''//go:build envtest

package x

import "testing"

func TestA(t *testing.T) {
	t.Attr("okf-feature", "one")
	t.Run("sub", func(t *testing.T) {
		t.Attr("okf-feature", "two")
	})
}

func TestB(t *testing.T) {
}

func helper(t *testing.T) {
}
'''
    assert classify("f", src) == "envtest"
    assert classify("f", "package x\n") == "unit"
    assert scan("f", src) == [("TestA", ["one", "two"])]
    for bad, why in (("package x\nfunc helper(t *testing.T) {\n\tt.Attr(\"okf-feature\", \"one\")\n}\n", "outside"),
                     ("package x\nfunc TestA(t *testing.T) {\n\tt.Attr(\"okf-feature\", id)\n}\n", "unreadable")):
        try:
            scan("f", bad)
        except Problem:
            continue
        raise AssertionError(f"scan accepted an attribute that is {why}")
    try:
        classify("f", "//go:build linux && envtest\npackage x\n")
        raise AssertionError("classify accepted a constraint it does not know")
    except Problem:
        pass
    ev = [json.dumps({"Action": "pass", "Package": "p", "Test": "TestA"}), json.dumps({"Action": "pass", "Package": "p", "Test": "TestA/sub"}),
          json.dumps({"Action": "output", "Package": "p", "Output": "testing: warning: no tests to run\n"})]
    assert missing(["TestA", "TestB"], ev) == ["TestB"], "a test with no event must be reported missing"
    assert missing(["TestA"], []) == ["TestA"], "an empty result must report everything missing"
    with tempfile.TemporaryDirectory() as d:
        os.makedirs(os.path.join(d, "go", "m", "pkg"))
        for n, body in (("go/m/go.mod", "module m\n"), ("go/m/pkg/a_test.go", src), ("go/m/pkg/b_test.go", "package x\n")):
            with open(os.path.join(d, n), "w", encoding="utf-8") as fh:
                fh.write(body)
        rows = plan(d)
        assert [(r[1], r[2], r[3]) for r in rows] == [("envtest", "./pkg", "TestA")], rows
        os.remove(os.path.join(d, "go", "m", "pkg", "a_test.go"))
        try:
            plan(d)
            raise AssertionError("plan accepted a tree with no tagged test")
        except Problem:
            pass
    print("okf-tests.py self-test passed")


def main(argv):
    import argparse
    ap = argparse.ArgumentParser(description=__doc__.split("\n")[0])
    sub = ap.add_subparsers(dest="cmd", required=True)
    for name in ("plan", "run", "verify", "coverage", "selftest"):
        p = sub.add_parser(name)
        p.add_argument("--root", default=".")
        if name in ("run", "verify"):
            p.add_argument("--module", required=True)
            p.add_argument("--tag", required=True, choices=("unit",) + TAGS)
        if name == "run":
            p.add_argument("--out", required=True)
            p.add_argument("--pkg-prefix", default="")
            p.add_argument("--timeout", default="30m")
        if name == "verify":
            p.add_argument("--pkg", default="")
            p.add_argument("--json", required=True)
        if name == "coverage":
            p.add_argument("files", nargs="+")
    a = ap.parse_args(argv)
    selftest_first = a.cmd != "selftest"
    if selftest_first:
        selftest()
    try:
        return {"plan": cmd_plan, "run": cmd_run, "verify": cmd_verify, "coverage": cmd_coverage, "selftest": lambda _: 0}[a.cmd](a) or 0
    except Problem as e:
        print(f"::error::{e}")
        return 1


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
