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

# Run plothole check with a plothole.yaml (e.g. just check path/to/plothole.yaml -v)
check config *args:
    go run ./cmd/plothole check -c {{quote(config)}} {{args}}

# Run the README orders example
check-orders *args:
    go run ./cmd/plothole check -c testdata/orders/plothole.yaml {{args}}

# Run the toy self-test fixture
check-toy *args:
    go run ./cmd/plothole check -c testdata/toy/plothole.yaml {{args}}

# Run the deep-search fixtures with large budgets and print the Markdown summary (needs PLOTHOLE_PG_DSN)
deep reach_states="20000":
    ci/deep/run.sh {{reach_states}}
