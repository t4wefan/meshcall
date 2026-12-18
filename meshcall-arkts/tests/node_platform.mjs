import crypto from "node:crypto";
import { spawn, execFileSync } from "node:child_process";
import fs from "node:fs";
import path from "node:path";
import readline from "node:readline";
import { createRequire } from "node:module";
import { fileURLToPath } from "node:url";

const __dirname = path.dirname(fileURLToPath(import.meta.url));
export const REPO_ROOT = path.resolve(__dirname, "../..");

const requireFromTs = createRequire(path.join(REPO_ROOT, "meshcall-ts", "package.json"));
const WebSocket = requireFromTs("ws");

/** Node.js MeshCallCrypto implementation used by headless conformance tests. */
export function createNodeCrypto(core) {
  return {
    randomBytes(length) {
      return new Uint8Array(crypto.randomBytes(length));
    },
    async sha256(data) {
      return new Uint8Array(crypto.createHash("sha256").update(data).digest());
    },
    async hmacSha256(key, data) {
      return new Uint8Array(crypto.createHmac("sha256", key).update(data).digest());
    },
    async x25519GenerateKeyPair() {
      const { privateKey, publicKey } = crypto.generateKeyPairSync("x25519");
      const privDer = new Uint8Array(privateKey.export({ type: "pkcs8", format: "der" }));
      const pubDer = new Uint8Array(publicKey.export({ type: "spki", format: "der" }));
      return new core.RawKeyPair(core.unwrapX25519Pkcs8(privDer), core.unwrapX25519Spki(pubDer));
    },
    async x25519PublicKeyFromPrivate(rawPriv) {
      const privObj = crypto.createPrivateKey({
        key: Buffer.from(core.wrapX25519Pkcs8(rawPriv)),
        format: "der",
        type: "pkcs8",
      });
      const pubObj = crypto.createPublicKey(privObj);
      const pubDer = new Uint8Array(pubObj.export({ type: "spki", format: "der" }));
      return core.unwrapX25519Spki(pubDer);
    },
    async x25519SharedSecret(rawPriv, rawPub) {
      const privObj = crypto.createPrivateKey({
        key: Buffer.from(core.wrapX25519Pkcs8(rawPriv)),
        format: "der",
        type: "pkcs8",
      });
      const pubObj = crypto.createPublicKey({
        key: Buffer.from(core.wrapX25519Spki(rawPub)),
        format: "der",
        type: "spki",
      });
      return new Uint8Array(crypto.diffieHellman({ privateKey: privObj, publicKey: pubObj }));
    },
    async aes256GcmSeal(key, nonce, plaintext, aad) {
      const cipher = crypto.createCipheriv("aes-256-gcm", key, nonce);
      if (aad.length > 0) {
        cipher.setAAD(aad);
      }
      const c1 = cipher.update(plaintext);
      const c2 = cipher.final();
      const tag = cipher.getAuthTag();
      return new Uint8Array(Buffer.concat([c1, c2, tag]));
    },
    async aes256GcmOpen(key, nonce, ciphertextWithTag, aad) {
      if (ciphertextWithTag.length < 16) {
        throw new Error("ciphertext too short");
      }
      const ct = ciphertextWithTag.slice(0, ciphertextWithTag.length - 16);
      const tag = ciphertextWithTag.slice(ciphertextWithTag.length - 16);
      const decipher = crypto.createDecipheriv("aes-256-gcm", key, nonce);
      if (aad.length > 0) {
        decipher.setAAD(aad);
      }
      decipher.setAuthTag(tag);
      const p1 = decipher.update(ct);
      const p2 = decipher.final();
      return new Uint8Array(Buffer.concat([p1, p2]));
    },
  };
}

/** Node.js ws WebSocketFactory implementation used by headless conformance tests. */
export function createNodeWebSocketFactory(core) {
  return (url, options) => {
    let ws = null;
    const queue = [];
    const waiters = [];
    let closedErr = null;

    const fail = (err) => {
      if (closedErr !== null) {
        return;
      }
      closedErr = err;
      while (waiters.length > 0) {
        waiters.shift().reject(err);
      }
    };

    return {
      open() {
        return new Promise((resolve, reject) => {
          let settled = false;
          ws = new WebSocket(url, {
            maxPayload: options.maxFrameSize,
            handshakeTimeout: options.handshakeTimeoutMs,
          });
          ws.on("open", () => {
            if (!settled) {
              settled = true;
              resolve();
            }
          });
          ws.on("unexpected-response", (_req, res) => {
            let body = "";
            res.on("data", (chunk) => {
              body += chunk.toString("utf8");
            });
            res.on("end", () => {
              const err = new core.SocketClosed(1006, body, res.statusCode, `HTTP ${res.statusCode}`);
              fail(err);
              if (!settled) {
                settled = true;
                reject(err);
              }
            });
          });
          ws.on("message", (data, isBinary) => {
            if (closedErr !== null) {
              return;
            }
            const text = isBinary ? Buffer.from(data).toString("utf8") : data.toString("utf8");
            if (Buffer.byteLength(text, "utf8") > options.maxFrameSize) {
              try {
                ws.close(1009, "Frame exceeds maximum size");
              } catch {}
              fail(new core.SocketClosed(1009, "Frame exceeds maximum size"));
              return;
            }
            if (waiters.length > 0) {
              waiters.shift().resolve(text);
            } else {
              queue.push(text);
            }
          });
          ws.on("close", (code, reasonBuf) => {
            const reason = reasonBuf ? reasonBuf.toString("utf8") : "";
            const err = new core.SocketClosed(code, reason);
            fail(err);
            if (!settled) {
              settled = true;
              reject(err);
            }
          });
          ws.on("error", (e) => {
            const err = new core.SocketClosed(1006, "", undefined, e.message);
            fail(err);
            if (!settled) {
              settled = true;
              reject(err);
            }
          });
        });
      },
      send(text) {
        if (closedErr !== null) {
          return Promise.reject(closedErr);
        }
        return new Promise((resolve, reject) => {
          if (!ws || ws.readyState !== WebSocket.OPEN) {
            reject(new core.SocketClosed(1006, "", undefined, "WebSocket is not open"));
            return;
          }
          ws.send(text, (err) => {
            if (err) {
              const closed = new core.SocketClosed(1006, "", undefined, err.message);
              fail(closed);
              reject(closed);
            } else {
              resolve();
            }
          });
        });
      },
      receive() {
        if (queue.length > 0) {
          return Promise.resolve(queue.shift());
        }
        if (closedErr !== null) {
          return Promise.reject(closedErr);
        }
        return new Promise((resolve, reject) => {
          waiters.push({ resolve, reject });
        });
      },
      close(code, reason) {
        fail(new core.SocketClosed(code, reason));
        if (ws) {
          try {
            if (ws.readyState === WebSocket.OPEN) {
              ws.close(code, reason);
            } else {
              ws.terminate();
            }
          } catch {}
        }
      },
    };
  };
}

