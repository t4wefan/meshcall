#!/usr/bin/env bash
# The one command that verifies the whole repository. CI runs the same steps.
#
#   scripts/check.sh                  everything
#   scripts/check.sh py demos drift   some parts: go | py | ts | swift | jvm | arkts | demos | drift | docs | conformance
set -euo pipefail
cd "$(dirname "$0")/.."
export MESHCALL_ROUTER_BINARY="$PWD/meshcall-router/bin/meshcall-router"
export MESHCALL_RUN_INTEROP=1
export NODE_OPTIONS="${NODE_OPTIONS:-} --no-deprecation"

step() { printf '\n==> %s\n' "$*"; }

router() {
  step "build router"
  (cd meshcall-router && CGO_ENABLED=0 go build -trimpath -ldflags="-X main.version=local" -o bin/meshcall-router ./cmd/meshcall-router \
    && CGO_ENABLED=0 go build -trimpath -ldflags="-X main.version=local" -o bin/meshcall ./cmd/meshcall)
}
go_checks() {
  step "go vet + race tests (Router, CLI, Go runtime)"
  (cd meshcall-router && test -z "$(gofmt -l .)" && go vet ./... && go test -race -count=1 ./...)
  (cd meshcall-go && test -z "$(gofmt -l .)" && go vet ./... && go test -race -count=1 ./...)
}
py_checks() {
  step "python lint, types, tests (incl. interop)"
  # The interop tests build and run the TypeScript runtime.
  (cd meshcall-ts && yarn -s install --frozen-lockfile)
  (cd meshcall-py && uv sync --frozen --quiet && uv run ruff check src tests ../demo && uv run ruff format --check src tests \
    && uv run pyright src tests ../demo && uv run pytest -q)
}
ts_checks() {
  step "typescript types + tests"
  (cd meshcall-ts && yarn -s install --frozen-lockfile && yarn -s run check && yarn -s test)
}
swift_checks() {
  step "swift build + tests (client against the Go fixture), generated Swift type-checks"
  # CryptoKit and URLSessionWebSocketTask: the runtime targets Apple platforms.
  if [ "$(uname)" != Darwin ] || ! command -v swift >/dev/null; then echo "needs macOS and Swift: skipped"; return 0; fi
  # XCTest and the iOS SDK come with Xcode, not the Command Line Tools.
  local xcode=1
  if ! xcrun --find xctest >/dev/null 2>&1; then
    xcode=0
    echo "no Xcode (XCTest, iOS SDK): tests and the iOS build skipped;" \
      "set DEVELOPER_DIR=/Applications/Xcode.app/Contents/Developer to run them"
  fi
  (cd meshcall-swift && swift build)
  if [ "$xcode" = 1 ]; then
    # The client environment (conformance/CLIENTS.md) with the Go fixture.
    (cd meshcall-router && go build -o bin/meshcall-conformance ./cmd/meshcall-conformance)
    (cd meshcall-go && go build -o bin/conformance-fixture ./conformance/fixture)
    (cd meshcall-swift && export MESHCALL_CONFORMANCE_BINARY="$PWD/../meshcall-router/bin/meshcall-conformance" \
      MESHCALL_FIXTURE_BINARY="$PWD/../meshcall-go/bin/conformance-fixture" && swift test)
    # The runtime's first users are iOS apps: it must build for iOS too.
    (cd meshcall-swift && swift build --scratch-path .build/ios --sdk "$(xcrun --sdk iphonesimulator --show-sdk-path)" \
      --triple arm64-apple-ios16.0-simulator)
  fi
  # Every golden Swift client the generator pins must compile against the runtime.
  # The module sits in the bin path (swiftbuild) or in its Modules/ (native build system).
  local modules
  modules=$(cd meshcall-swift && swift build --show-bin-path)
  for f in meshcall-router/internal/codegen/testdata/*/client.swift; do
    swiftc -typecheck -swift-version 6 -I "$modules" -I "$modules/Modules" "$f" || { echo "does not compile: $f"; return 1; }
  done
  (cd demo/ts2swift && swift run TS2SwiftDemo >/dev/null)
}
jvm_checks() {
  step "jvm (meshcall-jvm): build, tests against the Router and the Go fixture, every golden Kotlin client compiled"
  # Run it: macOS ships a /usr/bin/java stub that exists without any JDK.
  if ! "${JAVA_HOME:+$JAVA_HOME/bin/}java" -version >/dev/null 2>&1; then echo "needs a JDK (17): skipped"; return 0; fi
  (cd meshcall-jvm && ./gradlew --no-daemon --quiet build)
}
arkts_checks() {
  step "arkts (meshcall-arkts): strict ArkTS rules, golden client.ets compilation, Noise vectors, 42 conformance scenarios, and HAR build"
  if [ ! -d meshcall-ts/node_modules/typescript ] || [ ! -d meshcall-ts/node_modules/ws ]; then
    if command -v yarn >/dev/null 2>&1; then
      (cd meshcall-ts && yarn -s install --frozen-lockfile)
    else
      (cd meshcall-ts && corepack yarn -s install --frozen-lockfile)
    fi
  fi
  (cd meshcall-router && go build -o bin/meshcall-conformance ./cmd/meshcall-conformance)
  (cd meshcall-go && go build -o bin/conformance-fixture ./conformance/fixture)
  MESHCALL_CONFORMANCE_BINARY="$PWD/meshcall-router/bin/meshcall-conformance" \
    MESHCALL_FIXTURE_BINARY="$PWD/meshcall-go/bin/conformance-fixture" \
    node meshcall-arkts/tests/run-tests.mjs
  local hvigor_bin=""
  if command -v hvigorw >/dev/null 2>&1; then
    hvigor_bin="hvigorw"
  elif [ -x /Applications/DevEco-Studio.app/Contents/tools/hvigor/bin/hvigorw ]; then
    export DEVECO_HOME="/Applications/DevEco-Studio.app/Contents"
    export DEVECO_SDK_HOME="$DEVECO_HOME/sdk"
    export PATH="$DEVECO_HOME/tools/node/bin:$DEVECO_HOME/tools/ohpm/bin:$DEVECO_HOME/tools/hvigor/bin:$PATH"
    hvigor_bin="hvigorw"
  fi
  if [ -n "$hvigor_bin" ]; then
    (cd meshcall-arkts && ohpm install --all && hvigorw assembleHar --mode module -p module=meshcall@default -p product=default -p buildMode=release --no-daemon)
  else
    echo "no hvigorw (DevEco Studio / HarmonyOS CLI tools): HAR build skipped"
  fi
}
demos() {
  step "demos end to end (MESHCALL_STRICT=1: contract warnings fail)"
  export MESHCALL_STRICT=1
  # yarn keeps stale copies of file: dependencies whose version did not change.
  rm -rf demo/py2ts/ts-client/node_modules/meshcall demo/ts2py/ts-server/node_modules/meshcall best-practice/ts-client/node_modules/meshcall
  local log
  log=$(mktemp)
  for d in quickstart py2ts showcase router ts2py best-practice; do
    printf '%s... ' "$d"
    dir="demo/$d"
    [ "$d" = best-practice ] && dir="$d"
    # uv caches builds of path dependencies; force the ones that live in this repo.
    reinstall="--reinstall-package meshcall"
    [ "$d" = ts2py ] && reinstall="$reinstall --reinstall-package meshcall-demo-ts2py-client"
    [ "$d" = best-practice ] && reinstall="$reinstall --reinstall-package meshcall-best-practice"
    if [ "$d" = router ]; then
      (cd "$dir" && env -u MESHCALL_ROUTER_BINARY uv run --locked $reinstall demo >"$log" 2>&1) || { echo FAILED; cat "$log"; return 1; }
    else
      (cd "$dir" && uv run --locked $reinstall demo >"$log" 2>&1) || { echo FAILED; cat "$log"; return 1; }
    fi
    echo ok
  done
  unset MESHCALL_STRICT
}
drift() {
  step "generated clients match their generators"
  scripts/regenerate.sh --check
}
docs_checks() {
  step "documentation blocks, bilingual parity, anchors, mirrors, and tool tests"
  node --test scripts/docs-blocks.test.mjs
  node scripts/docs-blocks.mjs check --strict-symbols
}
conformance() {
  step "protocol conformance (Python, TypeScript and Go fixtures)"
  (cd meshcall-router && go build -o bin/meshcall-conformance ./cmd/meshcall-conformance)
  (cd meshcall-ts && yarn -s install --frozen-lockfile && yarn -s build)
  (cd meshcall-py && uv sync --frozen --quiet)
  (cd meshcall-go && go build -o bin/conformance-fixture ./conformance/fixture)
  # TCP and the local transport (a Unix socket here, a named pipe on Windows).
  for transport in tcp local; do
    printf 'python (%s)... ' "$transport"
    meshcall-router/bin/meshcall-conformance --transport "$transport" --fixture "uv run --project $PWD/meshcall-py --locked python $PWD/meshcall-py/conformance/fixture.py" >"$PWD/.conformance-py.log" 2>&1 \
      && echo ok || { echo FAILED; cat .conformance-py.log; return 1; }
    printf 'typescript (%s)... ' "$transport"
    meshcall-router/bin/meshcall-conformance --transport "$transport" --fixture "node $PWD/meshcall-ts/dist/conformance/fixture.js" >"$PWD/.conformance-ts.log" 2>&1 \
      && echo ok || { echo FAILED; cat .conformance-ts.log; return 1; }
    printf 'go (%s)... ' "$transport"
    meshcall-router/bin/meshcall-conformance --transport "$transport" --fixture "$PWD/meshcall-go/bin/conformance-fixture" >"$PWD/.conformance-go.log" 2>&1 \
      && echo ok || { echo FAILED; cat .conformance-go.log; return 1; }
  done
  rm -f .conformance-py.log .conformance-ts.log .conformance-go.log
}

parts=${*:-all}
need_router=0
for part in $parts; do
  if [ "$part" != "docs" ]; then need_router=1; break; fi
done
if [ "$need_router" = 1 ]; then router; fi
for part in $parts; do
  case $part in
    all)   go_checks; py_checks; ts_checks; swift_checks; jvm_checks; arkts_checks; demos; drift; docs_checks; conformance ;;
    go)    go_checks ;;
    py)    py_checks ;;
    ts)    ts_checks ;;
    swift) swift_checks ;;
    jvm)   jvm_checks ;;
    arkts) arkts_checks ;;
    demos) demos ;;
    drift) drift ;;
    docs)  docs_checks ;;
    conformance) conformance ;;
    *) echo "usage: scripts/check.sh [go|py|ts|swift|jvm|arkts|demos|drift|docs|conformance]..." >&2; exit 2 ;;
  esac
done
printf '\nall checks passed\n'
