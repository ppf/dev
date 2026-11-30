#!/usr/bin/env bash
# Wait until proxy.golang.org and sum.golang.org serve a ppf/dev tag, so the install never hits a cached 404. Usage: release-install.sh vX.Y.Z
set -euo pipefail

version=${1:?usage: release-install.sh vX.Y.Z}
[[ $version =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]] || { echo "bad version: $version" >&2; exit 2; }

remote=${RELEASE_REMOTE:-https://github.com/ppf/dev}
proxy=${RELEASE_PROXY:-https://proxy.golang.org/github.com/ppf/dev/@v}
sumdb=${RELEASE_SUMDB:-https://sum.golang.org/lookup/github.com/ppf/dev}
interval=${RELEASE_POLL_INTERVAL:-30}
timeout=${RELEASE_POLL_TIMEOUT:-600}

rc=0
GIT_TERMINAL_PROMPT=0 git ls-remote --exit-code --tags "$remote" "refs/tags/$version" >/dev/null || rc=$?
if (( rc == 2 )); then
  echo "tag $version not on $remote: push the tag first" >&2
  exit 1
elif (( rc != 0 )); then
  echo "cannot reach $remote (git exit $rc)" >&2
  exit 1
fi
echo "GitHub serves $version"

start=$SECONDS
# poll "<label> <url>" until 200: the .info/.mod/.zip go install fetches, then the checksum DB it also asks
for target in "proxy $proxy/$version.info" "proxy $proxy/$version.mod" "proxy $proxy/$version.zip" "sumdb $sumdb@$version"; do
  while :; do
    code=$(curl -sI -o /dev/null -w '%{http_code}' --max-time 20 "${target#* }" || true)
    echo "$(date +%T) ${target%% *} $version: $code"
    [[ $code == 200 ]] && break
    if (( SECONDS - start >= timeout )); then
      echo "${target%% *} still not serving $version after ${timeout}s (last: $code); the 404 is probably cached, do not retag" >&2
      exit 1
    fi
    sleep "$interval"
  done
done
echo "proxy and sumdb serve $version after $((SECONDS - start))s: safe to export/install"
