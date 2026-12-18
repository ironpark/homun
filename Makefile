.PHONY: ci fmt fmt-check vet test test-root test-codegen test-difftest codegen-check skill-check zero-dep-check bench bench-shrinking

ci: fmt-check vet zero-dep-check codegen-check skill-check test

fmt:
	gofmt -w .

fmt-check:
	@unformatted=$$(gofmt -l .); \
	if [ -n "$$unformatted" ]; then \
		echo "Unformatted files:"; \
		echo "$$unformatted"; \
		exit 1; \
	fi

vet:
	go vet ./...
	cd cmd/homun && go vet ./...
	cd internal/difftest && go vet ./...

test: test-root test-codegen test-difftest

test-root:
	go test -count=1 -race ./...

test-codegen:
	cd cmd/homun && go test -count=1 -race ./...

test-difftest:
	cd internal/difftest && go test -count=1 -race ./...

codegen-check:
	cd cmd/homun && go run . gen -dir=../../examples/codegen -type=Order,LineItem -out=order_homun_test.go -check
	cd cmd/homun && go run . gen -dir=../../examples/codegen -stateful=Cache -out=cache_homun_test.go -check
	cd cmd/homun && go run . gen -dir=../../examples/codegen -type=Page,Event -stateful=Repository,BlobStore -skip-methods=BlobStore.Close -custom-args=BlobStore.Put -out=repo_homun_test.go -check
	cd cmd/homun && go run . gen -dir=../../examples/codegen -stateful=SessionStore -bundle=Sessions:Get.id,Touch.id,Revoke.id -out=session_homun_test.go -check
	cd cmd/homun && go run . gen -dir=../../examples/codegen_spec -check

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
	raw_deps=$$(go list -f '{{range .Deps}}{{.}} {{end}}' ./...); \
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
	go test -run='^$$' -bench=. -benchmem ./...

bench-shrinking:
	cd bench/shrinking && go run . -out REPORT.md && go run . -suite quality -out REPORT-quality.md
