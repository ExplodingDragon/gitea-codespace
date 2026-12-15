GO ?= go
CONTAINER_TOOL ?= docker
SHFMT ?= shfmt
ARCH ?= $(shell $(GO) env GOARCH)
IMAGE ?= gitea-codespace-web-ide-selkies:local
PROVIDER_SOURCE ?= https://github.com/ExplodingDragon/gitea-codespace
PROVIDER_REVISION ?= development
SHELL_SCRIPTS := build.sh runtime/prepare runtime/serve
include version.env

.PHONY: check version bundle image clean
check:
	@set -e; for script in $(SHELL_SCRIPTS); do sh -n "$$script"; done
	$(SHFMT) -d -ln posix -i 2 $(SHELL_SCRIPTS)
	$(GO) vet .
	$(GO) test .

version:
	@printf '%s\n' '$(SELKIES_VERSION)'

bundle: check
	./build.sh $(ARCH)
	CGO_ENABLED=0 GOOS=linux GOARCH=$(ARCH) $(GO) build -trimpath -ldflags='-s -w' -o .tmp/$(ARCH)/lib/adapter .

image: bundle
	$(CONTAINER_TOOL) build \
		--build-arg TARGETARCH="$(ARCH)" \
		--build-arg PROVIDER_VERSION="$(SELKIES_VERSION)" \
		--build-arg PROVIDER_SOURCE="$(PROVIDER_SOURCE)" \
		--build-arg PROVIDER_REVISION="$(PROVIDER_REVISION)" \
		-t $(IMAGE) .

clean:
	$(RM) -r .tmp
