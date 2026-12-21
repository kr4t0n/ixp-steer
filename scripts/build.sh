#!/bin/sh
# Builds the static linux/amd64 release binary from a git checkout. The same
# commit, Go version and version string give the same bytes on any machine.
# The binary keeps its symbol table and Go's VCS stamp (commit, commit time,
# and whether the tree was modified), which `go version -m` prints.
#
# Usage: scripts/build.sh <version> <output-file>
set -eu

if [ "$#" -ne 2 ]; then
	echo "usage: $0 <version> <output-file>" >&2
	exit 2
fi
version=$1
case $2 in
/*) out=$2 ;;
*) out="$PWD/$2" ;;
esac

cd "$(dirname "$0")/.."
want="go$(sed -n 's/^go \([0-9.]*\)$/\1/p' go.mod)"
have=$(GOTOOLCHAIN=local go env GOVERSION)
if [ "$have" != "$want" ]; then
	echo "go.mod pins $want but this Go is $have: the binary would differ from the release" >&2
	exit 1
fi

GOTOOLCHAIN=local CGO_ENABLED=0 GOOS=linux GOARCH=amd64 GOAMD64=v1 GOFLAGS=-mod=readonly \
	go build -trimpath -ldflags="-w -X main.version=${version}" \
	-o "$out" ./cmd/ixp-steer
