---
name: dev-tech-writing
description: >-
  Technical documentation writing, bilingual alignment, and block-level
  proofreading specification for MeshCall (English & Simplified Chinese).
  Use whenever writing, updating, translating, or reviewing any MeshCall
  documentation — protocol specs, architecture docs, Router ops guides,
  developer guides, SDK READMEs, CONTRIBUTING, or skills/meshcall/SKILL.md.
  Core principle: high signal-to-noise precision so skilled developers and AI
  coding assistants can implement, integrate, and debug without reading source
  code, with 1:1 bilingual information parity verified block-by-block.
---

# Developer & AI Technical Documentation Guide (`dev-tech-writing`)

Apply this specification to every documentation change in MeshCall (`en` and
`zh-CN`). Unified bilingual terminology lives in
[references/glossary.md](./references/glossary.md).

---

## 1. Audience & Core Philosophy

MeshCall documentation serves two primary readers:

1. **Experienced developers** implementing services, clients, new runtimes, or
   operating Router clusters in production.
2. **AI coding tools** (Claude Code, Codex, Cursor, Copilot, etc.) generating
   code, diagnosing RPC errors, or exploring a running Mesh.

### 1.1 High-Density Precision ("No Source Reading Required")

Every protocol rule, runtime behavior, CLI flag, or configuration option MUST
state the facts a reader needs to implement or debug correctly without opening
Go, Python, or TypeScript source files.

The **5 precision elements**:

1. **Exact surface**: frame field, method signature, CLI flag, env var, or HTTP
   header (exact spelling and case).
2. **Defaults & bounds**: exact default value, min/max clamp, capacity cap, and
   unit (`15s`, `64 MiB`, `1..128`, `>= 1s`). Never write vague prose such as
   "short timeout", "reasonable limit", or "backed off automatically" without
   the numbers.
3. **Failure contract**: exact error `code`, `details.reason`, `details.source`,
   WebSocket close code (`4401`, `4503`, `1008`, `1001`), or HTTP status (`400`,
   `401`, `403`, `429`, `503`, `504`).
4. **Recovery semantics**: whether `retryable` is `true`/`false`, whether the
   connection drops or stays open, and what the caller must do next.
5. **Cross-runtime caveats**: explicitly flag every behavioral difference across
   Python, TypeScript (Node vs. `meshcall/web`), Go, Swift, and JVM instead of
   hiding limitations.

**Scope precision to document type** so guides stay readable while specs stay
exhaustive:

- **Normative / Reference blocks** (`docs/protocol.md`, `docs/router.md`, and
  SDK API/options/error tables): strictly apply all 5 elements.
- **Conceptual / Task-oriented blocks** (`docs/guide.md`,
  `docs/architecture.md`, `docs/client-runtimes.md`, `CONTRIBUTING.md`,
  `README.md`): state only task-critical defaults, sharp caveats, and concrete
  outcomes, and link to the SSOT anchor for exhaustive rules.

### 1.2 Calm, Honest, Zero-Fluff Tone

- **Lead with the rule or outcome**, not throat-clearing preamble.
- **No marketing adjectives** ("blazing fast", "effortlessly", "ultra-clean",
  "轻松打造", "极致体验"). State concrete guarantees and trade-offs.
- **Be honest about sharp edges**: document limitations, panics, non-interception
  paths, and unsupported features explicitly so readers hit them in the docs
  rather than in production.
- **Address the reader directly**: use `you` / `your` in English and 「你」 in
  Simplified Chinese (never stiff 「您」).

### 1.3 Single Source of Truth (SSOT) & Derived Projections

Never maintain four independent copies of the same rule table. Each topic has
**one SSOT document**:

- Wire frames, error codes, `details.reason`, close codes, timeouts, flow
  control, idempotency, E2E/Noise, HTTP v1, cluster link → `docs/protocol.md`
- Router flags/env vars, cluster HA & GC, auth JSON schema, Prometheus metrics,
  `meshcall` CLI reference → `docs/router.md`
- 4-layer API, 6-runtime capability matrix, execution loops, DI, interceptors,
  contract warnings, conformance → `docs/architecture.md`
- Building a new client-only runtime → `docs/client-runtimes.md`
- Task-oriented cookbook & runnable recipes → `docs/guide.md`
- Language-specific install, exports, option defaults, errors, caveats →
  `meshcall-<lang>/README.md`
- Standalone AI operational handbook (copied into external repos by
  `meshcall init`) → `skills/meshcall/SKILL.md`

**Derived block boundary**:

