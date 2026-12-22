#!/usr/bin/env bash
#
# End-to-end validation of the remote composition mirror (PR: remote-composition-mirror).
#
# Uses a local kind cluster as the management/hub cluster and ANY other cluster as the
# remote spoke, then runs the build-tagged reflector e2e test in
# internal/controllers/compositionmirror.
#
# The spoke is whatever SPOKE_KUBECONFIG points at (any distribution, any provider).
# Without it, a second local kind cluster is created and deleted on exit. A cluster that
# was supplied is never created, modified or deleted by this script.
#
# Neither cluster is the caller's active kubeconfig context: the hub is an isolated kind
# kubeconfig FILE and the spoke is reached only through a kubeconfig FILE in a throwaway
# directory. ~/.kube/config is never read or written and no current context is switched.
#
# What it proves against real clusters:
#   * a hub Composition is mirrored onto the spoke (spec carried, stamped managed);
#   * spoke Composition status is read back onto the hub Composition;
#   * garbage collection removes only reflector-managed spoke mirrors with no hub
#     counterpart, and never an unmanaged spoke instance.
#
# Requirements: kubectl, kind, go, python3 (+ docker for kind).
#
# Usage: scripts/e2e-remote-composition-mirror.sh
#   SPOKE_KUBECONFIG  kubeconfig of the spoke cluster. It must carry its credential inline
#                     (a `token`, or `client-certificate-data` + `client-key-data`, and
#                     `certificate-authority-data`): the controller refuses `exec`,
#                     `auth-provider` and file-path credentials. Optional.
#   SPOKE_CONTEXT     context to use inside SPOKE_KUBECONFIG (default: its current-context).
#   KIND_NODE_IMAGE   optional kind node image for the clusters this script creates.
#
# TARGET_KUBECONFIG is reachable from THIS host, because the e2e test runs here (not in a
# hub pod) and builds its spoke clients from that file. A controller running INSIDE the
# hub would instead need an address reachable from its pods; for a kind spoke that is
# `kind get kubeconfig --internal --name <spoke>`, since the host's 127.0.0.1 address is
# not reachable from there.
set -euo pipefail

cd "$(dirname "$0")/.."
# shellcheck source=scripts/e2e-spoke-lib.sh
source scripts/e2e-spoke-lib.sh

HUB_KIND_NAME="cpmirror-e2e-mgmt"
SPOKE_KIND_NAME="cpmirror-e2e-spoke"
SPOKE_KUBECONFIG="${SPOKE_KUBECONFIG:-}"
SPOKE_CONTEXT="${SPOKE_CONTEXT:-}"

# Validate the supplied spoke before anything is created.
if [ -n "$SPOKE_KUBECONFIG" ]; then
  e2e_require_inline_credential "$SPOKE_KUBECONFIG" "$SPOKE_CONTEXT"
fi

WORK="$(mktemp -d)"
MGMT_KUBECONFIG="$WORK/mgmt.kubeconfig"
TARGET_KUBECONFIG="$WORK/target.kubeconfig"
SPOKE_ADMIN_KUBECONFIG="$WORK/spoke-admin.kubeconfig"
HUB_CREATED=0
SPOKE_CREATED=0

cleanup() {
  echo "==> Cleanup"
  # Only clusters this run created are deleted.
  if [ "$HUB_CREATED" = 1 ]; then e2e_kind_delete "$HUB_KIND_NAME" "$MGMT_KUBECONFIG"; fi
  if [ "$SPOKE_CREATED" = 1 ]; then e2e_kind_delete "$SPOKE_KIND_NAME" "$SPOKE_ADMIN_KUBECONFIG"; fi
  rm -rf "$WORK"
}
trap cleanup EXIT

echo "==> Creating kind management cluster $HUB_KIND_NAME"
e2e_kind_refuse_existing "$HUB_KIND_NAME"
HUB_CREATED=1   # from here on this run owns the cluster
e2e_kind_create "$HUB_KIND_NAME" "$MGMT_KUBECONFIG"

if [ -n "$SPOKE_KUBECONFIG" ]; then
  echo "==> Spoke: supplied kubeconfig $SPOKE_KUBECONFIG${SPOKE_CONTEXT:+ (context $SPOKE_CONTEXT)}"
  e2e_extract_context "$SPOKE_KUBECONFIG" "$SPOKE_CONTEXT" "$TARGET_KUBECONFIG"
else
  echo "==> Spoke: creating a second kind cluster $SPOKE_KIND_NAME"
  e2e_kind_refuse_existing "$SPOKE_KIND_NAME"
  SPOKE_CREATED=1   # from here on this run owns the cluster
  e2e_kind_create "$SPOKE_KIND_NAME" "$SPOKE_ADMIN_KUBECONFIG"
  # Host-reachable kubeconfig (client-certificate-data inline) for the test running here.
  e2e_extract_context "$SPOKE_ADMIN_KUBECONFIG" "" "$TARGET_KUBECONFIG"
fi

echo "==> Running reflector e2e test"
# E2E_JSON_OUT (optional): also write `go test -json` to that file, for the feature report
# (.github/workflows/feature-report.yaml). Unset, the output is the plain -v output it always was.
GO_TEST_OUT=(-v)
if [ -n "${E2E_JSON_OUT:-}" ]; then GO_TEST_OUT=(-json); fi
set +e
MGMT_KUBECONFIG="$MGMT_KUBECONFIG" TARGET_KUBECONFIG="$TARGET_KUBECONFIG" \
  go test -tags e2e -run TestE2E_RemoteCompositionMirror "${GO_TEST_OUT[@]}" ./internal/controllers/compositionmirror/ \
  | if [ -n "${E2E_JSON_OUT:-}" ]; then tee "$E2E_JSON_OUT"; else cat; fi
status=("${PIPESTATUS[@]}")
set -e
if [ "${status[0]}" -ne 0 ]; then exit "${status[0]}"; fi

echo "==> e2e validation passed"
