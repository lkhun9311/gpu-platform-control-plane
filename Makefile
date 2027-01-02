# Image URL to use all building/pushing image targets
IMG ?= controller:latest
# The gateway is a separate process and a separate image, so it takes its own tag.
# Sharing IMG would overwrite the gateway with the controller's tag on every push.
GATEWAY_IMG ?= gateway:latest
# gpu-simulator is a third, independent process (a DaemonSet, not a Deployment), so it takes its own tag for the same reason.
GPU_SIMULATOR_IMG ?= gpu-simulator:latest
# benchharness stub-serve runs in-cluster as the backend the gateway-path evidence routes to, so it needs its own tag too.
BENCHHARNESS_IMG ?= benchharness:latest
# YEAR fills the YEAR placeholder in the boilerplate header.
# It is the year the generated files carry and not the clock's year, because CI compares the generated files with the committed ones.
# A year read from the clock changes them on the first of January.
YEAR ?= 2026

# Get the currently used golang install path (in GOPATH/bin, unless GOBIN is set)
ifeq (,$(shell go env GOBIN))
GOBIN=$(shell go env GOPATH)/bin
else
GOBIN=$(shell go env GOBIN)
endif

# CONTAINER_TOOL defines the container tool to be used for building images.
# Be aware that the target commands are only tested with Docker which is
# scaffolded by default. However, you might want to replace it to use other
# tools. (i.e. podman)
CONTAINER_TOOL ?= docker

# Setting SHELL to bash allows bash commands to be executed by recipes.
# Options are set to exit when a recipe line exits non-zero or a piped command fails.
SHELL = /usr/bin/env bash -o pipefail
.SHELLFLAGS = -ec

.PHONY: all
all: build

##@ General

# The help target prints out all targets with their descriptions organized
# beneath their categories. The categories are represented by '##@' and the
# target descriptions by '##'. The awk command is responsible for reading the
# entire set of makefiles included in this invocation, looking for lines of the
# file as xyz: ## something, and then pretty-format the target and help. Then,
# if there's a line with ##@ something, that gets pretty-printed as a category.
# More info on the usage of ANSI control characters for terminal formatting:
# https://en.wikipedia.org/wiki/ANSI_escape_code#SGR_parameters
# More info on the awk command:
# http://linuxcommand.org/lc3_adv_awk.php

.PHONY: help
help: ## Display this help.
	@awk 'BEGIN {FS = ":.*##"; printf "\nUsage:\n  make \033[36m<target>\033[0m\n"} /^[a-zA-Z_0-9-]+:.*?##/ { printf "  \033[36m%-15s\033[0m %s\n", $$1, $$2 } /^##@/ { printf "\n\033[1m%s\033[0m\n", substr($$0, 5) } ' $(MAKEFILE_LIST)

##@ Development

.PHONY: manifests
manifests: controller-gen ## Generate WebhookConfiguration, ClusterRole and CustomResourceDefinition objects.
	# The webhook output is redirected away from its default, which is config/webhook/manifests.yaml -- the file
	# the cluster actually gets, and which is hand-written because controller-gen cannot express a
	# namespaceSelector or the fully-qualified Service name this layout needs. Left at the default, every
	# `make test` overwrote the deployed configuration with a weaker one and then tested the result; CI was red
	# for exactly that reason. config/webhook/generated is what the markers say, and
	# TestHandWrittenWebhookMatchesTheMarkers keeps the two from disagreeing.
	"$(CONTROLLER_GEN)" rbac:roleName=manager-role crd webhook paths="./..." \
		output:crd:artifacts:config=config/crd/bases \
		output:webhook:artifacts:config=config/webhook/generated

.PHONY: generate
generate: controller-gen ## Generate code containing DeepCopy, DeepCopyInto, and DeepCopyObject method implementations.
	"$(CONTROLLER_GEN)" object:headerFile="hack/boilerplate.go.txt",year=$(YEAR) paths="./..."

.PHONY: fmt
fmt: ## Run go fmt against code.
	go fmt ./...

.PHONY: vet
vet: ## Run go vet against code.
	go vet ./...

.PHONY: test
test: manifests generate fmt vet setup-envtest ## Run tests.
# The assets path is resolved at RECIPE time and refused when empty, which is a different failure from the
# one setup-envtest above guards.
#
# This line used to expand `$(shell ...)` while the Makefile was being read -- a second, unretried call to
# the same downloader. When it failed, KUBEBUILDER_ASSETS became the empty string and the suite did not stop:
# internal/controller/suite_test.go falls back to getFirstFoundEnvTestBinaryDir, which returns the first
# directory under bin/k8s. The tests would then run against whatever version happened to be lying there, or
# report a confusing start failure, and neither reads as "the download did not happen".
	@ASSETS="$$("$(ENVTEST)" use $(ENVTEST_K8S_VERSION) --bin-dir "$(LOCALBIN)" -p path)"; \
	[ -n "$$ASSETS" ] || { echo "Error: envtest reported no assets path; refusing to run against whatever is in $(LOCALBIN)/k8s"; exit 1; }; \
	KUBEBUILDER_ASSETS="$$ASSETS" go test $(GO_TEST_FLAGS) $$(go list ./... | grep -v /e2e) -coverprofile cover.out

# TODO(user): To use a different vendor for e2e tests, modify the setup under 'tests/e2e'.
# The default setup assumes Kind is pre-installed and builds/loads the Manager Docker image locally.
# kubectl kuberc is disabled by default for test isolation; enable with:
# - KUBECTL_KUBERC=true
# CertManager is installed by default; skip with:
# - CERT_MANAGER_INSTALL_SKIP=true
KIND_CLUSTER ?= gpu-platform-control-plane-test-e2e
# In a recipe $$PPID is the make that runs it, so two runs in one checkout never read or remove each other's mark.
E2E_CREATED = $(LOCALBIN)/test-e2e-created-by-$$PPID

.PHONY: setup-test-e2e
setup-test-e2e: ## Set up a Kind cluster for e2e tests if it does not exist
	@command -v $(KIND) >/dev/null 2>&1 || { \
		echo "Kind is not installed. Please install Kind manually."; \
		exit 1; \
	}
	@# The mark says that this run made the cluster, so test-e2e leaves one it only reused.
	@# The name is matched whole, because a longer name that contains it is another cluster.
	@mkdir -p "$(LOCALBIN)" && rm -f "$(E2E_CREATED)"; \
	clusters="$$($(KIND) get clusters)" || { echo "Could not list the Kind clusters." >&2; exit 1; }; \
	if printf '%s\n' "$$clusters" | grep -qxF -- "$(KIND_CLUSTER)"; then \
		echo "Kind cluster '$(KIND_CLUSTER)' already exists. Skipping creation."; \
	else \
		echo "Creating Kind cluster '$(KIND_CLUSTER)'..."; \
		$(KIND) create cluster --name $(KIND_CLUSTER) && touch "$(E2E_CREATED)"; \
	fi

.PHONY: test-e2e
test-e2e: setup-test-e2e manifests generate fmt vet ## Run the e2e tests. Expected an isolated environment using Kind.
	KIND=$(KIND) KIND_CLUSTER=$(KIND_CLUSTER) go test -tags=e2e ./test/e2e/ -v -ginkgo.v
	@if [ -f "$(E2E_CREATED)" ]; then rm -f "$(E2E_CREATED)" && $(MAKE) cleanup-test-e2e; else \
		echo "Kind cluster '$(KIND_CLUSTER)' was there before this run, so it is left up."; fi

.PHONY: cleanup-test-e2e
cleanup-test-e2e: ## Tear down the Kind cluster used for e2e tests
	@$(KIND) delete cluster --name $(KIND_CLUSTER)

