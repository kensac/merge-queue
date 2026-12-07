#!/bin/sh
# Per-package statement coverage from every test in the module, checked
# against the floors in scripts/coverage-floors.txt.
#
#   scripts/coverage.sh <profile>   report, and fail on a package below its floor
#
# The profile is one or more concatenated profiles from `go test
# -coverpkg=./... -coverprofile=<file>`, so a package counts the coverage
# every package's tests give it: the adapters are tested mostly through the executor's scenarios, against
# the fake GitHub, which is where they matter.
set -eu
profile=$1
floors=$(dirname "$0")/coverage-floors.txt
report=$(mktemp)
trap 'rm -f "$report"' EXIT
status=0
awk -v floors="$floors" '
	BEGIN {
		while ((getline line < floors) > 0) {
			if (line ~ /^#/ || line == "") continue
			split(line, field, " ")
			floor[field[1]] = field[2]
		}
	}
	/^mode:/ { next }
	{
		# block: file:start,end statements count; a block is covered if any
		# test binary covered it.
		split($1, location, ":")
		block = $1
		statements[block] = $2
		if ($3 > 0) covered[block] = 1
		package = location[1]
		sub(/\/[^\/]*$/, "", package)
		sub(/^github.com\/kensac\/merge-queue\/v2\//, "", package)
		owner[block] = package
	}
	END {
		for (block in statements) {
			total[owner[block]] += statements[block]
			if (covered[block]) hit[owner[block]] += statements[block]
		}
		failed = 0
		for (package in total) {
			percent = 100 * hit[package] / total[package]
			want = (package in floor) ? floor[package] : 0
			status = (percent + 0.0001 < want) ? "BELOW" : "ok"
			if (status == "BELOW") failed = 1
			printf "%-28s %6.1f%%  floor %3d%%  %s\n", package, percent, want, status
		}
		for (package in floor) if (!(package in total)) {
			printf "%-28s missing from the profile\n", package
			failed = 1
		}
		exit failed
	}
' "$profile" > "$report" || status=$?
sort "$report"
exit "$status"
