import { ErrorCodes, MeshCallError, Violation } from "./Errors";

export type JsonObject = Map<string, JsonValue>;

export enum JsonKind {
  Null = 0,
  Bool = 1,
  Number = 2,
  String = 3,
  Array = 4,
  Object = 5,
}

/**
 * Strongly-typed JSON value representation for strict ArkTS (zero `any`/`unknown`).
 */
export class JsonValue {
  public readonly kind: JsonKind;
  private readonly boolVal: boolean;
  private readonly numVal: number;
  private readonly strVal: string;
  private readonly arrVal: Array<JsonValue> | null;
  private readonly objVal: JsonObject | null;

  private static readonly NULL_INSTANCE: JsonValue = new JsonValue(JsonKind.Null, false, 0, "", null, null);
  private static readonly TRUE_INSTANCE: JsonValue = new JsonValue(JsonKind.Bool, true, 0, "", null, null);
  private static readonly FALSE_INSTANCE: JsonValue = new JsonValue(JsonKind.Bool, false, 0, "", null, null);

  private constructor(
    kind: JsonKind,
    boolVal: boolean,
    numVal: number,
    strVal: string,
    arrVal: Array<JsonValue> | null,
    objVal: JsonObject | null,
  ) {
    this.kind = kind;
    this.boolVal = boolVal;
    this.numVal = numVal;
    this.strVal = strVal;
    this.arrVal = arrVal;
    this.objVal = objVal;
  }

  public static nullValue(): JsonValue {
    return JsonValue.NULL_INSTANCE;
  }

  public static fromBool(value: boolean): JsonValue {
    return value ? JsonValue.TRUE_INSTANCE : JsonValue.FALSE_INSTANCE;
  }

  public static fromNumber(value: number): JsonValue {
    return new JsonValue(JsonKind.Number, false, value, "", null, null);
  }

  public static fromString(value: string): JsonValue {
    return new JsonValue(JsonKind.String, false, 0, value, null, null);
  }

  public static fromArray(value: Array<JsonValue>): JsonValue {
    return new JsonValue(JsonKind.Array, false, 0, "", value, null);
  }

  public static fromObject(value: JsonObject): JsonValue {
    return new JsonValue(JsonKind.Object, false, 0, "", null, value);
  }

  public static emptyObject(): JsonValue {
    return JsonValue.fromObject(new Map<string, JsonValue>());
  }

  public get isNull(): boolean {
    return this.kind === JsonKind.Null;
  }

  public asBool(): boolean | undefined {
    return this.kind === JsonKind.Bool ? this.boolVal : undefined;
  }

  public asNumber(): number | undefined {
    return this.kind === JsonKind.Number ? this.numVal : undefined;
  }

  public asInt(): number | undefined {
    if (this.kind !== JsonKind.Number) {
      return undefined;
    }
    if (!Number.isFinite(this.numVal) || Math.floor(this.numVal) !== this.numVal) {
      return undefined;
    }
    return this.numVal;
  }

  public asString(): string | undefined {
    return this.kind === JsonKind.String ? this.strVal : undefined;
  }

  public asArray(): Array<JsonValue> | undefined {
    return this.kind === JsonKind.Array && this.arrVal !== null ? this.arrVal : undefined;
  }

  public asObject(): JsonObject | undefined {
    return this.kind === JsonKind.Object && this.objVal !== null ? this.objVal : undefined;
  }

  public getField(key: string): JsonValue | undefined {
    if (this.kind !== JsonKind.Object || this.objVal === null) {
      return undefined;
    }
    return this.objVal.get(key);
  }

  public toJsonString(): string {
    return stringifyJsonValue(this);
  }

  public static parse(text: string): JsonValue {
    const parser = new JsonParser(text);
    const val: JsonValue = parser.parseValue();
    parser.skipWhitespace();
    if (!parser.isAtEnd()) {
      throw new JsonSyntaxError("Unexpected trailing characters in JSON");
    }
    return val;
  }
}

export class JsonSyntaxError extends Error {
  public constructor(message: string) {
    super(message);
    this.name = "JsonSyntaxError";
  }
}

/** Raised when decoded payload violates a generated client model's schema. */
export class DecodeError extends Error {
  public readonly violation: Violation;

  public constructor(path: string, code: string, message: string) {
    super(path.length > 0 ? path + ": " + message : message);
    this.name = "DecodeError";
    this.violation = new Violation(path, code, message);
  }