.PHONY: lint
lint: golangci-lint ## Run golangci-lint linter
	"$(GOLANGCI_LINT)" run

.PHONY: vulncheck
vulncheck: ## Fail on any known Go vulnerability the code can reach (text mode: JSON and SARIF exit 0 on findings)
# Text output on purpose: govulncheck's -format json and sarif succeed even when they report a reachable
# vulnerability, so a gate written with them could never fail. Exit 3 is "your code is affected".
	go run golang.org/x/vuln/cmd/govulncheck@$(GOVULNCHECK_VERSION) ./...

.PHONY: lint-fix
lint-fix: golangci-lint ## Run golangci-lint linter and perform fixes
	"$(GOLANGCI_LINT)" run --fix

.PHONY: lint-config
lint-config: golangci-lint ## Verify golangci-lint linter configuration
# `config verify` fetches its JSON schema over the network, so this target fails whenever
# golangci-lint.run is slow -- observed as a CI failure on a change that touched no Go code at all.
# Retry absorbs that, and only that: an actually invalid config fails all three attempts just as fast,
# because the schema loads and the validation is what rejects it. Still fails closed when the network
# never comes back, which is the right answer -- an unverified config is not a verified one.
	@for i in 1 2 3; do \
		"$(GOLANGCI_LINT)" config verify && exit 0; \
		echo "config verify attempt $$i failed; retrying in 5s"; \
		sleep 5; \
	done; \
	echo "config verify failed three times"; exit 1

##@ Build

.PHONY: build
build: manifests generate fmt vet ## Build manager binary.
	go build -o bin/manager cmd/main.go

.PHONY: run
run: manifests generate fmt vet ## Run a controller from your host.
	go run ./cmd/main.go

.PHONY: build-gateway
build-gateway: fmt vet ## Build gateway binary.
	go build -o bin/gateway ./cmd/gateway

.PHONY: run-gateway
run-gateway: fmt vet ## Run the gateway from your host.
	go run ./cmd/gateway

.PHONY: docker-build-gateway
docker-build-gateway: ## Build docker image with the gateway.
	$(CONTAINER_TOOL) build -t ${GATEWAY_IMG} -f Dockerfile.gateway .

.PHONY: docker-push-gateway
docker-push-gateway: ## Push docker image with the gateway.
	$(CONTAINER_TOOL) push ${GATEWAY_IMG}

.PHONY: build-platformctl
build-platformctl: fmt vet ## Build platformctl, the operations-ledger CLI.
	go build -o bin/platformctl ./cmd/platformctl

.PHONY: build-strandedrun
build-strandedrun: fmt vet ## Build strandedrun, the stranded-GPU placement study's instrument.
	go build -o bin/strandedrun ./cmd/strandedrun

.PHONY: build-gpu-simulator
build-gpu-simulator: fmt vet ## Build gpu-simulator binary.
	go build -o bin/gpu-simulator ./cmd/gpu-simulator

.PHONY: run-gpu-simulator
run-gpu-simulator: fmt vet ## Run the gpu-simulator from your host.
	go run ./cmd/gpu-simulator

.PHONY: docker-build-gpu-simulator
docker-build-gpu-simulator: ## Build docker image with gpu-simulator.
	$(CONTAINER_TOOL) build -t ${GPU_SIMULATOR_IMG} -f Dockerfile.gpu-simulator .

.PHONY: docker-push-gpu-simulator
docker-push-gpu-simulator: ## Push docker image with gpu-simulator.
	$(CONTAINER_TOOL) push ${GPU_SIMULATOR_IMG}

.PHONY: docker-build-benchharness
docker-build-benchharness: ## Build docker image with benchharness (entrypoint: stub-serve).
	$(CONTAINER_TOOL) build -t ${BENCHHARNESS_IMG} -f Dockerfile.benchharness .

# If you wish to build the manager image targeting other platforms you can use the --platform flag.
# (i.e. docker build --platform linux/arm64). However, you must enable docker buildKit for it.
# More info: https://docs.docker.com/develop/develop-images/build_enhancements/
.PHONY: docker-build
docker-build: ## Build docker image with the manager.
	$(CONTAINER_TOOL) build -t ${IMG} .

.PHONY: docker-push
docker-push: ## Push docker image with the manager.
	$(CONTAINER_TOOL) push ${IMG}

# PLATFORMS defines the target platforms for the manager image be built to provide support to multiple
# architectures. (i.e. make docker-buildx IMG=myregistry/mypoperator:0.0.1). To use this option you need to:
# - be able to use docker buildx. More info: https://docs.docker.com/build/buildx/
# - have enabled BuildKit. More info: https://docs.docker.com/develop/develop-images/build_enhancements/
# - be able to push the image to your registry (i.e. if you do not set a valid value via IMG=<myregistry/image:<tag>> then the export will fail)
# To adequately provide solutions that are compatible with multiple platforms, you should consider using this option.
PLATFORMS ?= linux/arm64,linux/amd64,linux/s390x,linux/ppc64le
.PHONY: docker-buildx
docker-buildx: ## Build and push docker image for the manager for cross-platform support
	# copy existing Dockerfile and insert --platform=${BUILDPLATFORM} into Dockerfile.cross, and preserve the original Dockerfile
	sed -e '1 s/\(^FROM\)/FROM --platform=\$$\{BUILDPLATFORM\}/; t' -e ' 1,// s//FROM --platform=\$$\{BUILDPLATFORM\}/' Dockerfile > Dockerfile.cross
	- $(CONTAINER_TOOL) buildx create --name gpu-platform-control-plane-builder
	$(CONTAINER_TOOL) buildx use gpu-platform-control-plane-builder
	@# The build's status is kept through the cleanup and returned: with a leading -, a failed build or push left the
	@# target green and no image published (codex audit, 2026-10-28). The builder's removal stays ignored, as it was,
	@# so that under -e its failure cannot skip the file's removal or replace the build's status (codex review).
	rc=0; $(CONTAINER_TOOL) buildx build --push --platform=$(PLATFORMS) --tag ${IMG} -f Dockerfile.cross . || rc=$$?; \
	$(CONTAINER_TOOL) buildx rm gpu-platform-control-plane-builder || true; \
	rm Dockerfile.cross; \
	exit $$rc

.PHONY: build-installer
build-installer: manifests generate kustomize ## Generate a consolidated YAML with CRDs and deployment.
	mkdir -p dist
	cd config/manager && "$(KUSTOMIZE)" edit set image controller=${IMG}
	"$(KUSTOMIZE)" build config/default > dist/install.yaml

##@ Deployment

ifndef ignore-not-found
  ignore-not-found = false
endif

.PHONY: install
install: manifests kustomize ## Install CRDs into the K8s cluster specified in ~/.kube/config.
	@out="$$( "$(KUSTOMIZE)" build config/crd 2>/dev/null || true )"; \
	if [ -n "$$out" ]; then echo "$$out" | "$(KUBECTL)" apply -f -; else echo "No CRDs to install; skipping."; fi

.PHONY: uninstall
uninstall: manifests kustomize ## Uninstall CRDs from the K8s cluster specified in ~/.kube/config. Call with ignore-not-found=true to ignore resource not found errors during deletion.
	@out="$$( "$(KUSTOMIZE)" build config/crd 2>/dev/null || true )"; \
	if [ -n "$$out" ]; then echo "$$out" | "$(KUBECTL)" delete --ignore-not-found=$(ignore-not-found) -f -; else echo "No CRDs to delete; skipping."; fi

