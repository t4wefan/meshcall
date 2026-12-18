#!/usr/bin/env node
/**
 * Builds, signs (using the HarmonyOS SDK local debug key for the connected
 * emulator/device UDID), installs, and executes the real on-device `ohosTest`
 * Hypium suite (`HarmonyCrypto_OnDevice` + `HarmonyLiveRpc_OnDevice`) against
 * a live host Go Router + Go Conformance Fixture over `hdc rport`.
 *
 * Requires DevEco Studio (or HarmonyOS Command Line Tools with `hvigorw`,
 * `ohpm`, `hdc`, `hap-sign-tool.jar`, and JDK 17+) plus a running HarmonyOS
 * emulator or connected HarmonyOS device.
 */
import { execFile, execFileSync } from "node:child_process";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { promisify } from "node:util";
import { LiveMeshEnv, REPO_ROOT } from "./node_platform.mjs";

const execFileAsync = promisify(execFile);
const THIS_DIR = path.dirname(fileURLToPath(import.meta.url));
const WORKSPACE_DIR = path.resolve(THIS_DIR, "..");

function resolveDevEco() {
  const devEcoHome = process.env.DEVECO_HOME || "/Applications/DevEco-Studio.app/Contents";
  const sdkHome = process.env.DEVECO_SDK_HOME || path.join(devEcoHome, "sdk");
  const toolchains = path.join(sdkHome, "default/openharmony/toolchains");
  const javaHome = process.env.JAVA_HOME || path.join(devEcoHome, "jbr/Contents/Home");
  const env = {
    ...process.env,
    DEVECO_HOME: devEcoHome,
    DEVECO_SDK_HOME: sdkHome,
    JAVA_HOME: javaHome,
    PATH: [
      path.join(javaHome, "bin"),
      path.join(devEcoHome, "tools/node/bin"),
      path.join(devEcoHome, "tools/ohpm/bin"),
      path.join(devEcoHome, "tools/hvigor/bin"),
      toolchains,
      process.env.PATH || "",
    ].join(path.delimiter),
  };
  return {
    env,
    hdc: path.join(toolchains, "hdc"),
    libDir: path.join(toolchains, "lib"),
    hvigorw: path.join(devEcoHome, "tools/hvigor/bin/hvigorw"),
    ohpm: path.join(devEcoHome, "tools/ohpm/bin/ohpm"),
    java: path.join(javaHome, "bin/java"),
    keytool: path.join(javaHome, "bin/keytool"),
  };
}