  public toProtocolError(reason: string): MeshCallError {
    const msg: string = reason === "invalid_output_item" ? "Invalid output stream item" : "Invalid response";
    const err: MeshCallError = MeshCallError.detailed(ErrorCodes.PROTOCOL_ERROR, msg, "client", reason, false);
    const violations: Array<JsonValue> = [this.violation.toJsonValue()];
    return err.withDetail("violations", JsonValue.fromArray(violations));
  }
}

export type JsonEncodeFn<T> = (value: T) => JsonValue;
export type JsonDecodeFn<T> = (value: JsonValue, path: string) => T;

export class JsonCodec<T> {
  public readonly encode: JsonEncodeFn<T>;
  public readonly decode: JsonDecodeFn<T>;

  public constructor(encode: JsonEncodeFn<T>, decode: JsonDecodeFn<T>) {
    this.encode = encode;
    this.decode = decode;
  }
}

function joinPath(base: string, segment: string): string {
  return base.length === 0 ? segment : base + "." + segment;
}

export class JsonCodecs {
  public static readonly int: JsonCodec<number> = new JsonCodec<number>(
    (v: number): JsonValue => JsonValue.fromNumber(v),
    (v: JsonValue, path: string): number => {
      const n: number | undefined = v.asInt();
      if (n === undefined) {
        throw new DecodeError(path, "type", "expected integer");
      }
      return n;
    },
  );

  public static readonly double: JsonCodec<number> = new JsonCodec<number>(
    (v: number): JsonValue => JsonValue.fromNumber(v),
    (v: JsonValue, path: string): number => {
      const n: number | undefined = v.asNumber();
      if (n === undefined || !Number.isFinite(n)) {
        throw new DecodeError(path, "type", "expected number");
      }
      return n;
    },
  );

  public static readonly string: JsonCodec<string> = new JsonCodec<string>(
    (v: string): JsonValue => JsonValue.fromString(v),
    (v: JsonValue, path: string): string => {
      const s: string | undefined = v.asString();
      if (s === undefined) {
        throw new DecodeError(path, "type", "expected string");
      }
      return s;
    },
  );

  public static readonly bool: JsonCodec<boolean> = new JsonCodec<boolean>(
    (v: boolean): JsonValue => JsonValue.fromBool(v),
    (v: JsonValue, path: string): boolean => {
      const b: boolean | undefined = v.asBool();
      if (b === undefined) {
        throw new DecodeError(path, "type", "expected boolean");
      }
      return b;
    },
  );

  public static readonly any: JsonCodec<JsonValue> = new JsonCodec<JsonValue>(
    (v: JsonValue): JsonValue => v,
    (v: JsonValue, _path: string): JsonValue => v,
  );

  public static readonly jsonObject: JsonCodec<JsonObject> = new JsonCodec<JsonObject>(
    (v: JsonObject): JsonValue => JsonValue.fromObject(v),
    (v: JsonValue, path: string): JsonObject => JsonCodecs.decodeObject(v, path),
  );

  public static array<T>(elem: JsonCodec<T>): JsonCodec<Array<T>> {
    return new JsonCodec<Array<T>>(
      (arr: Array<T>): JsonValue => {
        const out: Array<JsonValue> = [];
        for (let i = 0; i < arr.length; i++) {
          out.push(elem.encode(arr[i]));
        }
        return JsonValue.fromArray(out);
      },
      (v: JsonValue, path: string): Array<T> => {
        const arr: Array<JsonValue> | undefined = v.asArray();
        if (arr === undefined) {
          throw new DecodeError(path, "type", "expected array");
        }
        const out: Array<T> = [];
        for (let i = 0; i < arr.length; i++) {
          out.push(elem.decode(arr[i], joinPath(path, i.toString())));
        }
        return out;
      },
    );
  }

  public static map<T>(elem: JsonCodec<T>): JsonCodec<Map<string, T>> {
    return new JsonCodec<Map<string, T>>(
      (m: Map<string, T>): JsonValue => {
        const out: JsonObject = new Map<string, JsonValue>();
        m.forEach((val: T, k: string) => {
          out.set(k, elem.encode(val));
        });
        return JsonValue.fromObject(out);
      },
      (v: JsonValue, path: string): Map<string, T> => {
        const obj: JsonObject = JsonCodecs.decodeObject(v, path);
        const out: Map<string, T> = new Map<string, T>();
        obj.forEach((val: JsonValue, k: string) => {
          out.set(k, elem.decode(val, joinPath(path, k)));
        });
        return out;
      },
    );
  }

