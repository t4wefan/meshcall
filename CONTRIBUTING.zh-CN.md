<!-- mc:block id="contrib.layout-toolchains" -->
# 贡献指南

[English](./CONTRIBUTING.md) | **简体中文**

## 仓库目录结构与最低工具链

| 目录 | 内容说明 | 最低工具链与检查命令 |
| --- | --- | --- |
| `meshcall-router/` | 独立 Go `Router`、`meshcall` CLI、6 目标代码生成器、一致性测试运行器 | Go `1.26.0`、`gofmt`、`go vet`、`go test -race` |
| `meshcall-go/` | Go 全栈运行时（服务定义、客户端、依赖注入、一致性测试固件） | Go `1.26.0`、`gofmt`、`go vet`、`go test -race` |
| `meshcall-py/` | Python 全栈运行时、契约导出器、`meshcall` CLI 启动器 | Python `>=3.11`、`uv`、`ruff`、`pyright`、`pytest` |
| `meshcall-ts/` | TypeScript Node（`meshcall`）与浏览器/边缘运行时（`meshcall/web`）、启动器 | Node `>=20`、Yarn 1、`tsc`、`node --test` |
| `meshcall-swift/` | Swift 纯客户端运行时（iOS `16+` / macOS `13+`，SwiftPM） | Swift `6.0`、macOS 上的 Xcode（`swift test`、iOS 模拟器构建） |
| `meshcall-jvm/` | Kotlin / Java / Android 纯客户端运行时（JVM `11` 字节码、Kotlin `2.1+`、`minSdk 24`） | JDK `17`、Gradle（`./gradlew build`） |
| `meshcall-arkts/` | HarmonyOS ArkTS 纯客户端运行时（API `12+`，Stage HAR） | Node `>=20`、Go `1.26.0`（安装 DevEco Studio `ohpm`/`hvigorw` 后可构建 HAR 并运行 `ohosTest`） |
| `skills/meshcall/` | 由 `meshcall init` 安装的 `SKILL.md` 源文件（镜像至 `meshcall-router/internal/skill/SKILL.md`） | `scripts/regenerate.sh skill` |
| `docs/` | 双语权威 SSOT 规范与指南（`docs/*.md` 与 `docs/zh-CN/*.md`） | Node `>=20`、`scripts/docs-blocks.mjs` |
| `demo/`、`best-practice/` | 可运行的端到端示例（独立的 `uv`、Yarn、Go 与 Swift 项目） | `scripts/check.sh demos`（`MESHCALL_STRICT=1`） |
<!-- /mc:block -->

<!-- mc:block id="contrib.protocol-first" -->
## 协议优先的变更流程

所有运行时与 `Router` 必须保持完全一致的逻辑帧、错误码、`details` 键、关闭码、超时与重连语义。任何行为或协议改动请严格按以下顺序推进：

1. **先改协议规范**：动手写实现代码前，先同步更新 [`docs/protocol.md`](docs/protocol.md) 与 [`docs/zh-CN/protocol.md`](docs/zh-CN/protocol.md)。切勿只在单一运行时中自行新增错误码、`details.reason` 或帧字段。
2. **跨运行时同步落地**：全栈特性须在 `meshcall-router/`、`meshcall-go/`、`meshcall-py/` 与 `meshcall-ts/` 中同步实现；涉及客户端行为改动时，一并更新纯客户端运行时（`meshcall-swift/`、`meshcall-jvm/`、`meshcall-arkts/`）。如需新增语言 SDK，见 [新增纯客户端运行时](docs/zh-CN/client-runtimes.md)。
3. **补充一致性测试覆盖**：
   - 服务端与协议场景位于 `meshcall-router/conformance/scenarios.go`（固件契约见 [`meshcall-router/conformance/FIXTURE.md`](meshcall-router/conformance/FIXTURE.md)），同时覆盖 `tcp` 与 `local`（Unix 套接字 / 命名管道）传输。
   - 纯客户端运行时场景位于 `meshcall-router/conformance/clients.go`（测试环境协议见 [`meshcall-router/conformance/CLIENTS.md`](meshcall-router/conformance/CLIENTS.md)）。
4. **补充跨语言互操作测试**：若变更跨越生成客户端或跨语言契约，在 `meshcall-py/tests/test_multilang_interop.py` 中补充覆盖。
5. **同步文档、`SKILL.md` 与生成客户端**：更新受影响的 SSOT 文档与 `skills/meshcall/SKILL.md`，然后运行 `scripts/regenerate.sh` 刷新入库示例客户端与内嵌 CLI 技能镜像。
6. **按块校对并锁定文档**：