.PHONY: deploy
deploy: manifests kustomize ## Deploy controller to the K8s cluster specified in ~/.kube/config.
	cd config/manager && "$(KUSTOMIZE)" edit set image controller=${IMG}
	"$(KUSTOMIZE)" build config/default | "$(KUBECTL)" apply -f -

.PHONY: undeploy
undeploy: kustomize ## Undeploy controller from the K8s cluster specified in ~/.kube/config. Call with ignore-not-found=true to ignore resource not found errors during deletion.
	"$(KUSTOMIZE)" build config/default | "$(KUBECTL)" delete --ignore-not-found=$(ignore-not-found) -f -

##@ Dependencies

## Location to install dependencies to
LOCALBIN ?= $(shell pwd)/bin
$(LOCALBIN):
	mkdir -p "$(LOCALBIN)"

## Tool Binaries
KUBECTL ?= kubectl
KIND ?= kind
KUSTOMIZE ?= $(LOCALBIN)/kustomize
CONTROLLER_GEN ?= $(LOCALBIN)/controller-gen
ENVTEST ?= $(LOCALBIN)/setup-envtest
GOLANGCI_LINT = $(LOCALBIN)/golangci-lint
GO_MOD_VERSION = $(shell awk '/^go [0-9]/{print $$2}' go.mod)
TERRAFORM = $(LOCALBIN)/terraform
ACTIONLINT = $(LOCALBIN)/actionlint
PROMTOOL = $(LOCALBIN)/promtool

## Tool Versions
KUSTOMIZE_VERSION ?= v5.8.1
CONTROLLER_TOOLS_VERSION ?= v0.20.1

#ENVTEST_VERSION is the version of controller-runtime release branch to fetch the envtest setup script (i.e. release-0.20)
ENVTEST_VERSION ?= $(shell v='$(call gomodver,sigs.k8s.io/controller-runtime)'; \
  [ -n "$$v" ] || { echo "Set ENVTEST_VERSION manually (controller-runtime replace has no tag)" >&2; exit 1; }; \
  printf '%s\n' "$$v" | sed -E 's/^v?([0-9]+)\.([0-9]+).*/release-\1.\2/')

#ENVTEST_K8S_VERSION is the version of Kubernetes to use for setting up ENVTEST binaries (i.e. 1.31)
ENVTEST_K8S_VERSION ?= $(shell v='$(call gomodver,k8s.io/api)'; \
  [ -n "$$v" ] || { echo "Set ENVTEST_K8S_VERSION manually (k8s.io/api replace has no tag)" >&2; exit 1; }; \
  printf '%s\n' "$$v" | sed -E 's/^v?[0-9]+\.([0-9]+).*/1.\1/')

GOLANGCI_LINT_VERSION ?= v2.14.0
GOVULNCHECK_VERSION ?= v1.8.0
# Kept equal to TF_VERSION in the infra workflows on purpose, and TestTerraformVersionAgreesEverywhere fails
# when it drifts. It drifted once already: this line sat at 1.9.8 while the roots moved to
# `required_version = ">= 1.10"` for use_lockfile, and `make infra-validate` refused every root in CI.
TERRAFORM_VERSION ?= 1.16.0
# From the release's terraform_$(TERRAFORM_VERSION)_SHA256SUMS; a version bump changes both lines.
TERRAFORM_SHA256 ?= 41d05b927aa174f15d1228c4eba832a323b716c68b415ef5a00179f46cc602d3
ACTIONLINT_VERSION ?= v1.7.7
# The release tarball's sha256, from that release's sha256sums.txt, so a replaced asset fails the download.
PROMETHEUS_VERSION ?= 2.55.1
PROMETHEUS_SHA256 ?= 19700bdd42ec31ee162e4079ebda4cd0a44432df4daa637141bdbea4b1cd8927
.PHONY: kustomize
kustomize: $(KUSTOMIZE) ## Download kustomize locally if necessary.
$(KUSTOMIZE): $(LOCALBIN)
	$(call go-install-tool,$(KUSTOMIZE),sigs.k8s.io/kustomize/kustomize/v5,$(KUSTOMIZE_VERSION))

.PHONY: controller-gen
controller-gen: $(CONTROLLER_GEN) ## Download controller-gen locally if necessary.
$(CONTROLLER_GEN): $(LOCALBIN)
	$(call go-install-tool,$(CONTROLLER_GEN),sigs.k8s.io/controller-tools/cmd/controller-gen,$(CONTROLLER_TOOLS_VERSION))

.PHONY: setup-envtest
setup-envtest: envtest ## Download the binaries required for ENVTEST in the local bin directory.
# The binaries are fetched from a GitHub release, so this target fails whenever that download does --
# observed as `504 Gateway Timeout` on a change that touched no Go code at all, in a run that died in 1m54s
# having executed no test. The same commit's other run, started two seconds apart, downloaded fine.
#
# Retry absorbs that, and only that, which is the argument lint-config already makes for its own three
# attempts: a version that genuinely does not exist fails all three just as fast, because the request
# completes and the answer is what rejects it. Still fails closed when the network never comes back -- a
# test suite whose binaries were never downloaded is not a passing test suite.
	@echo "Setting up envtest binaries for Kubernetes version $(ENVTEST_K8S_VERSION)..."
	@for i in 1 2 3; do \
		"$(ENVTEST)" use $(ENVTEST_K8S_VERSION) --bin-dir "$(LOCALBIN)" -p path && exit 0; \
		echo "envtest download attempt $$i failed; retrying in 5s"; \
		sleep 5; \
	done; \
	echo "Error: Failed to set up envtest binaries for version $(ENVTEST_K8S_VERSION) after three attempts."; \
	exit 1

.PHONY: envtest
envtest: $(ENVTEST) ## Download setup-envtest locally if necessary.
$(ENVTEST): $(LOCALBIN)
	$(call go-install-tool,$(ENVTEST),sigs.k8s.io/controller-runtime/tools/setup-envtest,$(ENVTEST_VERSION))

.PHONY: golangci-lint
golangci-lint: $(GOLANGCI_LINT) ## Download golangci-lint locally if necessary.
$(GOLANGCI_LINT): $(LOCALBIN)
	$(call go-install-tool,$(GOLANGCI_LINT),github.com/golangci/golangci-lint/v2/cmd/golangci-lint,$(GOLANGCI_LINT_VERSION))
# The plugin build must use the Go version this module targets. Left alone it follows golangci-lint's
# own go.mod (go 1.25) and produces a binary that then refuses to read this repo's config -- "the Go
# language version (go1.25) used to build golangci-lint is lower than the targeted Go version (1.26.0)".
# CI never sees this because setup-go's go-version-file: go.mod already pins the toolchain there, so it
# is a local-only failure that looks like a broken config rather than a broken build.
#
# GOTOOLCHAIN=local is not enough; the version has to be named. It is read from go.mod rather than
# written here, because a Go version repeated in two places is exactly the drift this repo keeps
# getting caught by -- bumping go.mod alone would silently rebuild the wrong linter.
	@test -f .custom-gcl.yml && { \
		echo "Building custom golangci-lint with plugins (go$(GO_MOD_VERSION))..." && \
		GOTOOLCHAIN=go$(GO_MOD_VERSION) $(GOLANGCI_LINT) custom --destination $(LOCALBIN) --name golangci-lint-custom && \
		mv -f $(LOCALBIN)/golangci-lint-custom $(GOLANGCI_LINT); \
	} || true

