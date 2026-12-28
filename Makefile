BINARY := bin/ctx-builder
EVAL_BINARY := bin/ctx-eval
BUILD_TAGS := fts5
CGO_FLAGS := CGO_ENABLED=1

EVAL_SUITE ?= evals/ctx-builder.yml
EVAL_REPO ?= .
EVAL_MODE ?= full
EVAL_PROVIDER ?= local-ollama

.PHONY: build build-eval test vet clean eval-validate eval-static eval-record eval-replay eval-diff

build:
	@mkdir -p $(dir $(BINARY))
	$(CGO_FLAGS) go build -tags "$(BUILD_TAGS)" -o $(BINARY) ./cmd/ctx-builder

build-eval:
	@mkdir -p $(dir $(EVAL_BINARY))
	$(CGO_FLAGS) go build -tags "$(BUILD_TAGS)" -o $(EVAL_BINARY) ./cmd/ctx-eval

test:
	$(CGO_FLAGS) go test -race -tags "$(BUILD_TAGS)" ./...

vet:
	$(CGO_FLAGS) go vet -tags "$(BUILD_TAGS)" ./...

eval-validate: build-eval
	./$(EVAL_BINARY) validate --repo "$(EVAL_REPO)" --suite "$(EVAL_SUITE)"

eval-static: build-eval
	./$(EVAL_BINARY) static

eval-record: build-eval
	./$(EVAL_BINARY) record --repo "$(EVAL_REPO)" --suite "$(EVAL_SUITE)" --provider "$(EVAL_PROVIDER)" $(if $(EVAL_SNAPSHOT),--snapshot "$(EVAL_SNAPSHOT)",) $(if $(EVAL_COMMIT),--commit "$(EVAL_COMMIT)",) --with-operational --with-static

eval-replay: build-eval
	./$(EVAL_BINARY) replay --repo "$(EVAL_REPO)" --suite "$(EVAL_SUITE)" --snapshot "$(EVAL_SNAPSHOT)" --mode "$(EVAL_MODE)" --diff --with-operational --with-static $(if $(EVAL_OUT),--out "$(EVAL_OUT)",) $(if $(EVAL_STRICT),--fail-on-regression,)

eval-diff: build-eval
	./$(EVAL_BINARY) diff --baseline "$(EVAL_BASELINE)" --candidate "$(EVAL_CANDIDATE)" $(if $(EVAL_STRICT),--fail-on-regression,)

clean:
	rm -rf bin
