GO  = go
EXT =

PLAKAR  = plakar
VERSION = v1.0.0

all: build

build:
	${GO} build -v -o iscsi-importer${EXT} ./plugin/importer
	${GO} build -v -o iscsi-exporter${EXT} ./plugin/exporter

test:
	${GO} vet ./...
	${GO} test ./...

check: test

package: build
	rm -f iscsi_*.ptar
	$(PLAKAR) pkg create ./manifest.yaml $(VERSION)

uninstall:
	-$(PLAKAR) pkg rm iscsi

install: package
	$(PLAKAR) pkg add -allow-unsigned ./iscsi_${VERSION}_*.ptar

reinstall: uninstall install

clean:
	rm -f iscsi-importer iscsi-exporter iscsi_*.ptar

.PHONY: all build test check package uninstall install reinstall clean
