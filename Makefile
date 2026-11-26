# YAClipboard build. Cross compiles from Linux/WSL, no CGO, no external tools
# except go-winres (only needed to embed the icon + manifest).

APP      := YAClipboard
VERSION  ?= 0.1.0
OUT      := build/$(APP).exe
LDFLAGS  := -s -w -H windowsgui -X main.version=$(VERSION)

.PHONY: all icon resources build vet test clean

all: build

icon:
	go run ./tools/genicon -out assets/app.ico -preview assets/preview-256.png

resources: icon
	GOARCH=amd64 go-winres simply --arch amd64 --manifest gui \
	  --icon assets/app.ico \
	  --product-name YAClipboard \
	  --file-description "YAClipboard - yet another clipboard" \
	  --copyright "MIT License" \
	  --product-version $(VERSION) --file-version $(VERSION)

build: resources
	GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -ldflags="$(LDFLAGS)" -o $(OUT) .
	@ls -la $(OUT)

vet:
	GOOS=windows GOARCH=amd64 go vet -unsafeptr=false ./...

test: vet
	go test ./internal/...
	GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build -o /dev/null .
	@files=$$(gofmt -l . | grep -v '^$$' || true); \
	if [ -n "$$files" ]; then echo "not gofmt-clean:"; echo "$$files"; exit 1; fi

clean:
	rm -rf build rsrc_windows_*.syso