# go-install-tool will 'go install' any package with custom target and name of binary, if it doesn't exist
# $1 - target path with name of binary
# $2 - package url which can be installed
# $3 - specific version of package
define go-install-tool
@[ -f "$(1)-$(3)" ] && [ "$$(readlink -- "$(1)" 2>/dev/null)" = "$(1)-$(3)" ] || { \
set -e; \
package=$(2)@$(3) ;\
echo "Downloading $${package}" ;\
rm -f "$(1)" ;\
GOBIN="$(LOCALBIN)" go install $${package} ;\
mv "$(LOCALBIN)/$$(basename "$(1)")" "$(1)-$(3)" ;\
} ;\
ln -sf "$$(realpath "$(1)-$(3)")" "$(1)"
endef

define gomodver
$(shell go list -m -f '{{if .Replace}}{{.Replace.Version}}{{else}}{{.Version}}{{end}}' $(1) 2>/dev/null)
endef

.PHONY: terraform
terraform: $(TERRAFORM) ## Download terraform locally if necessary.
$(TERRAFORM): $(LOCALBIN)
	@# The version is checked, not just the file's existence. A cached binary from an earlier pin is the same
	@# defect as a stale pin and hides behind the same `test -x`: bumping TERRAFORM_VERSION to 1.16.0 left an
	@# existing bin/terraform at 1.9.8, so `make infra-validate` kept refusing every root locally while CI --
	@# which starts with an empty bin/ -- passed.
	@"$(TERRAFORM)" version 2>/dev/null | head -1 | grep -qx "Terraform v$(TERRAFORM_VERSION)" || { \
		set -e; \
		echo "Downloading terraform $(TERRAFORM_VERSION)"; \
		curl -fsSL "https://releases.hashicorp.com/terraform/$(TERRAFORM_VERSION)/terraform_$(TERRAFORM_VERSION)_linux_amd64.zip" -o "$(LOCALBIN)/terraform.zip"; \
		echo "$(TERRAFORM_SHA256)  $(LOCALBIN)/terraform.zip" | sha256sum -c --quiet -; \
		unzip -o "$(LOCALBIN)/terraform.zip" -d "$(LOCALBIN)" >/dev/null; \
		rm -f "$(LOCALBIN)/terraform.zip"; \
	}

.PHONY: promtool
promtool: $(PROMTOOL) ## Download promtool locally if necessary.
$(PROMTOOL): $(LOCALBIN)
	@# The version is checked, not just the file's existence, for the reason terraform's is.
	@"$(PROMTOOL)" --version 2>/dev/null | head -1 | grep -q "^promtool, version $(PROMETHEUS_VERSION) " || { \
		set -e; \
		echo "Downloading promtool $(PROMETHEUS_VERSION)"; \
		tgz="$(LOCALBIN)/prometheus.tar.gz"; \
		curl -fsSL "https://github.com/prometheus/prometheus/releases/download/v$(PROMETHEUS_VERSION)/prometheus-$(PROMETHEUS_VERSION).linux-amd64.tar.gz" -o "$$tgz"; \
		echo "$(PROMETHEUS_SHA256)  $$tgz" | sha256sum -c --quiet -; \
		tar -xzf "$$tgz" -C "$(LOCALBIN)" --strip-components=1 "prometheus-$(PROMETHEUS_VERSION).linux-amd64/promtool"; \
		rm -f "$$tgz"; \
	}

.PHONY: gateway-monitoring
gateway-monitoring: promtool ## Check the gateway's alert rules with promtool, and run their firing and resolved tests.
	PROMTOOL="$(PROMTOOL)" ./hack/check-gateway-monitoring.sh

.PHONY: monitoring
monitoring: promtool gateway-monitoring ## Check every alert rule file, the rule tests and both dashboards.
	@# These three checks existed and no target or workflow ran them, so a renamed metric or a broken GPU alert
	@# expression reached main with every gate green.
	PROMTOOL="$(PROMTOOL)" ./hack/check-gpu-monitoring.sh
	@# The dashboard is named, so a DASH left in the environment cannot point this check at another file.
	DASH=config/prometheus/operator_dashboard.json PROMTOOL="$(PROMTOOL)" ./hack/check-dashboard.sh
	@# PROM is cleared, so the rules check asks no running Prometheus and the gate stays offline.
	env -u PROM PROMTOOL="$(PROMTOOL)" ./hack/check-prometheus-rules.sh
	@# A check that is wired in and cannot fail is the state this target replaces, so each one is broken once.
	PROMTOOL="$(PROMTOOL)" bash hack/test/check-monitoring-gate.sh
	@# The evidence verifiers' self-tests passed on any refusal, and nothing ran them either.
	bash hack/test/check-evidence-self-tests.sh

# A second prerequisite line and not an edit of the long one below, which open pull requests also change.
infra-validate: monitoring

.PHONY: gitops-monitoring
gitops-monitoring: kustomize ## Check by rendering that the operator Argo CD deploys can be scraped and that no Application path renders into the placeholder namespace.
	@# hack/check-webhook-overlay.sh ran from no target, and had stopped starting once the render outgrew one argument.
	@# This runs it for both overlays, and holds the GitOps operator to the manager and metrics Service of config/default.
	KUSTOMIZE="$(KUSTOMIZE)" bash hack/test/check-gitops-monitoring.sh

.PHONY: actionlint
actionlint: $(ACTIONLINT) ## Download actionlint locally if necessary.
$(ACTIONLINT): $(LOCALBIN)
	$(call go-install-tool,$(ACTIONLINT),github.com/rhysd/actionlint/cmd/actionlint,$(ACTIONLINT_VERSION))

.PHONY: infra-fmt
infra-fmt: terraform ## Check Terraform formatting under infra/aws.
	"$(TERRAFORM)" fmt -check -recursive infra/aws