  public static nullable<T>(inner: JsonCodec<T>): JsonCodec<T | null> {
    return new JsonCodec<T | null>(
      (v: T | null): JsonValue => (v === null ? JsonValue.nullValue() : inner.encode(v)),
      (v: JsonValue, path: string): T | null => (v.isNull ? null : inner.decode(v, path)),
    );
  }

  public static decodeObject(value: JsonValue, path: string): JsonObject {
    const obj: JsonObject | undefined = value.asObject();
    if (obj === undefined) {
      throw new DecodeError(path, "type", "expected object");
    }
    return obj;
  }

  public static decodeRequired<T>(
    obj: JsonObject,
    key: string,
    path: string,
    codec: JsonCodec<T>,
  ): T {
    const fieldPath: string = joinPath(path, key);
    const val: JsonValue | undefined = obj.get(key);
    if (val === undefined) {
      throw new DecodeError(fieldPath, "missing", "field required");
    }
    if (val.isNull) {
      throw new DecodeError(fieldPath, "missing", "expected non-null value");
    }
    return codec.decode(val, fieldPath);
  }

  public static decodeRequiredNull<T>(
    obj: JsonObject,
    key: string,
    path: string,
    codec: JsonCodec<T>,
  ): T | null {
    const fieldPath: string = joinPath(path, key);
    const val: JsonValue | undefined = obj.get(key);
    if (val === undefined) {
      throw new DecodeError(fieldPath, "missing", "field required");
    }
    if (val.isNull) {
      return null;
    }
    return codec.decode(val, fieldPath);
  }

  public static decodeOptional<T>(
    obj: JsonObject,
    key: string,
    path: string,
    codec: JsonCodec<T>,
  ): T | undefined {
    const val: JsonValue | undefined = obj.get(key);
    if (val === undefined || val.isNull) {
      return undefined;
    }
    return codec.decode(val, joinPath(path, key));
  }
}

export function decodeReceived<T>(value: JsonValue, codec: JsonCodec<T>, reason: string): T {
  try {
    return codec.decode(value, "");
  } catch (err) {
    if (err instanceof DecodeError) {
      throw err.toProtocolError(reason);
    }
    const msg: string = reason === "invalid_output_item" ? "Invalid output stream item" : "Invalid response";
    const proto: MeshCallError = MeshCallError.detailed(ErrorCodes.PROTOCOL_ERROR, msg, "client", reason, false);
    const v = new Violation("", "invalid", "invalid value");
    throw proto.withDetail("violations", JsonValue.fromArray([v.toJsonValue()]));
  }
}

/** Pure RFC 8259 JSON stringifier with zero reflection or `any`. */
export function stringifyJsonValue(value: JsonValue): string {
  const parts: Array<string> = [];
  writeJson(value, parts);
  return parts.join("");
}

function writeJson(value: JsonValue, out: Array<string>): void {
  if (value.kind === JsonKind.Null) {
    out.push("null");
    return;
  }
  if (value.kind === JsonKind.Bool) {
    out.push(value.asBool() === true ? "true" : "false");
    return;
  }
  if (value.kind === JsonKind.Number) {
    const n: number = value.asNumber() ?? 0;
    if (!Number.isFinite(n)) {
      out.push("null");
    } else {
      out.push(n.toString());
    }
    return;
  }
  if (value.kind === JsonKind.String) {
    out.push(quoteJsonString(value.asString() ?? ""));
    return;
  }
  if (value.kind === JsonKind.Array) {
    const arr: Array<JsonValue> = value.asArray() ?? [];
    out.push("[");
    for (let i = 0; i < arr.length; i++) {
      if (i > 0) {
        out.push(",");
      }
      writeJson(arr[i], out);
    }
    out.push("]");
    return;
  }
  const obj: JsonObject = value.asObject() ?? new Map<string, JsonValue>();
  out.push("{");
  let first: boolean = true;
  obj.forEach((v: JsonValue, k: string) => {
    if (!first) {
      out.push(",");
    }
    first = false;
    out.push(quoteJsonString(k));
    out.push(":");
    writeJson(v, out);
  });
  out.push("}");
}

function quoteJsonString(s: string): string {
  let out: string = "\"";
  for (let i = 0; i < s.length; i++) {
    const ch: number = s.charCodeAt(i);
    if (ch === 0x22) {
      out += "\\\"";
    } else if (ch === 0x5c) {
      out += "\\\\";
    } else if (ch === 0x08) {
      out += "\\b";
    } else if (ch === 0x0c) {
      out += "\\f";
    } else if (ch === 0x0a) {
      out += "\\n";
    } else if (ch === 0x0d) {
      out += "\\r";
    } else if (ch === 0x09) {
      out += "\\t";
    } else if (ch < 0x20) {
      const hex: string = ch.toString(16);
      out += "\\u" + "0".repeat(4 - hex.length) + hex;
    } else {
      out += s.charAt(i);
    }
  }
  out += "\"";
  return out;
}

