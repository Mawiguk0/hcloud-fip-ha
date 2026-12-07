VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -s -w -X main.version=$(VERSION)

# renovate: datasource=go depName=github.com/golangci/golangci-lint/v2
GOLANGCI_LINT_VERSION ?= v2.15.0
GOLANGCI_LINT := bin/tools/$(GOLANGCI_LINT_VERSION)/golangci-lint

IMAGE ?= hcloud-fip-ha:dev
CHART := charts/hcloud-fip-ha

.PHONY: build test lint fmt image chart-lint e2e e2e-ha
build:
	CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)" -o bin/hcloud-fip-ha ./cmd/hcloud-fip-ha

test:
	go test -race ./...

# golangci-lint is built with the Go toolchain of this project (see go.mod): a binary built with an older Go
# version refuses to lint this code.
$(GOLANGCI_LINT):
	GOTOOLCHAIN=$$(go env GOVERSION) GOBIN=$(CURDIR)/$(dir $@) go install \
		github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_LINT_VERSION)

lint: $(GOLANGCI_LINT)
	$(GOLANGCI_LINT) run

fmt: $(GOLANGCI_LINT)
	$(GOLANGCI_LINT) fmt

image:
	docker build -t $(IMAGE) --build-arg VERSION=$(VERSION) .

chart-lint:
	helm lint $(CHART) --set floatingIPs.selector=role=ingress --set token.existingSecret=hcloud-fip-ha
	helm template hcloud-fip-ha $(CHART) --namespace kube-system \
		--set floatingIPs.selector=role=ingress --set token.existingSecret=hcloud-fip-ha \
		--set metrics.serviceMonitor.enabled=true --set metrics.prometheusRule.enabled=true >/dev/null
	@# The old name of health.checks must fail instead of being ignored: no health check would run.
	! helm template hcloud-fip-ha $(CHART) --set floatingIPs.selector=role=ingress \
		--set token.existingSecret=hcloud-fip-ha --set 'healthChecks={tcp://:443}' >/dev/null 2>&1

# End-to-end test in kind against a mock of the Hetzner Cloud API. Needs docker, kind, kubectl, helm and jq.
e2e:
	test/e2e/run.sh

# The same with three control-plane nodes: an API server dies together with the holder of the Floating IPs.
e2e-ha:
	test/e2e/run-ha.sh