.PHONY: shell-check
shell-check: ## Parse every shell script under hack/, oss/ and .githooks/.
	@# Nothing checked these until 2026-09-22, and hack/gpu-session.sh is the one wrapper that spends money.
	@# `bash -n` is a parse, not a lint -- it will not find an unquoted expansion -- but it does catch the
	@# edit that leaves a block unterminated, which is the failure that would surface on a rented card.
	@# hack/test/ is in the glob because the harness that guards the paid runners was not guarded itself.
	@#
	@# characterize.sh is 43 KB and the recording stub is 20 KB, and neither was parse-checked -- so an edit
	@# that left a block unterminated in the very thing `make spot-lifecycle` depends on would have been found
	@# by running it, not by this. The stubs have no .sh suffix, so they are named rather than globbed.
	@# The closing line says what it checked rather than "every script", which this cannot know: it is a
	@# named list, and a script added outside it is still unchecked.
	@#
	@# The user-data goldens are in the list because they are the exact bytes sent to a rented instance.
	@#
	@# A golden that no longer parses means the next paid run boots a machine that dies in cloud-init, and
	@# nothing here would have said so. collapse.py is checked too -- the harness shells out to it for every
	@# transcript, so a syntax error there fails every suite for a reason that looks like a behaviour change.
	@# hack/test/teardown-replay/ is named because the glob stops at hack/test/*.sh and that directory is one
	@# level deeper. Proved by breaking replay.sh deliberately on 2026-09-30: the gate stayed green, so the
	@# tool written to verify the teardown classifier was itself unverified. Its aws stub is named for the same
	@# reason hack/test/spot-lifecycle/bin/aws is -- a stub with a syntax error answers nothing and every
	@# scenario then reads as "no residue", which is a false pass on the one question the replay asks.
	@# hack/meter-replicas/ and hack/e2e-kind/ are named because a paid session runs both on its cluster, and neither
	@# was in the list when the kind studies' first paid run ended as no result on 2026-12-29.
	@fail=0; for f in hack/*.sh hack/lib/*.sh hack/test/*.sh hack/test/spot-lifecycle/*.sh \
		hack/test/spot-lifecycle/bin/aws hack/test/spot-lifecycle/bin/git hack/test/spot-lifecycle/bin/sleep \
		hack/test/spot-lifecycle/golden/*/user-data*.sh \
		hack/test/teardown-replay/*.sh hack/test/teardown-replay/bin/aws \
		hack/eks-serve/holdcap-study/*.sh hack/eks-serve/prefix-route-study/*.sh hack/eks-integration/*.sh hack/slurm-ec2/*.sh hack/slurm-ec2/gpuhc-ec2.sh hack/slurm-ec2/rehearsal-nvidia-smi hack/reclaim-oracle/*.sh hack/meter-replicas/*.sh hack/e2e-kind/*.sh \
		oss/*/*/*.sh .githooks/*.sh .githooks/commit-msg .githooks/pre-push; do \
		[ -f "$$f" ] || continue; \
		bash -n "$$f" || { echo "shell-check: $$f does not parse" >&2; fail=1; }; \
	done; \
	for f in hack/test/spot-lifecycle/*.py hack/serving-stub/*.py hack/serving-release/*.py hack/eks-serve/holdcap-study/*.py hack/eks-serve/prefix-route-study/*.py \
		experiments/distributed-partial-placement/*.py experiments/cpu-ddp/*.py \
		experiments/multi-pod-ddp/*.py experiments/gateway-replica-limit/*.py experiments/mlops-lineage/*.py experiments/mlops-w2/*.py hack/slurm-ec2/*.py hack/test/slurm-ec2/aws hack/billing-e2e-kind/*.py hack/eks-integration/*.py \
		oss/*/*/*.py; do \
		[ -f "$$f" ] || continue; \
		python3 -m py_compile "$$f" || { echo "shell-check: $$f does not compile" >&2; fail=1; }; \
	done; \
	if [ "$$fail" != "0" ]; then exit 1; fi; \
	echo "shell-check: every listed shell script parses and every harness python file compiles"

.PHONY: scorer-tests
scorer-tests: ## Run the study scorers' own tests, which pin what each published verdict reads.
	@# Both suites existed and nothing ran them: compiling a scorer says it parses, not that its rules read their input.
	cd hack/eks-serve/holdcap-study && python3 -m unittest test_score
	cd hack/eks-serve/prefix-route-study && python3 -m unittest test_score
	cd hack/sched-policy && python3 -m unittest test_score test_defect
	@# The trainer's tests need torch and are skipped without it; its file says how to run them in the training image.
	cd hack/sched-policy/gpu && python3 -m unittest test_gpu test_drive test_train
	python3 -m unittest experiments/distributed-partial-placement/test_analyze.py
	python3 -m unittest experiments/multi-pod-ddp/test_analyze.py
	python3 -m unittest experiments/multi-gpu-throughput/test_analyze.py
	python3 -m unittest experiments/gateway-replica-limit/test_score.py
	python3 -m unittest hack/gateway-ha/test_score.py
	python3 -m unittest hack/weighted-release/test_check.py
	python3 -m unittest hack/gateway-ha/test_replica_memory_score.py
	python3 -m unittest experiments/gateway-held-memory/test_summarize.py
	python3 -m unittest experiments/otel-collector-fault/test_score.py
	python3 -m unittest experiments/otel-collector-fault/test_score.py experiments/otel-collector-fault/test_render.py experiments/otel-collector-fault/test_log_pattern.py
	cd experiments/gateway-sustained-capacity && python3 -m unittest test_ladder
	cd experiments/gpu-observability-timeline && python3 -m unittest test_timeline
	python3 -m unittest experiments/mlops-lineage/test_score.py
	python3 -m unittest experiments/checkpoint-resume/test_score.py
	python3 -m unittest hack/slo-autoscaling/test_analyze.py
	cd hack/gie-epp && python3 -m unittest test_score
	python3 -m unittest hack/serving-release/test_check_summary.py hack/serving-release/test_smoke.py
	python3 -m unittest hack/eks-serve/gpu-case/test_score_routing.py
	python3 -m unittest hack/eks-integration/test_judge_trace.py hack/eks-integration/test_judge_ha.py hack/eks-integration/test_judge_linger.py hack/eks-integration/test_judge_redis.py hack/eks-integration/test_client_keeps_up.py hack/eks-integration/test_engine_render.py
	@# The billing fault harness's scorers and its long-stream check; the last builds cmd/benchharness, so it runs here, where Go is set up.
	cd hack/billing-e2e-kind && python3 -m unittest test_long_streams test_repeat test_score_cells test_summarize_reps test_expect_class test_kept_set test_real_engine
	@# Each mutant removes one rule of the billing scorers or one stop of the paid plan, and the tests must catch every one.
	python3 hack/billing-e2e-kind/mutate.py
	python3 -m unittest hack/eks-serve/gpu-case/test_score_routing.py hack/eks-serve/gpu-case/test_score_triton_isolate.py \
		hack/eks-serve/gpu-case/test_bench_client_patch.py hack/eks-serve/gpu-case/test_score_triton.py
	@# W2's split rules, parser, metrics and gate need no third-party package, so they run here with the rest.
	python3 -m unittest experiments/mlops-w2/test_data.py experiments/mlops-w2/test_evaluate.py experiments/mlops-w2/test_prompt.py experiments/mlops-w2/test_gate.py

.PHONY: w2-control
w2-control: ## Run the W2 TF-IDF control's tests in a throwaway environment built from experiments/mlops-w2/requirements.txt.
	@# The only W2 tests that need third-party packages; everything else in experiments/mlops-w2 runs under scorer-tests.
	@# python3 -m venv where the system has it (CI), uv where it does not. A failed python3 -m venv leaves a half-made
	@# environment with a python and no packages, and the first version of this target ran the tests in it; uv therefore
	@# recreates the directory, and every step exits on failure instead of sitting inside an && chain set -e ignores.
	@set -e; d=$$(mktemp -d); trap 'rm -rf "$$d"' EXIT; \
	if python3 -m venv "$$d" >/dev/null 2>&1; then \
		"$$d/bin/pip" install -q -r experiments/mlops-w2/requirements.txt || { echo "w2-control: pip install failed" >&2; exit 1; }; \
	else \
		uv venv -q --clear "$$d" || { echo "w2-control: neither python3 -m venv nor uv could make an environment" >&2; exit 1; }; \
		VIRTUAL_ENV="$$d" uv pip install -q -r experiments/mlops-w2/requirements.txt || { echo "w2-control: uv pip install failed" >&2; exit 1; }; \
	fi; \
	"$$d/bin/python" -c "import sklearn" || { echo "w2-control: the environment has no scikit-learn" >&2; exit 1; }; \
	"$$d/bin/python" -m unittest experiments/mlops-w2/test_tfidf.py

.PHONY: reclaim-oracle
reclaim-oracle: ## Compare the deployed Kueue release with an exhaustive search on 500 seeded clusters, and replay the saved disagreements.
	hack/reclaim-oracle/check.sh

.PHONY: sweeper-tests
sweeper-tests: terraform ## Run the termination sweeper's tests, which pin what it terminates and that a refusal fails the invocation.
	@# The suite existed and nothing ran it, so its refusal test could not catch a sweeper that hid AccessDenied.
	python3 -m unittest infra/aws/bootstrap/sweeper/test_sweeper.py
	@# The session reaper deletes a cluster on a lease's word, so what it deletes and what it refuses are pinned the same way.
	python3 -m unittest infra/aws/bootstrap/reaper/test_reaper.py
	@# Both live in the bootstrap root, and a runbook destroyed that root at its end and again from its kill switch.
	bash hack/test/check-bootstrap-is-kept.sh
	@# The CI roles held account-wide managed policies, and nothing would have said if one came back.
	TERRAFORM="$(TERRAFORM)" bash hack/test/check-ci-policies.sh

.PHONY: workload-tests
workload-tests: ## Run train.py's backend and device selection tests and experiment C's bench arithmetic, without torch or a GPU.
	python3 -m unittest experiments/cpu-ddp/test_train.py
	python3 -m unittest experiments/multi-gpu-throughput/test_allreduce_bench.py experiments/multi-gpu-throughput/test_ddp_step_bench.py
	@# Kept here and not on the long harness line, which open pull requests also change.
	@# Seven cluster probes acted on whatever kubectl context was current, and nothing ran them against a stub.
	bash hack/test/check-probes-name-their-cluster.sh
	@# The build stages that the legacy builder leaves filled a disk, because nothing removed them.
	bash hack/test/check-build-stages.sh

.PHONY: session-refusals
session-refusals: ## Check what gpu-session.sh refuses before it spends anything.
	@# bash -n cannot see a deleted guard, and deleting all three left every other check green.
	./hack/gpu-session-refusals-test.sh
	@# Three runners recorded a lost launch they had just terminated as nothing launched, and no test ran their cleanup.
	bash hack/test/check-lost-launch-record.sh
	@# The README count gate took a skipped test for an executed one, and only the real suite ever reached it.
	bash hack/test/check-control-api-test-count.sh
	@# Two more runners had the same kind of test and no target ran it; both drive their session against a fake aws.
	bash hack/gpu-kit-session-test.sh
	bash hack/version-readiness-session-test.sh

.PHONY: session-manifest
session-manifest: ## Check that a campaign leaves an attempt history.
	@# Deleting the whole manifest block left every other check green, refusals test included.
	./hack/gpu-session-manifest-test.sh
	@# A deadline registered just before a later step failed was left behind, and the teardown then counted it as a leftover.
	bash hack/test/check-gpu-deadline-is-released.sh

.PHONY: spot-lifecycle
spot-lifecycle: kustomize ## Replay every paid runner against recording stubs and diff the call transcripts.
	@# Four golden suites existed and nothing ran them, which is how the thing they guard came back.
	@#
	@# They pin the parts of a paid session that spend money when they break -- launch arguments, zone retry,
	@# stale completion markers, teardown -- and two rounds of review found defects inside them that had been
	@# green for days: a suite whose every m5c golden ended `exit 1`, a trap assertion that accepted the bug it
	@# was rewritten for, a `shutting-down` branch no scenario executed. Every one of those was found by hand.
	@#
	@# Safe in CI and asserted to be: the runners are driven with hack/test/spot-lifecycle/bin/{aws,sleep}
	@# first on PATH, so no API is reached and no instance can launch. Checked by hiding docker, kind, aws,
	@# kubectl, helm and terraform behind exit-127 shims -- all four suites stay green -- and again on a PATH
	@# of /usr/bin:/bin plus Go. About 90 seconds for the four.
	@# One scenario cannot start a runner twice, and a second run into the first run's directory is what this pins.
	bash hack/test/check-run-collects-only-its-own.sh
	@fail=0; for t in hack/m5b-scheduler-microtest.sh hack/m5b-price-of-protection.sh \
		hack/m5c-gpu-session.sh hack/queuelab-gpu-session.sh; do \
		TARGET="$$t" ./hack/test/spot-lifecycle/characterize.sh || fail=1; \
	done; \
	if [ "$$fail" != "0" ]; then echo "spot-lifecycle: a runner's recorded behaviour changed" >&2; exit 1; fi
	@# The transcripts pin that the bucket calls name an owner, and this pins what the helpers do with a wrong one.
	bash hack/test/check-session-secrets-and-bucket.sh
	@# The goldens pin the bring-up's text, not whether it works: they held a sed that matched no line of the file it edits.
	@# This runs the queuelab runner's repointing block against the committed kustomization and renders the result.
	KUSTOMIZE="$(KUSTOMIZE)" bash hack/test/check-queuelab-repoint.sh

HARNESS_SHARD := $(if $(filter command line,$(origin SHARD)),$(SHARD))
HARNESS_LIST := $(if $(filter command line,$(origin LIST)),$(LIST))

.PHONY: harness-check
harness-check: terraform kustomize ## Run the self-contained test harnesses under hack/test/ that need no cluster.
	@# Seven harnesses live under hack/test/ and, until now, nothing ran any of them but the spot-lifecycle
	@# driver. README.md rests its claim of coverage on two of them, so the repository's own account of what
	@# it checks depended on scripts no gate executed -- the same shape `make spot-lifecycle` was added to close.
	@#
	@# Only the ones that are genuinely self-contained are here. Each lays out its own state in a mktemp
	@# directory and cleans it up, and needs no cluster, no card, no credentials and no third-party Python.
	@#
	@# The first two finish in about two seconds together. check-matrix-plan-refusals.sh is slower -- it
	@# builds cmd/benchharness and then generates every planned cell's trace for five plans -- and that is
	@# stated rather than hidden, because the thing it pins is a refusal that must arrive before a paid run
	@# and the alternative was no gate at all. It is bounded: no network, no retries, no waiting on a port.
	@#
	@# check-ladder-refusals.sh is NOT here, and the reason is worth writing down rather than calling it slow:
	@# it passes 28 checks and then stops at step 9, which runs `benchharness replay --target
	@# http://127.0.0.1:1`. Nothing listens on port 1, so that call hangs on connection retries rather than
	@# computing anything. Its header's "no cluster and no card" is true; its runtime is unbounded. Putting it
	@# in a CI gate would hang the build, and a gate that hangs gets deleted rather than fixed.
	@#
	@# The rehearse-* scripts build a real kind cluster and do not belong in a CI gate at all.
	@#
	@# check-fragmentation-collector.sh takes about 50 s, almost all of it fragmentation.sh's own fixed sleeps, and
	@# is bounded the same way: every cluster call is a stub.
	@#
	@# check-stranded-v2-order.sh redraws the second stranded campaign's blocks from its seed, in well under a second.
	@#
	@# check-mps-journal.sh builds benchharness and judges every journal it writes with the real classifier, so the
	@# MPS session's writer and reader are checked against each other rather than each against a copy.
	@# check-mps-capability-lib.sh does the same for the B0 to B3 instruments, with kubectl a stub answering from rules.
	@# check-mps-capability-session.sh runs the paid session's runner against a stub aws from a throwaway commit of the
	@# tree; it builds the binaries once per case, so it takes a few minutes.
	@# check-mig-probe-instance.sh runs the g7e MIG probe's instance side against a stub nvidia-smi, and
	@# check-mig-probe-session.sh runs its laptop side against a stub aws from a throwaway commit; both take seconds.
	@# check-mps-overlay.sh renders the real MPS overlay, which the kind rehearsal replaces with a simulator, and checks its
	@# mounts against the device plugin's own contract at the pinned tag. It and check-mps-capability-lib.sh render with the
	@# kustomize this target provisions, and read YAML with PyYAML, which this target does not install: like
	@# hack/check-prometheus-rules.sh and the stranded campaigns, they fail on its absence rather than skip (codex, review
	@# of bb7de393).
	@# check-restart-session.sh runs the distributed restart session's refusals against stubs from a throwaway commit, its
	@# library against stubs, and its scorer over generated runs, in about ten seconds.
	@# check-argo-revert-drill.sh judges fixture runs of the GitOps revert drill and runs its refusals against stubs, in about a second;
	@# the drill itself builds a kind cluster and is hack/argo-revert-drill.sh, outside any gate.
	@# check-release-study.sh checks that the hold-cap study's namespace is archived and gone before the integration phases run.
	@# check-eks-integration-phase-runner.sh runs the integration runner's phase loop, its timeout diagnostics and sealing on stand-in phases, in about 10 s.
	@# check-integration-only-session.sh checks the integration-only gate and after hook with local stand-ins.
	@# check-grpc-tls-deployers.sh checks that every script that applies the control API or billing makes the certificate and
	@# the CA their Pods mount, and that hack/lib/grpc-tls.sh issues what they need, in about a second.
	@# check-gitops-apply-revision.sh runs the runbook's apply against a stub cluster that is behind main, in a few seconds.
	@# check-record-deployment.sh runs the scripts that move the deploy branch against scratch bare repositories, in about
	@# ten seconds, and renders the real manifests with the kustomize this target provisions.
	@# check-tenant-boundary.sh re-scores the archived kind run of the tenant boundary and turns each of its checks into the
	@# opposite outcome once; the run itself needs a cluster and is hack/tenant-boundary/run.sh, outside any gate.
	@#
	@# The loop below only collects the list, and hack/infra-shards.py runs it, so the list line stays the one place a harness is added.
	@# The runner prints each script's wall time, because one serial loop of 92 scripts hid which of them were slow.
	@# SHARD=i/n runs one share of the list, split by the seconds in hack/harness-weights.tsv, and LIST=1 names the share and runs nothing.
	@# Both are read from the command line only, so a SHARD left in the environment cannot make a workstation run a part and call it the whole.
	@fail=0; for t in hack/test/check-phase-supervisor.sh hack/test/check-restart-session.sh hack/test/check-restart-kind-driver.sh hack/test/check-restart-directed-kind.sh hack/test/capture-evidence-test.sh hack/test/plot-device-observation-test.sh hack/test/check-matrix-plan-refusals.sh hack/test/check-token-unit-labels.sh hack/test/check-published-spreads.sh hack/test/check-cell-timing-record.sh hack/test/check-engine-metrics-scrape.sh hack/test/check-prefix-sampler.sh hack/test/check-prefix-runner-evidence.sh hack/test/check-triton-phase.sh hack/test/check-triton-score.sh hack/test/check-gpucase-owui-wait.sh hack/test/check-gpucase-pool-phase.sh hack/test/check-pool-runner.sh hack/test/check-collector-export.sh hack/test/check-bounded-calls.sh hack/test/check-harness-bin.sh hack/test/check-deploy-launch-gate.sh hack/test/check-instrument-validation-harness.sh hack/test/check-tail-crossing-self-tests.sh hack/test/check-gpu-max-nodes-validation.sh hack/test/check-train-session-lib.sh hack/test/check-ddp-arms-lib.sh hack/test/check-allreduce-arms-lib.sh hack/test/check-train-session-refusals.sh hack/test/check-serve-sync.sh hack/test/check-serve-rehearse.sh hack/test/check-fragmentation-collector.sh hack/test/check-stranded-v2-order.sh hack/test/check-mps-journal.sh hack/test/check-mps-capability-lib.sh hack/test/check-mps-capability-session.sh hack/test/check-mig-probe-instance.sh hack/test/check-mig-probe-session.sh hack/test/check-mps-overlay.sh hack/test/check-gpu-fault-session.sh hack/test/check-holdcap-conformance-dryrun.sh hack/test/check-holdcap-run-lib.sh hack/test/check-holdcap-session-budget.sh hack/test/check-integration-only-session.sh hack/test/check-holdcap-sampler.sh hack/test/check-gpu-ttl.sh hack/test/check-cni-eni-sweep.sh hack/test/check-session-teardown.sh hack/test/check-session-lease.sh hack/test/check-node-mirror.sh hack/test/check-rank-command-pid1.sh hack/test/check-webhook-live-logs.sh hack/test/check-slurm-lab-host.sh hack/test/check-linux-diag.sh hack/test/check-alert-receipts.sh hack/test/check-dcgm-diag-inspect-image.sh hack/test/check-spot-run-guards.sh hack/test/check-scp-eval.sh hack/test/teardown-replay/replay.sh hack/test/teardown-replay/tagcheck-replay.sh hack/test/check-net-diag.sh hack/test/check-tenant-boundary.sh hack/test/check-slurm-ec2-session.sh hack/test/check-slurm-ec2-score.sh hack/test/check-slurm-ec2-signals.sh hack/test/check-llmd-kv-lab-guards.sh hack/test/check-serving-release-cluster.sh hack/test/check-kube-list.sh hack/test/check-e2e-session-refusals.sh hack/test/check-evidence-identifiers.sh hack/test/check-lab-env.sh hack/test/check-ci-lab-env.sh hack/test/check-otel-load-push.sh hack/test/check-billing-e2e-kind.sh hack/test/check-grpc-tls-deployers.sh hack/test/check-gateway-ha-session.sh hack/test/check-gateway-metered.sh hack/test/check-argo-revert-drill.sh hack/test/check-eks-integration-phase-runner.sh hack/test/check-release-study.sh hack/test/check-failover-session-refusals.sh hack/test/check-sched-session.sh hack/test/check-late-session.sh hack/test/check-wrong-session.sh hack/test/check-studies-session.sh hack/test/check-record-deployment.sh hack/test/check-gitops-apply-revision.sh hack/test/check-observe-session.sh hack/test/check-kind-teardown-status.sh hack/test/check-e2e-cluster-ownership.sh hack/test/check-quota-comments.sh hack/test/check-documented-applies.sh hack/test/check-fallback-values.sh hack/test/check-eks-rehearsal-node.sh; do \
		set -- "$$@" "$$t"; \
	done; \
	HARNESS_SHARD="$(HARNESS_SHARD)" HARNESS_LIST="$(HARNESS_LIST)" TERRAFORM="$(TERRAFORM)" KUSTOMIZE="$(KUSTOMIZE)" python3 hack/infra-shards.py harness "$$@"

.PHONY: infra-offline
infra-offline: terraform ## Check that the Terraform validation step needs no AWS access.
	@# A prerequisite of infra-validate rather than a step inside it, because the thing it guards is the
	@# recipe below: if that recipe starts authenticating again, this fails before the recipe can hide it
	@# behind a green run on a machine that happens to have working credentials.
	./hack/infra-validate-is-offline-test.sh
	@# The approval rule was a line each runner copied, and five older runners and four other buyers never had it.
	bash hack/test/check-buyers-need-confirmation.sh

.PHONY: infra-validate
infra-validate: terraform kustomize actionlint shell-check gateway-monitoring gitops-monitoring scorer-tests w2-control sweeper-tests workload-tests session-refusals session-manifest docs-check spot-lifecycle harness-check infra-offline ## Validate Terraform (offline), Argo manifests, shell, workflow YAML, the session refusals, the campaign manifest, the published docs' names, every paid runner's recorded behaviour, and the self-contained test harnesses.

# The three targets below were this target's own recipe.
# They are targets so that a CI shard can run each by name, and so that hack/test/check-infra-shards.sh can account for them.
# They are a further prerequisite line for the reason monitoring is: open pull requests change the long one.
infra-validate: terraform-validate kustomize-builds workflow-checks

.PHONY: terraform-validate
terraform-validate: terraform ## Validate every Terraform root offline, and run the tests of each root that has them.
	@# Each root is validated in a throwaway TF_DATA_DIR, and the loop stops at the first failure.
	@#
	@# Two defects lived in the previous three lines. The first: `-backend=false` does not mean "no backend".
	@# A reused .terraform/terraform.tfstate still records `backend.type = s3`, and init configures that
	@# backend from the stored settings -- which calls STS. With a dead static [default] in
	@# ~/.aws/credentials that is a 403, so `init` failed and `validate` never ran at all. CI passed because a
	@# fresh checkout has no .terraform to reuse, so the same commit was red locally and green in CI, decided
	@# by a developer's home directory and their terraform history. Measured: moving that one cached file
	@# aside took init from exit 1 to exit 0 with nothing else changed.
	@#
	@# The second: the loop had no fail-fast. A `for` body that fails does not stop the loop, and a recipe's
	@# status is its LAST command -- so a broken root followed by a passing one reported success. The roots
	@# sort argo-bootstrap, bootstrap, cluster, org, and only the first and third carry a cached backend.
	@#
	@# TF_DATA_DIR is absolute because init and validate run after `cd` into the root. -lockfile=readonly
	@# keeps the isolated run from rewriting the committed provider lock.
	@#
	@# A root with a tests/ directory also runs `terraform test`. Those tests mock the provider and replace
	@# the modules, so they stay as offline as validate; what they add is the plan-time logic, such as the
	@# gpu group's zone pin, which validate accepts whatever it computes.
	@set -e; \
	for d in infra/aws/*/; do \
		if [ -f "$$d/versions.tf" ]; then \
			echo "validate $$d"; \
			tfdata="$$(mktemp -d)"; \
			( cd "$$d" && TF_DATA_DIR="$$tfdata" "$(abspath $(TERRAFORM))" init -backend=false -input=false -lockfile=readonly >/dev/null \
				&& TF_DATA_DIR="$$tfdata" "$(abspath $(TERRAFORM))" validate \
				&& { [ ! -d tests ] || TF_DATA_DIR="$$tfdata" "$(abspath $(TERRAFORM))" test -no-color; } ) \
				|| { rm -rf "$$tfdata"; echo "infra-validate: $$d failed" >&2; exit 1; }; \
			rm -rf "$$tfdata"; \
		fi; \
	done

