#!/usr/bin/env sh
set -eu

module_dir=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)
cd "$module_dir"
image=${PR_AGENT_IMAGE:-pr-agent-go:local}
docker_socket=${PR_AGENT_DOCKER_SOCKET:-/var/run/docker.sock}
go_bin=${PR_AGENT_GO:-go}

# An explicitly selected compiler must use its own standard library and tools.
unset GOROOT GOTOOLDIR
export GOENV=off GOTOOLCHAIN=local GOTELEMETRY=off
go_version=$("$go_bin" env GOVERSION)
IFS=. read -r version_major version_minor version_patch version_extra <<EOF_VERSION
${go_version#go}
EOF_VERSION
case "${version_major}:${version_minor}:${version_patch}:${version_extra}" in
    :*|*::*|*[!0-9:]*) version_major=0; version_minor=0; version_patch=0 ;;
esac
if [ "$version_major" -lt 1 ] ||
   { [ "$version_major" -eq 1 ] &&
     { [ "$version_minor" -lt 27 ] ||
       { [ "$version_minor" -eq 27 ] && [ "$version_patch" -lt 5 ]; }; }; }; then
    printf '%s\n' "Container build requires Go 1.27.5 or newer; found $go_version" >&2
    printf '%s\n' 'Set PR_AGENT_GO to the absolute path of the patched compiler.' >&2
    exit 2
fi

case "$docker_socket" in
    /*) test -S "$docker_socket" ;;
    *) printf '%s\n' 'PR_AGENT_DOCKER_SOCKET must be an absolute Unix socket path' >&2; exit 2 ;;
esac

host_arch=$("$go_bin" env GOHOSTARCH)
GOPROXY=off GOSUMDB=off CGO_ENABLED=0 GOOS=linux GOARCH="$host_arch" \
    "$go_bin" build -trimpath -ldflags='-s -w' -o bin/pr-agent-go ./cmd/pr-agent-go
GOPROXY=off GOSUMDB=off CGO_ENABLED=0 GOOS=linux GOARCH="$host_arch" \
    "$go_bin" build -trimpath -ldflags='-s -w' -o bin/pr-agent-egress ./cmd/pr-agent-egress

env -u DOCKER_CONTEXT -u DOCKER_HOST docker --host "unix://$docker_socket" \
    build --network=none --pull=false --tag "$image" .
