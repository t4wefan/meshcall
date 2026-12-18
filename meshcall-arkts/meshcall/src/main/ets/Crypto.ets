/** Raw 32-byte X25519 key pair. */
export class RawKeyPair {
  public readonly privateKey: Uint8Array;
  public readonly publicKey: Uint8Array;

  public constructor(privateKey: Uint8Array, publicKey: Uint8Array) {
    this.privateKey = privateKey;
    this.publicKey = publicKey;
  }
}

/**
 * Platform cryptographic primitives required by MeshCall's Noise_IK/NK/IKpsk2
 * E2E tunnels (X25519 + AES-256-GCM + SHA-256 + HMAC-SHA256).
 *
 * HarmonyOS apps use HarmonyCrypto (backed by @kit.CryptoArchitectureKit,
 * natively supported from API 11/12+); unit/conformance suites may inject a
 * Node.js implementation.
 */
export interface MeshCallCrypto {
  randomBytes(length: number): Uint8Array;
  sha256(data: Uint8Array): Promise<Uint8Array>;
  hmacSha256(key: Uint8Array, data: Uint8Array): Promise<Uint8Array>;
  x25519GenerateKeyPair(): Promise<RawKeyPair>;
  x25519PublicKeyFromPrivate(privateKey: Uint8Array): Promise<Uint8Array>;
  x25519SharedSecret(privateKey: Uint8Array, publicKey: Uint8Array): Promise<Uint8Array>;
  /** Encrypts plaintext with 32-byte key and 12-byte nonce; returns ciphertext || 16-byte tag. */
  aes256GcmSeal(key: Uint8Array, nonce: Uint8Array, plaintext: Uint8Array, aad: Uint8Array): Promise<Uint8Array>;
  /** Decrypts ciphertext || 16-byte tag with 32-byte key and 12-byte nonce; throws on auth failure. */
  aes256GcmOpen(key: Uint8Array, nonce: Uint8Array, ciphertextWithTag: Uint8Array, aad: Uint8Array): Promise<Uint8Array>;
}

/** DER prefix for X25519 SubjectPublicKeyInfo (RFC 8410, 12 bytes + 32-byte raw pubkey). */
export const X25519_SPKI_PREFIX: Uint8Array = new Uint8Array([
  0x30, 0x2a, 0x30, 0x05, 0x06, 0x03, 0x2b, 0x65, 0x6e, 0x03, 0x21, 0x00,
]);

/** DER prefix for X25519 PKCS#8 PrivateKeyInfo (RFC 8410, 16 bytes + 32-byte raw privkey). */
export const X25519_PKCS8_PREFIX: Uint8Array = new Uint8Array([
  0x30, 0x2e, 0x02, 0x01, 0x00, 0x30, 0x05, 0x06, 0x03, 0x2b, 0x65, 0x6e, 0x04, 0x22, 0x04, 0x20,
]);

export function wrapX25519Spki(rawPublicKey: Uint8Array): Uint8Array {
  return concatBytes(X25519_SPKI_PREFIX, rawPublicKey);
}

export function wrapX25519Pkcs8(rawPrivateKey: Uint8Array): Uint8Array {
  return concatBytes(X25519_PKCS8_PREFIX, rawPrivateKey);
}

export function unwrapX25519Spki(der: Uint8Array): Uint8Array {
  if (der.length === 32) {
    return der;
  }
  if (der.length === 44) {
    return der.slice(12, 44);
  }
  throw new Error("Unexpected X25519 SPKI DER length: " + der.length.toString());
}

export function unwrapX25519Pkcs8(der: Uint8Array): Uint8Array {
  if (der.length === 32) {
    return der;
  }
  if (der.length === 48) {
    return der.slice(16, 48);
  }
  throw new Error("Unexpected X25519 PKCS#8 DER length: " + der.length.toString());
}

export function concatBytes(a: Uint8Array, b: Uint8Array): Uint8Array {
  const out = new Uint8Array(a.length + b.length);
  out.set(a, 0);
  out.set(b, a.length);
  return out;
}

export function utf8Encode(text: string): Uint8Array {
  const bytes: Array<number> = [];
  for (let i = 0; i < text.length; i++) {
    let code: number = text.charCodeAt(i);
    if (code < 0x80) {
      bytes.push(code);
    } else if (code < 0x800) {
      bytes.push(0xc0 | (code >> 6), 0x80 | (code & 0x3f));
    } else if (code >= 0xd800 && code <= 0xdbff && i + 1 < text.length) {
      const next: number = text.charCodeAt(i + 1);
      if (next >= 0xdc00 && next <= 0xdfff) {
        i++;
        code = ((code - 0xd800) << 10) + (next - 0xdc00) + 0x10000;
        bytes.push(
          0xf0 | (code >> 18),
          0x80 | ((code >> 12) & 0x3f),
          0x80 | ((code >> 6) & 0x3f),
          0x80 | (code & 0x3f),
        );
      } else {
        bytes.push(0xef, 0xbf, 0xbd);
      }
    } else {
      bytes.push(0xe0 | (code >> 12), 0x80 | ((code >> 6) & 0x3f), 0x80 | (code & 0x3f));
    }
  }
  return new Uint8Array(bytes);
}

