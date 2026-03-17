# Containers run on this SSH host. Use `make up DOCKER_SSH_HOST=` for local Docker.
DOCKER_SSH_HOST ?= homelab.local
export DOCKER_SSH_HOST

COMPOSE = $(if $(DOCKER_SSH_HOST),DOCKER_HOST=ssh://$(DOCKER_SSH_HOST)) docker compose
MODULES = $$(go list -m -f '{{.Dir}}/...')

.PHONY: up down ps test lint vuln xendit-create

up:
	$(COMPOSE) up -d --wait --wait-timeout 300

down:
	$(COMPOSE) down

ps:
	$(COMPOSE) ps

test:
	scripts/with-docker.sh go test -race $(MODULES)

lint:
	@test -z "$$(gofmt -l .)" || { gofmt -l .; exit 1; }
	go vet $(MODULES)

vuln:
	go run golang.org/x/vuln/cmd/govulncheck@v1.11.0 $(MODULES)

# Only some methods: make xendit-create METHODS="qris va"
xendit-create:
	@set -a; . ./.env; set +a; go run ./cmd/xendit-probe create $(METHODS)
