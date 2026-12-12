.PHONY: test build dev release setup gen screens

GOTAGS ?= goolm
GOBUILD ?= -trimpath -ldflags "-s -w"
GOMEMLIMIT ?= 12GiB
GOSCRATCH ?= $(or $(XDG_CACHE_HOME),$(HOME)/.cache)/icebath/gotmp

define scratch
s="$(GOSCRATCH)"; mkdir -p "$$s"; \
for d in "$$s"/*; do [ -d "$$d" ] && ! kill -0 "$${d##*/}" 2>/dev/null && rm -rf "$$d"; done; \
d="$$s/$$$$"; mkdir -p "$$d"; trap 'rm -rf "$$d"' EXIT; trap 'exit 130' INT TERM HUP;
endef

go = @echo 'GOMEMLIMIT=$(GOMEMLIMIT) go $(1)'; $(scratch) GOMEMLIMIT=$(GOMEMLIMIT) GOTMPDIR="$$d" go $(1)

test:
	$(call go,test -tags "$(GOTAGS)" ./...)

gen:
	buf generate

build:
	$(call go,build $(GOBUILD) -tags "$(GOTAGS)" -o dist/icebath ./cmd/icebath)

dev:
	@echo 'GOMEMLIMIT=$(GOMEMLIMIT) go build -tags "$(GOTAGS)" ./cmd/icebath'; $(scratch) \
	GOMEMLIMIT=$(GOMEMLIMIT) GOTMPDIR="$$d" go build -tags "$(GOTAGS)" -o "$$d/icebath" ./cmd/icebath && \
	{ trap - INT TERM HUP; GOMEMLIMIT=$(GOMEMLIMIT) "$$d/icebath"; }

release:
	bash scripts/release/pushReleaseTag.sh $(RELEASE_FLAGS)

setup:
	bash scripts/release/setup.sh

screens: export ICEBATH_E2E ?= 1
screens:
	$(call go,test -tags "$(GOTAGS)" -count=1 -timeout 0 -v -run TestTour ./e2e)