.PHONY: kustomize-builds
kustomize-builds: kustomize ## Render every kustomization in the tree.
	@# Every kustomization in the tree, and a failure in any of them stops this target.
	@#
	@# Two defects were fixed here on 2026-09-30, both found by an external audit of the repository's own
	@# claims. The build's exit status was discarded: `for ... done` is one shell command whose status is the
	@# last iteration's, so a render that failed early was overwritten by a later success and `make
	@# infra-validate` -- which CI runs -- went green. And the list was hand-written with ten entries while
	@# the tree holds twenty-seven kustomizations, so the overlays this repository actually deploys from
	@# (config/operator-webhook, config/nvidia-device-plugin-mps, config/nvidia-device-plugin-timeslicing,
	@# config/vllm-shared, config/gateway-kind, config/webhook-enabled and eleven more) were never rendered
	@# by the gate that exists to render them. `find` cannot fall behind the tree the way a list can.
	@# Components are excluded, and that is not a loophole -- a kustomize Component is a fragment whose
	@# patches target resources it does not contain, so `kustomize build` on one fails by design.
	@# config/webhook-component is the case: it patches Deployment/controller-manager, which arrives from
	@# whichever overlay includes it, and the widened loop asked it to render alone on its first run. Its two
	@# consumers, config/operator-webhook and config/webhook-enabled, are in the list and do build, so the
	@# component is covered through them rather than skipped.
	@fail=0; for f in $$(find config -name kustomization.yaml | sort); do \
		k=$$(dirname "$$f"); \
		if grep -qE '^kind:[[:space:]]*Component[[:space:]]*$$' "$$f"; then \
			echo "kustomize build $$k -- component, built through its consumers"; \
			continue; \
		fi; \
		echo "kustomize build $$k"; \
		"$(KUSTOMIZE)" build "$$k" >/dev/null || { echo "infra-validate: kustomize build $$k failed" >&2; fail=1; }; \
	done; \
	if [ "$$fail" != "0" ]; then exit 1; fi

