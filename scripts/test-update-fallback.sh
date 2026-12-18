#!/usr/bin/env bash
# Regression checks for update-fallback.sh, run offline against sample feeds.
#
# Each case runs the generator in a throwaway copy of the package, so the committed
# snapshot is never touched. A rejected feed must exit non-zero and leave the
# snapshot byte-for-byte unchanged.
set -euo pipefail

repo="$(cd "$(dirname "$0")/.." && pwd)"
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT

failures=0

# run_case NAME EXPECTED_EXIT FEED_JSON [EXPECTED_ERROR]
# A rejected feed must also fail for the expected reason, so a case cannot pass
# because of an unrelated error.
run_case() {
  local name="$1" want="$2" feed="$3" reason="${4:-}"
  local dir="$work/$name"
  mkdir -p "$dir/scripts"
  cp "$repo"/*.go "$repo/go.mod" "$dir/"
  cp "$repo/scripts/update-fallback.sh" "$dir/scripts/"
  printf '%s' "$feed" >"$work/$name.json"
  cp "$dir/fallback_cidrs.go" "$work/$name.before"

  local got=0
  CLOUDFRONT_FEED_URL="file://$work/$name.json" "$dir/scripts/update-fallback.sh" >"$dir/out.log" 2>&1 || got=$?

  if [ "$want" -eq 0 ]; then
    [ "$got" -eq 0 ] || { echo "FAIL $name: exit $got, want 0"; cat "$dir/out.log"; failures=$((failures + 1)); return; }
  else
    [ "$got" -ne 0 ] || { echo "FAIL $name: exit 0, want failure"; failures=$((failures + 1)); return; }
    cmp -s "$work/$name.before" "$dir/fallback_cidrs.go" || { echo "FAIL $name: snapshot changed"; failures=$((failures + 1)); return; }
    grep -qF "$reason" "$dir/out.log" || { echo "FAIL $name: want error containing [$reason], got:"; cat "$dir/out.log"; failures=$((failures + 1)); return; }
  fi
  echo "ok   $name"
}

ok_lists='"CLOUDFRONT_REGIONAL_EDGE_IP_LIST":["13.113.196.64/26"]'
bad_entry="not a single address/prefix"
bad_range="candidate ranges failed the plugin's own validation"

run_case missing-global 1 "{$ok_lists}" "$bad_entry"
run_case empty-global 1 "{\"CLOUDFRONT_GLOBAL_IP_LIST\":[],$ok_lists}" "$bad_entry"
run_case non-string-entry 1 "{\"CLOUDFRONT_GLOBAL_IP_LIST\":[42],$ok_lists}" "$bad_entry"
run_case invalid-cidr 1 "{\"CLOUDFRONT_GLOBAL_IP_LIST\":[\"not-a-cidr\"],$ok_lists}" "$bad_entry"
run_case out-of-range 1 "{\"CLOUDFRONT_GLOBAL_IP_LIST\":[\"999.1.1.0/24\"],$ok_lists}" "$bad_range"
run_case embedded-newline 1 "{\"CLOUDFRONT_GLOBAL_IP_LIST\":[\"13.32.0.0/15\\n10.0.0.0/8\"],$ok_lists}" "$bad_entry"
run_case trailing-newline 1 "{\"CLOUDFRONT_GLOBAL_IP_LIST\":[\"13.32.0.0/15\\n\"],$ok_lists}" "$bad_entry"
run_case go-injection 1 "{\"CLOUDFRONT_GLOBAL_IP_LIST\":[\"13.32.0.0/15\\\", \\\"10.0.0.0/8\"],$ok_lists}" "$bad_entry"
run_case backslash 1 "{\"CLOUDFRONT_GLOBAL_IP_LIST\":[\"13.32.0.0/15\\\\\"],$ok_lists}" "$bad_entry"

# A valid feed: only the two plugin lists are used, so the unrelated array's
# range must not appear, and IPv6 entries are accepted.
run_case valid 0 "{\"CLOUDFRONT_GLOBAL_IP_LIST\":[\"13.32.0.0/15\",\"2600:9000::/28\"],$ok_lists,\"OTHER\":[\"10.0.0.0/8\"]}"
if [ -f "$work/valid/fallback_cidrs.go" ]; then
  got="$(grep -E '^\s+"' "$work/valid/fallback_cidrs.go" | tr -d '\t' | tr '\n' ' ')"
  want='"13.113.196.64/26", "13.32.0.0/15", "2600:9000::/28", '
  [ "$got" = "$want" ] || { echo "FAIL valid: ranges [$got], want [$want]"; failures=$((failures + 1)); }
fi

if [ "$failures" -ne 0 ]; then
  echo "test-update-fallback: $failures failure(s)" >&2
  exit 1
fi
echo "test-update-fallback: all cases passed"
