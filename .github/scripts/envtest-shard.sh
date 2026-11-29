#!/usr/bin/env bash
# Sharding for the core-provider envtest job (release-pullrequest.yaml, envtest-core-provider-*).
# Run from go/core-provider with KUBEBUILDER_ASSETS set where a subcommand runs tests.
#
#   envtest-shard.sh plan                        -> stdout: sorted "<package>\t<test>" for every envtest test
#   envtest-shard.sh slice <N> <I> <plan>        -> stdout: the plan lines whose 0-based index mod N == I
#   envtest-shard.sh run   <N> <I> <plan> <out>  -> runs slice I, writes "<package>\t<test>\t<PASS|FAIL>" to <out>
#   envtest-shard.sh gate  <plan> <ran>...       -> exits 1 unless the ran files cover the plan exactly once, all PASS
#
# The assignment is a pure function of the sorted plan, so every shard (and the gate) agrees on it with no
# coordination. All sorting is LC_ALL=C: a locale-dependent order would let two shards disagree.
set -euo pipefail
export LC_ALL=C

plan() {
  local pkg out name
  # `go test -list` prints the matching test names, then "ok <pkg> <time>"; a package with no matching
  # test prints only the ok line. A compile failure exits nonzero (set -e): that must fail the plan.
  while read -r pkg; do
    out=$(go test -tags envtest -list 'Envtest' "$pkg")
    while read -r name; do
      case "$name" in
        Test*) printf '%s\t%s\n' "$pkg" "$name" ;;
      esac
    done <<<"$out"
  done < <(go list -tags envtest ./...) | sort -u
}

slice() { # N I plan
  awk -v n="$1" -v i="$2" '(NR-1) % n == i' "$3"
}

run() { # N I plan out
  local n=$1 i=$2 planf=$3 outf=$4 failed=0 pkg re log mine
  : >"$outf"
  mine=$(slice "$n" "$i" "$planf")
  if [ -z "$mine" ]; then
    echo "::error::shard $i/$n was assigned 0 tests"
    return 1
  fi
  echo "shard $i/$n: $(echo "$mine" | wc -l | tr -d ' ') tests"
  log=$(mktemp)
  for pkg in $(echo "$mine" | cut -f1 | sort -u); do
    re=$(echo "$mine" | awk -F'\t' -v p="$pkg" '$1==p {print $2}' | paste -sd'|' -)
    echo "::group::$pkg"
    go test -tags envtest -count=1 -timeout 30m -v -run "^($re)\$" "$pkg" 2>&1 | tee "$log" || failed=1
    echo "::endgroup::"
    if grep -q -- "--- SKIP" "$log"; then
      echo "::error::an envtest test SKIPPED - this job exists to run them"
      grep -- "--- SKIP" "$log" || true
      failed=1
    fi
    # Top-level results only: subtests are indented, top-level lines start at column 0.
    grep -E -- '^--- (PASS|FAIL): ' "$log" | awk -v p="$pkg" '{sub(/:$/,"",$2); printf "%s\t%s\t%s\n", p, $3, $2}' >>"$outf" || true
  done
  return $failed
}

gate() { # plan ran...
  local planf=$1 rc=0 f
  shift
  [ -s "$planf" ] || { echo "::error::the plan is empty - the listing matched nothing"; return 1; }
  for f in "$@"; do
    [ -s "$f" ] || { echo "::error::$f ran 0 tests"; rc=1; }
  done
  local d; d=$(mktemp -d)
  cut -f1,2 "$planf" | sort >"$d/listed"
  cat "$@" | cut -f1,2 | sort >"$d/ran"
  sort -u "$d/ran" >"$d/ran.u"
  echo "listed: $(wc -l <"$d/listed" | tr -d ' ')  ran: $(wc -l <"$d/ran" | tr -d ' ')  distinct ran: $(wc -l <"$d/ran.u" | tr -d ' ')"
  if [ -n "$(uniq -d "$d/ran")" ]; then
    echo "::error::tests that ran in more than one shard:"; uniq -d "$d/ran"; rc=1
  fi
  if [ -n "$(comm -23 "$d/listed" "$d/ran.u")" ]; then
    echo "::error::listed but never ran:"; comm -23 "$d/listed" "$d/ran.u"; rc=1
  fi
  if [ -n "$(comm -13 "$d/listed" "$d/ran.u")" ]; then
    echo "::error::ran but not listed:"; comm -13 "$d/listed" "$d/ran.u"; rc=1
  fi
  if [ -n "$(cat "$@" | awk -F'\t' '$3!="PASS"')" ]; then
    echo "::error::tests that did not pass:"; cat "$@" | awk -F'\t' '$3!="PASS"'; rc=1
  fi
  if [ "$rc" -eq 0 ]; then echo "coverage gate: every listed test ran exactly once and passed"; fi
  return $rc
}

cmd=${1:?usage: plan|slice|run|gate}
shift
"$cmd" "$@"
