#!/usr/bin/env sh
set -eu

module_dir=$(CDPATH='' cd -- "$(dirname -- "$0")/.." && pwd)
legacy_cli=${PR_AGENT_PYTHON_CLI:-}
scratch=$(mktemp -d)
trap 'rm -rf -- "$scratch"' EXIT
cd "$module_dir"

GOTOOLCHAIN=local CGO_ENABLED=0 go build -trimpath -ldflags='-s -w' -o "$scratch/pr-agent-go" ./cmd/pr-agent-go

measure_startup() {
    label=$1
    program=$2
    iteration=1
    printf '\n%s CLI startup (seconds and KiB, three fresh processes)\n' "$label"
    printf 'wall_s user_s system_s peak_rss_kib\n'
    while [ "$iteration" -le 3 ]; do
        /usr/bin/time -f '%e %U %S %M' "$program" --help >/dev/null
        iteration=$((iteration + 1))
    done
}

printf 'Go binary (bytes)\n'
wc -c < "$scratch/pr-agent-go"
measure_startup Go "$scratch/pr-agent-go"

if [ -x "$legacy_cli" ]; then
    measure_startup Python "$legacy_cli"
    legacy_env=$(dirname -- "$legacy_cli")/..
    if [ -f "$legacy_env/pyvenv.cfg" ]; then
        printf '\nPython virtualenv on disk (including installed packages)\n'
        du -sh -- "$legacy_env"
    fi
else
    printf '\nSet PR_AGENT_PYTHON_CLI to the installed Python CLI to include the baseline.\n'
fi

printf '\nGo review round trip with mock APIs (time and allocations per run)\n'
GOTOOLCHAIN=local go test ./cmd/pr-agent-go -run '^$' -bench '^BenchmarkReview$' -benchmem -count=3
