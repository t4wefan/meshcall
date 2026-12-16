import assert from "node:assert/strict";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import test from "node:test";

import {
  collectAllBlocks,
  extractTechnicalSymbols,
  findAffectedBlocks,
  githubSlug,
  runCheck,
  runLock,
} from "./docs-blocks.mjs";

function makeTempRepo(files) {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "meshcall-docs-blocks-"));
  for (const [rel, content] of Object.entries(files)) {
    const abs = path.join(dir, rel);
    fs.mkdirSync(path.dirname(abs), { recursive: true });
    fs.writeFileSync(abs, content, "utf8");
  }
  return dir;
}

test("githubSlug handles English, punctuation, and CJK headings", () => {
  assert.equal(githubSlug("HTTP calls (`/v1/call`)"), "http-calls-v1call");
  assert.equal(githubSlug("错误码与 `details.reason`"), "错误码与-detailsreason");
  assert.equal(githubSlug("A — B"), "a--b");
});

test("cross-file & multi-part bilingual mapping, derivedFrom staleness, and strict symbols", () => {
  const repo = makeTempRepo({
    "docs/blocks.config.json": JSON.stringify({
      version: 1,
      locales: {
        en: ["docs/a.md", "docs/b.md", "skills/SKILL.md"],
        "zh-CN": ["docs/zh-CN/combined.md"],
      },
      exactMirrors: [{ source: "skills/SKILL.md", mirror: "internal/SKILL.md" }],
      blocks: {
        "proto.errors": {
          sources: ["meshcall-router/internal/router/protocol.go"],
        },
        "skill.errors": {
          derivedFrom: ["proto.errors"],
        },
      },
    }),
    "docs/a.md": [
      '<!-- mc:block id="proto.errors" part="1" -->',
      "## Errors",
      "Use `pairing_unknown` and `--cluster-etcd` with `4503`.",
      "<!-- /mc:block -->",
      "",
    ].join("\n"),
    "docs/b.md": [
      '<!-- mc:block id="proto.errors" part="2" -->',
      "See [Errors](a.md#errors) for `/v1/openapi.json`.",
      "<!-- /mc:block -->",
      "",
    ].join("\n"),
    "docs/zh-CN/combined.md": [
      '<!-- mc:block id="proto.errors" -->',
      "## 错误码",
      "使用 `pairing_unknown`、`--cluster-etcd`、`4503` 与 `/v1/openapi.json`。",
      "<!-- /mc:block -->",
      "",
    ].join("\n"),
    "skills/SKILL.md": [
      '<!-- mc:block id="skill.errors" lang-only="en" -->',
      "# Skill Errors",
      "Short summary of `pairing_unknown`.",
      "<!-- /mc:block -->",
      "",
    ].join("\n"),
    "internal/SKILL.md": [
      '<!-- mc:block id="skill.errors" lang-only="en" -->',
      "# Skill Errors",
      "Short summary of `pairing_unknown`.",
      "<!-- /mc:block -->",
      "",
    ].join("\n"),
  });

  // Before lock -> unlocked error
  let res = runCheck(repo, { strictSymbols: true });
  assert.equal(res.ok, false);
  assert.ok(res.errors.some((e) => e.includes('UNLOCKED block "proto.errors"')));

  // Lock all -> passes cleanly
  runLock(repo);
  res = runCheck(repo, { strictSymbols: true });
  assert.equal(res.ok, true, res.errors.join("\n"));
  assert.equal(res.totalBlocks, 2);

  // Edit upstream EN block -> flags both proto.errors AND derived skill.errors
  fs.writeFileSync(
    path.join(repo, "docs/a.md"),
    [
      '<!-- mc:block id="proto.errors" part="1" -->',
      "## Errors",
      "Use `pairing_unknown`, `instance_id_held`, and `--cluster-etcd` with `4503`.",
      "<!-- /mc:block -->",
      "",
    ].join("\n"),
    "utf8"
  );
  res = runCheck(repo, { strictSymbols: true });
  assert.equal(res.ok, false);
  assert.ok(res.errors.some((e) => e.includes('STALE block "proto.errors"')));
  assert.ok(res.errors.some((e) => e.includes('STALE block "skill.errors"') && e.includes("upstream changed: proto.errors")));
  assert.ok(res.errors.some((e) => e.includes("SYMBOL DRIFT") && e.includes("instance_id_held")));

  // Affected check traces direct + downstream derived blocks
  const config = JSON.parse(fs.readFileSync(path.join(repo, "docs/blocks.config.json"), "utf8"));
  const { derivedMap } = collectAllBlocks(repo, config);
  const affected = findAffectedBlocks(config, derivedMap, [
    "meshcall-router/internal/router/protocol.go",
  ]);
  assert.deepEqual(Object.keys(affected.direct), ["proto.errors"]);
  assert.deepEqual(Object.keys(affected.downstream), ["skill.errors"]);

  fs.rmSync(repo, { recursive: true, force: true });
});