.PHONY: workflow-checks
workflow-checks: actionlint ## Lint the workflows, and run the checks that read them and the CI shard table.
	"$(ACTIONLINT)" -color
	@# The image build's lookup before it pushes an immutable tag, against stubs, and the push role's grant for it.
	@# actionlint reads the workflow's syntax; this runs the two build steps it holds.
	bash hack/test/check-ci-image-lookup.sh
	@# The CI job runs this validation as parallel shards, and a check that no shard runs is a check that was dropped.
	@# This compares what the shards would run with what infra-validate would run, command by command and harness by harness.
	bash hack/test/check-infra-shards.sh
	@# A push starts a workflow on dev and main only, and the two checks main requires must report on every pull request.
	bash hack/test/check-ci-triggers.sh
	@# The secret scan reads a pull request's own commits, and this runs that choice and the scan on scratch repositories.
	bash hack/test/check-secret-scan-range.sh
	@# Timeouts, token scope, checkout credentials, pinning, privileged triggers and cancellation were kept by habit in each file.
	@# This reads every workflow, and each of its rules is failed once by a fixture.
	bash hack/test/check-workflow-limits.sh

# The recipe is one line and its comments are up here, so that a dry run prints one line the shard check can tell from a check's commands.
# The lookup refuses an unknown name, and make is never started without targets, where it would build the default goal.
# The name is read from the command line only, as SHARD is.
# make also exports it to every recipe, and a recipe that started this target again would otherwise run the same shard inside itself.
INFRA_SHARD_NAME := $(if $(filter command line,$(origin INFRA_SHARD)),$(INFRA_SHARD))
.PHONY: infra-shard
infra-shard: ## Run the share of infra-validate that hack/infra-shards.tsv gives to the shard named by INFRA_SHARD.
	@args=$$(python3 hack/infra-shards.py targets "$(INFRA_SHARD_NAME)") && [ -n "$$args" ] && $(MAKE) --no-print-directory $$args

