import fs from "node:fs";
import path from "node:path";
import { execFileSync } from "node:child_process";
import { fileURLToPath } from "node:url";

const __dirname = path.dirname(fileURLToPath(import.meta.url));
const ARKTS_ROOT = path.resolve(__dirname, "..");
const HAR_ROOT = path.join(ARKTS_ROOT, "meshcall");
const REPO_ROOT = path.resolve(ARKTS_ROOT, "..");
const BUILD_DIR = path.join(__dirname, ".build");
const STAGE_DIR = path.join(BUILD_DIR, "stage");
const TSC_BIN = path.join(REPO_ROOT, "meshcall-ts/node_modules/.bin/tsc");

function cleanDir(dir) {
  fs.rmSync(dir, { recursive: true, force: true });
  fs.mkdirSync(dir, { recursive: true });
}

function collectFiles(dir, suffix, out = []) {
  for (const entry of fs.readdirSync(dir, { withFileTypes: true })) {
    const full = path.join(dir, entry.name);
    if (entry.isDirectory()) {
      collectFiles(full, suffix, out);
    } else if (entry.name.endsWith(suffix)) {
      out.push(full);
    }
  }
  return out;
}

/**
 * 1. Enforce strict ArkTS static syntax discipline across all .ets files
 *    (including HarmonyOS platform adapters).
 */
function checkArkTSStaticRules() {
  const etsFiles = [
    path.join(HAR_ROOT, "Index.ets"),
    ...collectFiles(path.join(HAR_ROOT, "src/main/ets"), ".ets"),
  ];
  const forbidden = [
    { re: /:\s*any\b|<any>|as\s+any\b/, desc: "arkts-no-any-unknown (any)" },
    { re: /:\s*unknown\b|<unknown>|as\s+unknown\b/, desc: "arkts-no-any-unknown (unknown)" },
    { re: /\bthis\.#/, desc: "arkts-no-private-identifiers (#field)" },
    { re: /\bSymbol\./, desc: "arkts-no-symbol" },
    { re: /\beval\s*\(|new\s+Function\s*\(/, desc: "arkts-no-eval" },
    { re: /\{\s*\.\.\./, desc: "arkts-no-spread (object spread)" },
    { re: /\bconst\s+enum\b/, desc: "arkts-no-const-enum (use plain enum)" },
  ];
  const failures = [];
  for (const file of etsFiles) {
    const content = fs.readFileSync(file, "utf8");
    const lines = content.split("\n");
    for (let i = 0; i < lines.length; i++) {
      const line = lines[i];
      if (line.trim().startsWith("//") || line.trim().startsWith("*") || line.trim().startsWith("/*")) {
        continue;
      }
      for (const rule of forbidden) {
        if (rule.re.test(line)) {
          failures.push(`${path.relative(REPO_ROOT, file)}:${i + 1}: ${rule.desc}`);
        }
      }
    }
  }
  if (failures.length > 0) {
    throw new Error("Strict ArkTS static rule violations:\n" + failures.join("\n"));
  }
  console.log(`[arkts] Static ArkTS rule check passed (${etsFiles.length} .ets files).`);
}

/**
 * 2. Stage core .ets files + all codegen golden client.ets files as .ts
 *    and compile with strict TypeScript to verify types and emit runnable ESM.
 */
function compileCoreAndGoldens() {
  cleanDir(BUILD_DIR);
  fs.mkdirSync(STAGE_DIR, { recursive: true });

  const coreDir = path.join(HAR_ROOT, "src/main/ets");
  const coreFiles = fs
    .readdirSync(coreDir)
    .filter((f) => f.endsWith(".ets"))
    .map((f) => path.join(coreDir, f));

  const stagedPaths = [];
  for (const srcPath of coreFiles) {
    const rel = path.relative(HAR_ROOT, srcPath).replace(/\.ets$/, ".ts");
    const dstPath = path.join(STAGE_DIR, rel);
    fs.mkdirSync(path.dirname(dstPath), { recursive: true });
    let code = fs.readFileSync(srcPath, "utf8");
    // Rewrite relative extensionless imports to .js for NodeNext ESM emission.
    code = code.replace(/from\s+"(\.[^"]+)"/g, 'from "$1.js"');
    fs.writeFileSync(dstPath, code, "utf8");
    stagedPaths.push(dstPath);
  }

  // Stage all codegen golden client.ets files against the core runtime.
  const testdataDir = path.join(REPO_ROOT, "meshcall-router/internal/codegen/testdata");
  let goldenCount = 0;
  for (const entry of fs.readdirSync(testdataDir, { withFileTypes: true })) {
    if (!entry.isDirectory()) continue;
    const goldenPath = path.join(testdataDir, entry.name, "client.ets");
    if (!fs.existsSync(goldenPath)) continue;
    goldenCount++;
    const dstPath = path.join(STAGE_DIR, "goldens", entry.name, "client.ts");
    fs.mkdirSync(path.dirname(dstPath), { recursive: true });
    let code = fs.readFileSync(goldenPath, "utf8");
    code = code.replace(/from\s+"meshcall";/g, 'from "../../src/main/ets/core.js";');
    fs.writeFileSync(dstPath, code, "utf8");
    stagedPaths.push(dstPath);
  }

  const tsconfigPath = path.join(BUILD_DIR, "tsconfig.json");
  const tsconfig = {
    compilerOptions: {
      target: "ES2022",
      module: "NodeNext",
      moduleResolution: "NodeNext",
      rootDir: STAGE_DIR,
      outDir: BUILD_DIR,
      strict: true,
      noImplicitAny: true,
      strictNullChecks: true,
      noEmitOnError: true,
      skipLibCheck: true,
    },
    files: stagedPaths,
  };
  fs.writeFileSync(tsconfigPath, JSON.stringify(tsconfig, null, 2), "utf8");
  // Mark .build as ESM package so Node imports compiled .js cleanly.
  fs.writeFileSync(path.join(BUILD_DIR, "package.json"), JSON.stringify({ type: "module" }), "utf8");

  execFileSync(TSC_BIN, ["-p", tsconfigPath], { stdio: "inherit" });
  console.log(
    `[arkts] Strict compilation passed (${coreFiles.length} core .ets modules + ${goldenCount} codegen golden client.ets files).`,
  );
}

checkArkTSStaticRules();
compileCoreAndGoldens();

if (process.argv.includes("--compile-only")) {
  process.exit(0);
}

const testFiles = [
  path.join(__dirname, "e2e_vectors.test.mjs"),
  path.join(__dirname, "conformance.test.mjs"),
];
execFileSync(process.execPath, ["--test", ...testFiles], { stdio: "inherit" });
