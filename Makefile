APP := btseeder
MANAGER := btseeder-manager
LDFLAGS := -s -w

.PHONY: build build-linux-amd64 build-linux-arm64 build-manager-windows test clean

build:
	CGO_ENABLED=0 go build -trimpath -ldflags="$(LDFLAGS)" -o dist/$(APP) ./cmd/btseeder

build-linux-amd64:
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="$(LDFLAGS)" -o dist/$(APP)-linux-amd64 ./cmd/btseeder

build-linux-arm64:
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags="$(LDFLAGS)" -o dist/$(APP)-linux-arm64 ./cmd/btseeder

build-manager-windows:
	CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -trimpath -ldflags="-H=windowsgui $(LDFLAGS)" -o dist/$(MANAGER).exe ./cmd/btseeder-manager

test:
	go test -v ./...

clean:
	rm -rf dist
