ROOT_DIRS := $(filter-out target/ drafts/ docs/ cmd/ bench/,$(sort $(wildcard */)))
ROOT_PKGS := . $(foreach d,$(ROOT_DIRS),$(if $(shell find '$(d)' -name '*.go' 2>/dev/null | head -n 1),./$(d)...))

.PHONY: ci fmt fmt-check vet test test-root test-codegen test-difftest codegen-check skill-check zero-dep-check bench bench-shrinking

ci: fmt-check vet zero-dep-check codegen-check skill-check test

fmt:
	@find . \( -path './.git' -o -path './target' -o -path './drafts' \) -prune -o -name '*.go' -exec gofmt -w {} +

fmt-check:
	@unformatted=$$(find . \( -path './.git' -o -path './target' -o -path './drafts' \) -prune -o -name '*.go' -exec gofmt -l {} +); \
	if [ -n "$$unformatted" ]; then \
		echo "Unformatted files:"; \
		echo "$$unformatted"; \
		exit 1; \
	fi

vet:
	go vet $(ROOT_PKGS)
	cd cmd/homun && go vet ./...
	cd internal/difftest && go vet ./...

test: test-root test-codegen test-difftest

test-root:
	go test -count=1 -race $(ROOT_PKGS)

test-codegen:
	cd cmd/homun && go test -count=1 -race ./...

test-difftest:
	cd internal/difftest && go test -count=1 -race ./...

codegen-check:
	cd cmd/homun && go run . gen -dir=../../examples/codegen -check

skill-check:
	cd cmd/homun && go test -count=1 -run '^TestSkillIntegrity$$' .

zero-dep-check:
	@set -eu; \
	mods=$$(go list -m all); \
	mods=$$(printf '%s' "$$mods" | tr -d '\r'); \
	if [ "$$mods" != "github.com/ironpark/homun" ]; then \
		echo "Root module must have zero external dependencies, got:"; \
		echo "$$mods"; \
		exit 1; \
	fi; \
	raw_deps=$$(go list -f '{{range .Deps}}{{.}} {{end}}' $(ROOT_PKGS)); \
	deps=$$(printf '%s' "$$raw_deps" | tr -d '\r' | tr ' ' '\n' | sort -u | grep -v '^$$'); \
	nonstd_all=$$(go list -f '{{if not .Standard}}{{.ImportPath}}{{end}}' $$deps); \
	nonstd=$$(printf '%s\n' "$$nonstd_all" | tr -d '\r' | grep -v '^$$' | grep -v '^github.com/ironpark/homun' || true); \
	if [ -n "$$nonstd" ]; then \
		echo "Non-stdlib packages found in root module dependency graph:"; \
		echo "$$nonstd"; \
		exit 1; \
	fi; \
	echo "Root module verified: 100% stdlib only"

bench:
	go test -run='^$$' -bench=. -benchmem $(ROOT_PKGS)

bench-shrinking:
	cd bench/shrinking && go run . -out REPORT.md && go run . -suite quality -out REPORT-quality.md