- Derived blocks (in `README.md`, `docs/guide.md`, `skills/meshcall/SKILL.md`,
  or package READMEs) keep only **high-frequency decision criteria, core
  defaults, common errors, and the shortest runnable example**; omit edge-case
  state machines and exhaustive tables, and end with a relative link to the
  corresponding SSOT anchor.
- Exception: `skills/meshcall/SKILL.md` is embedded into external repos where
  `docs/` does not exist, so it stays self-contained (no relative links to
  `docs/`) while remaining linked to upstream SSOT blocks via `derivedFrom`.
- **Declaration precedence**: `docs/blocks.config.json`
  (`blocks.<id>.derivedFrom`) is the **canonical** place to declare upstream
  SSOT dependencies. Inline `derived-from="..."` on `<!-- mc:block -->` is
  optional and union-merged by `scripts/docs-blocks.mjs`; prefer updating
  `docs/blocks.config.json` so all dependency edges stay inspectable in one
  file.

---

## 2. Structural Rules for Humans & AI Scannability

1. **No walls of text**: break any paragraph exceeding **6 lines (~120–150
   words)** into bullet lists, numbered steps, or tables.
2. **Symmetric comparison tables**: when comparing options or runtimes (4 call
   shapes, 6 runtimes, standalone vs. cluster, plain vs. `NK` vs. `IK`/`IKpsk2`),
   use identical columns and criteria across every row.
3. **Structured error tables**: expand error reasons into scannable rows
   (`code` | `details.reason` | `source` | `retryable` | trigger & recovery)
   instead of cramming 8 reasons into a single 900-character table cell.
4. **Verified, runnable code snippets**:
   - Every Python, TypeScript, Go, Swift, or Kotlin snippet MUST match the
     current exported signatures in source code. Never write pseudocode or
     invent option names from memory.
   - Snippets MUST follow MeshCall best practices (return a model rather than a
     bare scalar, include descriptions/annotations, pass `MESHCALL_STRICT=1`).
   - Show the exact import path (`meshcall`, `meshcall/web`, `meshcall/otel`,
     `github.com/t4wefan/meshcall/meshcall-go`, etc.).

---

## 3. Bilingual Parity & Typography (`en` ↔ `zh-CN`)

1. **1:1 information parity**: Simplified Chinese docs are **full authoritative
   documents**, never compressed summaries of English docs. Every normative
   rule, default, limit, error code, `details.reason`, CLI flag, and
   cross-runtime caveat present in `en` MUST appear in `zh-CN` (and vice versa).
2. **Native phrasing, no literal machine translation**: write idiomatic English
   and idiomatic Simplified Chinese technical prose that reads naturally in
   each language while keeping technical meaning identical.
3. **Cross-file & arbitrary-order block mapping**: every managed document is
   100% covered by `<!-- mc:block id="..." --> ... <!-- /mc:block -->` blocks.
   Blocks match globally by `id` (and optional `part`), so `en` and `zh-CN` can
   place corresponding blocks in any section order or across different files
   when needed, while remaining strictly aligned and verifiable via
   `node scripts/docs-blocks.mjs`.
4. **Heading `#anchor` convention**: all `#anchor` fragments follow **GitHub
   Flavored Markdown native heading slugs** (Unicode/CJK characters preserved,
   ASCII lowercased, punctuation stripped, spaces mapped to `-`), enforced
   deterministically by `githubSlug()` in `scripts/docs-blocks.mjs`.

| Dimension | English (`en`) | Simplified Chinese (`zh-CN`) |
| --- | --- | --- |
| **Pronoun** | `you` / `your` | 「你」（不用「您」） |
| **Heading & label case** | Sentence case for headings and prose; preserve exact casing for API symbols, flags, and product names (`MeshCall`, `LocalRouter`, `WebSocket`). | 专有名词与 API 符号保持原拼写并用反引号标注（如 `LocalRouter`、`instance_id`、`--cluster-etcd`）。 |
| **Punctuation & spacing** | Standard ASCII punctuation; no trailing period on headings or short table labels. | 使用全角中文标点（`，。：；？！（）`）；标题与短表格标签末尾不加句号；**中英文与数字之间加半角空格**。 |
| **Numbers & units** | Arabic numerals. Duration suffixes (`ms`, `s`, `m`, `h`) attach directly (`15s`, `500ms`); byte/count units take a space (`64 MiB`, `512 B`, `3 attempts`). | 一律用阿拉伯数字。时长后缀（`ms`、`s`、`m`、`h`）紧贴数字（`15s`、`2s 超时`）；字节单位与中文量词加半角空格（`64 MiB`、`512 B`、`16 个条目`、`3 次`）。 |
| **Identifiers** | Wrap all frame kinds, fields, error codes, `details.reason`, CLI flags, env vars, HTTP headers, and paths in backticks. | 同左——禁止翻译反引号内的协议字面量（如不要把 `instance_offline` 改写为中文）。 |
| **Links** | Relative links inside the repo (absolute GitHub URLs only in PyPI/npm package `README.md` where registry rendering requires them). Never use `file:///`. | 同左；指向中文文档使用对应 `zh-CN` 路径，并确保 `#anchor` 符合 GitHub 原生 slug。 |

