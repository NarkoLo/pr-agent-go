#!/usr/bin/env sh
set -eu

module_dir=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)
image=${PR_AGENT_IMAGE:-pr-agent-go:local}
docker_socket=${PR_AGENT_DOCKER_SOCKET:-/var/run/docker.sock}
ca_file=${PR_AGENT_CA_FILE:-/etc/ssl/certs/ca-certificates.crt}
relay=${PR_AGENT_RELAY:-"$module_dir/bin/pr-agent-egress"}

: "${GITEA_URL:?GITEA_URL must be set explicitly}"
: "${OPENAI_BASE_URL:?OPENAI_BASE_URL must be set explicitly}"
case "$docker_socket" in
    /*) test -S "$docker_socket" ;;
    *) printf '%s\n' 'PR_AGENT_DOCKER_SOCKET must be an absolute Unix socket path' >&2; exit 2 ;;
esac
case "$ca_file" in
    /*) test -f "$ca_file" && test -r "$ca_file" ;;
    *) printf '%s\n' 'PR_AGENT_CA_FILE must be an absolute CA bundle path' >&2; exit 2 ;;
esac

case "$relay" in
    /*) test -x "$relay" ;;
    *) printf '%s\n' 'PR_AGENT_RELAY must be an absolute executable path' >&2; exit 2 ;;
esac

scratch=$(mktemp -d /tmp/pr-agent-egress.XXXXXXXX)
relay_pid=
cleanup() {
    if [ -n "$relay_pid" ]; then
        kill "$relay_pid" 2>/dev/null || :
        wait "$relay_pid" 2>/dev/null || :
    fi
    rm -rf -- "$scratch"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

(
    cd "$scratch"
    exec env -i GITEA_URL="$GITEA_URL" OPENAI_BASE_URL="$OPENAI_BASE_URL" \
        PR_AGENT_GITEA_IP="${PR_AGENT_GITEA_IP:-}" PR_AGENT_LLM_IP="${PR_AGENT_LLM_IP:-}" "$relay"
) &
relay_pid=$!

attempts=0
while [ ! -f "$scratch/ready" ]; do
    if ! kill -0 "$relay_pid" 2>/dev/null || [ "$attempts" -ge 100 ]; then
        printf '%s\n' 'The host relay did not create both sockets' >&2
        exit 1
    fi
    attempts=$((attempts + 1))
    sleep 0.05
done

env -u DOCKER_CONTEXT -u DOCKER_HOST docker --host "unix://$docker_socket" run \
    --rm --interactive --pull=never --network=none --read-only --cap-drop=ALL --user=65532:65532 \
    --security-opt=no-new-privileges --log-driver=local \
    --mount "type=bind,src=$scratch/sockets,dst=/run/pr-agent,readonly" \
    --mount "type=bind,src=$ca_file,dst=/etc/ssl/certs/ca-certificates.crt,readonly" \
    --env GITEA_URL --env GITEA_WEB_URL --env GITEA_TOKEN --env CHANGE_URL \
    --env OPENAI_BASE_URL --env OPENAI_MODEL --env OPENAI_API_KEY \
    --env GITEA_WEBHOOK_EVENT --env GITEA_WEBHOOK_SIGNATURE --env GITEA_WEBHOOK_SECRET \
    --env GITEA_COMMAND_USERS --env GITEA_REPO --env GITEA_PR_COMMANDS --env GITEA_PUSH_COMMANDS \
    "$image" "$@"
