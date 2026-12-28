#!/bin/sh
set -eu

cd "$(git rev-parse --show-toplevel)"

# Check the index separately so an unstaged edit cannot hide a staged error.
base=$(git merge-base HEAD origin/main)
git diff --cached --check "$base" --
git diff --check "$base" --

printf 'Checking Go formatting\n'
unformatted=$(gofmt -l .)
if [ -n "$unformatted" ]; then
  printf 'Run gofmt on these files:\n%s\n' "$unformatted" >&2
  exit 1
fi

printf 'Building Go packages\n'
go build ./...

printf 'Running go vet\n'
go vet ./...

printf 'Running Go tests with the race detector\n'
go test -race -count=1 ./...

printf 'Local CI passed\n'