.PHONY: docs-check
docs-check: ## Check that every name the published docs put in backticks and every path they link to exists in this repository, and that no tracked file holds the lab's identifiers beyond hack/lab-identifiers.allow.
	@# The self-test runs FIRST, and it runs here rather than being available to run.
	@#
	@# The checker carries a probe that proves an absent name would be reported. It had been failing for
	@# months -- its probe was a literal in a file the checker's own source blob reads, so it found itself --
	@# and nothing said so, because this target called the plain scan only. A green scan from a detector
	@# nobody has shown can fail is the thing this whole check exists to stop other documents doing.
	./hack/check-doc-symbols.sh --self-test
	./hack/check-doc-symbols.sh
	@# A link to a run directory that is not there takes the evidence away without a sign.
	python3 -B -m unittest hack/test_check_doc_links.py
	python3 -B hack/check-doc-links.py
	@# The architecture drawings name a source for every box and line, and the check reads each one.
	@# Its tests change the repository in memory once per rule, so a rule that stopped failing is seen here first.
	python3 -B -m unittest hack/architecture/test_architecture.py
	python3 -B hack/architecture/drawings.py check
	@# The repository is public, and on 2026-12-17 the lab account was found in 475 tracked files.
	@# The scan reads every tracked file against hack/lab-identifiers.allow, and its self-test runs first for the reason above.
	bash hack/test/check-lab-identifiers.sh
	python3 hack/check-lab-identifiers.py

.PHONY: architecture
architecture: ## Write the SVGs of docs/architecture from hack/architecture/layouts.
	python3 -B hack/architecture/drawings.py write

.PHONY: architecture-render
architecture-render: ## Also make the PNGs and the walkthrough video whose SVG changed (needs Chrome and ffmpeg).
	python3 -B hack/architecture/drawings.py render
