#!/usr/bin/env node
/**
 * MeshCall — Bilingual Block-Aligned Documentation CLI & CI Guard
 *
 * Syntax inside managed Markdown files:
 *   <!-- mc:block id="namespace.topic" -->
 *   ...markdown content...
 *   <!-- /mc:block -->
 *
 * Optional attributes:
 *   lang-only="en" | "zh-CN"          Single-locale block (e.g. embedded SKILL.md)
 *   part="1"                          Multi-part block split across positions/files
 *   derived-from="proto.errors,..."   Upstream SSOT block IDs (also configurable in blocks.config.json)
 *
 * Cross-file & arbitrary-order mapping:
 *   Blocks are indexed globally by `id` (and `part` when split), not by filename
 *   or heading order. One logical block can correspond to different sections or
 *   different files across locales.
 *
 * Commands:
 *   node scripts/docs-blocks.mjs check [--json] [--strict-symbols]
 *   node scripts/docs-blocks.mjs lock [block-id ...]
 *   node scripts/docs-blocks.mjs review [--stale] [--with-upstream] [block-id ...]
 *   node scripts/docs-blocks.mjs map [--json] [--graph]
 *   node scripts/docs-blocks.mjs affected [git-ref] [--json]
 */

import { execFileSync } from "node:child_process";
import crypto from "node:crypto";
import fs from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";

const __dirname = path.dirname(fileURLToPath(import.meta.url));
const DEFAULT_REPO_ROOT = path.resolve(__dirname, "..");

const OPEN_TAG_RE = /^<!--\s*mc:block\s+([^>]+?)\s*-->$/;
const CLOSE_TAG_RE = /^<!--\s*\/mc:block\s*-->$/;
const ATTR_RE = /([a-z-]+)="([^"]+)"/g;
const ID_RE = /^[a-z0-9][a-z0-9._-]*$/;
const PART_RE = /^[a-z0-9][a-z0-9._-]*$/;

const PROTOCOL_ERROR_CODES = new Set([
  "invalid_argument",
  "method_not_found",
  "unauthenticated",
  "permission_denied",
  "deadline_exceeded",
  "cancelled",
  "unavailable",
  "resource_exhausted",
  "protocol_error",
  "internal",
]);

const PROTOCOL_CLOSE_CODES = new Set(["1001", "1008", "4401", "4403", "4429", "4503"]);

const PROTOCOL_REASONS = new Set([
  "instance_required",
  "idempotency_key_on_duplex",
  "reserved_metadata",
  "no_instances",
  "instance_lost",
  "instance_draining",
  "instance_offline",
  "circuit_open",
  "balance_disabled",
  "node_lost",
  "instance_id_held",
  "cluster_store_unavailable",
  "router_draining",
  "router_shutdown",
  "overloaded",
  "frame_too_large",
  "flow_control_violation",
  "idle",
  "tunnel_scope",
  "tunnel_rejected",
  "tunnel_e2e_required",
  "e2e_peer_required",
  "policy_violation",
  "tunnel_revoked",
  "tunnel_closed",
  "key_changed",
  "token_revoked",
  "token_expired",
  "e2e_handshake_failed",
  "pairing_unknown",
  "e2e_session_unknown",
  "e2e_frame_rejected",
  "invalid_response",
  "invalid_output_item",
  "credential_source",
  "duplex_over_http",
  "missing_metadata",
  "invalid_metadata",
  "http_method",
  "http_path",
  "http_content_type",
  "http_body",
  "http_header",
  "store_unavailable",
]);

export function normalizeBlockContent(raw) {
  return raw
    .replace(/\r\n/g, "\n")
    .split("\n")
    .map((line) => line.replace(/[ \t]+$/g, ""))
    .join("\n")
    .trim();
}

export function sha256(text) {
  return crypto.createHash("sha256").update(text, "utf8").digest("hex").slice(0, 16);
}

