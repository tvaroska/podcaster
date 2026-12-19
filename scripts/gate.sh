#!/usr/bin/env bash
# Canonical verification gate for podcaster.
set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "${REPO_ROOT}"

GOCACHE="$(mktemp -d /tmp/go-build-podcaster-XXXXXX)"
export GOCACHE
EMULATOR_PID=""
EMULATOR_PGID=""
cleanup() {
  if [[ -n "${EMULATOR_PGID}" ]]; then
    kill -- "-${EMULATOR_PGID}" 2>/dev/null || true
  elif [[ -n "${EMULATOR_PID}" ]]; then
    pkill -P "${EMULATOR_PID}" 2>/dev/null || true
    kill "${EMULATOR_PID}" 2>/dev/null || true
  fi
  if [[ -n "${EMULATOR_PID}" ]]; then
    wait "${EMULATOR_PID}" 2>/dev/null || true
  fi
  rm -rf "${GOCACHE}"
}
trap cleanup EXIT

pick_free_port() {
  local p
  for p in $(seq 18421 18450); do
    if ! (exec 3<>"/dev/tcp/127.0.0.1/${p}") 2>/dev/null; then
      echo "${p}"
      return 0
    fi
  done
  return 1
}

start_firestore_emulator_if_installed() {
  if [[ -n "${FIRESTORE_EMULATOR_HOST:-}" ]]; then
    return 0
  fi
  if [[ "${PODCASTER_SKIP_EMULATOR:-}" == "1" ]]; then
    return 1
  fi
  local sdk_root=""
  if command -v gcloud >/dev/null 2>&1 && command -v java >/dev/null 2>&1; then
    sdk_root="$(gcloud info --format='value(installation.sdk_root)' 2>/dev/null || true)"
  fi
  if [[ -z "${sdk_root}" || ! -f "${sdk_root}/platform/cloud-firestore-emulator/cloud-firestore-emulator.jar" ]]; then
    return 1
  fi
  local port
  port="$(pick_free_port)" || return 1
  if command -v setsid >/dev/null 2>&1; then
    setsid gcloud beta emulators firestore start --host-port="127.0.0.1:${port}" >/dev/null 2>&1 &
    EMULATOR_PID=$!
    EMULATOR_PGID="${EMULATOR_PID}"
  else
    gcloud beta emulators firestore start --host-port="127.0.0.1:${port}" >/dev/null 2>&1 &
    EMULATOR_PID=$!
  fi
  for _ in $(seq 1 30); do
    if ! kill -0 "${EMULATOR_PID}" 2>/dev/null; then
      EMULATOR_PID=""
      EMULATOR_PGID=""
      return 1
    fi
    if (exec 3<>"/dev/tcp/127.0.0.1/${port}") 2>/dev/null; then
      if kill -0 "${EMULATOR_PID}" 2>/dev/null; then
        export FIRESTORE_EMULATOR_HOST="127.0.0.1:${port}"
        return 0
      fi
    fi
    sleep 0.5
  done
  if [[ -n "${EMULATOR_PGID}" ]]; then
    kill -- "-${EMULATOR_PGID}" 2>/dev/null || true
  else
    pkill -P "${EMULATOR_PID}" 2>/dev/null || true
    kill "${EMULATOR_PID}" 2>/dev/null || true
  fi
  wait "${EMULATOR_PID}" 2>/dev/null || true
  EMULATOR_PID=""
  EMULATOR_PGID=""
  return 1
}

unformatted="$(gofmt -s -l .)"
if [[ -n "${unformatted}" ]]; then
  echo "ERROR: run 'gofmt -s -w' on:" >&2
  echo "${unformatted}" >&2
  exit 1
fi
go vet ./...

EMULATOR_SKIPPED=0
if ! start_firestore_emulator_if_installed; then
  EMULATOR_SKIPPED=1
fi

if [[ $# -eq 0 ]]; then
  go test -race ./...
else
  go test -race "$@"
fi
if [[ "${EMULATOR_SKIPPED}" -eq 1 ]]; then
  echo "NOTE: Firestore emulator not running (FIRESTORE_EMULATOR_HOST unset); skipped live Firestore emulator contract suite (Cloud Storage and Cloud Run Job live cloud APIs also use local fakes here)."
fi
CGO_ENABLED=0 go build -o /dev/null ./cmd/server
CGO_ENABLED=0 go build -o /dev/null ./cmd/worker
