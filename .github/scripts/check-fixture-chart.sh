#!/usr/bin/env bash
# Asserts the core-provider#568 schemaless fixture chart is what its README says: no values.schema.json
# anywhere, no dependencies, no kubeVersion, and `helm template` renders ONLY a ConfigMap.
#   .github/scripts/check-fixture-chart.sh <chart-dir>
set -euo pipefail
dir="${1:?usage: check-fixture-chart.sh <chart-dir>}"
[ -f "$dir/Chart.yaml" ] || { echo "FAIL: $dir/Chart.yaml not found (nothing was checked)"; exit 1; }

schemas="$(find "$dir" -name 'values.schema.json' | wc -l | tr -d ' ')"
echo "values.schema.json files under $dir: $schemas"
[ "$schemas" = 0 ] || { echo "FAIL: the fixture must ship no values.schema.json"; exit 1; }

if grep -Eq '^(dependencies|kubeVersion):' "$dir/Chart.yaml"; then
  echo "FAIL: Chart.yaml declares dependencies or kubeVersion"; exit 1
fi
if [ -e "$dir/charts" ] || [ -e "$dir/Chart.lock" ]; then
  echo "FAIL: the fixture has a charts/ dir or Chart.lock"; exit 1
fi

kinds="$(helm template fixture "$dir" --namespace fixture-ns | sed -n 's/^kind: *//p' | sort | uniq -c)"
echo "rendered kinds:"
echo "$kinds"
if [ "$(echo "$kinds" | wc -l | tr -d ' ')" != 1 ] || ! echo "$kinds" | grep -Eq '^ *1 ConfigMap$'; then
  echo "FAIL: helm template must render exactly one ConfigMap and nothing else"; exit 1
fi
echo "OK"
