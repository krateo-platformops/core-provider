#!/usr/bin/env python3
"""Does core-provider's derived RBAC suffice to install a given chart? Run on a disposable cluster (CI).

    exercise-chart.py validate           # the inputs, before any cluster exists
    exercise-chart.py run                # install core-provider, define + compose the chart, report, decide

General-purpose: nothing here names a chart, a Kind, a group or a version. Everything chart-specific comes from
the environment (VERSION, CHART_URL, CHART_VERSION, VALUES), and the composition's Kind, group and version are
read from the CompositionDefinition's status. Inputs are untrusted: they reach this script through the
environment only, are validated by `validate` first, and are only ever passed as argv elements, never to a shell.

The derived rules come from chart-inspector's observations (composition-dynamic-controller
internal/rbacgen: derive.go, rbacgen.go). The question is answered by evidence, not by the absence of an error:
the controller's logs are searched for "forbidden", and that search is first shown to MATCH a request that is
known to be forbidden, because a zero count from a detector that cannot fire is not evidence.

Exit 1 when: the composition is not Ready, the forbidden count is above zero (before or after one forced further
reconcile), or the positive control did not match. The evidence is collected first in every case.
"""
import hashlib, importlib.util, json, os, re, subprocess, sys, time

HERE = os.path.dirname(os.path.abspath(__file__))
# The helpers of the other exercises (kubectl wrappers, wait): reused, not rewritten.
_spec = importlib.util.spec_from_file_location(
    "ex", os.path.join(HERE, "..", "..", "go", "composition-dynamic-controller", "hack", "interrupted-install-e2e", "run.py"))
ex = importlib.util.module_from_spec(_spec)
_spec.loader.exec_module(ex)
sh, kget, wait, log = ex.sh, ex.kget, ex.wait, ex.log

CP_NS = "krateo-system"
NS = "exercise"          # where the CompositionDefinition and the composition live
CD_NAME = "exercise"
COMP_NAME = "exercise"
CD_TIMEOUT = 300
READY_TIMEOUT = 600
# One pattern, used on the logs AND on the positive control: the control proves THIS detector.
FORBIDDEN = re.compile(r"forbidden", re.IGNORECASE)
OUT = os.environ.get("OUT_DIR") or os.path.join(os.environ.get("RUNNER_TEMP", "/tmp"), "exercise-chart")
SUMMARY = os.environ.get("GITHUB_STEP_SUMMARY")

VERSION_RE = re.compile(r"^[0-9]+\.[0-9]+\.[0-9]+(?:[-+][0-9A-Za-z.-]+)?$")
URL_RE = re.compile(r"^(?:oci|https?)://[A-Za-z0-9][A-Za-z0-9._~:/@%+-]*$")
NODE_IMAGE_RE = re.compile(r"^kindest/node:v[0-9]+\.[0-9]+\.[0-9]+(?:@sha256:[0-9a-f]{64})?$")
CHART_VERSION_RE = re.compile(r"^[0-9A-Za-z][0-9A-Za-z._+-]*$")


def validate():
    """Strict patterns on everything an operator typed. Returns the parsed values object."""
    errs = []
    v, url, cv = os.environ.get("VERSION", ""), os.environ.get("CHART_URL", ""), os.environ.get("CHART_VERSION", "")
    if not VERSION_RE.match(v):
        errs.append(f"version {v!r} is not a released version like 2.13.177")
    if not URL_RE.match(url) or ".." in url:
        errs.append(f"chart_url {url!r} must be oci://, https:// or http:// followed by [A-Za-z0-9._~:/@%+-]")
    if not CHART_VERSION_RE.match(cv):
        errs.append(f"chart_version {cv!r} does not match {CHART_VERSION_RE.pattern}")
    if not NODE_IMAGE_RE.match(os.environ.get("NODE_IMAGE", "")):
        errs.append(f"node_image {os.environ.get('NODE_IMAGE')!r} does not match {NODE_IMAGE_RE.pattern}")
    if os.environ.get("VALUES_SCHEMA", "") not in ("", "infer"):
        errs.append("values_schema must be empty or 'infer'")
    values = None
    try:
        values = json.loads(os.environ.get("VALUES") or "{}")
        if not isinstance(values, dict):
            errs.append("values must be a JSON object")
    except ValueError as e:
        errs.append(f"values is not JSON: {e}")
    if errs:
        for e in errs:
            print(f"::error::{e}")
        sys.exit(2)
    return values


