#!/bin/sh
set -eu

export GOTOOLCHAIN=local GOWORK=off

if [ "${1:-}" = --staged ]; then
    git diff --cached --check
    work="$(mktemp -d)"
    trap 'rm -rf "$work"' 0
    mkdir "$work/source"
    tree="$(git write-tree)"
    git archive --format=tar --output="$work/index.tar" "$tree"
    tar -xf "$work/index.tar" -C "$work/source"
    cd "$work/source"
fi

unformatted="$(gofmt -l .)"
if [ -n "$unformatted" ]; then
    printf 'Run gofmt on these files:\n%s\n' "$unformatted" >&2
    exit 1
fi

go mod tidy -diff
packages="$(go list -mod=readonly ./...)"
if [ -n "$packages" ]; then
    go vet -mod=readonly ./...
fi
