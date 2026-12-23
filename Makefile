FIPS_ENABLED=true

include boilerplate/generated-includes.mk

.PHONY: boilerplate-update
boilerplate-update:
	@boilerplate/update


# Utilize Kind or modify the e2e tests to load the image locally, enabling compatibility with other vendors.
E2E_TIMEOUT ?= 1h
# Channel this release stream ships on, see
# bundle/manifests/support-log-gather-operator.package.yaml. Named apart from
# the boilerplate's OLM_CHANNEL, which drives catalog builds and defaults to
# "alpha".
E2E_OLM_CHANNEL ?= tech-preview

.PHONY: e2e-operator-install  # Reinstall the operator from the redhat-operators catalog.
e2e-operator-install:
	OLM_CHANNEL=$(E2E_OLM_CHANNEL) hack/e2e-operator-install.sh

.PHONY: test-e2e  # Run the e2e tests against a Kind k8s instance that is spun up.
test-e2e: e2e-operator-install
	go test \
	-timeout $(E2E_TIMEOUT) \
	-count 1 \
	-v \
	-p 1 \
	-tags e2e \
	./test/e2e \
	-ginkgo.v \
	-ginkgo.show-node-events