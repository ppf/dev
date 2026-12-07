#!/usr/bin/env bash
# Wait for the Go proxy and checksum database to serve a ppf/dev tag. Usage: release-install.sh vX.Y.Z
set -euo pipefail

version=${1:?usage: release-install.sh vX.Y.Z}
[[ $version =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]] || { echo "bad version: $version" >&2; exit 2; }

remote=${RELEASE_REMOTE:-https://github.com/ppf/dev}
proxy=${RELEASE_PROXY:-}
sumdb=${RELEASE_SUMDB:-https://sum.golang.org/lookup/github.com/ppf/dev}
interval=${RELEASE_POLL_INTERVAL:-30}
timeout=${RELEASE_POLL_TIMEOUT:-600}
[[ $interval =~ ^(0|[1-9][0-9]*)$ && $timeout =~ ^(0|[1-9][0-9]*)$ ]] || { echo "RELEASE_POLL_INTERVAL and RELEASE_POLL_TIMEOUT take whole seconds" >&2; exit 2; }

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

if [[ -z $proxy ]]; then
  list=$(go env GOPROXY)
  IFS=',|' read -ra entries <<< "$list"
  first=
  for entry in ${entries[@]+"${entries[@]}"}; do
    entry=${entry#"${entry%%[![:space:]]*}"}
    entry=${entry%"${entry##*[![:space:]]}"}
    if [[ -n $entry ]]; then
      first=$entry
      break
    fi
  done
  case $first in
    direct|off) echo "GOPROXY=$first: skipping proxy polls" ;;
    '') echo "GOPROXY has no entries" >&2; exit 1 ;;
    *)
      if [[ $first != *://* ]]; then
        first=https://$first
      fi
      proxy=${first%/}/github.com/ppf/dev/@v
      ;;
  esac
fi

targets=("sumdb $sumdb@$version")
if [[ -n $proxy ]]; then
  targets=("proxy $proxy/$version.info" "proxy $proxy/$version.mod" "proxy $proxy/$version.zip" "${targets[@]}")
fi
start=$SECONDS
deadline=$((start + timeout))
for target in "${targets[@]}"; do
  label=${target%% *}
  url=${target#* }
  code="no response"
  while :; do
    left=$((deadline - SECONDS))
    if (( left <= 0 )); then
      echo "$label still not serving $version after ${timeout}s (last: $code); do not retag" >&2
      if [[ $label == proxy ]]; then
        if [[ $code == 404 ]]; then
          echo "The proxy may have cached the 404." >&2
        fi
        echo "Only with the user's OK, install directly: GOPROXY=direct go install github.com/ppf/dev@$version" >&2
      fi
      exit 1
    fi
    if code=$(curl -sIL -o /dev/null -w '%{http_code}' --max-time "$((left < 20 ? left : 20))" "$url"); then
      # A successful HEAD against a file:// proxy has no HTTP status.
      if [[ $url == file://* ]]; then
        code=200
      fi
    else
      code="no response"
    fi
    echo "$(date +%T) $label $version: $code"
    [[ $code == 200 ]] && break
    left=$((deadline - SECONDS))
    if (( left > 0 )); then
      sleep "$((left < interval ? left : interval))"
    fi
  done
done
if [[ -n $proxy ]]; then
  echo "proxy and sumdb serve $version after $((SECONDS - start))s: safe to export/install"
else
  echo "sumdb serves $version after $((SECONDS - start))s"
fi
