FIPS_ENABLED=true

include boilerplate/generated-includes.mk

.PHONY: boilerplate-update
boilerplate-update:
	@boilerplate/update


##@ golangci-lint version
##
## The boilerplate ensure.sh downloads golangci-lint 2.9.0, which is built with
## Go 1.26 and refuses to lint this Go 1.27 module. Install the release pinned
## here (built with Go 1.27) into GOPATH/bin before the boilerplate go-check and
## the repo lint targets run; ensure.sh uses a golangci-lint already on PATH.
## Keep .custom-gcl.yml on the same version.

GOLANGCI_LINT_PIN_VERSION := 2.15.0

.PHONY: golangci-lint-pin
golangci-lint-pin: ## Install the pinned golangci-lint release into GOPATH/bin
	@set -e; \
	gobin="$$(go env GOPATH)/bin"; \
	if [ "$$(golangci-lint version --short 2>/dev/null || true)" != "$(GOLANGCI_LINT_PIN_VERSION)" ]; then \
		name="golangci-lint-$(GOLANGCI_LINT_PIN_VERSION)-$$(go env GOHOSTOS)-$$(go env GOHOSTARCH)"; \
		url="https://github.com/golangci/golangci-lint/releases/download/v$(GOLANGCI_LINT_PIN_VERSION)"; \
		tmp="$$(mktemp -d)"; trap 'rm -rf "$$tmp"' EXIT; \
		curl -sSfL -o "$$tmp/$$name.tar.gz" "$$url/$$name.tar.gz"; \
		curl -sSfL -o "$$tmp/checksums.txt" "$$url/golangci-lint-$(GOLANGCI_LINT_PIN_VERSION)-checksums.txt"; \
		sha256="sha256sum"; command -v sha256sum >/dev/null 2>&1 || sha256="shasum -a 256"; \
		(cd "$$tmp" && grep " $$name.tar.gz$$" checksums.txt | $$sha256 -c -); \
		mkdir -p "$$gobin"; \
		tar -C "$$gobin" -xzf "$$tmp/$$name.tar.gz" --strip-components=1 "$$name/golangci-lint"; \
	fi; \
	found="$$(golangci-lint version --short 2>/dev/null || true)"; \
	if [ "$$found" != "$(GOLANGCI_LINT_PIN_VERSION)" ]; then \
		echo "golangci-lint on PATH is '$$found', want $(GOLANGCI_LINT_PIN_VERSION); put $$gobin first in PATH" >&2; \
		exit 1; \
	fi

# Boilerplate go-check runs golangci-lint from ensure.sh; install the pin first.
go-check: golangci-lint-pin


##@ Kube API Linter
##
## kube-api-linter (sigs.k8s.io/kube-api-linter) is not part of the boilerplate
## golangci-lint config, so it's built and run as a separate golangci-lint
## plugin binary via a custom-gcl build, using .golangci-kube-api.yml.
## Chained onto `lint` below so `make lint` (as run in CI) always includes it.

bin/golangci-lint-kube-api-linter: .custom-gcl.yml | golangci-lint-pin
	${CONVENTION_DIR}/ensure.sh golangci-lint
	golangci-lint custom

.PHONY: kube-api-lint
kube-api-lint: bin/golangci-lint-kube-api-linter ## Run kube-api-linter against the API types
	${GOENV} GOLANGCI_LINT_CACHE=${GOLANGCI_LINT_CACHE} ./bin/golangci-lint-kube-api-linter run -c .golangci-kube-api.yml ./...

.PHONY: golangci-repo-lint
golangci-repo-lint: golangci-lint-pin ## Root .golangci.yml (depguard, revive, errcheck, gosec, staticcheck)
	${CONVENTION_DIR}/ensure.sh golangci-lint
	${GOENV} GOLANGCI_LINT_CACHE=${GOLANGCI_LINT_CACHE} golangci-lint run -c .golangci.yml ./...

lint: kube-api-lint golangci-repo-lint


##@ Unit tests
##
## Default unit tests remain `make go-test` (FIPS-enabled via boilerplate).
## Coverage is a separate target and writes coverage.out for local inspection.
## `make coverage` remains the Codecov upload path from boilerplate.

.PHONY: coverage-unit
coverage-unit: ## Run unit tests with coverage profile (excludes e2e).
	$(MAKE) go-test TESTOPTS="-coverprofile=coverage.out -covermode=atomic -coverpkg=./..."


# Utilize Kind or modify the e2e tests to load the image locally, enabling compatibility with other vendors.
E2E_TIMEOUT ?= 1h
.PHONY: test-e2e  # Run the e2e tests against a Kind k8s instance that is spun up.
test-e2e:
	go test \
	-timeout $(E2E_TIMEOUT) \
	-count 1 \
	-v \
	-p 1 \
	-tags e2e \
	./test/e2e \
	-ginkgo.v \
	-ginkgo.show-node-events


##@ E2E Coverage
##
## Targets for building a coverage-instrumented operator image, collecting
## coverage data written during E2E tests, and uploading the report to Codecov.
##
## Typical flow (local):
##   make image-build-coverage image-push-coverage       # build & push coverage image
##   COVERAGE_IMAGE=<pullspec> hack/e2e-coverage.sh setup  # patch CSV/deployment
##   make test-e2e                                         # run E2E suite
##   make e2e-coverage-collect                             # collect + upload
##
## In CI, hack/e2e-coverage.sh handles setup and collection automatically.

COVERAGE_IMG ?= $(IMG)-e2e-coverage

# OpenShift cluster nodes are linux/amd64. When building on macOS (especially
# Apple Silicon), cross-build so the image can be pulled and run on the cluster.
# Override with COVERAGE_PLATFORM_FLAG= to disable, or set another platform.
UNAME_S := $(shell uname -s)
ifeq ($(UNAME_S),Darwin)
COVERAGE_PLATFORM_FLAG ?= --platform=linux/amd64
else
COVERAGE_PLATFORM_FLAG ?=
endif

.PHONY: image-build-coverage
image-build-coverage: ## Build coverage-instrumented container image.
	$(CONTAINER_ENGINE) build $(COVERAGE_PLATFORM_FLAG) -f images/ci/Dockerfile.coverage -t $(COVERAGE_IMG) .

.PHONY: image-push-coverage
image-push-coverage: ## Push coverage-instrumented container image.
	$(CONTAINER_ENGINE) push $(COVERAGE_IMG)

.PHONY: e2e-coverage-collect
e2e-coverage-collect: ## Collect e2e coverage data and optionally upload to Codecov.
	ARTIFACT_DIR=$${ARTIFACT_DIR:-.} hack/e2e-coverage.sh collect
