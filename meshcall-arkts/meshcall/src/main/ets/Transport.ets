/** Raised when a WebSocket connection closes or fails during upgrade. */
export class SocketClosed extends Error implements Error {
  public readonly code: number;
  public readonly reason: string;
  public readonly httpStatus?: number;
  public readonly underlying?: string;

  public constructor(code: number, reason: string, httpStatus?: number, underlying?: string) {
    super(underlying !== undefined ? underlying : "WebSocket closed (" + code.toString() + "): " + reason);
    this.name = "SocketClosed";
    this.code = code;
    this.reason = reason;
    this.httpStatus = httpStatus;
    this.underlying = underlying;
  }
}

export interface WebSocketOpenOptions {
  readonly maxFrameSize: number;
  readonly handshakeTimeoutMs: number;
}

/**
 * Minimal WebSocket client transport abstraction.
 * HarmonyOS apps use HarmonyWebSocket (@kit.NetworkKit); unit/conformance
 * tests inject a Node.js ws adapter.
 */
export interface MeshCallWebSocket {
  open(): Promise<void>;
  send(text: string): Promise<void>;
  receive(): Promise<string>;
  close(code: number, reason: string): void;
}

export type WebSocketFactory = (url: string, options: WebSocketOpenOptions) => MeshCallWebSocket;
