import { JsonObject, JsonValue } from "./JsonValue";

/** Standard MeshCall protocol error codes (docs/protocol.md -> Errors). */
export type ErrorCode = string;

export class ErrorCodes {
  public static readonly CANCELLED: ErrorCode = "cancelled";
  public static readonly DEADLINE_EXCEEDED: ErrorCode = "deadline_exceeded";
  public static readonly INVALID_ARGUMENT: ErrorCode = "invalid_argument";
  public static readonly METHOD_NOT_FOUND: ErrorCode = "method_not_found";
  public static readonly PERMISSION_DENIED: ErrorCode = "permission_denied";
  public static readonly UNAUTHENTICATED: ErrorCode = "unauthenticated";
  public static readonly RESOURCE_EXHAUSTED: ErrorCode = "resource_exhausted";
  public static readonly UNAVAILABLE: ErrorCode = "unavailable";
  public static readonly PROTOCOL_ERROR: ErrorCode = "protocol_error";
  public static readonly INTERNAL: ErrorCode = "internal";
}

/** One field-level validation finding; never carries raw input values. */
export class Violation {
  public readonly path: string;
  public readonly code: string;
  public readonly message: string;

  public constructor(path: string, code: string, message: string) {
    this.path = path;
    this.code = code;
    this.message = message;
  }

  public toJsonValue(): JsonValue {
    const obj: JsonObject = new Map<string, JsonValue>();
    obj.set("path", JsonValue.fromString(this.path));
    obj.set("code", JsonValue.fromString(this.code));
    obj.set("message", JsonValue.fromString(this.message));
    return JsonValue.fromObject(obj);
  }
}

/** Static client configuration error raised synchronously before any I/O. */
export class ConfigurationError extends Error implements Error {
  public constructor(message: string) {
    super(message);
    this.name = "ConfigurationError";
  }
}

/** Raised when a credential source returns the wrong credential kind. */
export class CredentialSourceError extends Error implements Error {
  public constructor(message: string) {
    super(message);
    this.name = "CredentialSourceError";
  }
}

/** An RPC error carrying a stable code, human message, retryable flag, and details. */
export class MeshCallError extends Error implements Error {
  public readonly code: ErrorCode;
  public readonly retryable: boolean;
  public readonly details: JsonObject;

  public constructor(
    code: ErrorCode,
    message: string,
    retryable: boolean = false,
    details?: JsonObject,
  ) {
    super(message);
    this.name = "MeshCallError";
    this.code = code;
    this.retryable = retryable;
    this.details = details !== undefined ? copyJsonObject(details) : new Map<string, JsonValue>();
  }

  public get source(): string | undefined {
    const val: JsonValue | undefined = this.details.get("source");
    return val !== undefined ? val.asString() : undefined;
  }

  public get reason(): string | undefined {
    const val: JsonValue | undefined = this.details.get("reason");
    return val !== undefined ? val.asString() : undefined;
  }

  public get instanceId(): string | undefined {
    const val: JsonValue | undefined = this.details.get("instance_id");
    return val !== undefined ? val.asString() : undefined;
  }

  public get stage(): string | undefined {
    const val: JsonValue | undefined = this.details.get("stage");
    return val !== undefined ? val.asString() : undefined;
  }

  public get attempts(): number | undefined {
    const val: JsonValue | undefined = this.details.get("attempts");
    return val !== undefined ? val.asInt() : undefined;
  }

  public get violations(): Array<Violation> {
    const raw: JsonValue | undefined = this.details.get("violations");
    const arr: Array<JsonValue> | undefined = raw !== undefined ? raw.asArray() : undefined;
    if (arr === undefined) {
      return [];
    }
    const out: Array<Violation> = [];
    for (let i = 0; i < arr.length; i++) {
      const rec: JsonObject | undefined = arr[i].asObject();
      if (rec === undefined) {
        continue;
      }
      const p: string = rec.get("path")?.asString() ?? "";
      const c: string = rec.get("code")?.asString() ?? "";
      const m: string = rec.get("message")?.asString() ?? "";
      out.push(new Violation(p, c, m));
    }
    return out;
  }

  public get isFrameTooLarge(): boolean {
    return this.code === ErrorCodes.RESOURCE_EXHAUSTED && this.reason === "frame_too_large";
  }