/** Pure RFC 8259 recursive-descent JSON parser with zero `any`/`unknown`. */
class JsonParser {
  private readonly text: string;
  private readonly len: number;
  private pos: number = 0;

  public constructor(text: string) {
    this.text = text;
    this.len = text.length;
  }

  public isAtEnd(): boolean {
    return this.pos >= this.len;
  }

  public skipWhitespace(): void {
    while (this.pos < this.len) {
      const ch: number = this.text.charCodeAt(this.pos);
      if (ch === 0x20 || ch === 0x09 || ch === 0x0a || ch === 0x0d) {
        this.pos++;
      } else {
        break;
      }
    }
  }

  public parseValue(): JsonValue {
    this.skipWhitespace();
    if (this.pos >= this.len) {
      throw new JsonSyntaxError("Unexpected end of JSON input");
    }
    const ch: number = this.text.charCodeAt(this.pos);
    if (ch === 0x7b) {
      return this.parseObject();
    }
    if (ch === 0x5b) {
      return this.parseArray();
    }
    if (ch === 0x22) {
      return JsonValue.fromString(this.parseString());
    }
    if (ch === 0x74) {
      this.expectLiteral("true");
      return JsonValue.fromBool(true);
    }
    if (ch === 0x66) {
      this.expectLiteral("false");
      return JsonValue.fromBool(false);
    }
    if (ch === 0x6e) {
      this.expectLiteral("null");
      return JsonValue.nullValue();
    }
    if (ch === 0x2d || (ch >= 0x30 && ch <= 0x39)) {
      return JsonValue.fromNumber(this.parseNumber());
    }
    throw new JsonSyntaxError("Unexpected token in JSON at position " + this.pos.toString());
  }

  private expectLiteral(lit: string): void {
    if (this.text.slice(this.pos, this.pos + lit.length) !== lit) {
      throw new JsonSyntaxError("Expected " + lit + " at position " + this.pos.toString());
    }
    this.pos += lit.length;
  }

  private parseObject(): JsonValue {
    this.pos++; // '{'
    const obj: JsonObject = new Map<string, JsonValue>();
    this.skipWhitespace();
    if (this.pos < this.len && this.text.charCodeAt(this.pos) === 0x7d) {
      this.pos++;
      return JsonValue.fromObject(obj);
    }
    while (true) {
      this.skipWhitespace();
      if (this.pos >= this.len || this.text.charCodeAt(this.pos) !== 0x22) {
        throw new JsonSyntaxError("Expected string key in object at position " + this.pos.toString());
      }
      const key: string = this.parseString();
      this.skipWhitespace();
      if (this.pos >= this.len || this.text.charCodeAt(this.pos) !== 0x3a) {
        throw new JsonSyntaxError("Expected ':' after object key at position " + this.pos.toString());
      }
      this.pos++;
      const val: JsonValue = this.parseValue();
      obj.set(key, val);
      this.skipWhitespace();
      if (this.pos >= this.len) {
        throw new JsonSyntaxError("Unterminated object");
      }
      const next: number = this.text.charCodeAt(this.pos);
      if (next === 0x7d) {
        this.pos++;
        return JsonValue.fromObject(obj);
      }
      if (next !== 0x2c) {
        throw new JsonSyntaxError("Expected ',' or '}' in object at position " + this.pos.toString());
      }
      this.pos++;
    }
  }

  private parseArray(): JsonValue {
    this.pos++; // '['
    const arr: Array<JsonValue> = [];
    this.skipWhitespace();
    if (this.pos < this.len && this.text.charCodeAt(this.pos) === 0x5d) {
      this.pos++;
      return JsonValue.fromArray(arr);
    }
    while (true) {
      arr.push(this.parseValue());
      this.skipWhitespace();
      if (this.pos >= this.len) {
        throw new JsonSyntaxError("Unterminated array");
      }
      const next: number = this.text.charCodeAt(this.pos);
      if (next === 0x5d) {
        this.pos++;
        return JsonValue.fromArray(arr);
      }
      if (next !== 0x2c) {
        throw new JsonSyntaxError("Expected ',' or ']' in array at position " + this.pos.toString());
      }
      this.pos++;
    }
  }

