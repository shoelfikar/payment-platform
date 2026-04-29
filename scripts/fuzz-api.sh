#!/bin/sh
# Runs Schemathesis against the real services in a Compose project of its own,
# with a fake Xendit and no way to the internet. Everything is removed at the
# end. Arguments go to `schemathesis run`.
set -eu

export COMPOSE_PROJECT_NAME=payment-fuzz COMPOSE_PROFILES=postgres
[ -z "${DOCKER_SSH_HOST:-}" ] || export DOCKER_HOST="ssh://$DOCKER_SSH_HOST"

dir=$(mktemp -d)
compose() { docker compose --progress quiet --env-file "$dir/env" -f compose.yaml -f test/schemathesis/compose.yaml "$@"; }
clean() { compose --profile "*" down -v --rmi local --remove-orphans >/dev/null; }
# Many calls at once go over SSH, and the host may refuse one of them.
trap 'clean || clean || echo "remove the Compose project payment-fuzz by hand" >&2; rm -rf "$dir"' EXIT
trap 'exit 130' INT TERM

# Throwaway secrets. The values of .env must not get here.
umask 077
for name in POSTGRES GATEWAY_DB WEBHOOK_DB PAYMENT_DB PROVIDER_DB NOTIFICATION_DB; do
	echo "${name}_PASSWORD=$(openssl rand -hex 16)"
done >"$dir/env"
cat >>"$dir/env" <<END
CREDENTIALS_KEY=$(openssl rand -base64 32)
XENDIT_SECRET_KEY=xnd_development_fake
XENDIT_WEBHOOK_TOKEN=fake
DATABASE_HOST=postgres:5432
DATABASE_NETWORK=payment-fuzz_database
DATABASE_NETWORK_EXTERNAL=false
END
set -a
. "$dir/env"
set +a

compose --profile run build -q fake-xendit gateway-service payment-service provider-service dev-certs schemathesis
compose up -d --wait postgres kafka
DATABASE_CONTAINER=payment-fuzz-postgres-1 scripts/create-databases.sh >/dev/null
compose up -d --wait fake-xendit provider-service payment-service gateway-service

API_KEY=$(compose exec -T gateway-service /app api-key create fuzz | awk '$1 == "key" { print $2 }')
ADMIN_PASSWORD=$(compose exec -T gateway-service /app admin create fuzz@example.com | awk '$1 == "password" { print $2 }')
export API_KEY ADMIN_PASSWORD
compose exec -T postgres psql -qX -v ON_ERROR_STOP=1 -U postgres -d payment_payment <test/schemathesis/seed.sql

status=0
compose run --rm -T schemathesis "$@" || status=$?
if [ "$status" != 0 ]; then
	compose logs --no-log-prefix gateway-service payment-service provider-service | grep '"level":"ERROR"' | grep -v 'traces export' | head -20 || true
fi
exit "$status"
