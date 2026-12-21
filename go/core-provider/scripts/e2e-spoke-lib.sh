# shellcheck shell=bash
# Shared helpers for the remote-targeting e2e scripts. Sourced, not executed.
#
# The "spoke" (remote target) is ANY cluster:
#   * SPOKE_KUBECONFIG=<file> [SPOKE_CONTEXT=<name>] uses that cluster as is. The script
#     never creates, modifies or deletes anything about it beyond what the e2e test itself
#     creates and cleans up.
#   * without SPOKE_KUBECONFIG, a second local kind cluster is created and deleted on exit
#     (only if this script created it).
#
# Nothing here reads or writes ~/.kube/config or switches a current context: every kubectl
# and kind call is given an explicit --kubeconfig (and --context where relevant).

e2e_die() { echo "error: $*" >&2; exit 1; }

# e2e_kind_cluster_exists NAME -> 0 when a kind cluster of that name exists.
e2e_kind_cluster_exists() {
  kind get clusters 2>/dev/null | grep -qx "$1"
}

# e2e_kind_refuse_existing NAME
# Stops if a kind cluster of that name exists: it was not created by this run, so the
# script must neither reuse nor delete it. Call this BEFORE marking a cluster as "ours".
e2e_kind_refuse_existing() {
  if e2e_kind_cluster_exists "$1"; then
    e2e_die "a kind cluster named '$1' already exists and was not created by this run; delete it or choose another name"
  fi
}

# e2e_kind_create NAME KUBECONFIG_FILE
# Creates a kind cluster whose kubeconfig is written ONLY to KUBECONFIG_FILE.
# KIND_NODE_IMAGE lets a host whose Docker rejects kind's default node image pin a working
# one (e.g. Docker Desktop / Apple Silicon: KIND_NODE_IMAGE=kindest/node:v1.32.2).
e2e_kind_create() {
  local name="$1" kubeconfig="$2"
  local image_flag=()
  if [ -n "${KIND_NODE_IMAGE:-}" ]; then image_flag=(--image "$KIND_NODE_IMAGE"); fi
  kind create cluster --name "$name" --kubeconfig "$kubeconfig" ${image_flag[@]+"${image_flag[@]}"}
}

# e2e_kind_delete NAME KUBECONFIG_FILE
# --kubeconfig keeps kind from pruning entries out of the caller's ~/.kube/config.
e2e_kind_delete() {
  kind delete cluster --name "$1" --kubeconfig "$2" >/dev/null 2>&1 || true
}

# e2e_require_inline_credential KUBECONFIG_FILE [CONTEXT]
# The controller reads a target kubeconfig out of a Secret and refuses credentials that
# have to be resolved on the controller's own filesystem or by running a program (#974):
# `exec`, `auth-provider`, and file-path credentials. The selected user must carry a
# `token` or `client-certificate-data` + `client-key-data` inline. Stops with a message
# otherwise. Works offline (kubectl config view does not contact the cluster).
e2e_require_inline_credential() {
  local file="$1" ctx="${2:-}"
  [ -f "$file" ] || e2e_die "SPOKE_KUBECONFIG=$file: no such file"
  local args=(--kubeconfig "$file" config view --raw --minify)
  if [ -n "$ctx" ]; then args+=(--context "$ctx"); fi
  local view
  view="$(kubectl "${args[@]}" -o json 2>&1)" ||
    e2e_die "SPOKE_KUBECONFIG=$file${ctx:+ (context $ctx)}: cannot read it: $view"
  local out
  out="$(printf '%s' "$view" | python3 -I -c '
import json, sys
cfg = json.load(sys.stdin)
users = cfg.get("users") or []
clusters = cfg.get("clusters") or []
if not users or not clusters:
    print("the selected context has no user or no cluster"); sys.exit(0)
u = users[0].get("user") or {}
c = clusters[0].get("cluster") or {}
bad = []
for k, why in (("exec", "runs a credential plugin"),
               ("auth-provider", "uses an auth-provider plugin"),
               ("tokenFile", "reads the token from a file path"),
               ("client-certificate", "reads the client certificate from a file path"),
               ("client-key", "reads the client key from a file path")):
    if u.get(k):
        bad.append("user.%s (%s)" % (k, why))
if c.get("certificate-authority"):
    bad.append("cluster.certificate-authority (reads the CA from a file path; use certificate-authority-data)")
if u.get("username") or u.get("password"):
    bad.append("user.username/password (basic auth is not a supported credential)")
if bad:
    print("unsupported: " + "; ".join(bad)); sys.exit(0)
has_token = bool(u.get("token"))
has_cert = bool(u.get("client-certificate-data")) and bool(u.get("client-key-data"))
if not (has_token or has_cert):
    print("no inline credential: need user.token, or client-certificate-data and client-key-data")
' 2>&1)" || e2e_die "could not inspect $file (python3 is required)"
  if [ -n "$out" ]; then
    e2e_die "SPOKE_KUBECONFIG=$file${ctx:+ (context $ctx)}: $out.
The controller refuses exec, auth-provider and file-path credentials, so the kubeconfig must be self-contained
(an inline token or client-certificate-data/client-key-data, and certificate-authority-data)."
  fi
}

# e2e_extract_context KUBECONFIG_FILE CONTEXT OUT_FILE
# Writes a self-contained, single-context copy of the kubeconfig (current-context set),
# so the e2e test and the Secret carry exactly one cluster+user.
e2e_extract_context() {
  local args=(--kubeconfig "$1" config view --raw --minify)
  if [ -n "$2" ]; then args+=(--context "$2"); fi
  kubectl "${args[@]}" > "$3"
}
