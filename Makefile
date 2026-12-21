.PHONY: up down test lint vuln smoke

up: ## start everything and wait until it is ready
	docker compose up --build --detach --wait

down: ## stop everything, keeping the data
	docker compose down

test: ## run all tests; needs Docker
	go test -race ./...

lint:
	docker run --rm -v "$(CURDIR)":/src:ro -v "$$(go env GOMODCACHE)":/go/pkg/mod:ro -w /src \
		golangci/golangci-lint:v2.16.0 golangci-lint run ./...

vuln: ## look for known vulnerabilities in the code and its dependencies
	go run golang.org/x/vuln/cmd/govulncheck@v1.11.0 ./...

smoke: ## try the Kubernetes manifests in a temporary kind cluster
	./deploy/k8s/smoke.sh
