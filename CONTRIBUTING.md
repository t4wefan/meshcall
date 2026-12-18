<!-- mc:block id="contrib.layout-toolchains" -->
# Contributing

**English** | [简体中文](./CONTRIBUTING.zh-CN.md)

## Repository Layout & Minimum Toolchains

| Directory | Contents | Minimum Toolchain & Checks |
| --- | --- | --- |
| `meshcall-router/` | Standalone Go Router, `meshcall` CLI, 6-target codegen, conformance runner | Go `1.26.0`, `gofmt`, `go vet`, `go test -race` |
| `meshcall-go/` | Go full-stack runtime (services, clients, DI, conformance fixture) | Go `1.26.0`, `gofmt`, `go vet`, `go test -race` |
| `meshcall-py/` | Python full-stack runtime, contract exporter, `meshcall` CLI launcher | Python `>=3.11`, `uv`, `ruff`, `pyright`, `pytest` |
| `meshcall-ts/` | TypeScript Node (`meshcall`) & browser/edge (`meshcall/web`) runtime, launcher | Node `>=20`, Yarn 1, `tsc`, `node --test` |
| `meshcall-swift/` | Swift client-only runtime (iOS `16+` / macOS `13+`, SwiftPM) | Swift `6.0`, Xcode on macOS (`swift test`, iOS simulator build) |
| `meshcall-jvm/` | Kotlin/Java/Android client-only runtime (JVM `11` bytecode, Kotlin `2.1+`, `minSdk 24`) | JDK `17`, Gradle (`./gradlew build`) |
| `meshcall-arkts/` | HarmonyOS ArkTS client-only runtime (API `12+`, Stage HAR) | Node `>=20`, Go `1.26.0` (optional DevEco Studio `ohpm`/`hvigorw` for HAR & `ohosTest`) |
| `skills/meshcall/` | Source `SKILL.md` installed by `meshcall init` (mirrored into `meshcall-router/internal/skill/SKILL.md`) | `scripts/regenerate.sh skill` |
| `docs/` | Bilingual SSOT specs and guides (`docs/*.md` and `docs/zh-CN/*.md`) | Node `>=20`, `scripts/docs-blocks.mjs` |
| `demo/`, `best-practice/` | Runnable end-to-end examples (independent `uv`, Yarn, Go, and Swift projects) | `scripts/check.sh demos` (`MESHCALL_STRICT=1`) |
<!-- /mc:block -->

<!-- mc:block id="contrib.protocol-first" -->
## Protocol-First Change Workflow

All runtimes and the Router must share identical wire frames, error codes, `details` keys, close codes, timeouts, and reconnect rules. Follow this order for any behavior or protocol change:

1. **Protocol spec first**: update [`docs/protocol.md`](docs/protocol.md) and [`docs/zh-CN/protocol.md`](docs/zh-CN/protocol.md) before writing implementation code. Do not invent error codes, `details.reason` values, or frame fields in a single runtime.
2. **Implement across runtimes**: land full-stack features together in `meshcall-router/`, `meshcall-go/`, `meshcall-py/`, and `meshcall-ts/`, and update client-only runtimes (`meshcall-swift/`, `meshcall-jvm/`, `meshcall-arkts/`) whenever client behavior changes. See [Adding a Client Runtime](docs/client-runtimes.md) when adding a new client SDK.
3. **Add conformance coverage**:
   - Server and protocol scenarios live in `meshcall-router/conformance/scenarios.go` (fixture contract in [`meshcall-router/conformance/FIXTURE.md`](meshcall-router/conformance/FIXTURE.md)), run over both `tcp` and `local` (Unix socket / named pipe) transports.
   - Client-only runtime scenarios live in `meshcall-router/conformance/clients.go` (harness protocol in [`meshcall-router/conformance/CLIENTS.md`](meshcall-router/conformance/CLIENTS.md)).
4. **Add cross-language interop tests**: when a change crosses generated clients or contracts, cover it in `meshcall-py/tests/test_multilang_interop.py`.
5. **Sync docs, `SKILL.md`, and generated clients**: update affected SSOT docs and `skills/meshcall/SKILL.md`, then run `scripts/regenerate.sh` to refresh checked-in demo clients and the embedded CLI skill mirror.
6. **Proofread and lock doc blocks**:

```bash
node scripts/docs-blocks.mjs affected origin/main
node scripts/docs-blocks.mjs review --stale --with-upstream
node scripts/docs-blocks.mjs lock
```
<!-- /mc:block -->

<!-- mc:block id="contrib.verification" -->
## Local Verification

`scripts/check.sh` runs the exact same checks as CI. It automatically builds `meshcall-router` and `meshcall`, sets `MESHCALL_ROUTER_BINARY` and `MESHCALL_RUN_INTEROP=1`, and runs demos with `MESHCALL_STRICT=1`:

```bash
scripts/check.sh                  # all 10 parts below
scripts/check.sh py demos drift   # run selected parts only
```

The 10 selectable parts are:

| Part | What it runs |
| --- | --- |
| `go` | `gofmt`, `go vet`, and `go test -race -count=1 ./...` in `meshcall-router/` and `meshcall-go/` |
| `py` | `ruff check`, `ruff format --check`, `pyright`, and `pytest` (including cross-language interop) |
| `ts` | `yarn check` (`tsc --noEmit`) and `yarn test` in `meshcall-ts/` |
| `swift` | `swift build`, `swift test` against the Go fixture, iOS simulator build, golden Swift typecheck, and `demo/ts2swift` (skipped off macOS or without Xcode) |
| `jvm` | `./gradlew --no-daemon --quiet build` in `meshcall-jvm/` including tests and golden Kotlin compilation (skipped without JDK `17`) |
| `arkts` | Static ArkTS rule checks, strict compilation of core + golden `client.ets`, Noise vectors, 42 live conformance scenarios, and `hvigorw assembleHar` when DevEco CLI tools are installed |
| `demos` | All `demo/*` and `best-practice/` runners under `MESHCALL_STRICT=1` (contract warnings fail) |
| `drift` | `scripts/regenerate.sh --check` to verify checked-in generated clients and `SKILL.md` mirror have zero drift |
| `docs` | `node --test scripts/docs-blocks.test.mjs` and `node scripts/docs-blocks.mjs check --strict-symbols` |
| `conformance` | `meshcall-conformance` against Python, TypeScript, and Go fixtures over both `tcp` and `local` transports |

### Strict Mode, `Makefile` Targets, and Doc Guards