export function stripCodeFences(raw) {
  const lines = raw.replace(/\r\n/g, "\n").split("\n");
  let fenceChar = null;
  let fenceLen = 0;
  return lines
    .map((line) => {
      const m = line.match(/^\s*(`{3,}|~{3,})/);
      if (m) {
        const ch = m[1][0];
        const len = m[1].length;
        if (!fenceChar) {
          fenceChar = ch;
          fenceLen = len;
          return "";
        }
        if (ch === fenceChar && len >= fenceLen && line.trim().replaceAll(ch, "") === "") {
          fenceChar = null;
          fenceLen = 0;
          return "";
        }
      }
      return fenceChar ? "" : line;
    })
    .join("\n");
}

/**
 * GitHub-compatible Markdown heading slugger (supports Latin + CJK).
 */
export function githubSlug(headingText) {
  const plain = headingText
    .replace(/!\[([^\]]*)\]\([^)]+\)/g, "$1")
    .replace(/\[([^\]]+)\]\([^)]+\)/g, "$1")
    .replace(/<[^>]+>/g, "")
    .replace(/`([^`]+)`/g, "$1")
    .replace(/[*_~]/g, "")
    .trim()
    .toLowerCase();

  return plain
    .replace(/[^\p{L}\p{N}\s_-]/gu, "")
    .replace(/ /g, "-");
}

export function collectHeadingSlugs(rawMarkdown) {
  const cleaned = stripCodeFences(rawMarkdown);
  const slugs = new Set();
  const seen = new Map();
  for (const line of cleaned.split("\n")) {
    const m = line.match(/^#{1,6}\s+(.+?)\s*#*\s*$/);
    if (!m) continue;
    const base = githubSlug(m[1]);
    if (!base) continue;
    const count = seen.get(base) ?? 0;
    seen.set(base, count + 1);
    slugs.add(count === 0 ? base : `${base}-${count}`);
  }
  return slugs;
}

/**
 * Extract high-signal technical symbols from inline code spans (outside fenced
 * code blocks) to verify bilingual technical parity.
 */
export function extractTechnicalSymbols(markdown) {
  const cleaned = stripCodeFences(markdown);
  const symbols = new Set();
  const inlineCodeRe = /`([^`\n]+)`/g;

  for (const match of cleaned.matchAll(inlineCodeRe)) {
    const raw = match[1].trim();
    if (!raw) continue;

    // Extract CLI flags (--foo-bar)
    for (const m of raw.matchAll(/(?:^|[\s([,])(--[a-z][a-z0-9-]{1,})/g)) {
      symbols.add(m[1]);
    }
    // Extract MESHCALL_* env vars
    for (const m of raw.matchAll(/\b(MESHCALL_[A-Z0-9_]+)\b/g)) {
      symbols.add(m[1]);
    }
    // Extract built-in Router service names & methods
    for (const m of raw.matchAll(/\b(meshcall\.router\.v1\.[A-Za-z]+(?:\/[a-z_]+)?)\b/g)) {
      symbols.add(m[1]);
    }
    // Extract Noise protocol names
    for (const m of raw.matchAll(/\b(Noise_[A-Za-z0-9_]+)\b/g)) {
      symbols.add(m[1]);
    }
    // Extract contract warning codes
    for (const m of raw.matchAll(/\b(W00[1-9])\b/g)) {
      symbols.add(m[1]);
    }
    // Extract Router HTTP paths
    for (const m of raw.matchAll(/(?:^|[\s"'`(])(\/(?:v1\/[a-z0-9_{}/.-]+|healthz|readyz|cluster\/v1\/link))/g)) {
      symbols.add(m[1].replace(/[.,;:)]+$/, ""));
    }
    // Extract credential prefixes
    for (const m of raw.matchAll(/\b(mtun_e2e\.|mtun_|mk_|tok_|tun_)/g)) {
      symbols.add(m[1]);
    }
    // Exact inline code tokens: protocol error codes, reasons, close codes
    if (PROTOCOL_ERROR_CODES.has(raw) || PROTOCOL_REASONS.has(raw) || PROTOCOL_CLOSE_CODES.has(raw)) {
      symbols.add(raw);
    }
  }
  return symbols;
}