---

## 4. Agent Execution Guardrails & Block Proofreading Workflow

### Agent Execution Guardrails

- **Read before write**: Always open the relevant source files,
  [references/glossary.md](./references/glossary.md), and
  `docs/blocks.config.json` before drafting or updating any block. Never guess
  defaults, flags, method signatures, or error reasons from memory.
- **Document reality, flag gaps**: Describe what the current source actually
  implements. If source behavior contradicts existing docs or expected protocol
  rules, document current behavior accurately and explicitly flag the
  discrepancy to the user instead of inventing idealized behavior.
- **Preserve block integrity**: Never drop, rename, or nest `<!-- mc:block -->`
  tags unless intentionally restructuring via `docs/blocks.config.json`. Always
  update the upstream SSOT block before syncing downstream `derivedFrom` blocks;
  never edit a derived block in a way that diverges from its upstream SSOT.
- **Scope precision to doc type**: Apply all 5 elements (§1.1) strictly to
  normative/reference blocks (`docs/protocol.md`, `docs/router.md`, SDK API
  tables). For conceptual or task-oriented blocks (`docs/guide.md`,
  `docs/architecture.md`, `README.md`), state only task-critical defaults and
  caveats and link to the SSOT anchor for exhaustive rules.

### Block-Level Proofreading Workflow

1. **Read context & identify affected blocks**:
   - Open `docs/blocks.config.json`, `references/glossary.md`, and the source
     files anchored to the target block(s).
   - After editing code: run
     `node scripts/docs-blocks.mjs affected origin/main` to list impacted SSOT
     and downstream derived blocks.
   - Check current lock status: `node scripts/docs-blocks.mjs check`.
2. **Edit upstream SSOT first, then both locales and derived blocks**:
   - Update both `en` and `zh-CN` for the SSOT block first.
   - Sync every downstream `derivedFrom` block (such as `README.md`,
     `docs/guide.md`, or `skills/meshcall/SKILL.md`).
3. **Inspect side by side**:
   - Run `node scripts/docs-blocks.mjs review --stale --with-upstream` to compare
     `en`, `zh-CN`, and upstream SSOT context.
4. **Run the 8-point proofreading checklist** (§5 below) on every modified block.
5. **Lock & verify**:
   - Run `node scripts/docs-blocks.mjs lock <id ...>` (or `lock` for all).
   - If `skills/meshcall/SKILL.md` changed, run `scripts/regenerate.sh skill`.
   - Run `node scripts/docs-blocks.mjs check --strict-symbols` and
     `scripts/check.sh drift` until green.

---

## 5. Pre-Lock 8-Point Proofreading Checklist

Run through every item before locking a block:

1. **Source verified**: every API signature, CLI flag, env var, error code,
   `details.reason`, close code, and numeric default matches current source.
2. **Code verified**: every code snippet compiles/runs against current exports
   and obeys MeshCall strict-mode rules.
3. **Right-sized precision**: normative/reference blocks cover all 5 applicable
   elements (§1.1); conceptual/task blocks state task-critical defaults/caveats
   and link to the SSOT anchor.
4. **SSOT & derived boundary respected**: exhaustive wire/ops rules live in
   their SSOT block; derived blocks stay concise, declare `derivedFrom` in
   `docs/blocks.config.json`, and link back to SSOT (except standalone
   `SKILL.md`).
5. **Scannable structure**: no >6-line walls of text; multi-dimensional rules
   use symmetric tables or structured lists.
6. **1:1 bilingual parity**: `en` and `zh-CN` carry the exact same technical
   facts, symbols, constraints, and links in idiomatic native prose.
7. **Glossary & typography**: terms match [glossary.md](./references/glossary.md);
   punctuation, duration vs. unit spacing, numerals, `#anchor` slugs, and
   backtick usage follow §3.
8. **CI guards clean**: `node scripts/docs-blocks.mjs check --strict-symbols`
   passes with zero stale blocks, zero broken anchors/links, and clean mirrors.
