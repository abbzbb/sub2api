#!/usr/bin/env bash
set -euo pipefail

# Tests start their own Redis processes, including on Unix sockets.
# Copy the Debian image's native binary to the runner for those fixtures.
redis_bin="${RUNNER_TEMP:?}/redis-bin"
mkdir -p "$redis_bin"
container=$(docker create --pull missing redis:7@sha256:6b645a37f49b0546582468706b32e71a8b7fbb5ba4583d0f9e27a8004716b738)
trap 'docker rm "$container" >/dev/null' EXIT
docker cp -L "$container:/usr/local/bin/redis-server" "$redis_bin/redis-server"
"$redis_bin/redis-server" --version
printf '%s\n' "$redis_bin" >> "${GITHUB_PATH:?}"
