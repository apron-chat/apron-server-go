#!/usr/bin/env bash
# check-files.sh fails if the repository tracks a file larger than MAX_BYTES
# (1 MiB by default) or a compiled executable (ELF, Mach-O, or PE, by their
# first bytes), such as a binary `go build` wrote into an example's own
# directory. A large file that belongs, such as a fixture, is listed by path,
# one a line, in scripts/large-files.txt.
#
#   scripts/check-files.sh                     # the files of HEAD
#   scripts/check-files.sh origin/main..HEAD   # and every file a commit of the range added
#
# With a range, a binary that one commit added and a later one removed fails
# too: the history keeps it, and every clone downloads it. Submodules are
# not looked into.
set -euo pipefail

MAX_BYTES=${MAX_BYTES:-1048576}
root=$(git rev-parse --show-toplevel)
allow="$root/scripts/large-files.txt"

# Each blob as "<object> <size> <path>": HEAD's, then the range's.
blobs() {
	git ls-tree -r -l --full-tree HEAD | awk -F'\t' '{ split($1, f, " "); if (f[2] == "blob") print f[3], f[4], $2 }'
	if [ $# -gt 0 ]; then
		git rev-list --objects "$@" |
			git cat-file --batch-check='%(objecttype) %(objectname) %(objectsize) %(rest)' |
			awk '$1 == "blob" && $4 != "" { sub(/^blob /, ""); print }'
	fi
}

allowed() {
	[ -f "$allow" ] && grep -qxF -- "$1" "$allow"
}

failed=0
seen=" "
while read -r object size path; do
	case "$seen" in *" $object "*) continue ;; esac
	seen="$seen$object "
	if [ "$size" -gt "$MAX_BYTES" ] && ! allowed "$path"; then
		echo "$path ($object): $size bytes, over $MAX_BYTES; list it in scripts/large-files.txt if it belongs" >&2
		failed=1
	fi
	# head stops reading early, which pipefail would count against git.
	magic=$(git cat-file blob "$object" | head -c 4 | od -An -tx1 | tr -d ' \n' || true)
	case "$magic" in
	7f454c46) kind=ELF ;;
	feedface | feedfacf | cefaedfe | cffaedfe | cafebabe) kind=Mach-O ;;
	4d5a*) kind=PE ;;
	*) kind= ;;
	esac
	if [ -n "$kind" ]; then
		echo "$path ($object): an $kind executable; build it, do not commit it" >&2
		failed=1
	fi
done < <(blobs "$@")
exit "$failed"
