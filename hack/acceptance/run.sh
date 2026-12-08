#!/usr/bin/env bash
# Runs the acceptance scripts of several phases one after another.
#
#   hack/acceptance/run.sh <phases> <gpu-node-1> [<gpu-node-2>]
#
# <phases> is a list or a range, for example 2-9 or 2,4,7. Phases 7 to 9 need
# two GPU nodes and are skipped with one. The host checks of phase 1 run on
# the node itself: sudo hack/acceptance/host-check.sh.
#
# Environment: KUBECTL and everything the phase scripts read, see there.
set -uo pipefail

PHASES=${1:?usage: $0 <phases> <gpu-node-1> [<gpu-node-2>]}
N1=${2:?usage: $0 <phases> <gpu-node-1> [<gpu-node-2>]}
N2=${3:-}
dir=$(dirname "$0")

expand() {
	local part out=()
	IFS=, read -ra parts <<<"$1"
	for part in "${parts[@]}"; do
		if [[ $part == *-* ]]; then
			mapfile -t -O "${#out[@]}" out < <(seq "${part%-*}" "${part#*-}")
		else
			out+=("$part")
		fi
	done
	echo "${out[@]}"
}

results=()
failed=0
for p in $(expand "$PHASES"); do
	script=$dir/phase$p.sh
	if [[ ! -x $script ]]; then
		results+=("phase $p: no script")
		continue
	fi
	if grep -q '<gpu-node-2>\|<gpu-node-b>' "$script"; then
		if [[ -z $N2 ]]; then
			results+=("phase $p: skipped, needs two GPU nodes")
			continue
		fi
		args=("$N1" "$N2")
	else
		args=("$N1")
	fi
	echo "=== phase $p: $script ${args[*]}"
	if "$script" "${args[@]}"; then
		results+=("phase $p: passed")
	else
		results+=("phase $p: FAILED")
		failed=$((failed + 1))
	fi
done

echo "==="
printf '%s\n' "${results[@]}"
[[ $failed -eq 0 ]]
