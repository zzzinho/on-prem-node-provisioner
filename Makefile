# ONP — On-Prem Node Provisioner
#
# controller-gen runs via Go's `tool` directive (go.mod), so it is pinned with
# the rest of the build and needs no separate install step.

.DEFAULT_GOAL := build

CONTROLLER_GEN := go tool controller-gen
CRD_DIR := config/crd/bases
# The chart ships its own copy of the CRDs (Helm installs charts/onp/crds/).
# make manifests keeps it byte-identical to CRD_DIR.
CHART_CRD_DIR := charts/onp/crds
RBAC_DIR := config/rbac

# Image coordinates: <REGISTRY>/<component>:<TAG>. TAG tracks the chart's
# appVersion (charts/onp/Chart.yaml) so a chart release and its images move
# together. Override either: make docker-push REGISTRY=... TAG=...
REGISTRY ?= ghcr.io/zzzinho
TAG ?= 0.8.6
PLATFORM ?= linux/amd64

# Per-image buildx flags. shutdown-agent needs the alpine runtime-privileged
# stage for nsenter; the other two take the default distroless stage.
define BUILDX
docker buildx build --platform $(PLATFORM) --build-arg BIN=$(1) $(2) -t $(REGISTRY)/$(1):$(TAG)
endef

.PHONY: generate
generate: ## Generate DeepCopy methods (zz_generated.deepcopy.go).
	$(CONTROLLER_GEN) object paths=./api/...

.PHONY: manifests
manifests: ## Generate CRD manifests (and the chart's copy) and the controller RBAC Role.
	$(CONTROLLER_GEN) crd paths=./api/... output:crd:dir=$(CRD_DIR)
	rm -f $(CHART_CRD_DIR)/*.yaml
	cp $(CRD_DIR)/*.yaml $(CHART_CRD_DIR)/
	$(CONTROLLER_GEN) rbac:roleName=onp-controller paths=./internal/controller/... output:rbac:dir=$(RBAC_DIR)

.PHONY: build
build: ## Compile all packages to check they build (no binaries are kept).
	go build ./...

.PHONY: test
test: ## Run all tests, including the CRD schema checks in their own module.
	go test ./...
	cd test/crdvalidation && go test ./...

.PHONY: fmt
fmt: ## Format all Go source.
	gofmt -w .

.PHONY: vet
vet: ## Run go vet.
	go vet ./...

.PHONY: docker-build
docker-build: ## Build all three images locally (buildx --load).
	$(call BUILDX,onp-controller,) --load .
	$(call BUILDX,onp-wol-agent,) --load .
	$(call BUILDX,onp-shutdown-agent,--target runtime-privileged) --load .

.PHONY: docker-push
docker-push: ## Build and push all three images (buildx --push).
	$(call BUILDX,onp-controller,) --push .
	$(call BUILDX,onp-wol-agent,) --push .
	$(call BUILDX,onp-shutdown-agent,--target runtime-privileged) --push .
