#!/bin/sh
# uncovered.sh PROFILE fails, naming each one, when a coverage profile has a
# block of statements no test reached. A block's counts are summed first,
# since a profile can list one block more than once; a block with no
# statements, such as an empty case, counts for nothing, as in go test -cover.
set -eu
[ -r "$1" ] || { echo "::error::no coverage profile at $1"; exit 1; }
counted=$(awk 'NR > 1 && $(NF-1) > 0 { n[$1] += $NF; seen = 1 } END { if (!seen) exit 1; for (b in n) if (!n[b]) print b }' "$1") ||
	{ echo "::error::$1 lists no statements"; exit 1; }
[ -z "$counted" ] && exit 0
for b in $(printf '%s\n' "$counted" | sort); do
	echo "::error::no test reaches $b"
done
exit 1