test("rejects broken anchor, untracked content, and mirror drift", () => {
  const repo = makeTempRepo({
    "docs/blocks.config.json": JSON.stringify({
      version: 1,
      locales: {
        en: ["docs/a.md"],
        "zh-CN": ["docs/zh-CN/a.md"],
      },
      exactMirrors: [{ source: "docs/a.md", mirror: "docs/a-copy.md" }],
    }),
    "docs/a.md": [
      "Untracked line outside block",
      '<!-- mc:block id="a.one" -->',
      "# Title",
      "See [Missing](#nonexistent).",
      "<!-- /mc:block -->",
      "",
    ].join("\n"),
    "docs/a-copy.md": "different\n",
    "docs/zh-CN/a.md": [
      '<!-- mc:block id="a.one" -->',
      "# 标题",
      "<!-- /mc:block -->",
      "",
    ].join("\n"),
  });

  const res = runCheck(repo);
  assert.equal(res.ok, false);
  assert.ok(res.errors.some((e) => e.includes("untracked content outside any mc:block")));
  assert.ok(res.errors.some((e) => e.includes('broken anchor "#nonexistent"')));
  assert.ok(res.errors.some((e) => e.includes("Exact mirror drift")));

  fs.rmSync(repo, { recursive: true, force: true });
});

test("extractTechnicalSymbols ignores fenced code blocks and captures flags/errors/routes", () => {
  const syms = extractTechnicalSymbols(
    [
      "Pass `--cluster-etcd` or `MESHCALL_ROUTER_URL` to `/v1/openapi.json` (`W006`, `Noise_IKpsk2_25519_AESGCM_SHA256`, `pairing_unknown`, `4401`).",
      "```bash",
      "meshcall --ignored-in-fence",
      "```",
    ].join("\n")
  );
  assert.ok(syms.has("--cluster-etcd"));
  assert.ok(syms.has("MESHCALL_ROUTER_URL"));
  assert.ok(syms.has("/v1/openapi.json"));
  assert.ok(syms.has("W006"));
  assert.ok(syms.has("Noise_IKpsk2_25519_AESGCM_SHA256"));
  assert.ok(syms.has("pairing_unknown"));
  assert.ok(syms.has("4401"));
  assert.equal(syms.has("--ignored-in-fence"), false);
});

test("allows leading YAML frontmatter before first block and ignores inline-code links", () => {
  const repo = makeTempRepo({
    "docs/blocks.config.json": JSON.stringify({
      version: 1,
      locales: {
        en: ["skills/SKILL.md"],
        "zh-CN": [],
      },
    }),
    "skills/SKILL.md": [
      "---",
      "name: demo",
      "description: test",
      "---",
      "",
      '<!-- mc:block id="skill.intro" lang-only="en" -->',
      "# Skill",
      "Use `Meta[T](\"x-user\")` cleanly.",
      "<!-- /mc:block -->",
      "",
    ].join("\n"),
  });

  runLock(repo);
  const res = runCheck(repo, { strictSymbols: true });
  assert.equal(res.ok, true, res.errors.join("\n"));
  assert.equal(res.totalBlocks, 1);

  fs.rmSync(repo, { recursive: true, force: true });
});
