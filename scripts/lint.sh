#!/bin/sh
set -eu

cd "$(dirname "$0")/.."
read -r version < .golangci-lint-version
exec go run "github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$version" run
