#!/usr/bin/env bash
# Upcast foundation acceptance gate (issue #29 close-out).
#
# Reproduces the epic's acceptance claim — `go build`, `go vet`, and
# `go test -race` green on BOTH Go modules — plus a mechanical check that
# the build-time ldflags version stamp actually lands.
#
# Why two modules: a naive `go test -race ./...` from the repo root SKIPS
# desktop/ (it has its own go.mod), which is the single most likely
# false-"complete" trap for this repo. This script iterates both explicitly.
#
# Safety: runs with a scratch UPCAST_DATA_DIR and non-default ports so it
# never contends with a live server on :5557/:5556 and never touches the
# real ~/.upcast store. It never binds any port — the test suites use
# ephemeral listeners (httptest / :0).
#
# Usage:
#   scripts/accept.sh            # full gate, both modules
#   UPCAST_PORT=18057 scripts/accept.sh   # override the scratch port defaults

set -euo pipefail
cd "$(dirname "$0")/.."

export UPCAST_DATA_DIR="${UPCAST_DATA_DIR:-$(mktemp -d "${TMPDIR:-/tmp}/upcast-accept.XXXXXX")}"
export UPCAST_PORT="${UPCAST_PORT:-18057}"
export UPCAST_COMPAT_PORT="${UPCAST_COMPAT_PORT:-18056}"

# Gio's X11 backend needs xkbcommon-x11, which some Linux hosts lack; the
# desktop README documents extracting the devel RPM into ~/.local/xkbdevel.
# Honor that workaround when present (no-op everywhere else, incl. CI).
if [ -d "$HOME/.local/xkbdevel/lib64/pkgconfig" ]; then
	export PKG_CONFIG_PATH="$HOME/.local/xkbdevel/lib64/pkgconfig:${PKG_CONFIG_PATH:-}"
fi

echo "== scratch env: data dir $UPCAST_DATA_DIR, ports $UPCAST_PORT/$UPCAST_COMPAT_PORT =="

echo "== root module: go build ./... =="
go build ./...

echo "== root module: go vet ./... =="
go vet ./...

echo "== root module: go test -race ./... =="
go test -race ./...

echo "== desktop module: go build ./... =="
(cd desktop && go build ./...)

echo "== desktop module: go vet ./... =="
(cd desktop && go vet ./...)

echo "== desktop module: go test -race ./... =="
(cd desktop && go test -race ./...)

echo "== version stamp check =="
stamp="0.0.0-acceptance-check"
tmp="$(mktemp -d "${TMPDIR:-/tmp}/upcast-stamp.XXXXXX")"
trap 'rm -rf "$tmp"' EXIT
go build -ldflags "-X github.com/DigitalCyberSoft/upcast/internal/config.version=$stamp" \
	-o "$tmp/appsim" ./cmd/appsim
got="$("$tmp/appsim" version)"
if [ "$got" != "$stamp" ]; then
	echo "FAIL: ldflags version stamp did not land: 'appsim version' printed '$got', want '$stamp'" >&2
	exit 1
fi
echo "OK: ldflags stamp verified ('appsim version' reports '$stamp' when built with -X)"

echo "ALL ACCEPTANCE CHECKS PASSED"
