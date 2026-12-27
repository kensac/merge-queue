#!/bin/sh
# Per-package statement coverage from every test in the module, checked
# against the floors in scripts/coverage-floors.txt.
#
#   scripts/coverage.sh <profile>   report, and fail on a package below its
#                                   floor, or with neither a floor nor an
#                                   exemption
#
# The profile is one or more concatenated profiles from `go test
# -coverpkg=./... -coverprofile=<file>`, so a package counts the coverage
# every package's tests give it: the adapters are tested mostly through the executor's scenarios, against
# the fake GitHub, which is where they matter.
set -eu
profile=${1:?usage: $0 <profile>}
root=$(dirname "$0")/..
floors=$root/scripts/coverage-floors.txt
if [ ! -r "$floors" ]; then
	echo "cannot read $floors: without it no package has a floor" >&2
	exit 1
fi
# The profile names each file by its import path; the floors name packages
# by their path in the module.
module=$(sed -n 's/^module //p' "$root/go.mod")
report=$(mktemp)
trap 'rm -f "$report"' EXIT
status=0
awk -v floors="$floors" -v module="$module/" '
	BEGIN {
		while ((getline line < floors) > 0) {
			if (line ~ /^#/ || line == "") continue
			split(line, field, " ")
			if (field[2] == "-") exempt[field[1]] = 1
			else floor[field[1]] = field[2]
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
		if (index(package, module) == 1) package = substr(package, length(module) + 1)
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
			if (package in exempt) {
				printf "%-28s %6.1f%%  exempt\n", package, percent
			} else if (!(package in floor)) {
				# A new package is guarded from its first change, not from
				# when someone remembers the floors.
				printf "%-28s %6.1f%%  NO FLOOR: give it one, or an exemption, in scripts/coverage-floors.txt\n", package, percent
				failed = 1
			} else {
				status = (percent < floor[package]) ? "BELOW" : "ok"
				if (status == "BELOW") failed = 1
				printf "%-28s %6.1f%%  floor %3d%%  %s\n", package, percent, floor[package], status
			}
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
