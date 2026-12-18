import { utf8ByteLength } from "./Crypto";
import { JsonObject, JsonSyntaxError, JsonValue } from "./JsonValue";

export const PROTOCOL_VERSION: string = "meshcall/1";
export const DEFAULT_MAX_FRAME_SIZE: number = 64 * 1024 * 1024;
const MAX_SAFE_INT: number = 9007199254740991;

/** Raised when an inbound wire frame fails structural validation. */
export class FrameDecodeError extends Error {
  public readonly callId?: string;

  public constructor(message: string, callId?: string) {
    super(message);
    this.name = "FrameDecodeError";
    this.callId = callId;
  }
}

export class Frame {
  public readonly kind: string;
  public readonly fields: JsonObject;

  public constructor(kind: string, fields?: JsonObject) {
    this.kind = kind;
    this.fields = fields !== undefined ? fields : new Map<string, JsonValue>();
  }

  public get(key: string): JsonValue | undefined {
    return this.fields.get(key);
  }

  public set(key: string, value: JsonValue): void {
    this.fields.set(key, value);
  }

  public delete(key: string): void {
    this.fields.delete(key);
  }

  public clone(): Frame {
    const copied: JsonObject = new Map<string, JsonValue>();
    this.fields.forEach((v: JsonValue, k: string) => {
      copied.set(k, v);
    });
    return new Frame(this.kind, copied);
  }

  public get callId(): string | undefined {
    return this.fields.get("call_id")?.asString();
  }

  public get direction(): string | undefined {
    return this.fields.get("direction")?.asString();
  }

  public get payload(): JsonValue {
    const val: JsonValue | undefined = this.fields.get("payload");
    return val !== undefined ? val : JsonValue.nullValue();
  }

  public get metadata(): Map<string, string> {
    const out = new Map<string, string>();
    const obj: JsonObject | undefined = this.fields.get("metadata")?.asObject();
    if (obj === undefined) {
      return out;
    }
    obj.forEach((v: JsonValue, k: string) => {
      const s: string | undefined = v.asString();
      if (s !== undefined) {
        out.set(k, s);
      }
    });
    return out;
  }

  public get isControl(): boolean {
    return (
      this.kind === "call.cancel" ||
      this.kind === "stream.window" ||
      this.kind === "ping" ||
      this.kind === "pong"
    );
  }

  public encoded(): string {
    const obj: JsonObject = new Map<string, JsonValue>();
    obj.set("kind", JsonValue.fromString(this.kind));
    this.fields.forEach((v: JsonValue, k: string) => {
      obj.set(k, v);
    });
    return JsonValue.fromObject(obj).toJsonString();
  }

  public static decode(text: string): Frame {
    let root: JsonValue;
    try {
      root = JsonValue.parse(text);
    } catch (err) {
      if (err instanceof JsonSyntaxError) {
        throw new FrameDecodeError("Invalid MeshCall frame");
      }
      throw new FrameDecodeError("Invalid MeshCall frame");
    }
    const obj: JsonObject | undefined = root.asObject();
    if (obj === undefined) {
      throw new FrameDecodeError("Invalid MeshCall frame");
    }
    const kind: string | undefined = obj.get("kind")?.asString();
    if (kind === undefined) {
      throw new FrameDecodeError("Invalid MeshCall frame");
    }
    const fields: JsonObject = new Map<string, JsonValue>();
    obj.forEach((v: JsonValue, k: string) => {
      if (k !== "kind") {
        fields.set(k, v);
      }
    });
    const frame = new Frame(kind, fields);
    const rules: Map<string, FieldRule> | undefined = FRAME_RULES.get(kind);
    if (rules === undefined) {
      throw new FrameDecodeError("Unknown MeshCall frame kind " + kind);
    }
    const rawCallId: string | undefined = frame.callId;
    const callId: string | undefined = rawCallId !== undefined && rawCallId.length > 0 ? rawCallId : undefined;
    const invalidMsg: string = "Invalid MeshCall " + kind + " frame";
    rules.forEach((rule: FieldRule, fieldName: string) => {
      const val: JsonValue | undefined = fields.get(fieldName);
      if (val === undefined) {
        if (rule.required) {
          throw new FrameDecodeError(invalidMsg, callId);
        }
        return;
      }
      if (val.isNull) {
        if (!rule.nullable) {
          throw new FrameDecodeError(invalidMsg, callId);
        }
        return;
      }
      if (!rule.check(val)) {
        throw new FrameDecodeError(invalidMsg, callId);
      }
    });
    return frame;
  }
}

type FieldCheckFn = (value: JsonValue) => boolean;

class FieldRule {
  public readonly required: boolean;
  public readonly nullable: boolean;
  public readonly check: FieldCheckFn;

  public constructor(required: boolean, nullable: boolean, check: FieldCheckFn) {
    this.required = required;
    this.nullable = nullable;
    this.check = check;
  }
}

function stringRule(required: boolean = false, nonEmpty: boolean = false, maxBytes?: number): FieldRule {
  return new FieldRule(required, !required, (val: JsonValue): boolean => {
    const s: string | undefined = val.asString();
    if (s === undefined) {
      return false;
    }
    if (nonEmpty && s.length === 0) {
      return false;
    }
    if (maxBytes !== undefined && utf8ByteLength(s) > maxBytes) {
      return false;
    }
    return true;
  });
}

