# Containers run on this SSH host. Use `make test DOCKER_SSH_HOST=` for local Docker.
DOCKER_SSH_HOST ?= homelab.local
export DOCKER_SSH_HOST

MODULES = $$(go list -m -f '{{.Dir}}/...')

.PHONY: test lint vuln

test:
	scripts/with-docker.sh go test -race $(MODULES)

lint:
	@test -z "$$(gofmt -l .)" || { gofmt -l .; exit 1; }
	go vet $(MODULES)

vuln:
	go run golang.org/x/vuln/cmd/govulncheck@v1.11.0 $(MODULES)