def kjson(*args):
    return json.loads(sh("kubectl", *args, "-o", "json"))


class Report:
    """The step summary and the artifact carry the same text."""

    def __init__(self):
        os.makedirs(OUT, exist_ok=True)
        self.parts = []

    def add(self, text):
        self.parts.append(text)
        print(text, flush=True)

    def section(self, title):
        self.add(f"\n## {title}\n")

    def block(self, title, body, lang="", cap=60000):
        body = body if len(body) <= cap else body[:cap] + f"\n... truncated, {len(body) - cap} more characters in the artifact"
        self.add(f"<details><summary>{title}</summary>\n\n```{lang}\n{body.rstrip()}\n```\n\n</details>")

    def save(self, name, text):
        with open(os.path.join(OUT, name), "w") as f:
            f.write(text)

    def finish(self):
        text = "\n".join(self.parts) + "\n"
        self.save("summary.md", text)
        if SUMMARY:
            with open(SUMMARY, "a") as f:
                f.write(text)


def conditions(o):
    return [{k: c.get(k) for k in ("type", "status", "reason", "message", "observedGeneration", "lastTransitionTime")}
            for c in ((o or {}).get("status") or {}).get("conditions") or []]


def ready_of(o):
    return next((c for c in conditions(o) if c["type"] == "Ready"), None)


def install_core_provider(version):
    """The released charts, as the other exercises install them (sized for a CI runner). The CRDs chart goes
    first: core-provider crash-loops with "required CRDs are not served" without it."""
    for c, extra in (("core-provider-crds", []),
                     ("core-provider", ["--set", "chartInspector.replicaCount=1",
                                        "--set", "chartInspector.resources.requests.cpu=100m",
                                        "--set", "resources.requests.cpu=100m",
                                        # No authn on this cluster: its serviceaccount CRD is absent.
                                        "--set", "apiRefRBAC.enabled=false"])):
        log(f"installing {c} {version}")
        sh("helm", "upgrade", "--install", c, f"oci://ghcr.io/krateo-platformops/charts/{c}", "--version", version,
           "-n", CP_NS, "--create-namespace", "--wait", "--timeout", "8m", *extra)


def rules_digest(rules):
    return hashlib.sha256(json.dumps(rules, sort_keys=True).encode()).hexdigest()[:16]


def rbac_state(rel):
    """The derived ClusterRole and every Role of that name, with the fields that tell a rewrite from a no-op."""
    name = f"{rel}-krateo-rbac"
    cr = None
    p = subprocess.run(["kubectl", "get", "clusterrole", name, "-o", "json"], capture_output=True, text=True)
    if p.returncode == 0:
        o = json.loads(p.stdout)
        cr = {"resourceVersion": o["metadata"]["resourceVersion"], "rules": o.get("rules") or [], "yaml": None}
    elif "NotFound" not in p.stderr:
        raise RuntimeError(f"reading ClusterRole {name}: {p.stderr.strip()[:300]}")
    roles = {}
    for r in kjson("get", "roles", "-A")["items"]:
        if r["metadata"]["name"] == name:
            roles[r["metadata"]["namespace"]] = {"resourceVersion": r["metadata"]["resourceVersion"], "rules": r.get("rules") or []}
    return {"name": name, "clusterrole": cr, "roles": roles}


def rbac_yaml(rel):
    name = f"{rel}-krateo-rbac"
    out = [sh("kubectl", "get", "clusterrole", name, "-o", "yaml", check=False) or f"# ClusterRole {name}: not found\n"]
    for r in kjson("get", "roles", "-A")["items"]:
        if r["metadata"]["name"] == name:
            out.append(sh("kubectl", "get", "role", name, "-n", r["metadata"]["namespace"], "-o", "yaml"))
    return "---\n".join(out)


