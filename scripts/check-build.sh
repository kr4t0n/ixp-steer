#!/bin/sh
# Checks a binary from scripts/build.sh: static, stamped with the commit it
# was built from and a clean tree, and keeping its symbol table.
#
# Usage: scripts/check-build.sh <binary> <commit>
set -eu

if [ "$#" -ne 2 ]; then
	echo "usage: $0 <binary> <commit>" >&2
	exit 2
fi
bin=$1
commit=$2
if ! printf '%s\n' "$commit" | grep -Eq '^[0-9a-f]{40}$'; then
	echo "$0: $commit is not a full commit hash" >&2
	exit 2
fi

info=$(go version -m "$bin")
settings=$(printf '%s\n' "$info" | awk -F '\t' '$2 == "build" { print $3 }')
headers=$(readelf -l -W "$bin")
sections=$(readelf -S -W "$bin")

fail=0
for want in "vcs.revision=$commit" vcs.modified=false; do
	if ! printf '%s\n' "$settings" | grep -Fxq "$want"; then
		echo "$bin: build settings lack $want" >&2
		fail=1
	fi
done
if printf '%s\n' "$headers" | grep -q INTERP; then
	echo "$bin: asks for a dynamic loader" >&2
	fail=1
fi
if ! printf '%s\n' "$sections" | grep -Eq '[[:space:]]\.symtab[[:space:]]'; then
	echo "$bin: has no .symtab section" >&2
	fail=1
fi
exit "$fail"
