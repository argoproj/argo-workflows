#!/usr/bin/env bash
# Wait for every resource of a running `tilt up` to become ready, for CI.
#
# `tilt up` does not retry a failed build until its files change, so a build
# error fails at once, with that resource's log, instead of polling until the
# step times out. Tilt's own output goes to a file that the "Failure debug -
# logs" step prints, so each failure here points there.
#
# Usage: hack/tilt/wait-ready.sh [TIMEOUT_SECONDS]
# Keep TIMEOUT_SECONDS below the step's timeout-minutes, so this reports what is
# not ready before GitHub kills the step.
set -euo pipefail

timeout_seconds=${1:-840}
debug_hint="The full Tilt log is printed by the 'Failure debug - logs' step at the end of this job."

# Print an error annotation (GitHub needs %, CR and LF escaped) and exit.
fail() {
  local msg="$1 $debug_hint"
  msg=${msg//'%'/'%25'}
  msg=${msg//$'\r'/'%0D'}
  msg=${msg//$'\n'/'%0A'}
  echo "::error::$msg"
  exit 1
}

show_status() {
  tilt get uiresources -o custom-columns=NAME:.metadata.name,BUILD:.status.updateStatus,RUNTIME:.status.runtimeStatus 2>/dev/null || true
}

# Fail with each errored resource's log if any build or deploy has failed.
check_build_errors() {
  local errored
  errored=$(tilt get uiresources -o jsonpath='{range .items[?(@.status.updateStatus=="error")]}{.metadata.name}{"\n"}{end}' 2>/dev/null) || return 0
  [ -n "$errored" ] || return 0
  show_status
  local resource
  while read -r resource; do
    echo "::group::Tilt log for $resource (last 100 lines)"
    tilt logs "$resource" 2>&1 | tail -n 100 || true
    # the log need not end in a newline, and ::endgroup:: must start a line
    printf '\n::endgroup::\n'
  done <<< "$errored"
  fail "Tilt failed to build or deploy: ${errored//$'\n'/, }. Its log is above."
}

check_deadline() {
  if (( SECONDS >= timeout_seconds )); then
    show_status
    fail "Tilt resources were not ready after ${timeout_seconds}s: $1"
  fi
}

# Resources only register once the Tiltfile finishes evaluating; wait for one
# we know is always defined before trusting `--all`, which would otherwise pass
# on the (Tiltfile) resource alone.
until tilt get uiresource workflow-controller >/dev/null 2>&1; do
  echo "waiting for Tilt to load..."
  check_build_errors
  check_deadline "the Tiltfile did not finish loading."
  sleep 2
done

until tilt wait --for=condition=Ready uiresource --all --timeout=15s 2>/dev/null; do
  echo "waiting for Tilt resources to become ready..."
  check_build_errors
  check_deadline "see the BUILD and RUNTIME columns above."
  show_status
  sleep 5
done
show_status