  private parseString(): string {
    this.pos++; // '"'
    let out: string = "";
    let chunkStart: number = this.pos;
    while (this.pos < this.len) {
      const ch: number = this.text.charCodeAt(this.pos);
      if (ch === 0x22) {
        out += this.text.slice(chunkStart, this.pos);
        this.pos++;
        return out;
      }
      if (ch === 0x5c) {
        out += this.text.slice(chunkStart, this.pos);
        this.pos++;
        if (this.pos >= this.len) {
          throw new JsonSyntaxError("Unterminated escape sequence");
        }
        const esc: number = this.text.charCodeAt(this.pos);
        this.pos++;
        if (esc === 0x22) {
          out += "\"";
        } else if (esc === 0x5c) {
          out += "\\";
        } else if (esc === 0x2f) {
          out += "/";
        } else if (esc === 0x62) {
          out += "\b";
        } else if (esc === 0x66) {
          out += "\f";
        } else if (esc === 0x6e) {
          out += "\n";
        } else if (esc === 0x72) {
          out += "\r";
        } else if (esc === 0x74) {
          out += "\t";
        } else if (esc === 0x75) {
          if (this.pos + 4 > this.len) {
            throw new JsonSyntaxError("Invalid unicode escape");
          }
          const hexStr: string = this.text.slice(this.pos, this.pos + 4);
          const codeUnit: number = parseHex4(hexStr);
          if (codeUnit < 0) {
            throw new JsonSyntaxError("Invalid unicode escape");
          }
          this.pos += 4;
          out += String.fromCharCode(codeUnit);
        } else {
          throw new JsonSyntaxError("Invalid escape character");
        }
        chunkStart = this.pos;
      } else if (ch < 0x20) {
        throw new JsonSyntaxError("Unescaped control character in string");
      } else {
        this.pos++;
      }
    }
    throw new JsonSyntaxError("Unterminated string");
  }

  private parseNumber(): number {
    const start: number = this.pos;
    if (this.text.charCodeAt(this.pos) === 0x2d) {
      this.pos++;
    }
    if (this.pos >= this.len) {
      throw new JsonSyntaxError("Invalid number");
    }
    if (this.text.charCodeAt(this.pos) === 0x30) {
      this.pos++;
    } else if (this.text.charCodeAt(this.pos) >= 0x31 && this.text.charCodeAt(this.pos) <= 0x39) {
      this.pos++;
      while (this.pos < this.len && isDigit(this.text.charCodeAt(this.pos))) {
        this.pos++;
      }
    } else {
      throw new JsonSyntaxError("Invalid number");
    }
    if (this.pos < this.len && this.text.charCodeAt(this.pos) === 0x2e) {
      this.pos++;
      if (this.pos >= this.len || !isDigit(this.text.charCodeAt(this.pos))) {
        throw new JsonSyntaxError("Invalid fractional number");
      }
      while (this.pos < this.len && isDigit(this.text.charCodeAt(this.pos))) {
        this.pos++;
      }
    }
    if (this.pos < this.len) {
      const e: number = this.text.charCodeAt(this.pos);
      if (e === 0x65 || e === 0x45) {
        this.pos++;
        if (this.pos < this.len) {
          const sign: number = this.text.charCodeAt(this.pos);
          if (sign === 0x2b || sign === 0x2d) {
            this.pos++;
          }
        }
        if (this.pos >= this.len || !isDigit(this.text.charCodeAt(this.pos))) {
          throw new JsonSyntaxError("Invalid exponent in number");
        }
        while (this.pos < this.len && isDigit(this.text.charCodeAt(this.pos))) {
          this.pos++;
        }
      }
    }
    const raw: string = this.text.slice(start, this.pos);
    const num: number = Number(raw);
    if (!Number.isFinite(num)) {
      throw new JsonSyntaxError("Number out of range");
    }
    return num;
  }
}

function isDigit(ch: number): boolean {
  return ch >= 0x30 && ch <= 0x39;
}

function parseHex4(s: string): number {
  let out: number = 0;
  for (let i = 0; i < 4; i++) {
    const ch: number = s.charCodeAt(i);
    let digit: number = -1;
    if (ch >= 0x30 && ch <= 0x39) {
      digit = ch - 0x30;
    } else if (ch >= 0x61 && ch <= 0x66) {
      digit = ch - 0x61 + 10;
    } else if (ch >= 0x41 && ch <= 0x46) {
      digit = ch - 0x41 + 10;
    } else {
      return -1;
    }
    out = (out << 4) | digit;
  }
  return out;
}
