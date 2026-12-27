BINARY := bin/ctx-builder
BUILD_TAGS := fts5
CGO_FLAGS := CGO_ENABLED=1

.PHONY: build test vet clean

build:
	@mkdir -p $(dir $(BINARY))
	$(CGO_FLAGS) go build -tags "$(BUILD_TAGS)" -o $(BINARY) ./cmd/ctx-builder

test:
	$(CGO_FLAGS) go test -race -tags "$(BUILD_TAGS)" ./...

vet:
	$(CGO_FLAGS) go vet -tags "$(BUILD_TAGS)" ./...

clean:
	rm -rf bin