def release_name(comp):
    """As core-provider names it: the composition's krateo.io/release-name label; else the one helm release
    in the composition's namespace that starts with its name. Never guessed."""
    lab = ((comp or {}).get("metadata", {}).get("labels") or {}).get("krateo.io/release-name")
    if lab:
        return lab
    names = sorted({s["metadata"]["labels"]["name"] for s in kget("secrets", selector="owner=helm", ns=NS)
                    if s["metadata"]["labels"]["name"].startswith(COMP_NAME)})
    if len(names) != 1:
        raise RuntimeError(f"cannot tell the release name: no label and helm releases {names}")
    return names[0]


def controller(group, kind):
    """The composition controller's Deployment, found from the CRD the CD generated: <plural>-<version>-controller."""
    plural = next((c["spec"]["names"]["plural"] for c in kjson("get", "crd")["items"]
                   if c["spec"]["group"] == group and c["spec"]["names"]["kind"] == kind), None)
    if not plural:
        raise RuntimeError(f"no CRD for {kind}.{group}")
    pat = re.compile(rf"^{re.escape(plural)}-.+-controller$")
    deps = [d for d in kjson("get", "deployments", "-A")["items"] if pat.match(d["metadata"]["name"])]
    if len(deps) != 1:
        raise RuntimeError(f"want exactly one Deployment {plural}-<version>-controller, found {[d['metadata']['name'] for d in deps]}")
    d = deps[0]
    return {"plural": plural, "name": d["metadata"]["name"], "namespace": d["metadata"]["namespace"],
            "sa": d["spec"]["template"]["spec"].get("serviceAccountName") or "default",
            "selector": d["spec"]["selector"]["matchLabels"]}


def controller_logs(ctl):
    """Every pod of the controller Deployment, current container and previous if it restarted. Returns the text."""
    sel = ",".join(f"{k}={v}" for k, v in ctl["selector"].items())
    text = []
    for p in kget("pods", ns=ctl["namespace"], selector=sel):
        n = p["metadata"]["name"]
        text.append(f"=== pod {n}")
        text.append(sh("kubectl", "logs", "-n", ctl["namespace"], n, "--all-containers", "--tail=-1", check=False))
        if any(cs.get("restartCount") for cs in p["status"].get("containerStatuses") or []):
            text.append(f"=== pod {n} (previous container)")
            text.append(sh("kubectl", "logs", "-n", ctl["namespace"], n, "--all-containers", "--previous", "--tail=-1", check=False))
    return "\n".join(text)


def forbidden_lines(text):
    return [l for l in text.splitlines() if FORBIDDEN.search(l)]


def positive_control(ctl):
    """One request that must be forbidden for the controller's own ServiceAccount; the SAME pattern must match
    its error text. Returns (ok, detail). The candidates are tried in turn so that a cluster where the first
    happens to be allowed is reported as such, not read as a pass."""
    who = f"system:serviceaccount:{ctl['namespace']}:{ctl['sa']}"
    tried = []
    for argv in (["get", "secrets", "-n", "kube-system"],
                 ["get", "nodes"],
                 ["delete", "clusterrole", "cluster-admin", "--dry-run=server"]):
        p = subprocess.run(["kubectl", f"--as={who}", *argv], capture_output=True, text=True)
        err = (p.stderr or "").strip()
        tried.append((argv, p.returncode, err))
        if p.returncode != 0 and FORBIDDEN.search(err):
            return True, f"as {who}: kubectl {' '.join(argv)} -> exit {p.returncode}: {err}"
    detail = "; ".join(f"kubectl {' '.join(a)} -> exit {rc}: {e[:200] or '(no error)'}" for a, rc, e in tried)
    return False, f"as {who}: no request produced an error the pattern {FORBIDDEN.pattern!r} matches: {detail}"


