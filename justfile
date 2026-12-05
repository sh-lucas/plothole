default:
    @just --list

# Build the plothole binary
build:
    go build -o plothole ./cmd/plothole

# Install plothole into GOBIN
install:
    go install ./cmd/plothole

# Run all unit and integration tests
test:
    go test -v ./...

# Run fast unit tests only (skips harness integration tests)
test-short:
    go test -short -v ./...

# Run static checks
vet:
    go vet ./...

# Run plothole check against any Go + sqlc module
check dir inv *args:
    go run ./cmd/plothole check -C {{quote(dir)}} -inv {{quote(inv)}} {{args}}

# Run the README orders example
check-orders *args:
    go run ./cmd/plothole check -C testdata/orders -inv testdata/orders/invariants.sql {{args}}

# Run the toy self-test fixture
check-toy *args:
    go run ./cmd/plothole check -C testdata/toy -inv testdata/toy/invariants.sql {{args}}
