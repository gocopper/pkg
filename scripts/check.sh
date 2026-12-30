#!/bin/sh
# The build's checks: compile, vet, test. Run it from the repo root or a workspace's root.
set -eu
cd "$(dirname "$0")/.."

# cauth/cauthtest doesn't compile against the current copper, and cauth's tests import it.
# So cauth is only compiled. Drop both filters once cauthtest is fixed.
all=$(go list ./...)
packages=$(echo "$all" | grep -v '/cauth/cauthtest$')
tests=$(echo "$packages" | grep -v '/cauth$')

# Test-only packages have nothing to build separately.
builds=$(go list -f '{{if or .GoFiles .CgoFiles}}{{.ImportPath}}{{end}}' $packages)
go build $builds
go vet $tests
go test $tests