function intRule(required: boolean = false, minimum: number = 0): FieldRule {
  return new FieldRule(required, !required, (val: JsonValue): boolean => {
    const n: number | undefined = val.asInt();
    if (n === undefined) {
      return false;
    }
    return n >= minimum && n <= MAX_SAFE_INT;
  });
}

const ANY_RULE: FieldRule = new FieldRule(true, true, (_val: JsonValue): boolean => true);

const DIRECTION_RULE: FieldRule = new FieldRule(true, false, (val: JsonValue): boolean => {
  const s: string | undefined = val.asString();
  return s === "client" || s === "server";
});

const METADATA_RULE: FieldRule = new FieldRule(false, true, (val: JsonValue): boolean => {
  const obj: JsonObject | undefined = val.asObject();
  if (obj === undefined) {
    return false;
  }
  let ok: boolean = true;
  obj.forEach((v: JsonValue, k: string) => {
    if (k.length === 0 || v.asString() === undefined) {
      ok = false;
    }
  });
  return ok;
});

const ERROR_RULE: FieldRule = new FieldRule(true, false, (val: JsonValue): boolean => {
  const obj: JsonObject | undefined = val.asObject();
  if (obj === undefined) {
    return false;
  }
  if (obj.get("code")?.asString() === undefined || obj.get("message")?.asString() === undefined) {
    return false;
  }
  const retryable: JsonValue | undefined = obj.get("retryable");
  if (retryable !== undefined && retryable.asBool() === undefined) {
    return false;
  }
  const details: JsonValue | undefined = obj.get("details");
  if (details !== undefined && !details.isNull && details.asObject() === undefined) {
    return false;
  }
  return true;
});

function buildRules(): Map<string, Map<string, FieldRule>> {
  const m = new Map<string, Map<string, FieldRule>>();

  const hello = new Map<string, FieldRule>();
  hello.set("protocol", stringRule(true));
  hello.set("role", stringRule(true));
  hello.set("peer_id", stringRule(true));
  m.set("hello", hello);

  const helloAck = new Map<string, FieldRule>();
  helloAck.set("protocol", stringRule(true));
  helloAck.set("connection_id", stringRule(true));
  m.set("hello.ack", helloAck);

  const srvReg = new Map<string, FieldRule>();
  srvReg.set("instance_id", stringRule(true));
  m.set("server.register", srvReg);

  const srvRegAck = new Map<string, FieldRule>();
  srvRegAck.set("instance_id", stringRule(true));
  m.set("server.register.ack", srvRegAck);

  m.set("server.drain", new Map<string, FieldRule>());
  m.set("server.drain.ack", new Map<string, FieldRule>());

  const callOpen = new Map<string, FieldRule>();
  callOpen.set("call_id", stringRule(true));
  callOpen.set("service", stringRule(true));
  callOpen.set("method", stringRule(true));
  callOpen.set("payload", ANY_RULE);
  callOpen.set("timeout_ms", intRule(false, 1));
  callOpen.set("idle_timeout_ms", intRule(false, 1));
  callOpen.set("metadata", METADATA_RULE);
  callOpen.set("idempotency_key", stringRule(false, true, 128));
  callOpen.set("instance_id", stringRule(false, true));
  callOpen.set("e2e_session", stringRule(false));
  callOpen.set("sealed", stringRule(false));
  m.set("call.open", callOpen);

  const callResult = new Map<string, FieldRule>();
  callResult.set("call_id", stringRule(true));
  callResult.set("metadata", METADATA_RULE);
  callResult.set("sealed", stringRule(false));
  m.set("call.result", callResult);

  const callError = new Map<string, FieldRule>();
  callError.set("call_id", stringRule(true));
  callError.set("error", ERROR_RULE);
  callError.set("metadata", METADATA_RULE);
  callError.set("sealed", stringRule(false));
  m.set("call.error", callError);

  const callCancel = new Map<string, FieldRule>();
  callCancel.set("call_id", stringRule(true));
  callCancel.set("reason", stringRule(false));
  m.set("call.cancel", callCancel);

  const streamItem = new Map<string, FieldRule>();
  streamItem.set("call_id", stringRule(true));
  streamItem.set("direction", DIRECTION_RULE);
  streamItem.set("sequence", intRule(true, 0));
  streamItem.set("payload", ANY_RULE);
  streamItem.set("sealed", stringRule(false));
  m.set("stream.item", streamItem);

  const streamEnd = new Map<string, FieldRule>();
  streamEnd.set("call_id", stringRule(true));
  streamEnd.set("direction", DIRECTION_RULE);
  m.set("stream.end", streamEnd);

  const streamWindow = new Map<string, FieldRule>();
  streamWindow.set("call_id", stringRule(true));
  streamWindow.set("direction", DIRECTION_RULE);
  streamWindow.set("credit", intRule(true, 1));
  m.set("stream.window", streamWindow);

  const ping = new Map<string, FieldRule>();
  ping.set("nonce", stringRule(true));
  m.set("ping", ping);

  const pong = new Map<string, FieldRule>();
  pong.set("nonce", stringRule(true));
  m.set("pong", pong);

  return m;
}

const FRAME_RULES: Map<string, Map<string, FieldRule>> = buildRules();