def release_objects(rel):
    """Every object of the release as kind/namespace/name, from the live cluster (metadata only: the objects are
    read in memory, three fields kept, nothing else printed or stored, so no Secret data and not the release Secret)."""
    rows, notes = [], []
    for what in ("manifest", "hooks"):
        p = subprocess.run(["helm", "get", what, rel, "-n", NS], capture_output=True, text=True)
        if p.returncode:
            notes.append(f"helm get {what}: {p.stderr.strip()[:300]}")
            continue
        if not p.stdout.strip():
            continue
        g = subprocess.run(["kubectl", "get", "-f", "-", "-o", "json"], input=p.stdout, capture_output=True, text=True)
        if g.stdout.strip():
            o = json.loads(g.stdout)
            for it in (o["items"] if o.get("kind") == "List" else [o]):
                rows.append((what, it["kind"], it["metadata"].get("namespace") or "", it["metadata"]["name"]))
        if g.returncode:
            notes.append(f"{what}: some objects could not be read live: {g.stderr.strip()[:600]}")
    return sorted(set(rows)), notes


def table(rows, head):
    out = ["| " + " | ".join(head) + " |", "|" + "---|" * len(head)]
    out += ["| " + " | ".join(c or "(cluster)" for c in r) + " |" for r in rows]
    return "\n".join(out)


def diagnostics(rep, ctl):
    """Everything that explains a red run, to the artifact only (kept out of the summary)."""
    for n, a in (("events.txt", ["get", "events", "-A", "--sort-by=.lastTimestamp"]),
                 ("pods.txt", ["get", "pods", "-A", "-o", "wide"]),
                 ("core-provider.log", ["logs", "-n", CP_NS, "deployment/core-provider", "--tail=2000"]),
                 ("chart-inspector.log", ["logs", "-n", CP_NS, "deployment/chart-inspector", "--tail=2000"])):
        rep.save(n, sh("kubectl", *a, check=False))
    if ctl:
        rep.save("controller-describe.txt", sh("kubectl", "describe", "deployment", ctl["name"], "-n", ctl["namespace"], check=False))


def cd_now():
    try:
        return kget("compositiondefinitions.core.krateo.io", CD_NAME)
    except Exception:
        return None