```bash
node scripts/docs-blocks.mjs affected origin/main
node scripts/docs-blocks.mjs review --stale --with-upstream
node scripts/docs-blocks.mjs lock
```
<!-- /mc:block -->

<!-- mc:block id="contrib.verification" -->
## 本地验证

`scripts/check.sh` 执行与 CI 完全一致的检查流程，会自动构建 `meshcall-router` 与 `meshcall`，导出 `MESHCALL_ROUTER_BINARY` 与 `MESHCALL_RUN_INTEROP=1`，并在 `MESHCALL_STRICT=1` 下运行全部示例：

```bash
scripts/check.sh                  # 运行以下全部 10 项检查
scripts/check.sh py demos drift   # 仅运行指定部分
```

全部 10 个可选检查项如下：

| 检查项 | 执行内容 |
| --- | --- |
| `go` | 在 `meshcall-router/` 与 `meshcall-go/` 中运行 `gofmt`、`go vet` 与 `go test -race -count=1 ./...` |
| `py` | 运行 `ruff check`、`ruff format --check`、`pyright` 与 `pytest`（含跨语言互操作测试） |
| `ts` | 在 `meshcall-ts/` 中运行 `yarn check`（`tsc --noEmit`）与 `yarn test` |
| `swift` | `swift build`、对接 Go 固件的 `swift test`、iOS 模拟器构建、Swift golden 类型检查与 `demo/ts2swift`（非 macOS 或无 Xcode 时自动跳过） |
| `jvm` | 在 `meshcall-jvm/` 中运行 `./gradlew --no-daemon --quiet build`，含测试与 Kotlin golden 编译（无 JDK `17` 时自动跳过） |
| `arkts` | 执行严格 ArkTS 静态规则检查、运行时与全部 golden `client.ets` 严格编译、Noise 测试向量、42 项在线一致性测试，并在检测到 `hvigorw` 时自动构建 HAR |
| `demos` | 在 `MESHCALL_STRICT=1` 下运行全部 `demo/*` 与 `best-practice/`（任何契约告警即失败） |
| `drift` | 运行 `scripts/regenerate.sh --check`，校验入库生成客户端与 `SKILL.md` 镜像无漂移 |
| `docs` | 运行 `node --test scripts/docs-blocks.test.mjs` 与 `node scripts/docs-blocks.mjs check --strict-symbols` |
| `conformance` | 在 `tcp` 与 `local` 两种传输上，针对 Python、TypeScript 与 Go 固件运行 `meshcall-conformance` |

### 严格模式、`Makefile` 快捷命令与文档守卫

