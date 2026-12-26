# Makefile for building and running the Kubernetes operator

# Variables
# Binary
BINARY_NAME=operator
GO_FILES=$(shell find go -name '*.go')
OUTPUT_DIR=go/bin

# Docker
DOCKER_IMAGE=bestgres/operator
PROMETHEUS_IMAGE=prom/prometheus:v3.17.0
# Generate a tag based on the current git sha
GIT_SHA := $(shell git rev-parse --short HEAD)
TAG := dev-$(GIT_SHA)

# Build platform
BUILDPLATFORM = linux/amd64
GOOS = linux
GOARCH = amd64

# Determine the operating system and architecture
UNAME_S := $(shell uname -s)
UNAME_M := $(shell uname -m)

ifeq ($(UNAME_S),Darwin)
    GOOS = darwin
    ifeq ($(UNAME_M),arm64)
        GOARCH = arm64
		BUILDPLATFORM = linux/arm64
    else
        GOARCH = amd64
    endif
endif

# Default target
all: docker-build-linux generate

# Build the binary
build: $(GO_FILES)
	mkdir -p $(OUTPUT_DIR)
	cd go && \
	CGO_ENABLED=0 GOOS=$(GOOS) GOARCH=$(GOARCH) go build -o bin/$(BINARY_NAME) ./cmd

# Build for Linux
build-linux: $(GO_FILES)
	mkdir -p $(OUTPUT_DIR)
	cd go && \
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o bin/$(BINARY_NAME)-linux-amd64 ./cmd

# Generate code
deepcopy:
	@echo "Generating deepcopy code..."
	cd go && \
	controller-gen \
	object:headerFile="hack/boilerplate.go.txt" \
	paths="./..."

# Generate manifests e.g. CRD, RBAC etc.
manifests: deepcopy
	@echo "Generating CRD manifests..."
	cd go && \
	controller-gen \
		object:headerFile="hack/boilerplate.go.txt" \
		crd \
		paths=./api/... \
		output:crd:artifacts:config=deploy/helm/bestgres-operator/crds

# Generate RBAC manifests
rbac: deepcopy
	@echo "Generating RBAC manifests..."
	cd go && \
	controller-gen \
		rbac:roleName=bestgres-operator \
		paths=./controllers/... \
		output:rbac:artifacts:config=deploy/helm/bestgres-operator/templates

# Generate all manifests (CRD, RBAC, etc.)
generate: deepcopy manifests rbac

# Run tests
test: $(GO_FILES)
	cd go && go test ./... -cover

# Test the Prometheus alerting rules
test-alerts:
	docker run --rm -v "$(CURDIR)":/bestgres:ro --entrypoint promtool $(PROMETHEUS_IMAGE) \
		check rules --lint=all /bestgres/go/deploy/helm/bestgres-operator/files/alerts.yaml
	docker run --rm -v "$(CURDIR)":/bestgres:ro --entrypoint promtool $(PROMETHEUS_IMAGE) \
		test rules /bestgres/test/alerts/alerts_test.yaml

# Check for known vulnerabilities in code that is actually called
vulncheck:
	cd go && go run golang.org/x/vuln/cmd/govulncheck@latest ./...

# Clean up build artifacts
clean:
	rm -rf $(OUTPUT_DIR)

download:
	cd go && go mod download

# Build the Docker image
docker-build-linux: build
	docker buildx build --platform linux/amd64 -t $(DOCKER_IMAGE):$(TAG) go/.

# Build the Docker image
docker-build: build
	docker buildx build --platform $(BUILDPLATFORM) -t $(DOCKER_IMAGE):$(TAG) go/.

# Install the operator from this checkout, with images that were built here. A local cluster
# such as kind or k3d also needs them loaded, for example with "kind load docker-image".
deploy:
	kubectl apply --server-side --force-conflicts -f go/deploy/helm/bestgres-operator/crds
	helm upgrade --install bestgres-operator go/deploy/helm/bestgres-operator \
		--set image.repository=$(DOCKER_IMAGE) --set image.tag=$(TAG) --set databaseImage=bestgres/postgres:18

# Build the database image
postgres-image:
	docker build -t bestgres/postgres:18 images/postgres

# Build both images for FIPS mode
fips-images:
	docker build --build-arg GOFIPS140=v1.26.0 -t $(DOCKER_IMAGE):$(TAG)-fips go
	docker build --target fips -t bestgres/postgres:18-fips images/postgres

# Build the images of pgvector and PostGIS
extension-images:
	docker buildx bake -f images/docker-bake.hcl --load

# Help message
help:
	@echo "Usage: make [target]"
	@echo ""
	@echo "Targets:"
	@echo "  all                Default target, builds the binary for the current OS/arch"
	@echo "  build              Build the binary for the current OS/arch"
	@echo "  build-linux        Build the binary for Linux/amd64"
	@echo "  test               Run tests"
	@echo "  test-alerts        Test the Prometheus alerting rules"
	@echo "  clean              Clean up build artifacts"
	@echo "  download           Download dependencies"
	@echo "  docker-build       Build the Docker image"
	@echo "  postgres-image     Build the database image"
	@echo "  fips-images        Build the operator and database images for FIPS mode"
	@echo "  extension-images   Build the pgvector and PostGIS images"
	@echo "  deploy             Install the operator from this checkout"
	@echo "  help               Display this help message"

.PHONY: all build build-linux test test-alerts vulncheck clean docker-build postgres-image fips-images extension-images deploy help