  public withDetails(extra: JsonObject): MeshCallError {
    const merged: JsonObject = copyJsonObject(this.details);
    extra.forEach((v: JsonValue, k: string) => {
      merged.set(k, v);
    });
    return new MeshCallError(this.code, this.message, this.retryable, merged);
  }

  public withDetail(key: string, value: JsonValue): MeshCallError {
    const merged: JsonObject = copyJsonObject(this.details);
    merged.set(key, value);
    return new MeshCallError(this.code, this.message, this.retryable, merged);
  }

  public static detailed(
    code: ErrorCode,
    message: string,
    source: string,
    reason?: string,
    retryable: boolean = false,
  ): MeshCallError {
    const details: JsonObject = new Map<string, JsonValue>();
    details.set("source", JsonValue.fromString(source));
    if (reason !== undefined && reason.length > 0) {
      details.set("reason", JsonValue.fromString(reason));
    }
    return new MeshCallError(code, message, retryable, details);
  }

  public static lost(message: string = "Connection was lost"): MeshCallError {
    return new MeshCallError(ErrorCodes.UNAVAILABLE, message, true);
  }

  public static callCancelled(message: string = "Call was cancelled"): MeshCallError {
    return new MeshCallError(ErrorCodes.CANCELLED, message, false);
  }

  public static localDeadline(idle: boolean = false): MeshCallError {
    return idle
      ? MeshCallError.detailed(ErrorCodes.DEADLINE_EXCEEDED, "Output stream idle timeout", "client", "idle", false)
      : MeshCallError.detailed(ErrorCodes.DEADLINE_EXCEEDED, "Call deadline exceeded", "client", undefined, false);
  }

  public static protocolViolation(message: string): MeshCallError {
    return new MeshCallError(ErrorCodes.PROTOCOL_ERROR, message, false);
  }
}

export function copyJsonObject(src: JsonObject): JsonObject {
  const out: JsonObject = new Map<string, JsonValue>();
  src.forEach((v: JsonValue, k: string) => {
    out.set(k, v);
  });
  return out;
}

export const CLOSE_UNAUTHENTICATED: number = 4401;

const ALLOWED_4401_REASONS: Set<string> = new Set<string>([
  "tunnel_revoked",
  "tunnel_closed",
  "key_changed",
  "token_revoked",
]);

/** Maps a Router WebSocket close code to a MeshCallError, or null for a plain connection loss. */
export function closeError(code: number, reason: string): MeshCallError | null {
  if (code === CLOSE_UNAUTHENTICATED) {
    const details: JsonObject = new Map<string, JsonValue>();
    details.set("source", JsonValue.fromString("router"));
    if (ALLOWED_4401_REASONS.has(reason)) {
      details.set("reason", JsonValue.fromString(reason));
    }
    const suffix: string = reason.length === 0 ? "unauthenticated" : reason;
    return new MeshCallError(
      ErrorCodes.UNAUTHENTICATED,
      "The Router closed the connection: " + suffix,
      false,
      details,
    );
  }
  if (code === 1008) {
    const suffix: string = reason.length === 0 ? "policy violation" : reason;
    return MeshCallError.detailed(
      ErrorCodes.PERMISSION_DENIED,
      "The Router refused the connection: " + suffix,
      "router",
      "policy_violation",
      false,
    );
  }
  if (code === 4403 || code === 4429 || code === 4503) {
    return handshakeError(code - 4000, reason);
  }
  return null;
}

/** Maps an HTTP status refusing a WebSocket upgrade to a MeshCallError. */
export function handshakeError(status: number, body: string = ""): MeshCallError | null {
  const trimmed: string = body.trim();
  const suffix: string = " (HTTP " + status.toString() + ")" + (trimmed.length === 0 ? "" : ": " + trimmed);
  const details: JsonObject = new Map<string, JsonValue>();
  details.set("source", JsonValue.fromString("router"));
  if (status === 401) {
    return new MeshCallError(ErrorCodes.UNAUTHENTICATED, "The Router refused the credentials" + suffix, false, details);
  }
  if (status === 403) {
    return new MeshCallError(ErrorCodes.PERMISSION_DENIED, "The Router refused the connection" + suffix, false, details);
  }
  if (status === 429) {
    return new MeshCallError(ErrorCodes.RESOURCE_EXHAUSTED, "The Router refused the connection" + suffix, true, details);
  }
  if (status === 503) {
    return new MeshCallError(ErrorCodes.UNAVAILABLE, "The Router is busy" + suffix, true, details);
  }
  return null;
}
