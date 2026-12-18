import { webSocket } from "@kit.NetworkKit";
import { BusinessError } from "@kit.BasicServicesKit";
import { utf8ByteLength, utf8Decode } from "../Crypto";
import { MeshCallWebSocket, SocketClosed, WebSocketFactory, WebSocketOpenOptions } from "../Transport";

interface ReceiveWaiter {
  resolve: (text: string) => void;
  reject: (err: Error) => void;
}

/**
 * Native HarmonyOS WebSocket transport backed by @kit.NetworkKit.
 * Enforces inbound maxFrameSize (closing with 1009 on overflow) and queues
 * incoming frames for backpressure-safe pull consumption by ClientCore.
 */
export class HarmonyWebSocket implements MeshCallWebSocket {
  private readonly url: string;
  private readonly maxFrameSize: number;
  private readonly ws: webSocket.WebSocket;
  private readonly queue: Array<string> = [];
  private readonly waiters: Array<ReceiveWaiter> = [];
  private closedError: SocketClosed | null = null;
  private opened: boolean = false;
  private openResolve: (() => void) | null = null;
  private openReject: ((err: Error) => void) | null = null;

  public constructor(url: string, options: WebSocketOpenOptions) {
    this.url = url;
    this.maxFrameSize = options.maxFrameSize;
    this.ws = webSocket.createWebSocket();
    this.bindEvents();
  }

  private bindEvents(): void {
    this.ws.on("open", (_err: BusinessError, _value: Object) => {
      this.opened = true;
      if (this.openResolve !== null) {
        const res = this.openResolve;
        this.openResolve = null;
        this.openReject = null;
        res();
      }
    });

    this.ws.on("message", (_err: BusinessError, value: string | ArrayBuffer) => {
      if (this.closedError !== null) {
        return;
      }
      const text: string = typeof value === "string" ? value : utf8Decode(new Uint8Array(value));
      if (utf8ByteLength(text) > this.maxFrameSize) {
        this.close(1009, "Frame exceeds maximum size");
        this.fail(new SocketClosed(1009, "Frame exceeds maximum size"));
        return;
      }
      if (this.waiters.length > 0) {
        const w: ReceiveWaiter = this.waiters.shift() as ReceiveWaiter;
        w.resolve(text);
      } else {
        this.queue.push(text);
      }
    });

    this.ws.on("close", (_err: BusinessError, value: webSocket.CloseResult) => {
      this.fail(new SocketClosed(value.code, value.reason));
    });

    this.ws.on("error", (err: BusinessError) => {
      const httpStatus: number | undefined = !this.opened ? extractHttpStatus(err) : undefined;
      this.fail(new SocketClosed(1006, "", httpStatus, formatBusinessError(err)));
    });
  }

  private fail(err: SocketClosed): void {
    if (this.closedError !== null) {
      return;
    }
    this.closedError = err;
    if (!this.opened && this.openReject !== null) {
      const rej = this.openReject;
      this.openResolve = null;
      this.openReject = null;
      rej(err);
    }
    const list: Array<ReceiveWaiter> = this.waiters.splice(0, this.waiters.length);
    for (let i = 0; i < list.length; i++) {
      list[i].reject(err);
    }
  }

  public open(): Promise<void> {
    if (this.closedError !== null) {
      return Promise.reject(this.closedError);
    }
    return new Promise<void>((resolve: () => void, reject: (err: Error) => void) => {
      this.openResolve = resolve;
      this.openReject = reject;
      const reqOptions: webSocket.WebSocketRequestOptions = buildConnectOptions();
      this.ws.connect(this.url, reqOptions, (err: BusinessError, _ok: boolean) => {
        if (err) {
          const httpStatus: number | undefined = !this.opened ? extractHttpStatus(err) : undefined;
          this.fail(new SocketClosed(1006, "", httpStatus, formatBusinessError(err)));
        }
      });
    });
  }

  public send(text: string): Promise<void> {
    if (this.closedError !== null) {
      return Promise.reject(this.closedError);
    }
    return new Promise<void>((resolve: () => void, reject: (err: Error) => void) => {
      this.ws.send(text, (err: BusinessError, _ok: boolean) => {
        if (err) {
          const closed = new SocketClosed(1006, "", undefined, err.message);
          this.fail(closed);
          reject(closed);
        } else {
          resolve();
        }
      });
    });
  }

  public receive(): Promise<string> {
    if (this.queue.length > 0) {
      return Promise.resolve(this.queue.shift() as string);
    }
    if (this.closedError !== null) {
      return Promise.reject(this.closedError);
    }
    return new Promise<string>((resolve: (text: string) => void, reject: (err: Error) => void) => {
      this.waiters.push({ resolve, reject });
    });
  }

  public close(code: number, reason: string): void {
    this.fail(new SocketClosed(code, reason));
    try {
      this.ws.close({ code: code, reason: reason }, () => {});
    } catch (_err) {
      // Best effort close.
    }
  }
}

export function createHarmonyWebSocketFactory(): WebSocketFactory {
  return (url: string, options: WebSocketOpenOptions): MeshCallWebSocket => {
    return new HarmonyWebSocket(url, options);
  };
}

/**
 * HarmonyOS @kit.NetworkKit (libwebsockets) omits the port from its automatic
 * `Origin` header by default, which causes same-origin WebSocket servers on
 * non-default ports (such as Go coder/websocket) to reject upgrades with HTTP 403.
 * Setting `supportOriginPort: true` (supported since API 26.0.0; ignored on older
 * OS versions) includes the port in `Origin` so it matches `Host`.
 */
function buildConnectOptions(): webSocket.WebSocketRequestOptions {
  return { supportOriginPort: true };
}

function extractHttpStatus(err: BusinessError): number | undefined {
  try {
    const raw: string = JSON.stringify(err);
    const match: RegExpMatchArray | null = raw.match(/"data"\s*:\s*"(\d{3})"/);
    if (match !== null && match.length > 1) {
      const status: number = parseInt(match[1], 10);
      if (status >= 100 && status <= 599) {
        return status;
      }
    }
  } catch (_e) {
    // Ignore parse errors.
  }
  return undefined;
}

function formatBusinessError(err: BusinessError): string {
  const parts: Array<string> = [];
  if (err.code !== undefined) {
    parts.push("code=" + String(err.code));
  }
  if (err.message !== undefined && err.message.length > 0) {
    parts.push(err.message);
  }
  try {
    const raw: string = JSON.stringify(err);
    if (raw.length > 0 && raw !== "{}") {
      parts.push(raw);
    }
  } catch (_e) {
    // Ignore non-serializable error fields.
  }
  return parts.length > 0 ? parts.join(": ") : "websocket error";
}
