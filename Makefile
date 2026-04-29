# Containers run on this SSH host. Use `make up DOCKER_SSH_HOST=` for local Docker.
DOCKER_SSH_HOST ?= homelab.local
export DOCKER_SSH_HOST

COMPOSE = $(if $(DOCKER_SSH_HOST),DOCKER_HOST=ssh://$(DOCKER_SSH_HOST)) docker compose
MODULES = $$(go list -m -f '{{.Dir}}/...')

.PHONY: up down ps databases api-key admin credentials test lint vuln fuzz probe

up:
	$(COMPOSE) up -d --build --wait --wait-timeout 300

down:
	$(COMPOSE) down

ps:
	$(COMPOSE) ps

# Creates the payment_* databases and users. Safe to run again.
databases:
	@set -a; . ./.env; set +a; $(if $(DOCKER_SSH_HOST),DOCKER_HOST=ssh://$(DOCKER_SSH_HOST)) scripts/create-databases.sh

# Shows a new API key once. Example: make api-key MERCHANT=demo
api-key:
	$(COMPOSE) exec gateway-service /app api-key create $(MERCHANT)

# The password is shown once. ACTION=reset-password replaces it and ends every
# session of the admin.
admin:
	$(COMPOSE) exec gateway-service /app admin $(or $(ACTION),create) $(EMAIL)

# Replaces the stored credentials of every provider that has some in .env, and
# restarts the service that uses them.
credentials:
	$(COMPOSE) run --rm --no-deps provider-service credentials store
	$(COMPOSE) up -d --no-deps --force-recreate --wait --wait-timeout 60 provider-service

test:
	scripts/with-docker.sh go test -race -parallel 22 $(MODULES)

lint:
	@test -z "$$(gofmt -l .)" || { gofmt -l .; exit 1; }
	go vet $(MODULES)

vuln:
	go run golang.org/x/vuln/cmd/govulncheck@v1.11.0 $(MODULES)

# Sends generated requests to the real services and compares every answer with
# openapi.yaml. It has its own databases, a fake Xendit and no internet.
# Example: make fuzz ARGS="--seed 42"
fuzz:
	scripts/fuzz-api.sh $(ARGS)

# Example: make probe PROVIDER=midtrans METHODS="qris va"
# ACTION=duplicate sends the same reference several times.
# ACTION=lost drops the create response, then looks for the payment.
# ACTION=cancel cancels an unpaid and a paid payment, not for DOKU.
# ACTION=refund sends the same partial refund several times, not for Midtrans.
# ACTION=refund-lost drops the refund response, then looks for it, not for Midtrans.
# ACTION=verify checks the stored webhooks again, without a new payment.
ACTION ?= create
probe:
	@set -a; . ./.env; set +a; go run ./cmd/provider-probe $(ACTION) $(PROVIDER) $(METHODS)
