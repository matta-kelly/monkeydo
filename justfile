set shell := ["bash", "-euo", "pipefail", "-c"]

# List the commands
default:
    @just --list

# The check set: scripts/check.sh, which crate's merge queue runs too
check:
    scripts/check.sh

# The real-pod tests: they need rootless Podman and the user's own systemd, which the check's container lacks, so run them on
# a machine that has both. They fail when either is missing, and they take about 4 minutes.
check-podman:
    MONKEYDO_REAL_PODMAN=1 go test ./lanes/containers -run 'Real' -v -timeout 15m

# The binary, with its version in it
build version="dev":
    CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version={{version}}" -o dist/monkeydo/bin/monkeydo ./cmd/monkeydo
