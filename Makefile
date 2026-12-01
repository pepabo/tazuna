.PHONY: all format test test-integration test-e2e test-all cover build devenv-create devenv-destroy install lint ci ci-test hooks

all: format test build lint

format:
	go fmt ./...

test:
	go test ./...

cover:
	go test -race -covermode=atomic -coverprofile=coverage.out ./...
	go tool cover -func=coverage.out | tail -1

test-integration:
	go test -tags=integration ./...

test-e2e: build devenv-create
	go test -tags=e2e -count=1 ./test/e2e/...

test-all: test test-integration test-e2e

build:
	go build .

lint: 
	golangci-lint run

# CI (.github/workflows/ci.yaml) の test / lint / integration ジョブと同じ検査。
# e2e は KinD クラスタが必要なため含めない (make test-e2e で別途実行する)。
# ci.yaml の実行コマンドを変更したらここも合わせて更新すること。
ci: ci-test build lint test-integration

ci-test:
	go test -race -covermode=atomic ./...

# .githooks/ を git hooks として有効化する (clone 後に一度だけ実行)
hooks:
	git config core.hooksPath .githooks
	@echo "git hooks enabled: .githooks"

install: build
	sudo mv tazuna /usr/local/bin

devenv-create:
	@if ! kind get clusters | grep -q '^tazuna$$'; then \
		kind create cluster --name tazuna; \
	else \
		echo "KinD cluster 'tazuna' already exists"; \
		kubectl config use-context kind-tazuna; \
	fi
	kubectl cluster-info --context kind-tazuna

devenv-destroy:
	kind delete cluster --name tazuna

