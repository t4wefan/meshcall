import { cryptoFramework } from "@kit.CryptoArchitectureKit";
import {
  concatBytes,
  MeshCallCrypto,
  RawKeyPair,
  unwrapX25519Pkcs8,
  unwrapX25519Spki,
  wrapX25519Pkcs8,
  wrapX25519Spki,
} from "../Crypto";

/** RFC 7748 X25519 basepoint u = 9 (32 bytes little-endian). */
const X25519_BASEPOINT: Uint8Array = new Uint8Array([
  9, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0,
  0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0,
]);

/**
 * Native HarmonyOS cryptographic provider backed by @kit.CryptoArchitectureKit.
 * Every primitive used by MeshCall Noise_IK/NK/IKpsk2 (X25519, AES-256-GCM,
 * SHA-256, HMAC-SHA256) is natively supported since HarmonyOS API 11/12.
 */
export class HarmonyCrypto implements MeshCallCrypto {
  public static readonly INSTANCE: HarmonyCrypto = new HarmonyCrypto();

  public randomBytes(length: number): Uint8Array {
    const rand: cryptoFramework.Random = cryptoFramework.createRandom();
    const blob: cryptoFramework.DataBlob = rand.generateRandomSync(length);
    return blob.data;
  }

  public async sha256(data: Uint8Array): Promise<Uint8Array> {
    const md: cryptoFramework.Md = cryptoFramework.createMd("SHA256");
    if (data.length > 0) {
      await md.update({ data: data });
    }
    const digest: cryptoFramework.DataBlob = await md.digest();
    return digest.data;
  }

  public async hmacSha256(key: Uint8Array, data: Uint8Array): Promise<Uint8Array> {
    const mac: cryptoFramework.Mac = cryptoFramework.createMac("SHA256");
    const symKeyGen: cryptoFramework.SymKeyGenerator = cryptoFramework.createSymKeyGenerator("HMAC");
    const symKey: cryptoFramework.SymKey = await symKeyGen.convertKey({ data: key });
    await mac.init(symKey);
    if (data.length > 0) {
      await mac.update({ data: data });
    }
    const result: cryptoFramework.DataBlob = await mac.doFinal();
    return result.data;
  }

  public async x25519GenerateKeyPair(): Promise<RawKeyPair> {
    const gen: cryptoFramework.AsyKeyGenerator = cryptoFramework.createAsyKeyGenerator("X25519");
    const pair: cryptoFramework.KeyPair = await gen.generateKeyPair();
    const privDer: Uint8Array = pair.priKey.getEncoded().data;
    const pubDer: Uint8Array = pair.pubKey.getEncoded().data;
    return new RawKeyPair(unwrapX25519Pkcs8(privDer), unwrapX25519Spki(pubDer));
  }

  public async x25519PublicKeyFromPrivate(privateKey: Uint8Array): Promise<Uint8Array> {
    // Computing X25519(priv, basepoint=9) is portable across every HarmonyOS
    // API version without relying on convertKey(null, pri) populating pubKey.
    return this.x25519SharedSecret(privateKey, X25519_BASEPOINT);
  }

  public async x25519SharedSecret(privateKey: Uint8Array, publicKey: Uint8Array): Promise<Uint8Array> {
    const gen: cryptoFramework.AsyKeyGenerator = cryptoFramework.createAsyKeyGenerator("X25519");
    const pubPair: cryptoFramework.KeyPair = await gen.convertKey({ data: wrapX25519Spki(publicKey) }, null);
    const priPair: cryptoFramework.KeyPair = await gen.convertKey(null, { data: wrapX25519Pkcs8(privateKey) });
    const agreement: cryptoFramework.KeyAgreement = cryptoFramework.createKeyAgreement("X25519");
    const secret: cryptoFramework.DataBlob = await agreement.generateSecret(priPair.priKey, pubPair.pubKey);
    return secret.data;
  }

  public async aes256GcmSeal(
    key: Uint8Array,
    nonce: Uint8Array,
    plaintext: Uint8Array,
    aad: Uint8Array,
  ): Promise<Uint8Array> {
    if (plaintext.length === 0 && aad.length > 0 && nonce.length === 12) {
      return this.aes256GcmTagEmptyPlaintext(key, nonce, aad);
    }
    const symKeyGen: cryptoFramework.SymKeyGenerator = cryptoFramework.createSymKeyGenerator("AES256");
    const symKey: cryptoFramework.SymKey = await symKeyGen.convertKey({ data: key });
    const cipher: cryptoFramework.Cipher = cryptoFramework.createCipher("AES256|GCM|NoPadding");
    const gcmSpec: cryptoFramework.GcmParamsSpec = {
      algName: "GcmParamsSpec",
      iv: { data: nonce },
      aad: { data: aad },
      authTag: { data: new Uint8Array(16) },
    };
    await cipher.init(cryptoFramework.CryptoMode.ENCRYPT_MODE, symKey, gcmSpec);
    let ct: Uint8Array = new Uint8Array(0);
    if (plaintext.length > 0) {
      const updated: cryptoFramework.DataBlob | null = await cipher.update({ data: plaintext });
      if (updated !== null && updated.data.length > 0) {
        ct = updated.data;
      }
    }
    const tagBlob: cryptoFramework.DataBlob = await cipher.doFinal(null);
    return concatBytes(ct, tagBlob.data);
  }

