#!/usr/bin/env bash
# The check set of this repo. `just check` and crate's merge queue both run this file, so green means the same in both.
# One set, code: the justfile's four steps, format, lint, types and test. `scripts/check.sh all` and
# `scripts/check.sh code` run the same. It runs in the dev image, which holds the tools.
set -euo pipefail
cd "$(dirname "$0")/.."

case "${1:-all}" in
  all | code) ;;
  --plan)
    echo code
    exit 0
    ;;
  *)
    echo "usage: scripts/check.sh [all|code|--plan]" >&2
    exit 2
    ;;
esac

# Each step runs even when one before it failed, so one run shows every fault.
failed=()
for step in format lint types test; do
  echo "== $step"
  just "$step" || failed+=("$step")
done
if ((${#failed[@]})); then
  printf -v names '%s, ' "${failed[@]}"
  echo "check failed: ${names%, }" >&2
  exit 1
fi
echo "check passed"
