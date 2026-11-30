#!/usr/bin/env bash
# Wait until proxy.golang.org serves a ppf/dev tag, so the install never hits a cached 404. Usage: release-install.sh vX.Y.Z
set -euo pipefail

version=${1:?usage: release-install.sh vX.Y.Z}
[[ $version =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]] || { echo "bad version: $version" >&2; exit 2; }

remote=${RELEASE_REMOTE:-https://github.com/ppf/dev}
proxy=${RELEASE_PROXY:-https://proxy.golang.org/github.com/ppf/dev/@v}
interval=${RELEASE_POLL_INTERVAL:-30}
timeout=${RELEASE_POLL_TIMEOUT:-600}

if ! git ls-remote --exit-code --tags "$remote" "refs/tags/$version" >/dev/null; then
  echo "tag $version not on $remote: push the tag first" >&2
  exit 1
fi
echo "GitHub serves $version"

start=$SECONDS
while :; do
  code=$(curl -s -o /dev/null -w '%{http_code}' "$proxy/$version.info" || true)
  echo "$(date +%T) proxy $version.info: $code"
  [[ $code == 200 ]] && break
  if (( SECONDS - start >= timeout )); then
    echo "proxy still not serving $version after ${timeout}s (last: $code); the 404 is probably cached, do not retag" >&2
    exit 1
  fi
  sleep "$interval"
done
echo "proxy serves $version after $((SECONDS - start))s: safe to export/install"
