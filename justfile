set shell := ["bash", "-euo", "pipefail", "-c"]

# List the commands
default:
    @just --list

# Run the four commands below in the workspace, as crate runs them before a land. Each runs even when one before it failed.
check: up
    #!/usr/bin/env bash
    failed=
    for command in format lint types test; do crate run just "$command" || failed+=" $command"; done
    [ -z "$failed" ] || { echo "check failed:$failed" >&2; exit 1; }

# Run a command in the workspace, from the repo folder: `just run just lint`
run +command: up
    @crate run {{command}}

# Make this checkout's workspace, or start what stopped. A second up changes nothing.
up:
    @crate up

# Remove this checkout's workspace
down:
    @crate down

# The four commands, by the names every repo has. Each runs in the dev image, where the tools are: from the repo folder on
# the host, `just run just lint`. A step only reads: it reports, and changes no file that git tracks.

# Is it written our way? gofmt for Go, shfmt for shell. Both run, so one run shows every finding.
# The fix: `just run gofmt -w .` and `just run shfmt -i 2 -ci -w .`
format:
    #!/usr/bin/env bash
    set -uo pipefail
    failed=0
    # gofmt can say what differs and still exit 0, so what it prints is the verdict
    diff=$(gofmt -d .) || failed=1
    if [ -n "$diff" ]; then
      echo "$diff"
      failed=1
    fi
    shfmt -i 2 -ci -d . || failed=1
    exit "$failed"

# Does it follow our rules? golangci-lint (.golangci.yml) for Go, shellcheck for shell. Both run.
# The fix, for what golangci-lint can fix: `just run golangci-lint run --fix`. The rest is by hand.
lint:
    #!/usr/bin/env bash
    set -uo pipefail
    failed=0
    golangci-lint run ./... || failed=1
    shfmt -f . | xargs -r shellcheck || failed=1
    exit "$failed"

# Do the parts fit? The compiler, then go vet, which reads the tests too. It keeps no binary. The fix is by hand.
types:
    #!/usr/bin/env bash
    set -uo pipefail
    failed=0
    go build ./... || failed=1
    go vet ./... || failed=1
    exit "$failed"

# Does it behave? Every test but the real-pod ones (`just check-podman`). The fix is by hand.
test:
    go test ./...

# The real-pod tests: they need rootless Podman and the user's own systemd, which the check's container lacks, so run them on
# a machine that has both. They fail when either is missing, and they take about 8 minutes.
check-podman:
    MONKEYDO_REAL_PODMAN=1 go test ./lanes/containers -run 'Real' -v -timeout 15m

# The binary, with its version in it
build version="dev":
    CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version={{version}}" -o dist/monkeydo/bin/monkeydo ./cmd/monkeydo