async function main() {
  const tools = resolveDevEco();
  const targetsRaw = execFileSync(tools.hdc, ["list", "targets"], { encoding: "utf8", env: tools.env }).trim();
  const targets = targetsRaw
    .split(/\r?\n/)
    .map((s) => s.trim())
    .filter((s) => s.length > 0 && s !== "[Empty]");
  if (targets.length === 0) {
    throw new Error("No HarmonyOS emulator or device found via `hdc list targets`.");
  }
  const target = process.env.OHOS_TARGET || targets[0];
  console.log(`Target HarmonyOS device: ${target}`);

  const udidOut = execFileSync(tools.hdc, ["-t", target, "shell", "bm get --udid"], {
    encoding: "utf8",
    env: tools.env,
  });
  const udidLines = udidOut
    .split(/\r?\n/)
    .map((s) => s.trim())
    .filter((s) => /^[0-9A-Fa-f]{32,}$/.test(s));
  if (udidLines.length === 0) {
    throw new Error(`Could not parse UDID from bm get --udid: ${udidOut}`);
  }
  const udid = udidLines[0];

  console.log("1/4 Installing ohpm dependencies and building meshcall@ohosTest HAP...");
  execFileSync(tools.ohpm, ["install", "--all"], { cwd: WORKSPACE_DIR, env: tools.env, stdio: "inherit" });
  execFileSync(
    tools.hvigorw,
    [
      "--mode",
      "module",
      "-p",
      "module=meshcall@ohosTest",
      "-p",
      "product=default",
      "-p",
      "buildMode=test",
      "ohosTest@PackageHap",
      "--no-daemon",
    ],
    { cwd: WORKSPACE_DIR, env: tools.env, stdio: "inherit" },
  );

  const unsignedHap = path.join(
    WORKSPACE_DIR,
    "meshcall/build/default/outputs/ohosTest/meshcall-ohosTest-unsigned.hap",
  );
  if (!fs.existsSync(unsignedHap)) {
    throw new Error(`Expected unsigned HAP at ${unsignedHap}`);
  }

  const signDir = fs.mkdtempSync(path.join(os.tmpdir(), "meshcall-ohos-sign-"));
  try {
    console.log(`2/4 Signing ohosTest HAP for UDID ${udid.slice(0, 12)}...`);
    const tplPath = path.join(tools.libDir, "UnsgnedDebugProfileTemplate.json");
    const tpl = JSON.parse(fs.readFileSync(tplPath, "utf8"));
    const nowSec = Math.floor(Date.now() / 1000);
    tpl.validity["not-before"] = nowSec - 86400;
    tpl.validity["not-after"] = nowSec + 365 * 86400;
    tpl["bundle-info"]["bundle-name"] = "io.github.t4wefan.meshcall";
    tpl["debug-info"]["device-ids"] = [udid];
    const profileJson = path.join(signDir, "profile.json");
    fs.writeFileSync(profileJson, JSON.stringify(tpl, null, 2));

    const p7b = path.join(signDir, "meshcall.p7b");
    const keystore = path.join(tools.libDir, "OpenHarmony.p12");
    const signJar = path.join(tools.libDir, "hap-sign-tool.jar");

    execFileSync(
      tools.java,
      [
        "-jar",
        signJar,
        "sign-profile",
        "-keyAlias",
        "openharmony application profile debug",
        "-signAlg",
        "SHA256withECDSA",
        "-mode",
        "localSign",
        "-profileCertFile",
        path.join(tools.libDir, "OpenHarmonyProfileDebug.pem"),
        "-inFile",
        profileJson,
        "-keystoreFile",
        keystore,
        "-outFile",
        p7b,
        "-keyPwd",
        "123456",
        "-keystorePwd",
        "123456",
      ],
      { env: tools.env, stdio: "inherit" },
    );

    const exportCert = (alias) =>
      execFileSync(
        tools.keytool,
        ["-exportcert", "-rfc", "-alias", alias, "-keystore", keystore, "-storetype", "PKCS12", "-storepass", "123456"],
        { encoding: "utf8", env: tools.env },
      );
    const certChain = path.join(signDir, "app-chain.cer");
    fs.writeFileSync(
      certChain,
      `${tpl["bundle-info"]["development-certificate"]}\n${exportCert("openharmony application ca")}\n${exportCert("openharmony application root ca")}`,
    );

    const signedHap = path.join(signDir, "meshcall-ohosTest-signed.hap");
    execFileSync(
      tools.java,
      [
        "-jar",
        signJar,
        "sign-app",
        "-keyAlias",
        "openharmony application release",
        "-signAlg",
        "SHA256withECDSA",
        "-mode",
        "localSign",
        "-appCertFile",
        certChain,
        "-profileFile",
        p7b,
        "-inFile",
        unsignedHap,
        "-keystoreFile",
        keystore,
        "-outFile",
        signedHap,
        "-keyPwd",
        "123456",
        "-keystorePwd",
        "123456",
        "-signCode",
        "1",
      ],
      { env: tools.env, stdio: "inherit" },
    );

    console.log("3/4 Installing signed ohosTest HAP...");
    execFileSync(tools.hdc, ["-t", target, "install", "-r", signedHap], { env: tools.env, stdio: "inherit" });
  } finally {
    fs.rmSync(signDir, { recursive: true, force: true });
  }

  // Ensure the compiled core helper exists for LiveMeshEnv
  const builtCore = path.join(THIS_DIR, ".build/src/main/ets/core.js");
  if (!fs.existsSync(builtCore)) {
    execFileSync(process.execPath, [path.join(THIS_DIR, "run-tests.mjs")], {
      cwd: REPO_ROOT,
      env: tools.env,
      stdio: "inherit",
    });
  }
  const core = await import(builtCore);

  console.log("4/4 Starting host Go Router + Fixture and executing ohosTest over hdc rport...");
  const meshEnv = await LiveMeshEnv.start(core);
  const port = new URL(meshEnv.routerUrl).port;
  try {
    execFileSync(tools.hdc, ["-t", target, "rport", `tcp:${port}`, `tcp:${port}`], {
      env: tools.env,
      stdio: "inherit",
    });
    const pairing = meshEnv.e2ePairings[0];
    const cmd = [
      "aa test",
      "-b io.github.t4wefan.meshcall",
      "-m meshcall_test",
      "-s unittest OpenHarmonyTestRunner",
      "-s timeout 60000",
      "-s requireLive 1",
      `-s routerUrl ${meshEnv.routerUrl}`,
      `-s issuerUsername ${meshEnv.issuerUsername}`,
      `-s issuerPassword ${meshEnv.issuerPassword}`,
      `-s instanceId ${meshEnv.instanceId}`,
      `-s e2eKey ${meshEnv.e2eKey}`,
      `-s e2eClientKey ${meshEnv.e2eClientKey}`,
      `-s e2ePairingId ${pairing.id}`,
      `-s e2ePairingPsk ${pairing.psk}`,
    ].join(" ");
    const { stdout } = await execFileAsync(tools.hdc, ["-t", target, "shell", cmd], {
      encoding: "utf8",
      env: tools.env,
      timeout: 90000,
    });
    console.log(stdout);
    if (!stdout.includes("OHOS_REPORT_CODE: 0") || stdout.includes("Failure: 1") || stdout.includes("Error: 1")) {
      throw new Error("On-device HarmonyOS ohosTest reported failures");
    }
    if (!stdout.includes("Pass: 7")) {
      throw new Error("Expected all 7 on-device HarmonyOS tests to pass");
    }
  } finally {
    try {
      execFileSync(tools.hdc, ["-t", target, "fport", "rm", `tcp:${port}`, `tcp:${port}`], {
        env: tools.env,
        stdio: "ignore",
      });
    } catch {
      // Ignore cleanup error if already removed.
    }
    await meshEnv.stop();
  }
}

main().catch((err) => {
  console.error(err);
  process.exit(1);
});