def main_run():
    values = validate()
    version, url, cv = os.environ["VERSION"], os.environ["CHART_URL"], os.environ["CHART_VERSION"]
    rep = Report()
    problems = []
    ctl = comp = cd = rel = gvk = None
    rep.add(f"# exercise-chart\n\ncore-provider `{version}`, chart `{url}` version `{cv}`, spec `{json.dumps(values, sort_keys=True)}`")
    rep.add("\n| installed | value |\n|---|---|\n"
            f"| core-provider-crds | `{version}` |\n| core-provider | `{version}` (`apiRefRBAC.enabled=false`, `chartInspector.replicaCount=1`, cpu requests 100m) |\n"
            f"| composed chart | `{url}` `{cv}` |\n| composition spec | `{json.dumps(values, sort_keys=True)}` |\n"
            f"| CD values-schema annotation | `{os.environ.get('VALUES_SCHEMA') or '(none)'}` |")
    try:
        install_core_provider(version)
        sh("kubectl", "create", "namespace", NS, check=False)
        sh("kubectl", "apply", "-f", "-", inp=json.dumps({
            "apiVersion": "core.krateo.io/v1alpha1", "kind": "CompositionDefinition",
            "metadata": {"name": CD_NAME, "namespace": NS,
                         # A chart without values.schema.json is refused unless the definition opts in to inference.
                         "annotations": ({"krateo.io/values-schema": "infer"} if os.environ.get("VALUES_SCHEMA") == "infer" else {})},
            "spec": {"chart": {"url": url, "version": cv}}}))

        def cd_ready():
            o = kget("compositiondefinitions.core.krateo.io", CD_NAME)
            r = ready_of(o)
            if r and r["status"] == "True":
                return o
        cd = wait("the CompositionDefinition to be Ready", cd_ready, CD_TIMEOUT, 3)
        st = cd["status"]
        group, version_k = st["apiVersion"].split("/")
        kind = st["kind"]
        gvk = (group, version_k, kind)
        log(f"CompositionDefinition Ready: {st['apiVersion']} {kind}")
        ctl = controller(group, kind)
        log(f"controller: {ctl['namespace']}/{ctl['name']} as {ctl['sa']}")
        res = f"{ctl['plural']}.{group}"
        sh("kubectl", "apply", "-f", "-", inp=json.dumps({
            "apiVersion": st["apiVersion"], "kind": kind,
            "metadata": {"name": COMP_NAME, "namespace": NS,
                         "labels": {"krateo.io/release-name": COMP_NAME, "krateo.io/composition-version": version_k}},
            "spec": values}))

        def comp_ready():
            o = kget(res, COMP_NAME)
            r = ready_of(o)
            return o if r and r["status"] == "True" else None
        try:
            comp = wait("the composition to be Ready=True", comp_ready, READY_TIMEOUT, 3)
        except TimeoutError as e:
            problems.append(str(e))
    except Exception as e:  # collect the evidence of whatever exists, then fail
        problems.append(f"{type(e).__name__}: {e}")

    # ---- the evidence, whatever happened above
    live = None
    try:
        if gvk and ctl:
            live = kget(f"{ctl['plural']}.{gvk[0]}", COMP_NAME)
    except Exception as e:
        problems.append(f"reading the composition: {e}")
    r = ready_of(live)
    if not (r and r["status"] == "True"):
        problems.append(f"the composition is not Ready=True (Ready: {r})")

    rep.section("(e) Conditions")
    rep.block("CompositionDefinition", json.dumps(conditions(cd_now()), indent=2), "json")
    rep.block("Composition", json.dumps(conditions(live), indent=2), "json")

    before = after = None
    if live:
        try:
            rel = release_name(live)
            before = rbac_state(rel)
            rep.section(f"(a) Derived RBAC, release `{rel}`")
            rep.add(f"ClusterRole `{rel}-krateo-rbac`: " + ("present" if before["clusterrole"] else "ABSENT")
                    + f"; Roles of that name in: {sorted(before['roles']) or 'no namespace'}")
            y = rbac_yaml(rel)
            rep.save("derived-rbac.yaml", y)
            rep.block(f"{rel}-krateo-rbac ClusterRole and Roles", y, "yaml")
        except Exception as e:
            problems.append(f"(a) {e}")
            rep.add(f"(a) FAILED: {e}")

    logs_before = ""
    count_before = None
    rep.section("(b) `forbidden` in the composition controller's logs")
    if ctl:
        try:
            logs_before = controller_logs(ctl)
            rep.save("controller.log", logs_before)
            lines = forbidden_lines(logs_before)
            count_before = len(lines)
            rep.add(f"Deployment `{ctl['namespace']}/{ctl['name']}`: {len(logs_before.splitlines())} log lines, "
                    f"**{count_before}** matching `{FORBIDDEN.pattern}` (case-insensitive).")
            if lines:
                rep.block("matching lines", "\n".join(lines[:200]))
                rep.save("forbidden-lines.txt", "\n".join(lines))
                problems.append(f"{count_before} forbidden line(s) in the controller's logs")
        except Exception as e:
            problems.append(f"(b) {e}")
            rep.add(f"(b) FAILED: {e}")
    else:
        rep.add("no controller found, nothing to read")

    rep.section("(c) Positive control for that pattern")
    if ctl:
        try:
            ok, detail = positive_control(ctl)
        except Exception as e:
            ok, detail = False, f"the control itself failed: {e}"
        rep.add(("MATCHED" if ok else "**DID NOT MATCH**") + f": {detail}")
        if not ok:
            problems.append("positive control: the detector did not match a known-forbidden request")
    else:
        rep.add("**DID NOT RUN** (no controller)")
        problems.append("positive control did not run")

    rep.section("(d) Objects of the release")
    if rel:
        try:
            rows, notes = release_objects(rel)
            rep.save("release-objects.txt", "\n".join("\t".join(r) for r in rows))
            rep.add(table(rows, ["from", "kind", "namespace", "name"]) if rows else "no objects read")
            for n in notes:
                rep.add(f"- {n}")
        except Exception as e:
            rep.add(f"(d) FAILED: {e}")
            problems.append(f"(d) {e}")
    else:
        rep.add("no release")

    # ---- (f) one forced further reconcile
    rep.section("(f) After one forced further reconcile")
    if live and ctl and before is not None:
        try:
            res = f"{ctl['plural']}.{gvk[0]}"
            n0 = len(logs_before.splitlines())
            stamp = str(int(time.time()))
            sh("kubectl", "label", res, COMP_NAME, "-n", NS, f"exercise-chart/forced-reconcile={stamp}", "--overwrite")
            rv1 = kget(res, COMP_NAME)["metadata"]["resourceVersion"]  # after our own write

            def pass_seen():
                # A pass shows as the controller writing the composition again (status), or as new log lines.
                return (kget(res, COMP_NAME)["metadata"]["resourceVersion"] != rv1
                        or len(controller_logs(ctl).splitlines()) > n0) or None
            try:
                wait("a further pass of the controller", pass_seen, 180, 5)
                observed = True
            except TimeoutError as e:
                observed = False
                rep.add(f"WARNING: {e}; the comparison below covers a quiet interval, not an observed pass")
            time.sleep(30)
            logs_after = controller_logs(ctl)
            rep.save("controller-after.log", logs_after)
            lines = forbidden_lines(logs_after)
            after = rbac_state(rel)
            changed = []
            if before["clusterrole"] != after["clusterrole"]:
                changed.append("ClusterRole: resourceVersion/rules " + (
                    "rules changed" if (before["clusterrole"] or {}).get("rules") != (after["clusterrole"] or {}).get("rules")
                    else "resourceVersion changed, rules identical"))
            for ns in sorted(set(before["roles"]) | set(after["roles"])):
                if before["roles"].get(ns) != after["roles"].get(ns):
                    b, a = before["roles"].get(ns), after["roles"].get(ns)
                    changed.append(f"Role in {ns}: " + ("appeared/disappeared" if not (a and b) else
                                   "rules changed" if a["rules"] != b["rules"] else "resourceVersion changed, rules identical"))
            rep.add(f"- a further pass observed: **{observed}** (composition rewritten or new controller log lines, within 180s)\n"
                    f"- forbidden lines now: **{len(lines)}** (before: {count_before})")
            if before["clusterrole"]:
                rep.add(f"- ClusterRole `{before['name']}`: resourceVersion {before['clusterrole']['resourceVersion']} -> "
                        f"{(after['clusterrole'] or {}).get('resourceVersion')}, rules digest {rules_digest(before['clusterrole']['rules'])} -> "
                        f"{rules_digest((after['clusterrole'] or {}).get('rules'))}")
            rep.add("- derived RBAC unchanged by the reconcile" if not changed else "- **derived RBAC CHANGED**: " + "; ".join(changed))
            if lines:
                rep.block("matching lines after", "\n".join(lines[:200]))
                problems.append(f"{len(lines)} forbidden line(s) after a forced reconcile")
        except Exception as e:
            rep.add(f"(f) FAILED: {e}")
            problems.append(f"(f) {e}")
    else:
        rep.add("not run: no Ready composition to reconcile")

    try:
        diagnostics(rep, ctl)
    except Exception as e:
        rep.add(f"diagnostics failed: {e}")

    rep.section("Verdict")
    if problems:
        rep.add("**FAIL**\n" + "\n".join(f"- {p}" for p in problems))
    else:
        rep.add("**PASS**: the composition is Ready, no `forbidden` in the controller's logs (before or after a forced "
                "reconcile), and the detector matched its positive control.")
    rep.finish()
    sys.exit(1 if problems else 0)


if __name__ == "__main__":
    if sys.argv[1:] == ["validate"]:
        validate()
        print("inputs valid")
    elif sys.argv[1:] == ["run"]:
        main_run()
    else:
        sys.exit(__doc__)