  public async aes256GcmOpen(
    key: Uint8Array,
    nonce: Uint8Array,
    ciphertextWithTag: Uint8Array,
    aad: Uint8Array,
  ): Promise<Uint8Array> {
    if (ciphertextWithTag.length < 16) {
      throw new Error("AES-GCM ciphertext too short");
    }
    const ct: Uint8Array = ciphertextWithTag.slice(0, ciphertextWithTag.length - 16);
    const tag: Uint8Array = ciphertextWithTag.slice(ciphertextWithTag.length - 16);
    if (ct.length === 0 && aad.length > 0 && nonce.length === 12) {
      const expected: Uint8Array = await this.aes256GcmTagEmptyPlaintext(key, nonce, aad);
      if (!constantTimeEqual(expected, tag)) {
        throw new Error("AES-GCM authentication failed");
      }
      return new Uint8Array(0);
    }
    const symKeyGen: cryptoFramework.SymKeyGenerator = cryptoFramework.createSymKeyGenerator("AES256");
    const symKey: cryptoFramework.SymKey = await symKeyGen.convertKey({ data: key });
    const cipher: cryptoFramework.Cipher = cryptoFramework.createCipher("AES256|GCM|NoPadding");
    const gcmSpec: cryptoFramework.GcmParamsSpec = {
      algName: "GcmParamsSpec",
      iv: { data: nonce },
      aad: { data: aad },
      authTag: { data: tag },
    };
    await cipher.init(cryptoFramework.CryptoMode.DECRYPT_MODE, symKey, gcmSpec);
    let plain: Uint8Array = new Uint8Array(0);
    if (ct.length > 0) {
      const updated: cryptoFramework.DataBlob | null = await cipher.update({ data: ct });
      if (updated !== null && updated.data.length > 0) {
        plain = updated.data;
      }
    }
    const tail: cryptoFramework.DataBlob | null = await cipher.doFinal(null);
    if (tail !== null && tail.data.length > 0) {
      plain = concatBytes(plain, tail.data);
    }
    return plain;
  }

  /**
   * Computes the NIST SP 800-38D AES-256-GCM tag for empty plaintext with
   * non-empty AAD. HarmonyOS @kit.CryptoArchitectureKit's GCM cipher silently
   * omits GcmParamsSpec.aad when no plaintext bytes are passed to update(),
   * which breaks Noise handshake messages with empty payloads. Using native
   * AES256|ECB|NoPadding to derive H = E_K(0^128) and E_K(J_0) keeps AES
   * hardware-backed while computing GHASH_H(AAD) ^ E_K(J_0) identically to
   * OpenSSL / BoringSSL / CryptoKit across all HarmonyOS API levels.
   */
  private async aes256GcmTagEmptyPlaintext(
    key: Uint8Array,
    nonce: Uint8Array,
    aad: Uint8Array,
  ): Promise<Uint8Array> {
    const symKeyGen: cryptoFramework.SymKeyGenerator = cryptoFramework.createSymKeyGenerator("AES256");
    const symKey: cryptoFramework.SymKey = await symKeyGen.convertKey({ data: key });
    const ecb: cryptoFramework.Cipher = cryptoFramework.createCipher("AES256|ECB|NoPadding");
    await ecb.init(cryptoFramework.CryptoMode.ENCRYPT_MODE, symKey, null);
    const blocks: Uint8Array = new Uint8Array(32);
    // Block 0: 0^128 -> H = E_K(0^128)
    // Block 1: J_0 = nonce(12B) || 0x00000001 -> E_K(J_0)
    for (let i = 0; i < 12; i++) {
      blocks[16 + i] = nonce[i];
    }
    blocks[31] = 1;
    const enc: cryptoFramework.DataBlob = await ecb.doFinal({ data: blocks });
    const h: Uint8Array = enc.data.slice(0, 16);
    const ekJ0: Uint8Array = enc.data.slice(16, 32);
    const s: Uint8Array = ghashAadOnly(h, aad);
    const tag: Uint8Array = new Uint8Array(16);
    for (let i = 0; i < 16; i++) {
      tag[i] = s[i] ^ ekJ0[i];
    }
    return tag;
  }
}

function gf128Mul(x: Uint8Array, y: Uint8Array): Uint8Array {
  const z: Uint8Array = new Uint8Array(16);
  const v: Uint8Array = new Uint8Array(16);
  for (let i = 0; i < 16; i++) {
    v[i] = y[i];
  }
  for (let i = 0; i < 128; i++) {
    const bit: number = (x[i >>> 3] >>> (7 - (i & 7))) & 1;
    const mask: number = -bit & 0xff;
    for (let j = 0; j < 16; j++) {
      z[j] ^= v[j] & mask;
    }
    const lsb: number = v[15] & 1;
    for (let j = 15; j > 0; j--) {
      v[j] = ((v[j] >>> 1) | ((v[j - 1] & 1) << 7)) & 0xff;
    }
    v[0] = ((v[0] >>> 1) ^ (-lsb & 0xe1)) & 0xff;
  }
  return z;
}

function ghashAadOnly(h: Uint8Array, aad: Uint8Array): Uint8Array {
  let y: Uint8Array = new Uint8Array(16);
  for (let offset = 0; offset < aad.length; offset += 16) {
    const end: number = Math.min(offset + 16, aad.length);
    for (let i = 0; i < end - offset; i++) {
      y[i] ^= aad[offset + i];
    }
    y = gf128Mul(y, h);
  }
  const aadBits: bigint = BigInt(aad.length) * 8n;
  for (let i = 0; i < 8; i++) {
    y[7 - i] ^= Number((aadBits >> BigInt(i * 8)) & 0xffn);
  }
  return gf128Mul(y, h);
}

function constantTimeEqual(a: Uint8Array, b: Uint8Array): boolean {
  if (a.length !== b.length) {
    return false;
  }
  let diff: number = 0;
  for (let i = 0; i < a.length; i++) {
    diff |= a[i] ^ b[i];
  }
  return diff === 0;
}