- 编写或修改服务时始终开启 `MESHCALL_STRICT=1`，让契约告警立即以带修复提示的错误暴露；详见 [契约告警与严格模式](docs/zh-CN/architecture.md#契约告警与严格模式)。
- `Makefile` 快捷别名：`make check`（`scripts/check.sh`）、`make router`（`scripts/check.sh go`）、`make regenerate`（`scripts/regenerate.sh`）与 `make drift`（`scripts/check.sh drift`）。
- 无需重新编译 Go 二进制即可直接运行文档守卫：

```bash
node scripts/docs-blocks.mjs check --strict-symbols
```
<!-- /mc:block -->

<!-- mc:block id="contrib.branch-commit-codegen" -->
## 分支、提交、代码生成与文档校对规范

### 分支命名与提交信息

- 从最新 `main` 切出分支，命名格式为 `<type>/<domain>/<topic>`：
  - `type`：`feat`、`fix`、`docs`、`test`、`build`、`refactor` 或 `chore`。
  - `domain`：`go`（`meshcall-router/`）、`py`（`meshcall-py/`）、`ts`（`meshcall-ts/`）、`gort`（`meshcall-go/`）、`swift`（`meshcall-swift/`）、`jvm`（`meshcall-jvm/`）、`arkts`（`meshcall-arkts/`）、`docs`、`ci`、`demo` 或 `skill`；跨多个目录时用 `+` 连接（例如 `feat/go+py+ts/windows-pipes`、`fix/ts/reconnect-race`、`docs/docs/http-calls`）。
- 提交信息遵循带作用域的 Conventional Commits：`type(scope): summary`（例如 `fix(ts): ...`、`feat(router): ...`、`docs(protocol): ...`）。每次提交只包含一个逻辑变更，并用 `Closes #N` 关联议题。
- 每个 Pull Request 只做一件事，合并后删除分支。禁止提交凭据、令牌、`.env` 文件或与任务无关的本地调试产物。

### 严禁手改生成代码

- 任何带有 `Generated by MeshCall` 文件头的代码（以及内嵌镜像 `meshcall-router/internal/skill/SKILL.md`）都不得手工编辑。
- 修改 `meshcall-router/internal/codegen/` 下的代码生成器时：
  1. 执行 `go -C meshcall-router test ./internal/codegen -update` 更新锁定的 golden 测试快照。
  2. 执行 `scripts/regenerate.sh` 重新生成所有入库示例客户端与内嵌技能文件。
  3. 执行 `scripts/check.sh drift` 校验无漂移。

### 文档分块校对

- 遵循 [`.agents/skills/dev-tech-writing/SKILL.md`](.agents/skills/dev-tech-writing/SKILL.md) 与 [`.agents/skills/dev-tech-writing/references/glossary.md`](.agents/skills/dev-tech-writing/references/glossary.md) 的 SSOT 边界、双语术语表与排版规范。
- 确保每个 `en` 与 `zh-CN` 块保持 1:1 技术信息对等，且通过 `--strict-symbols` 零符号漂移检查。
<!-- /mc:block -->

<!-- mc:block id="contrib.release-checklist" -->
## 发布清单

所有包与二进制共享同一个 `X.Y.Z` 语义化版本号（不使用与 PEP 440 存在拼写分歧的预发布后缀），并从 `main` 分支发布。

### 1. 统一升级版本清单

在干净的工作树上运行 `scripts/release/bump.sh X.Y.Z`：

```bash
scripts/release/bump.sh 0.5.1
```

该脚本会自动更新：

- `meshcall-py/pyproject.toml`（并刷新 `meshcall-py/uv.lock` 与各示例项目的 `uv.lock`）
- `meshcall-ts/package.json`
- `meshcall-jvm/meshcall/build.gradle.kts`（`io.github.t4wefan:meshcall`）
- `meshcall-router/internal/codegen/packages.go`（`RuntimeRelease`）
- `CHANGELOG.md`（将 `## [Unreleased]` 提升为 `## [X.Y.Z]`）

同时检查并更新 `README.md` 与 `README.zh-CN.md` 中固定版本号的安装示例（如 `io.github.t4wefan:meshcall:X.Y.Z`），并审阅 `CHANGELOG.md` 发布说明。

### 2. 重新生成快照并全量验证

```bash
go -C meshcall-router test ./internal/codegen -update
scripts/regenerate.sh
scripts/check.sh
```

### 3. 提交并推送双标签

同时为仓库根目录（`vX.Y.Z`）与 Go 子目录模块（`meshcall-go/vX.Y.Z`）打标签并推送：

```bash
git commit -am "build(release): release v0.5.1"
git push origin main
git tag v0.5.1
git tag meshcall-go/v0.5.1
git push origin v0.5.1 meshcall-go/v0.5.1
```

### 4. 自动发布工作流（`.github/workflows/release.yml`）

推送 `vX.Y.Z` 会触发 `.github/workflows/release.yml`（配合 `scripts/release/bundle.sh`）：

1. **`Router` 二进制（GoReleaser）**：在 `meshcall-router/` 运行 `go test -race ./...`，跨 14 个目标平台（Linux `amd64`/`arm64`/`386`/`armv7`/`riscv64`/`ppc64le`/`s390x`、macOS `amd64`/`arm64`、Windows `amd64`/`arm64`/`386`、FreeBSD `amd64`/`arm64`）编译静态 `meshcall-router` 与 `meshcall` 二进制，并将 `.tar.gz` 归档与 `checksums.txt` 上传至 GitHub Release。
2. **PyPI（`meshcall`）**：校验 `vX.Y.Z` 与 `meshcall-py/pyproject.toml` 一致，打包携带 Go 二进制的各平台 wheel（Linux `manylinux` 与 `musllinux`、macOS、Windows）以及纯 Python 兜底 wheel 与 sdist，通过 PyPI Trusted Publishing（OIDC）发布。
3. **npm（`meshcall` + 14 个 `meshcall-router-<os>-<cpu>` 包）**：校验 `vX.Y.Z` 与 `meshcall-ts/package.json` 一致，将 14 个平台二进制包写入 `optionalDependencies`，先发平台包再发主包 `meshcall`（`--provenance --access public`，重跑幂等）。包已存在时使用 npm Trusted Publishing（OIDC），首次发布新包时回退使用 `NPM_TOKEN`。
4. **Go、Swift 与 Maven Central（`meshcall-jvm`）**：Go 模块通过 `meshcall-go/vX.Y.Z` 标签解析，SwiftPM 消费仓库标签；`meshcall-jvm/meshcall/build.gradle.kts` 已在步骤 1 同步升级版本号，但 `.github/workflows/release.yml` 尚未接入 Maven Central 自动发布（在接入前需单独执行 Maven Central 发布，或通过 Gradle `includeBuild` 消费）。
<!-- /mc:block -->
