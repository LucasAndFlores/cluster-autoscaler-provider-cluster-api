.PHONY: test-e2e test-unit test-e2e-unit

SUITE_PATH ?= ./suites
ARTIFACTS ?= _artifacts

test-e2e: ## Run the local CAPI/Kubemark Ginkgo suite.
	go run github.com/onsi/ginkgo/v2/ginkgo --tags e2e -v --trace \
		--timeout 60m --output-dir $(ARTIFACTS) --junit-report=junit.xml $(SUITE_PATH)

test-unit: ## Run the environment helper tests without creating a cluster.
	go test ./pkg/environment/...

test-e2e-unit: test-unit ## Run the e2e environment unit tests without creating a cluster.