export function parseMarkdownBlocks(repoRoot, relPath, locale) {
  const absPath = path.join(repoRoot, relPath);
  if (!fs.existsSync(absPath)) {
    return { blocks: [], errors: [`Missing managed ${locale} file: ${relPath}`] };
  }
  const raw = fs.readFileSync(absPath, "utf8").replace(/\r\n/g, "\n");
  const lines = raw.split("\n");

  const blocks = [];
  const errors = [];
  let current = null;
  let fenceChar = null;
  let fenceLen = 0;
  const outsideLines = [];

  // Allow optional leading YAML frontmatter (e.g. SKILL.md) before the first block.
  let startIdx = 0;
  if (lines[0]?.trim() === "---") {
    for (let j = 1; j < lines.length; j += 1) {
      if (lines[j].trim() === "---") {
        startIdx = j + 1;
        break;
      }
    }
  }

  for (let i = startIdx; i < lines.length; i += 1) {
    const lineNo = i + 1;
    const line = lines[i];
    const trimmed = line.trim();

    const fenceMatch = line.match(/^\s*(`{3,}|~{3,})/);
    if (fenceMatch) {
      const ch = fenceMatch[1][0];
      const len = fenceMatch[1].length;
      if (!fenceChar) {
        fenceChar = ch;
        fenceLen = len;
      } else if (ch === fenceChar && len >= fenceLen && trimmed.replaceAll(ch, "") === "") {
        fenceChar = null;
        fenceLen = 0;
      }
      if (current) current.lines.push(line);
      else outsideLines.push({ lineNo, text: trimmed });
      continue;
    }

    if (!fenceChar) {
      const openMatch = trimmed.match(OPEN_TAG_RE);
      if (openMatch) {
        if (current) {
          errors.push(
            `${relPath}:${lineNo}: nested mc:block inside "${current.id}" (started at line ${current.startLine})`
          );
          continue;
        }
        const attrs = {};
        for (const m of openMatch[1].matchAll(ATTR_RE)) {
          attrs[m[1]] = m[2];
        }
        if (!attrs.id || !ID_RE.test(attrs.id)) {
          errors.push(`${relPath}:${lineNo}: invalid or missing block id in "${trimmed}"`);
          continue;
        }
        if (attrs.part && !PART_RE.test(attrs.part)) {
          errors.push(`${relPath}:${lineNo}: invalid part "${attrs.part}" on block "${attrs.id}"`);
          continue;
        }
        if (attrs["lang-only"] && attrs["lang-only"] !== locale) {
          errors.push(
            `${relPath}:${lineNo}: block "${attrs.id}" declares lang-only="${attrs["lang-only"]}" inside ${locale} file`
          );
        }
        const derivedFrom = attrs["derived-from"]
          ? attrs["derived-from"]
              .split(",")
              .map((s) => s.trim())
              .filter(Boolean)
          : [];
        current = {
          id: attrs.id,
          part: attrs.part ?? null,
          locale,
          file: relPath,
          startLine: lineNo,
          endLine: lineNo,
          langOnly: attrs["lang-only"] ?? null,
          derivedFrom,
          lines: [],
        };
        continue;
      }

      if (CLOSE_TAG_RE.test(trimmed)) {
        if (!current) {
          errors.push(`${relPath}:${lineNo}: stray <!-- /mc:block --> without opening tag`);
          continue;
        }
        current.endLine = lineNo;
        const normalized = normalizeBlockContent(current.lines.join("\n"));
        if (!normalized) {
          errors.push(`${relPath}:${current.startLine}: empty block "${current.id}"`);
        }
        blocks.push({
          id: current.id,
          part: current.part,
          locale: current.locale,
          file: current.file,
          startLine: current.startLine,
          endLine: current.endLine,
          langOnly: current.langOnly,
          derivedFrom: current.derivedFrom,
          content: normalized,
          sha256: sha256(normalized),
        });
        current = null;
        continue;
      }
    }

    if (current) {
      current.lines.push(line);
    } else if (trimmed !== "" && !trimmed.startsWith("<!--")) {
      outsideLines.push({ lineNo, text: trimmed });
    }
  }

  if (current) {
    errors.push(`${relPath}:${current.startLine}: unclosed mc:block "${current.id}"`);
  }

  if (outsideLines.length > 0) {
    const sample = outsideLines[0];
    errors.push(
      `${relPath}:${sample.lineNo}: untracked content outside any mc:block ("${sample.text.slice(0, 60)}")`
    );
  }

  return { blocks, errors };
}

function compareParts(a, b) {
  if (a.part === b.part) return a.file.localeCompare(b.file) || a.startLine - b.startLine;
  const an = Number(a.part);
  const bn = Number(b.part);
  if (!Number.isNaN(an) && !Number.isNaN(bn)) return an - bn;
  return String(a.part ?? "").localeCompare(String(b.part ?? ""));
}

export function collectAllBlocks(repoRoot, config) {
  const rawByLocale = { en: new Map(), "zh-CN": new Map() };
  const errors = [];

  for (const locale of ["en", "zh-CN"]) {
    const files = config.locales?.[locale] ?? [];
    for (const relPath of files) {
      const parsed = parseMarkdownBlocks(repoRoot, relPath, locale);
      errors.push(...parsed.errors);
      for (const seg of parsed.blocks) {
        const list = rawByLocale[locale].get(seg.id) ?? [];
        list.push(seg);
        rawByLocale[locale].set(seg.id, list);
      }
    }
  }

  const byLocale = { en: new Map(), "zh-CN": new Map() };

  for (const locale of ["en", "zh-CN"]) {
    for (const [id, segments] of rawByLocale[locale].entries()) {
      if (segments.length > 1) {
        const seenParts = new Set();
        for (const seg of segments) {
          if (!seg.part) {
            errors.push(
              `Duplicate ${locale} block id "${id}" in ${seg.file}:${seg.startLine} without distinct part="..." attribute`
            );
          } else if (seenParts.has(seg.part)) {
            errors.push(
              `Duplicate ${locale} block id "${id}" part="${seg.part}" in ${seg.file}:${seg.startLine}`
            );
          } else {
            seenParts.add(seg.part);
          }
        }
      }

      const sorted = [...segments].sort(compareParts);
      const langOnlySet = new Set(sorted.map((s) => s.langOnly).filter(Boolean));
      if (langOnlySet.size > 1) {
        errors.push(`Conflicting lang-only attributes across parts of ${locale} block "${id}"`);
      }
      const derivedFrom = [...new Set(sorted.flatMap((s) => s.derivedFrom))];
      const combinedContent = sorted.map((s) => s.content).join("\n\n");
      const aggregateHash =
        sorted.length === 1 && sorted[0].part === null
          ? sorted[0].sha256
          : sha256(sorted.map((s) => `[part=${s.part ?? ""}]\n${s.content}`).join("\n---\n"));

      byLocale[locale].set(id, {
        id,
        locale,
        langOnly: [...langOnlySet][0] ?? null,
        derivedFrom,
        parts: sorted.map((s) => ({
          file: s.file,
          part: s.part,
          startLine: s.startLine,
          endLine: s.endLine,
          sha256: s.sha256,
          content: s.content,
        })),
        content: combinedContent,
        sha256: aggregateHash,
      });
    }
  }

  const allIds = [...new Set([...byLocale.en.keys(), ...byLocale["zh-CN"].keys()])].sort();

  // Merge derivedFrom from config.blocks[id].derivedFrom and validate existence
  const derivedMap = new Map();
  for (const id of allIds) {
    const en = byLocale.en.get(id);
    const zh = byLocale["zh-CN"].get(id);
    const cfgDerived = config.blocks?.[id]?.derivedFrom ?? [];
    const merged = [...new Set([...(en?.derivedFrom ?? []), ...(zh?.derivedFrom ?? []), ...cfgDerived])].sort();
    for (const up of merged) {
      if (!byLocale.en.has(up) && !byLocale["zh-CN"].has(up)) {
        errors.push(`Block "${id}" declares derivedFrom "${up}", which does not exist in any managed doc`);
      }
    }
    if (merged.length > 0) {
      derivedMap.set(id, merged);
    }
  }

  return { byLocale, allIds, derivedMap, errors };
}

export function checkLinksAndHygiene(repoRoot, config) {
  const errors = [];
  const files = new Set([
    ...(config.locales?.en ?? []),
    ...(config.locales?.["zh-CN"] ?? []),
    ...(config.hygieneFiles ?? []),
  ]);
  const allowDeprecated = new Set(config.allowDeprecatedLinkFiles ?? []);
  const mdLinkRe = /!?\[[^\]]*\]\(([^)]+)\)/g;
  const htmlHrefRe = /\b(?:href|src)="([^"]+)"/g;
  const slugCache = new Map();

  function getSlugs(absPath) {
    if (!slugCache.has(absPath)) {
      const raw = fs.readFileSync(absPath, "utf8");
      slugCache.set(absPath, collectHeadingSlugs(raw));
    }
    return slugCache.get(absPath);
  }

  for (const relPath of [...files].sort()) {
    const absPath = path.join(repoRoot, relPath);
    if (!fs.existsSync(absPath)) {
      errors.push(`Missing hygiene-checked doc file: ${relPath}`);
      continue;
    }
    const raw = fs.readFileSync(absPath, "utf8");
    const cleaned = stripCodeFences(raw).replace(/`[^`\n]+`/g, "");
    const dir = path.dirname(absPath);

    if (cleaned.includes("file:///")) {
      errors.push(`${relPath}: contains forbidden local machine URL (file:///)`);
    }

    const targets = [];
    for (const m of cleaned.matchAll(mdLinkRe)) {
      const rawTarget = m[1].trim().split(/\s+/)[0];
      targets.push(rawTarget);
    }
    for (const m of cleaned.matchAll(htmlHrefRe)) {
      targets.push(m[1].trim());
    }

    for (const rawTarget of targets) {
      if (
        !rawTarget ||
        rawTarget.startsWith("http://") ||
        rawTarget.startsWith("https://") ||
        rawTarget.startsWith("mailto:")
      ) {
        continue;
      }

      const hashIdx = rawTarget.indexOf("#");
      const filePart = hashIdx >= 0 ? rawTarget.slice(0, hashIdx) : rawTarget;
      const fragPart = hashIdx >= 0 ? rawTarget.slice(hashIdx + 1) : "";

      const resolved = filePart ? path.resolve(dir, filePart) : absPath;
      if (filePart) {
        if (!fs.existsSync(resolved)) {
          errors.push(`${relPath}: broken relative link "${rawTarget}"`);
          continue;
        }
        const relResolved = path.relative(repoRoot, resolved).replace(/\\/g, "/");
        if (
          (relResolved.startsWith("_deprecated/") || relResolved.includes("/_deprecated/")) &&
          !allowDeprecated.has(relPath)
        ) {
          errors.push(`${relPath}: active doc links into deprecated archive "${rawTarget}"`);
        }
      }

      if (fragPart && resolved.endsWith(".md") && fs.statSync(resolved).isFile()) {
        let decoded = fragPart;
        try {
          decoded = decodeURIComponent(fragPart);
        } catch {
          // keep raw fragment
        }
        const slugs = getSlugs(resolved);
        if (!slugs.has(decoded.toLowerCase())) {
          errors.push(`${relPath}: broken anchor "#${fragPart}" in "${rawTarget}"`);
        }
      }
    }
  }

  return errors;
}

export function checkMirrors(repoRoot, config) {
  const errors = [];
  for (const pair of config.exactMirrors ?? []) {
    const aPath = path.join(repoRoot, pair.source);
    const bPath = path.join(repoRoot, pair.mirror);
    if (!fs.existsSync(aPath) || !fs.existsSync(bPath)) {
      errors.push(`Missing mirror file pair: ${pair.source} <-> ${pair.mirror}`);
      continue;
    }
    if (fs.readFileSync(aPath, "utf8") !== fs.readFileSync(bPath, "utf8")) {
      errors.push(`Exact mirror drift: ${pair.source} !== ${pair.mirror}`);
    }
  }
  return errors;
}

function canonicalBlockHash(id, byLocale) {
  const en = byLocale.en.get(id);
  if (en) return en.sha256;
  const zh = byLocale["zh-CN"].get(id);
  return zh ? zh.sha256 : null;
}

function serializeLocaleLock(block) {
  return {
    sha256: block.sha256,
    parts: block.parts.map((p) => {
      const item = { file: p.file, line: p.startLine, sha256: p.sha256 };
      if (p.part !== null) item.part = p.part;
      return item;
    }),
  };
}

function localeLockChanged(lockLocale, block) {
  if (!block && !lockLocale) return false;
  if (!block || !lockLocale) return true;
  if (lockLocale.sha256 !== block.sha256) return true;
  const lockParts = lockLocale.parts ?? [];
  if (lockParts.length !== block.parts.length) return true;
  for (let i = 0; i < block.parts.length; i += 1) {
    if (
      lockParts[i].file !== block.parts[i].file ||
      (lockParts[i].part ?? null) !== block.parts[i].part ||
      lockParts[i].sha256 !== block.parts[i].sha256
    ) {
      return true;
    }
  }
  return false;
}

function formatBlockLoc(block) {
  if (!block) return "-";
  return block.parts.map((p) => `${p.file}:${p.startLine}${p.part ? `[${p.part}]` : ""}`).join("+");
}

export function evaluateParityAndLock(allIds, byLocale, derivedMap, lock, config) {
  const errors = [];
  const warnings = [];
  const stale = [];
  const lockedBlocks = lock?.blocks ?? {};

  for (const id of allIds) {
    const en = byLocale.en.get(id);
    const zh = byLocale["zh-CN"].get(id);
    const isEnOnly = en?.langOnly === "en" && !zh;
    const isZhOnly = zh?.langOnly === "zh-CN" && !en;

    if (!en && !isZhOnly) {
      errors.push(`MISSING en block "${id}" (present in ${formatBlockLoc(zh)})`);
      continue;
    }
    if (!zh && !isEnOnly) {
      errors.push(`MISSING zh-CN block "${id}" (present in ${formatBlockLoc(en)})`);
      continue;
    }

    // Technical symbol parity check for bilingual blocks
    if (en && zh) {
      const ignored = new Set(config.blocks?.[id]?.ignoreSymbols ?? []);
      const enSyms = extractTechnicalSymbols(en.content);
      const zhSyms = extractTechnicalSymbols(zh.content);
      const onlyEn = [...enSyms].filter((s) => !zhSyms.has(s) && !ignored.has(s)).sort();
      const onlyZh = [...zhSyms].filter((s) => !enSyms.has(s) && !ignored.has(s)).sort();
      if (onlyEn.length > 0 || onlyZh.length > 0) {
        const parts = [];
        if (onlyEn.length > 0) parts.push(`missing in zh-CN: ${onlyEn.join(", ")}`);
        if (onlyZh.length > 0) parts.push(`missing in en: ${onlyZh.join(", ")}`);
        warnings.push(`SYMBOL DRIFT in "${id}" (${parts.join("; ")})`);
      }
    }

    const lockEntry = lockedBlocks[id];
    if (!lockEntry) {
      stale.push({ id, reason: "unlocked", en: formatBlockLoc(en), "zh-CN": formatBlockLoc(zh) });
      errors.push(
        `UNLOCKED block "${id}": not recorded in docs/blocks.lock.json — review and run "node scripts/docs-blocks.mjs lock ${id}"`
      );
      continue;
    }

    const enChanged = localeLockChanged(lockEntry.en, en);
    const zhChanged = localeLockChanged(lockEntry["zh-CN"], zh);
    const upstreamIds = derivedMap.get(id) ?? [];
    const changedUpstreams = [];
    for (const up of upstreamIds) {
      const currentUpHash = canonicalBlockHash(up, byLocale);
      const lockedUpHash = lockEntry.derivedFrom?.[up];
      if (currentUpHash !== lockedUpHash) {
        changedUpstreams.push(up);
      }
    }

    if (enChanged || zhChanged || changedUpstreams.length > 0) {
      const reasons = [];
      if (enChanged && !zhChanged) reasons.push("en updated; zh-CN needs review");
      else if (!enChanged && zhChanged) reasons.push("zh-CN updated; en needs review");
      else if (enChanged && zhChanged) reasons.push("both updated; lock needs refresh");
      if (changedUpstreams.length > 0) reasons.push(`upstream changed: ${changedUpstreams.join(", ")}`);
      const reason = reasons.join("; ");

      stale.push({ id, reason, en: formatBlockLoc(en), "zh-CN": formatBlockLoc(zh) });
      errors.push(
        `STALE block "${id}" (${reason}): en=${formatBlockLoc(en)} | zh=${formatBlockLoc(zh)}`
      );
    }
  }

  for (const lockedId of Object.keys(lockedBlocks)) {
    if (!byLocale.en.has(lockedId) && !byLocale["zh-CN"].has(lockedId)) {
      errors.push(
        `ORPHAN lock entry "${lockedId}" in docs/blocks.lock.json (block no longer exists in any managed doc)`
      );
    }
  }

  return { errors, warnings, stale };
}

export function matchSourcePattern(filePath, pattern) {
  const normFile = filePath.replace(/\\/g, "/");
  const normPat = pattern.replace(/\\/g, "/");
  if (normPat.endsWith("/")) {
    return normFile.startsWith(normPat);
  }
  if (!normPat.includes("*")) {
    return normFile === normPat;
  }
  const regexStr = normPat
    .replace(/[.+?^${}()|[\]\\]/g, "\\$&")
    .replace(/\*\*/g, "___GLOBSTAR___")
    .replace(/\*/g, "[^/]*")
    .replace(/___GLOBSTAR___/g, ".*");
  return new RegExp(`^${regexStr}$`).test(normFile);
}

export function findAffectedBlocks(config, derivedMap, changedFiles) {
  const direct = new Map();
  for (const [id, meta] of Object.entries(config.blocks ?? {})) {
    const patterns = meta.sources ?? [];
    const hits = [];
    for (const file of changedFiles) {
      if (patterns.some((p) => matchSourcePattern(file, p))) {
        hits.push(file);
      }
    }
    if (hits.length > 0) {
      direct.set(id, hits.sort());
    }
  }

  // Transitive downstream derived blocks
  const downstream = new Map();
  const reverseDerived = new Map();
  for (const [id, upstreams] of derivedMap.entries()) {
    for (const up of upstreams) {
      const list = reverseDerived.get(up) ?? [];
      list.push(id);
      reverseDerived.set(up, list);
    }
  }
  const queue = [...direct.keys()];
  const visited = new Set(queue);
  while (queue.length > 0) {
    const cur = queue.shift();
    for (const dep of reverseDerived.get(cur) ?? []) {
      const via = downstream.get(dep) ?? new Set();
      via.add(cur);
      downstream.set(dep, via);
      if (!visited.has(dep)) {
        visited.add(dep);
        queue.push(dep);
      }
    }
  }

  return {
    direct: Object.fromEntries([...direct.entries()].sort((a, b) => a[0].localeCompare(b[0]))),
    downstream: Object.fromEntries(
      [...downstream.entries()]
        .filter(([id]) => !direct.has(id))
        .sort((a, b) => a[0].localeCompare(b[0]))
        .map(([id, set]) => [id, [...set].sort()])
    ),
  };
}

export function runCheck(repoRoot, { strictSymbols = false } = {}) {
  const configPath = path.join(repoRoot, "docs/blocks.config.json");
  const lockPath = path.join(repoRoot, "docs/blocks.lock.json");
  const config = JSON.parse(fs.readFileSync(configPath, "utf8"));
  const lock = fs.existsSync(lockPath)
    ? JSON.parse(fs.readFileSync(lockPath, "utf8"))
    : { version: 1, blocks: {} };

  const { byLocale, allIds, derivedMap, errors: parseErrors } = collectAllBlocks(repoRoot, config);
  const {
    errors: parityErrors,
    warnings: symbolWarnings,
    stale,
  } = evaluateParityAndLock(allIds, byLocale, derivedMap, lock, config);
  const mirrorErrors = checkMirrors(repoRoot, config);
  const linkErrors = checkLinksAndHygiene(repoRoot, config);

  const allErrors = [
    ...parseErrors,
    ...parityErrors,
    ...mirrorErrors,
    ...linkErrors,
    ...(strictSymbols ? symbolWarnings : []),
  ];

  return {
    ok: allErrors.length === 0,
    totalBlocks: allIds.length,
    enFiles: config.locales?.en?.length ?? 0,
    zhFiles: config.locales?.["zh-CN"]?.length ?? 0,
    staleBlocks: stale.length,
    errors: allErrors,
    warnings: strictSymbols ? [] : symbolWarnings,
    stale,
  };
}

export function runLock(repoRoot, targetIds = []) {
  const configPath = path.join(repoRoot, "docs/blocks.config.json");
  const lockPath = path.join(repoRoot, "docs/blocks.lock.json");
  const config = JSON.parse(fs.readFileSync(configPath, "utf8"));
  const existing = fs.existsSync(lockPath)
    ? JSON.parse(fs.readFileSync(lockPath, "utf8"))
    : { version: 1, blocks: {} };

  const { byLocale, allIds, derivedMap, errors: parseErrors } = collectAllBlocks(repoRoot, config);
  if (parseErrors.length > 0) {
    throw new Error(`Cannot lock while block syntax errors exist:\n${parseErrors.join("\n")}`);
  }

  const filterSet = targetIds.length > 0 ? new Set(targetIds) : null;
  const nextBlocks = {};

  for (const id of allIds) {
    const en = byLocale.en.get(id);
    const zh = byLocale["zh-CN"].get(id);
    const isEnOnly = en?.langOnly === "en" && !zh;
    const isZhOnly = zh?.langOnly === "zh-CN" && !en;
    if ((!en && !isZhOnly) || (!zh && !isEnOnly)) {
      throw new Error(`Cannot lock unpaired block "${id}" (missing one locale).`);
    }
    if (filterSet && !filterSet.has(id)) {
      if (existing.blocks?.[id]) nextBlocks[id] = existing.blocks[id];
      continue;
    }
    const entry = {};
    if (en) entry.en = serializeLocaleLock(en);
    if (zh) entry["zh-CN"] = serializeLocaleLock(zh);
    if (en?.langOnly || zh?.langOnly) entry.langOnly = en?.langOnly ?? zh?.langOnly;
    const upstreams = derivedMap.get(id) ?? [];
    if (upstreams.length > 0) {
      entry.derivedFrom = Object.fromEntries(
        upstreams.map((up) => [up, canonicalBlockHash(up, byLocale)])
      );
    }
    nextBlocks[id] = entry;
  }

  const sortedBlocks = Object.fromEntries(
    Object.keys(nextBlocks)
      .sort()
      .map((k) => [k, nextBlocks[k]])
  );
  const payload = { version: 1, blocks: sortedBlocks };
  fs.writeFileSync(lockPath, `${JSON.stringify(payload, null, 2)}\n`, "utf8");
  return payload;
}

function cmdCheck(repoRoot, args) {
  const asJson = args.includes("--json");
  const strictSymbols = args.includes("--strict-symbols");
  const result = runCheck(repoRoot, { strictSymbols });

  if (asJson) {
    console.log(JSON.stringify(result, null, 2));
  } else if (result.ok) {
    console.log(
      `docs-blocks check passed: ${result.totalBlocks} blocks aligned across ${result.enFiles} en + ${result.zhFiles} zh-CN files, mirrors/links/anchors clean.`
    );
    if (result.warnings.length > 0) {
      console.warn(`\nWarnings (${result.warnings.length}):`);
      for (const w of result.warnings) console.warn(`  - ${w}`);
    }
  } else {
    console.error(`docs-blocks check failed (${result.errors.length} issue(s)):\n`);
    for (const err of result.errors) console.error(`  - ${err}`);
    if (result.warnings.length > 0) {
      console.warn(`\nWarnings (${result.warnings.length}):`);
      for (const w of result.warnings) console.warn(`  - ${w}`);
    }
    if (result.staleBlocks > 0) {
      console.error(
        `\nTip: run "node scripts/docs-blocks.mjs review --stale --with-upstream" to proofread changed blocks.`
      );
    }
  }
  process.exit(result.ok ? 0 : 1);
}

function cmdLock(repoRoot, args) {
  const ids = args.filter((a) => !a.startsWith("--"));
  try {
    const payload = runLock(repoRoot, ids);
    console.log(
      `Updated docs/blocks.lock.json (${Object.keys(payload.blocks).length} block(s) locked).`
    );
  } catch (err) {
    console.error(err.message);
    process.exit(1);
  }
}

function cmdReview(repoRoot, args) {
  const onlyStale = args.includes("--stale");
  const withUpstream = args.includes("--with-upstream");
  const ids = args.filter((a) => !a.startsWith("--"));
  const config = JSON.parse(fs.readFileSync(path.join(repoRoot, "docs/blocks.config.json"), "utf8"));
  const lockPath = path.join(repoRoot, "docs/blocks.lock.json");
  const lock = fs.existsSync(lockPath)
    ? JSON.parse(fs.readFileSync(lockPath, "utf8"))
    : { version: 1, blocks: {} };

  const { byLocale, allIds, derivedMap } = collectAllBlocks(repoRoot, config);
  const { stale } = evaluateParityAndLock(allIds, byLocale, derivedMap, lock, config);
  const staleMap = new Map(stale.map((s) => [s.id, s.reason]));

  let selected = allIds;
  if (ids.length > 0) {
    selected = ids.filter((id) => byLocale.en.has(id) || byLocale["zh-CN"].has(id));
  } else if (onlyStale) {
    selected = stale.map((s) => s.id);
  }

  if (selected.length === 0) {
    console.log(
      onlyStale
        ? "No stale blocks — all blocks match docs/blocks.lock.json."
        : "No matching blocks found."
    );
    return;
  }

  for (const id of selected) {
    const en = byLocale.en.get(id);
    const zh = byLocale["zh-CN"].get(id);
    const status = staleMap.get(id) ?? "aligned";
    const upstreams = derivedMap.get(id) ?? [];
    console.log("=".repeat(78));
    console.log(
      `BLOCK: ${id}   [${status}]${upstreams.length ? `   derived-from: ${upstreams.join(", ")}` : ""}`
    );
    console.log("-".repeat(78));
    if (en) {
      console.log(`[en]    ${formatBlockLoc(en)} (${en.sha256})`);
      console.log(en.content);
    } else {
      console.log("[en]    <none>");
    }
    console.log("-".repeat(78));
    if (zh) {
      console.log(`[zh-CN] ${formatBlockLoc(zh)} (${zh.sha256})`);
      console.log(zh.content);
    } else {
      console.log("[zh-CN] <none>");
    }
    if (withUpstream && upstreams.length > 0) {
      for (const up of upstreams) {
        const upBlock = byLocale.en.get(up) ?? byLocale["zh-CN"].get(up);
        console.log("-".repeat(78));
        console.log(`[upstream:${up}] ${formatBlockLoc(upBlock)} (${upBlock?.sha256 ?? "-"})`);
        console.log(upBlock?.content ?? "<missing>");
      }
    }
    console.log("");
  }
}

function cmdMap(repoRoot, args) {
  const asJson = args.includes("--json");
  const config = JSON.parse(fs.readFileSync(path.join(repoRoot, "docs/blocks.config.json"), "utf8"));
  const { byLocale, allIds, derivedMap } = collectAllBlocks(repoRoot, config);
  const rows = allIds.map((id) => ({
    id,
    en: byLocale.en.has(id) ? formatBlockLoc(byLocale.en.get(id)) : null,
    "zh-CN": byLocale["zh-CN"].has(id) ? formatBlockLoc(byLocale["zh-CN"].get(id)) : null,
    derivedFrom: derivedMap.get(id) ?? [],
    sources: config.blocks?.[id]?.sources ?? [],
  }));

  if (asJson) {
    console.log(JSON.stringify(rows, null, 2));
    return;
  }
  console.log("| Block ID | en | zh-CN | derivedFrom |");
  console.log("| --- | --- | --- | --- |");
  for (const r of rows) {
    console.log(
      `| \`${r.id}\` | ${r.en ?? "—"} | ${r["zh-CN"] ?? "—"} | ${r.derivedFrom.join(", ") || "—"} |`
    );
  }
}

function cmdAffected(repoRoot, args) {
  const asJson = args.includes("--json");
  const ref = args.find((a) => !a.startsWith("--"));
  const config = JSON.parse(fs.readFileSync(path.join(repoRoot, "docs/blocks.config.json"), "utf8"));
  const { derivedMap } = collectAllBlocks(repoRoot, config);

  let changedFiles = [];
  if (ref) {
    const out = execFileSync("git", ["diff", "--name-only", ref], {
      cwd: repoRoot,
      encoding: "utf8",
    });
    changedFiles = out
      .split("\n")
      .map((s) => s.trim())
      .filter(Boolean);
  } else {
    const out = execFileSync("git", ["status", "--porcelain"], {
      cwd: repoRoot,
      encoding: "utf8",
    });
    changedFiles = out
      .split("\n")
      .map((line) => line.slice(3).trim().split(" -> ").pop())
      .filter(Boolean);
  }

  const affected = findAffectedBlocks(config, derivedMap, changedFiles);
  if (asJson) {
    console.log(JSON.stringify({ changedFiles, ...affected }, null, 2));
    return;
  }
  const directKeys = Object.keys(affected.direct);
  const downKeys = Object.keys(affected.downstream);
  if (directKeys.length === 0 && downKeys.length === 0) {
    console.log("No documentation blocks anchored to the changed files.");
    return;
  }
  if (directKeys.length > 0) {
    console.log("Directly affected blocks:");
    for (const id of directKeys) {
      console.log(`  - ${id}  (${affected.direct[id].join(", ")})`);
    }
  }
  if (downKeys.length > 0) {
    console.log("Downstream derived blocks to sync:");
    for (const id of downKeys) {
      console.log(`  - ${id}  (derived from ${affected.downstream[id].join(", ")})`);
    }
  }
}

const isMain = process.argv[1] && path.resolve(process.argv[1]) === fileURLToPath(import.meta.url);
if (isMain) {
  const [, , cmd = "check", ...rest] = process.argv;
  switch (cmd) {
    case "check":
      cmdCheck(DEFAULT_REPO_ROOT, rest);
      break;
    case "lock":
      cmdLock(DEFAULT_REPO_ROOT, rest);
      break;
    case "review":
      cmdReview(DEFAULT_REPO_ROOT, rest);
      break;
    case "map":
      cmdMap(DEFAULT_REPO_ROOT, rest);
      break;
    case "affected":
      cmdAffected(DEFAULT_REPO_ROOT, rest);
      break;
    default:
      console.error(
        "Usage: node scripts/docs-blocks.mjs <check|lock|review|map|affected> [options]"
      );
      process.exit(2);
  }
}
