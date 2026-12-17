#!/bin/sh
# Build the public gh-pages tree in site/build.
set -eu
cd "$(dirname "$0")/.."

(
	cd site
	npm ci
	npm run check
	BASE_PATH=/di npm run build
)

# Match the badge: only hand-written tests count toward coverage.
profile=site/.ssr/coverage.out
go test -count=1 -skip '^(TestMachine|TestProperty|FuzzMachine)' -coverprofile="$profile" ./...
sh scripts/uncovered.sh "$profile"
go tool cover -html="$profile" -o site/build/coverage.html
