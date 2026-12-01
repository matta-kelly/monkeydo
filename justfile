set shell := ["bash", "-euo", "pipefail", "-c"]

# List the commands
default:
    @just --list

# The check set: scripts/check.sh, which crate's merge queue runs too
check:
    scripts/check.sh

# The binary, with its version in it
build version="dev":
    CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version={{version}}" -o dist/monkeydo/bin/monkeydo ./cmd/monkeydo