export function utf8ByteLength(text: string): number {
  let len: number = 0;
  for (let i = 0; i < text.length; i++) {
    const code: number = text.charCodeAt(i);
    if (code < 0x80) {
      len += 1;
    } else if (code < 0x800) {
      len += 2;
    } else if (code >= 0xd800 && code <= 0xdbff && i + 1 < text.length) {
      const next: number = text.charCodeAt(i + 1);
      if (next >= 0xdc00 && next <= 0xdfff) {
        i++;
        len += 4;
      } else {
        len += 3;
      }
    } else {
      len += 3;
    }
  }
  return len;
}

export function utf8Decode(bytes: Uint8Array): string {
  let out: string = "";
  let i: number = 0;
  while (i < bytes.length) {
    const b0: number = bytes[i++];
    if (b0 < 0x80) {
      out += String.fromCharCode(b0);
    } else if ((b0 & 0xe0) === 0xc0 && i < bytes.length) {
      const b1: number = bytes[i++];
      out += String.fromCharCode(((b0 & 0x1f) << 6) | (b1 & 0x3f));
    } else if ((b0 & 0xf0) === 0xe0 && i + 1 < bytes.length) {
      const b1: number = bytes[i++];
      const b2: number = bytes[i++];
      out += String.fromCharCode(((b0 & 0x0f) << 12) | ((b1 & 0x3f) << 6) | (b2 & 0x3f));
    } else if ((b0 & 0xf8) === 0xf0 && i + 2 < bytes.length) {
      const b1: number = bytes[i++];
      const b2: number = bytes[i++];
      const b3: number = bytes[i++];
      let cp: number = ((b0 & 0x07) << 18) | ((b1 & 0x3f) << 12) | ((b2 & 0x3f) << 6) | (b3 & 0x3f);
      cp -= 0x10000;
      out += String.fromCharCode(0xd800 + (cp >> 10), 0xdc00 + (cp & 0x3ff));
    } else {
      out += "\ufffd";
    }
  }
  return out;
}

const HEX_CHARS: string = "0123456789abcdef";

export function hexEncode(bytes: Uint8Array): string {
  let out: string = "";
  for (let i = 0; i < bytes.length; i++) {
    const b: number = bytes[i];
    out += HEX_CHARS.charAt(b >> 4) + HEX_CHARS.charAt(b & 0x0f);
  }
  return out;
}

const B64_STD: string = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/";
const B64_URL: string = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_";

export function base64Encode(bytes: Uint8Array): string {
  return encodeBase64Alphabet(bytes, B64_STD, true);
}

export function base64UrlEncode(bytes: Uint8Array): string {
  return encodeBase64Alphabet(bytes, B64_URL, false);
}

function encodeBase64Alphabet(bytes: Uint8Array, alphabet: string, pad: boolean): string {
  let out: string = "";
  const len: number = bytes.length;
  let i: number = 0;
  while (i < len) {
    const b0: number = bytes[i++];
    const has1: boolean = i < len;
    const b1: number = has1 ? bytes[i++] : 0;
    const has2: boolean = i < len;
    const b2: number = has2 ? bytes[i++] : 0;

    out += alphabet.charAt(b0 >> 2);
    out += alphabet.charAt(((b0 & 0x03) << 4) | (b1 >> 4));
    if (has1) {
      out += alphabet.charAt(((b1 & 0x0f) << 2) | (b2 >> 6));
    } else if (pad) {
      out += "=";
    }
    if (has2) {
      out += alphabet.charAt(b2 & 0x3f);
    } else if (pad) {
      out += "=";
    }
  }
  return out;
}

export function base64UrlDecode(value: string): Uint8Array | null {
  if (value.length % 4 === 1) {
    return null;
  }
  const out: Array<number> = [];
  let buf: number = 0;
  let bits: number = 0;
  for (let i = 0; i < value.length; i++) {
    const ch: number = value.charCodeAt(i);
    let val: number = -1;
    if (ch >= 0x41 && ch <= 0x5a) {
      val = ch - 0x41;
    } else if (ch >= 0x61 && ch <= 0x7a) {
      val = ch - 0x61 + 26;
    } else if (ch >= 0x30 && ch <= 0x39) {
      val = ch - 0x30 + 52;
    } else if (ch === 0x2d) {
      val = 62;
    } else if (ch === 0x5f) {
      val = 63;
    } else {
      return null;
    }
    buf = (buf << 6) | val;
    bits += 6;
    if (bits >= 8) {
      bits -= 8;
      out.push((buf >> bits) & 0xff);
    }
  }
  return new Uint8Array(out);
}

export function newRandomHexId(crypto: MeshCallCrypto): string {
  return hexEncode(crypto.randomBytes(16));
}

let fallbackCounter: number = 0;

/** Generates a 32-char hex ID using crypto when available, or a deterministic-free fallback. */
export function newPeerId(crypto?: MeshCallCrypto): string {
  if (crypto !== undefined) {
    return newRandomHexId(crypto);
  }
  fallbackCounter++;
  const bytes = new Uint8Array(16);
  const now: number = Date.now();
  for (let i = 0; i < 6; i++) {
    bytes[i] = Math.floor(now / Math.pow(256, 5 - i)) & 0xff;
  }
  bytes[6] = (fallbackCounter >> 8) & 0xff;
  bytes[7] = fallbackCounter & 0xff;
  for (let i = 8; i < 16; i++) {
    bytes[i] = Math.floor(Math.random() * 256) & 0xff;
  }
  return hexEncode(bytes);
}
