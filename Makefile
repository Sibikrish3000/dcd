.PHONY: help build test test-scripts vet fmt clean release

help:
	@echo "dcd build system"
	@echo ""
	@echo "Available targets:"
	@echo "  build         - Build dcd binary"
	@echo "  test          - Run all Go tests"
	@echo "  test-scripts  - Run release-script tests"
	@echo "  vet           - Run go vet"
	@echo "  fmt           - Run gofmt"
	@echo "  coverage      - Run tests with coverage"
	@echo "  release       - Build release binaries for all platforms"
	@echo "  release-local - Build local platform release binary"
	@echo "  version       - Print dcd version"
	@echo "  clean         - Remove build artifacts"

build:
	go build -o bin/dcd ./cmd/dcd

test-scripts:
	python3 scripts/stamp_changelog_test.py

test:
	go test ./... -count=1 -timeout=60s

vet:
	go vet ./...

fmt:
	gofmt -w internal cmd/dcd

coverage:
	go test ./... -count=1 -timeout=60s -coverprofile=coverage.out
	go tool cover -html=coverage.out -o coverage.html
	@echo "Coverage report: coverage.html"

version:
	go run ./cmd/dcd version

release: clean
	./scripts/build-releases.sh $(VERSION)

release-local: clean
	./scripts/build-releases.sh dev
	@echo "Built binary: dist/dcd-dev-$$(go env GOOS)-$$(go env GOARCH)"

clean:
	rm -rf bin/ dist/ coverage.out coverage.html

.PHONY: ci-test
ci-test: fmt vet test test-scripts
	@echo "All CI checks passed!"
