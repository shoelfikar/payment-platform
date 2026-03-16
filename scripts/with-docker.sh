#!/bin/sh
# Runs a command against the Docker daemon on $DOCKER_SSH_HOST.
# testcontainers cannot use ssh:// hosts, so this forwards the remote socket.
set -eu

[ -n "${DOCKER_SSH_HOST:-}" ] || exec "$@"

# shortcut: one fixed socket path, so two runs at once on one machine collide
dir="$HOME/.cache/payment-platform"
mkdir -p "$dir"
chmod 700 "$dir"
trap 'ssh -S "$dir/ctl" -O exit "$DOCKER_SSH_HOST" 2>/dev/null || true' EXIT
trap 'exit 130' INT TERM
ssh -fNM -o BatchMode=yes -o ExitOnForwardFailure=yes -o StreamLocalBindUnlink=yes \
	-S "$dir/ctl" -L "$dir/docker.sock:/var/run/docker.sock" "$DOCKER_SSH_HOST"

export DOCKER_HOST="unix://$dir/docker.sock"
# Mapped ports open on the remote host, not on this machine.
TESTCONTAINERS_HOST_OVERRIDE=$(ssh -G "$DOCKER_SSH_HOST" | awk '$1 == "hostname" { print $2 }')
# The cleanup container mounts the socket by its path on the remote host.
TESTCONTAINERS_DOCKER_SOCKET_OVERRIDE=/var/run/docker.sock
export TESTCONTAINERS_HOST_OVERRIDE TESTCONTAINERS_DOCKER_SOCKET_OVERRIDE
"$@"