- Set `MESHCALL_STRICT=1` whenever writing or editing a service so advisory contract warnings fail immediately with actionable hints; see [Contract warnings and strict mode](docs/architecture.md#contract-warnings-and-strict-mode).
- Convenience `Makefile` aliases: `make check` (`scripts/check.sh`), `make router` (`scripts/check.sh go`), `make regenerate` (`scripts/regenerate.sh`), and `make drift` (`scripts/check.sh drift`).
- Run documentation checks directly without rebuilding Go binaries:

```bash
node scripts/docs-blocks.mjs check --strict-symbols
```
<!-- /mc:block -->

<!-- mc:block id="contrib.branch-commit-codegen" -->
## Branches, Commits, Codegen & Doc Proofreading

### Branch Naming & Commits

- Create branches from the latest `main` using `<type>/<domain>/<topic>`:
  - `type`: `feat`, `fix`, `docs`, `test`, `build`, `refactor`, or `chore`.
  - `domain`: `go` (`meshcall-router/`), `py` (`meshcall-py/`), `ts` (`meshcall-ts/`), `gort` (`meshcall-go/`), `swift` (`meshcall-swift/`), `jvm` (`meshcall-jvm/`), `arkts` (`meshcall-arkts/`), `docs`, `ci`, `demo`, or `skill`; join multiple domains with `+` (for example, `feat/go+py+ts/windows-pipes`, `fix/ts/reconnect-race`, `docs/docs/http-calls`).
- Use scoped Conventional Commits: `type(scope): summary` (for example, `fix(ts): ...`, `feat(router): ...`, `docs(protocol): ...`). Keep one logical change per commit and reference issues with `Closes #N`.
- Keep one concern per pull request and delete the branch after merging. Never commit credentials, tokens, `.env` files, or unrelated local artifacts.

### Never Hand-Edit Generated Code

- Files carrying a `Generated by MeshCall` header (and the embedded mirror `meshcall-router/internal/skill/SKILL.md`) are never edited by hand.
- When changing a code generator under `meshcall-router/internal/codegen/`:
  1. Update pinned golden fixtures with `go -C meshcall-router test ./internal/codegen -update`.
  2. Regenerate all checked-in demo clients and the embedded skill with `scripts/regenerate.sh`.
  3. Verify with `scripts/check.sh drift`.

### Documentation Block Proofreading

- Follow [`.agents/skills/dev-tech-writing/SKILL.md`](.agents/skills/dev-tech-writing/SKILL.md) and [`.agents/skills/dev-tech-writing/references/glossary.md`](.agents/skills/dev-tech-writing/references/glossary.md) for SSOT boundaries, bilingual terminology, and typography.
- Keep `en` and `zh-CN` blocks at 1:1 technical parity with zero symbol drift (`--strict-symbols`).
<!-- /mc:block -->

<!-- mc:block id="contrib.release-checklist" -->
## Release Checklist

All packages and binaries share a single `X.Y.Z` SemVer version (no pre-release suffixes that diverge from PEP 440) and are released from `main`.

### 1. Bump Version Manifests

Run `scripts/release/bump.sh X.Y.Z` on a clean working tree:

```bash
scripts/release/bump.sh 0.5.1
```

This updates:

- `meshcall-py/pyproject.toml` (and refreshes `meshcall-py/uv.lock` plus demo `uv.lock` files)
- `meshcall-ts/package.json`
- `meshcall-jvm/meshcall/build.gradle.kts` (`io.github.t4wefan:meshcall`)
- `meshcall-router/internal/codegen/packages.go` (`RuntimeRelease`)
- `CHANGELOG.md` (promotes `## [Unreleased]` to `## [X.Y.Z]`)

Also update any version-pinned install snippets in `README.md` and `README.zh-CN.md` (such as `io.github.t4wefan:meshcall:X.Y.Z`), and review the `CHANGELOG.md` release notes.

### 2. Regenerate Fixtures & Verify

```bash
go -C meshcall-router test ./internal/codegen -update
scripts/regenerate.sh
scripts/check.sh
```

### 3. Commit and Push Dual Tags

Tag both the repository root (`vX.Y.Z`) and the Go subdirectory module (`meshcall-go/vX.Y.Z`):

```bash
git commit -am "build(release): release v0.5.1"
git push origin main
git tag v0.5.1
git tag meshcall-go/v0.5.1
git push origin v0.5.1 meshcall-go/v0.5.1
```

### 4. Automated Release Workflow (`.github/workflows/release.yml`)

Pushing `vX.Y.Z` triggers `.github/workflows/release.yml` (paired with `scripts/release/bundle.sh`):

1. **Router binaries (GoReleaser)**: runs `go test -race ./...` in `meshcall-router/`, builds static `meshcall-router` and `meshcall` binaries across 14 targets (Linux `amd64`/`arm64`/`386`/`armv7`/`riscv64`/`ppc64le`/`s390x`, macOS `amd64`/`arm64`, Windows `amd64`/`arm64`/`386`, FreeBSD `amd64`/`arm64`), and publishes `.tar.gz` archives plus `checksums.txt` to the GitHub Release.
2. **PyPI (`meshcall`)**: verifies `vX.Y.Z` matches `meshcall-py/pyproject.toml`, packs platform wheels (`manylinux` and `musllinux` on Linux, macOS, and Windows) carrying the Go binaries plus the pure fallback wheel and sdist, and publishes via PyPI Trusted Publishing (OIDC).
3. **npm (`meshcall` + 14 `meshcall-router-<os>-<cpu>` packages)**: verifies `vX.Y.Z` matches `meshcall-ts/package.json`, bundles the 14 platform binary packages as `optionalDependencies`, and publishes platform packages first followed by `meshcall` (`--provenance --access public`, idempotent across re-runs). Uses npm Trusted Publishing (OIDC) once packages exist, or `NPM_TOKEN` for brand-new packages.
4. **Go, Swift, and Maven Central (`meshcall-jvm`)**: the Go module resolves from the `meshcall-go/vX.Y.Z` tag and SwiftPM consumes the repository tag; `meshcall-jvm/meshcall/build.gradle.kts` is versioned in step 1, while Maven Central publication is not yet automated in `.github/workflows/release.yml` (handle Maven Central release separately or consume via Gradle `includeBuild` until wired).
<!-- /mc:block -->
