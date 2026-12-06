#!/usr/bin/env bash
# Runs harness.mjs once for each pairing given, one at a time, such as
# go-go-go or cf-go-cf (A-B-C: the owner, then its two mirrors), or all six
# with "all". Each pairing's output is out/<pairing>.txt, and its servers'
# state and logs are under out/<pairing>/. Exits non-zero if any failed.
set -uo pipefail
cd "$(dirname "$0")"

all=(go-go-go cf-go-cf go-cf-go cf-cf-go go-go-cf cf-cf-cf)
pairings=("${@:-go-go-go}")
[ "${pairings[*]}" = all ] && pairings=("${all[@]}")

[ -d node_modules/ws ] || npm ci --silent || exit 1
mkdir -p out
if [ -z "${APROND:-}" ]; then
	go build -o out/aprond ../../cmd/aprond || exit 1
	export APROND=$PWD/out/aprond
fi

failed=()
for pairing in "${pairings[@]}"; do
	IFS=- read -r a b c <<<"$pairing"
	echo "== $pairing"
	if A_KIND=$a B_KIND=$b C_KIND=$c OUT=$PWD/out/$pairing timeout "${PAIRING_TIMEOUT:-1500}" node harness.mjs >"out/$pairing.txt" 2>&1; then
		tail -1 "out/$pairing.txt"
	else
		grep -E '^FAIL|passed$' "out/$pairing.txt" | cut -c1-400
		failed+=("$pairing")
	fi
done
[ ${#failed[@]} -eq 0 ] || { echo "failed: ${failed[*]}"; exit 1; }