function ensureBinary(envVar, builtRel, moduleRel, pkg) {
  if (process.env[envVar]) {
    return process.env[envVar];
  }
  const built = path.join(REPO_ROOT, builtRel);
  if (!fs.existsSync(built)) {
    fs.mkdirSync(path.dirname(built), { recursive: true });
    execFileSync("go", ["build", "-o", built, pkg], {
      cwd: path.join(REPO_ROOT, moduleRel),
      stdio: "inherit",
    });
  }
  return built;
}

/** Manages one `meshcall-conformance env` subprocess (Router + TCP pause proxy + Fixture). */
export class LiveMeshEnv {
  static async start(core) {
    const conformanceBin = ensureBinary(
      "MESHCALL_CONFORMANCE_BINARY",
      "meshcall-router/bin/meshcall-conformance",
      "meshcall-router",
      "./cmd/meshcall-conformance",
    );
    const fixtureBin =
      process.env.MESHCALL_FIXTURE ||
      ensureBinary(
        "MESHCALL_FIXTURE_BINARY",
        "meshcall-go/bin/conformance-fixture",
        "meshcall-go",
        "./conformance/fixture",
      );

    const proc = spawn(conformanceBin, ["env", "--fixture", fixtureBin], {
      cwd: REPO_ROOT,
      stdio: ["pipe", "pipe", "inherit"],
    });
    const rl = readline.createInterface({ input: proc.stdout });
    const lineQueue = [];
    const lineWaiters = [];

    rl.on("line", (line) => {
      if (lineWaiters.length > 0) {
        lineWaiters.shift().resolve(line);
      } else {
        lineQueue.push(line);
      }
    });
    rl.on("close", () => {
      while (lineWaiters.length > 0) {
        lineWaiters.shift().reject(new Error("meshcall-conformance env exited"));
      }
    });

    const nextLine = () => {
      if (lineQueue.length > 0) {
        return Promise.resolve(lineQueue.shift());
      }
      return new Promise((resolve, reject) => lineWaiters.push({ resolve, reject }));
    };

    const readyRaw = await nextLine();
    const ready = JSON.parse(readyRaw);
    if (ready.kind !== "env.ready") {
      proc.kill();
      throw new Error("Expected env.ready, got: " + readyRaw);
    }

    const env = new LiveMeshEnv(core, proc, nextLine, ready);
    return env;
  }

  constructor(core, proc, nextLine, ready) {
    this.core = core;
    this.proc = proc;
    this.nextLine = nextLine;
    this.routerUrl = ready.router_url;
    this.instanceId = ready.instance_id || "fixture-1";
    this.e2eKey = ready.e2e_key;
    this.e2eClientKey = ready.e2e_client_key || "";
    this.e2ePairings = (ready.e2e_pairings || []).map((p) => new core.E2EPairing(p.id, p.psk));
    this.stopped = false;
  }

  async command(name) {
    this.proc.stdin.write(JSON.stringify({ command: name }) + "\n");
    const line = await this.nextLine();
    const ans = JSON.parse(line);
    if (!ans.ok) {
      throw new Error(`env command ${name} failed: ${ans.error || "unknown"}`);
    }
  }

  restartRouter() {
    return this.command("restart_router");
  }
  pauseRouter() {
    return this.command("pause_router");
  }
  resumeRouter() {
    return this.command("resume_router");
  }
  restartFixture() {
    return this.command("restart_fixture");
  }
  stopFixture() {
    return this.command("stop_fixture");
  }
  startFixture() {
    return this.command("start_fixture");
  }

  mesh(options) {
    const opts = options ? options.clone() : new this.core.MeshOptions();
    return this.core.Mesh.create(this.core.Router.fromUrl(this.routerUrl), opts);
  }

  async stop() {
    if (this.stopped) {
      return;
    }
    this.stopped = true;
    try {
      this.proc.stdin.write(JSON.stringify({ command: "stop" }) + "\n");
      this.proc.stdin.end();
    } catch {}
    await new Promise((resolve) => {
      const t = setTimeout(() => {
        try {
          this.proc.kill("SIGKILL");
        } catch {}
        resolve();
      }, 3000);
      this.proc.once("exit", () => {
        clearTimeout(t);
        resolve();
      });
    });
  }
}
