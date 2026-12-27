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
TAG ?= $(shell sed -n 's/^appVersion: *"\{0,1\}\([^" ]*\).*/\1/p' charts/onp/Chart.yaml)
PLATFORM ?= linux/amd64
# Images the docker-* targets act on, and extra buildx flags for them.
IMAGES ?= onp-controller onp-wol-agent onp-shutdown-agent
BUILD_FLAGS ?=

# shutdown-agent needs the alpine runtime-privileged stage for nsenter; the
# other two take the default distroless stage.
TARGET_onp-shutdown-agent := --target runtime-privileged

# One buildx command per image. The blank line ends each recipe line.
define BUILDX
docker buildx build --platform $(PLATFORM) --build-arg BIN=$(1) $(TARGET_$(1)) $(BUILD_FLAGS) -t $(REGISTRY)/$(1):$(TAG) $(2) .

endef
BUILD_IMAGES = $(foreach image,$(IMAGES),$(call BUILDX,$(image),$(1)))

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
	$(call BUILD_IMAGES,--load)

.PHONY: docker-check
docker-check: ## Check that all three images build; keep and push nothing.
	$(call BUILD_IMAGES,--output type=cacheonly)

.PHONY: docker-push
docker-push: ## Build and push all three images (buildx --push).
	$(call BUILD_IMAGES,--push)
