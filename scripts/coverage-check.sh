#!/usr/bin/env bash
# coverage-check.sh — NFR-14 coverage gate.
#
# Usage: scripts/coverage-check.sh <profile>...
#
# Merges one or more Go cover profiles (a block counts as covered if it is
# covered in any profile), prints per-package statement coverage and fails if:
#   - total coverage of ./internal/...          < 80 %
#   - internal/monitor or internal/urlguard     < 95 %
#   - internal/httpapi                          < 85 %
# Gated packages that are absent from the profiles (not written yet) are skipped.
# The computed total is cross-checked against `go tool cover -func`.
set -euo pipefail

readonly TOTAL_MIN=80
readonly -a PKG_GATES=(
	"internal/monitor:95"
	"internal/urlguard:95"
	"internal/httpapi:85"
)

die() {
	echo "coverage-check: $*" >&2
	exit 2
}

[[ $# -ge 1 ]] || die "usage: $0 <profile>..."
for p in "$@"; do
	[[ -f "$p" ]] || die "profile not found: $p"
done

merged="$(mktemp "${TMPDIR:-/tmp}/coverage-merged.XXXXXX")"
trap 'rm -f "$merged"' EXIT

# Merge: key = "file:range numStmts"; counts are summed. If the profiles use
# different modes, the result uses mode "set" with 0/1 counts.
awk '
	FNR == 1 {
		if ($1 != "mode:") { printf "coverage-check: %s: not a cover profile\n", FILENAME > "/dev/stderr"; exit 2 }
		if (mode == "") mode = $2
		else if (mode != $2) mixed = 1
		next
	}
	NF == 0 { next }
	{
		key = $1 " " $2
		if (!(key in count)) { order[++n] = key; count[key] = 0 }
		count[key] += $3
	}
	END {
		if (mixed) mode = "set"
		print "mode: " mode
		for (i = 1; i <= n; i++) {
			c = count[order[i]]
			if (mode == "set" && c > 0) c = 1
			print order[i], c
		}
	}
' "$@" >"$merged"

# Per-package statement coverage. Package = import path of the file's directory.
report="$(awk '
	NR == 1 { next }
	{
		file = $1; sub(/:[^:]*$/, "", file)
		pkg = file; sub(/\/[^\/]*$/, "", pkg)
		stmts = $2 + 0
		total[pkg] += stmts
		if ($3 > 0) covered[pkg] += stmts
	}
	END {
		for (p in total) printf "%s %d %d\n", p, total[p], covered[p] + 0
	}
' "$merged" | sort)"

[[ -n "$report" ]] || die "profiles contain no coverage blocks"

pct() { awk -v c="$1" -v t="$2" 'BEGIN { if (t == 0) printf "100.0"; else printf "%.1f", 100 * c / t }'; }
below() { awk -v v="$1" -v m="$2" 'BEGIN { exit !(v + 0 < m + 0) }'; }

fail=0
int_total=0
int_covered=0

echo "Per-package statement coverage:"
while read -r pkg stmts cov; do
	printf "  %-60s %6s%%  (%d/%d)\n" "$pkg" "$(pct "$cov" "$stmts")" "$cov" "$stmts"
	if [[ "$pkg" == */internal/* ]]; then
		int_total=$((int_total + stmts))
		int_covered=$((int_covered + cov))
	fi
done <<<"$report"
echo

echo "Gates (NFR-14):"
for gate in "${PKG_GATES[@]}"; do
	suffix="${gate%%:*}"
	min="${gate##*:}"
	line="$(grep -E "/${suffix} " <<<"$report" || true)"
	if [[ -z "$line" ]]; then
		printf "  %-20s skipped (package not present)\n" "$suffix"
		continue
	fi
	read -r _ stmts cov <<<"$line"
	value="$(pct "$cov" "$stmts")"
	if below "$value" "$min"; then
		printf "  %-20s %6s%%  FAIL (min %s%%)\n" "$suffix" "$value" "$min"
		fail=1
	else
		printf "  %-20s %6s%%  ok   (min %s%%)\n" "$suffix" "$value" "$min"
	fi
done

[[ $int_total -gt 0 ]] || die "no ./internal/... packages in profiles"
total="$(pct "$int_covered" "$int_total")"
if below "$total" "$TOTAL_MIN"; then
	printf "  %-20s %6s%%  FAIL (min %s%%)\n" "./internal/..." "$total" "$TOTAL_MIN"
	fail=1
else
	printf "  %-20s %6s%%  ok   (min %s%%)\n" "./internal/..." "$total" "$TOTAL_MIN"
fi

if [[ $fail -ne 0 ]]; then
	echo "coverage-check: FAILED" >&2
	exit 1
fi

# Cross-check a passing result against the Go toolchain. go tool cover reports
# every file in the profile, so compare only when all blocks belong to ./internal/....
if ! grep -v '^mode:' "$merged" | grep -qv '/internal/'; then
	if ! func_out="$(go tool cover -func="$merged" 2>&1)"; then
		echo "$func_out" >&2
		die "go tool cover -func failed"
	fi
	go_total="$(awk '/^total:/ { sub(/%$/, "", $NF); print $NF }' <<<"$func_out")"
	# Both totals are rounded to one decimal, so they may differ by one step
	# (0.1). Compare in integer tenths: 95.7 - 95.6 is 0.1000000000000085 in
	# floating point and would otherwise count as a mismatch.
	if awk -v a="$total" -v b="$go_total" 'BEGIN { d = int(a * 10 + 0.5) - int(b * 10 + 0.5); if (d < 0) d = -d; exit !(d > 1) }'; then
		die "total mismatch: script ${total}% vs go tool cover ${go_total}%"
	fi
	echo "  cross-check: go tool cover -func total = ${go_total}%"
fi

echo "coverage-check: OK"
