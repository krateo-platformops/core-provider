#!/usr/bin/env bash
# envtest-assets.sh <version>: prints the directory with the envtest programs of that Kubernetes version, for
# KUBEBUILDER_ASSETS. It tries the download a few times, and fails with its own message when none succeeds.
#
# Assign first and export in a second line. `export X="$(...)"` hides the failure, and the job then ends in an error
# about something else, because tests without the programs fail or are skipped (#1095).
set -euo pipefail
version=${1:?usage: envtest-assets.sh <version>}
for pause in 10 30 60 0; do
  if path=$(setup-envtest use "$version" -p path) && [ -x "$path/kube-apiserver" ]; then
    printf '%s\n' "$path"
    exit 0
  fi
  echo "the envtest programs $version could not be fetched; next try in ${pause}s (0: none)" >&2
  sleep "$pause"
done
echo "::error::the envtest programs $version could not be downloaded, so no test ran" >&2
exit 1
