GO ?= go
CONTROLLER_GEN ?= $(shell $(GO) env GOPATH)/bin/controller-gen
CONTROLLER_GEN_VERSION ?= v0.20.0
ENVTEST ?= $(shell $(GO) env GOPATH)/bin/setup-envtest
ENVTEST_VERSION ?= release-0.24
ENVTEST_K8S_VERSION ?= 1.36.x
BIN ?= bin/bedrock
VERSION ?= dev
IMAGE ?= ghcr.io/cloudyfolks-io/bedrock:$(VERSION)
HELM ?= helm
CRANE ?= $(shell $(GO) env GOPATH)/bin/crane
CRANE_VERSION ?= v0.22.1
RELEASE_CONFIG ?= release/components.yaml
RELEASE_OPTIONAL ?=
PIN_DIGESTS ?=
BUNDLE_ARCH ?= amd64
K0S_VERSION ?=

.PHONY: plugin-binaries
.PHONY: build test lint generate crds envtest-assets e2e-kind e2e-init e2e-bundle e2e-authn e2e-tenant controller-gen release crane bundle binaries rbac local-ci ui

ui:
ifeq ($(UI_PREBUILT),1)
	test -f internal/authn/server/ui/dist/index.html
	test -f internal/proxy/ui/dist/index.html
else
	$(MAKE) ui-test
	$(MAKE) ui-build
endif

.PHONY: ui-test ui-build
ui-test:
	cd ui && pnpm install --frozen-lockfile && pnpm -r test && pnpm -r typecheck

ui-build:
	cd ui && pnpm install --frozen-lockfile && pnpm --filter login build && pnpm --filter panel build
	touch internal/authn/server/ui/dist/.keep
	touch internal/proxy/ui/dist/.keep

build: ui
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags "-X github.com/cloudyfolks-io/bedrock/internal/cli.Version=$(VERSION)" -o $(BIN) ./cmd/bedrock

binaries: ui
	for arch in amd64 arm64; do CGO_ENABLED=0 GOOS=linux GOARCH=$$arch $(GO) build -trimpath -ldflags "-X github.com/cloudyfolks-io/bedrock/internal/cli.Version=$(VERSION)" -o dist/bedrock-$(VERSION)-linux-$$arch ./cmd/bedrock; done

PLUGIN_PLATFORMS ?= linux-amd64 linux-arm64 darwin-amd64 darwin-arm64 windows-amd64 windows-arm64

plugin-binaries:
	for platform in $(PLUGIN_PLATFORMS); do os=$${platform%-*}; arch=$${platform#*-}; suffix=; if [ $$os = windows ]; then suffix=.exe; fi; CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch $(GO) build -trimpath -ldflags "-X github.com/cloudyfolks-io/bedrock/internal/plugin.Version=$(VERSION)" -o dist/kubectl-bedrock-$(VERSION)-$$platform$$suffix ./cmd/kubectl-bedrock || exit 1; done

test: envtest-assets
	KUBEBUILDER_ASSETS="$$($(ENVTEST) use $(ENVTEST_K8S_VERSION) -p path)" $(GO) test ./... -count=1 -timeout 45m

.PHONY: test-unit test-envtest release-from-build bundle-from-release
test-unit:
	bash hack/ci-test.sh unit

test-envtest: envtest-assets
	KUBEBUILDER_ASSETS="$$($(ENVTEST) use $(ENVTEST_K8S_VERSION) -p path)" bash hack/ci-test.sh envtest

lint:
	$(GO) vet ./...
	test -z "$$(gofmt -l .)"

controller-gen:
	@test -x $(CONTROLLER_GEN) || $(GO) install sigs.k8s.io/controller-tools/cmd/controller-gen@$(CONTROLLER_GEN_VERSION)

generate: controller-gen
	$(CONTROLLER_GEN) object paths=./api/...

crds: controller-gen
	$(CONTROLLER_GEN) crd paths=./api/... output:crd:artifacts:config=manifests/00-crds

envtest-assets:
	@test -x $(ENVTEST) || $(GO) install sigs.k8s.io/controller-runtime/tools/setup-envtest@$(ENVTEST_VERSION)
	@$(ENVTEST) use $(ENVTEST_K8S_VERSION) -p path >/dev/null

crane:
	@test -x $(CRANE) || $(GO) install github.com/google/go-containerregistry/cmd/crane@$(CRANE_VERSION)

e2e-kind: crds crane
	CRANE=$(CRANE) hack/e2e-kind.sh

e2e-init: build release
	hack/e2e-init.sh

release: build binaries
	$(MAKE) release-from-build

release-from-build:
	@command -v $(HELM) >/dev/null || { echo "helm is required"; exit 1; }
	$(BIN) release build --config $(RELEASE_CONFIG) --version $(VERSION) --image $(IMAGE) --out dist/release --helm $(HELM) --cache-dir dist/cache --binaries dist $(if $(RELEASE_OPTIONAL),--with $(RELEASE_OPTIONAL),) $(if $(PIN_DIGESTS),--pin-digests,) $(if $(K0S_VERSION),--k0s-version $(K0S_VERSION),)

rbac: build
	$(BIN) release rbac --release dist/release --out manifests/90-bedrock/operator-rbac.yaml

bundle: build release
	$(MAKE) bundle-from-release

bundle-from-release:
	$(BIN) bundle build --release dist/release --arch $(BUNDLE_ARCH) --out dist/bedrock-$(VERSION)-bundle-$(BUNDLE_ARCH).tar.zst --cache-dir dist/cache --bedrock-binary dist/bedrock-$(VERSION)-linux-$(BUNDLE_ARCH)

e2e-bundle: bundle
	BUNDLE=dist/bedrock-$(VERSION)-bundle-$(BUNDLE_ARCH).tar.zst hack/e2e-init.sh

e2e-authn: bundle crane
	CGO_ENABLED=0 $(GO) test -c -tags e2e -o dist/e2e-authn.test ./test/e2e/authn
	CGO_ENABLED=0 $(GO) build -o dist/e2e-kubectl-bedrock ./cmd/kubectl-bedrock
	CRANE=$(CRANE) hack/e2e-authn-images.sh
	BUNDLE=dist/bedrock-$(VERSION)-bundle-$(BUNDLE_ARCH).tar.zst hack/e2e-init.sh
	E2E_TEST=dist/e2e-authn.test hack/e2e-authn.sh

e2e-tenant: crane
	hack/e2e-release-config.sh release/components.yaml dist/components-e2e.yaml
	$(MAKE) bundle RELEASE_CONFIG=dist/components-e2e.yaml
	CGO_ENABLED=0 $(GO) test -c -tags e2e -o dist/e2e-tenant.test ./test/e2e/tenant
	CRANE=$(CRANE) hack/e2e-tenant-images.sh
	E2E_OSD_DEVICE=loop E2E_PROVIDER_NETWORK=public BUNDLE=dist/bedrock-$(VERSION)-bundle-$(BUNDLE_ARCH).tar.zst hack/e2e-init.sh
	E2E_TEST=dist/e2e-tenant.test hack/e2e-tenant.sh

local-ci:
	hack/local-ci.sh $(JOBS)
