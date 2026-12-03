// Web Push: notifications to the human's browsers and phones. The hub sends
// each device's push service (Apple's, Google's, Mozilla's) a message
// encrypted for that device (RFC 8291), signed with the hub's VAPID key
// (RFC 8292). Only Web Crypto is needed.

export interface Vapid {
  publicKey: string; // base64url: the uncompressed P-256 point, 65 bytes
  privateKey: string; // base64url: the private scalar, 32 bytes
  subject: string; // a contact for the push services: an https: or mailto: URL
}

export interface Subscription {
  endpoint: string;
  p256dh: string; // base64url: the device's public key
  auth: string; // base64url: the device's authentication secret
}

export interface PushOptions {
  ttl?: number; // seconds the push service keeps it for a device that's away
  urgency?: "very-low" | "low" | "normal" | "high";
}

const enc = new TextEncoder();

export function b64urlEncode(bytes: Uint8Array): string {
  let s = "";
  for (const b of bytes) s += String.fromCharCode(b);
  return btoa(s).replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/, "");
}

export function b64urlDecode(s: string): Uint8Array {
  const b = atob(s.replace(/-/g, "+").replace(/_/g, "/").replace(/\s/g, "") + "===".slice((s.length + 3) % 4));
  return Uint8Array.from(b, (c) => c.charCodeAt(0));
}

function concat(...parts: Uint8Array[]): Uint8Array {
  const out = new Uint8Array(parts.reduce((n, p) => n + p.length, 0));
  let i = 0;
  for (const p of parts) {
    out.set(p, i);
    i += p.length;
  }
  return out;
}

async function hkdf(salt: Uint8Array, ikm: Uint8Array, info: Uint8Array, bytes: number): Promise<Uint8Array> {
  const key = await crypto.subtle.importKey("raw", ikm, "HKDF", false, ["deriveBits"]);
  return new Uint8Array(await crypto.subtle.deriveBits({ name: "HKDF", hash: "SHA-256", salt, info }, key, bytes * 8));
}

// The application server's key pair for one message, given for tests.
export interface Ephemeral {
  salt: Uint8Array;
  publicKey: Uint8Array;
  privateKey: CryptoKey;
}

// encrypt encrypts a message for a device: aes128gcm (RFC 8188) with a key
// agreed between a fresh key pair and the device's key, and the device's
// authentication secret (RFC 8291), as one record.
export async function encrypt(plaintext: Uint8Array, sub: Subscription, eph?: Ephemeral): Promise<Uint8Array> {
  const uaPublic = b64urlDecode(sub.p256dh);
  const authSecret = b64urlDecode(sub.auth);
  if (!eph) {
    const pair = (await crypto.subtle.generateKey({ name: "ECDH", namedCurve: "P-256" }, true, ["deriveBits"])) as CryptoKeyPair;
    eph = {
      salt: crypto.getRandomValues(new Uint8Array(16)),
      publicKey: new Uint8Array((await crypto.subtle.exportKey("raw", pair.publicKey)) as ArrayBuffer),
      privateKey: pair.privateKey,
    };
  }
  const uaKey = await crypto.subtle.importKey("raw", uaPublic, { name: "ECDH", namedCurve: "P-256" }, false, []);
  // Workers' types call the standard "public" field "$public"; the runtime
  // takes "public", as browsers and Node do.
  const ecdh = { name: "ECDH", public: uaKey } as unknown as SubtleCryptoDeriveKeyAlgorithm;
  const ecdhSecret = new Uint8Array(await crypto.subtle.deriveBits(ecdh, eph.privateKey, 256));
  const keyInfo = concat(enc.encode("WebPush: info\0"), uaPublic, eph.publicKey);
  const ikm = await hkdf(authSecret, ecdhSecret, keyInfo, 32);
  const cek = await hkdf(eph.salt, ikm, enc.encode("Content-Encoding: aes128gcm\0"), 16);
  const nonce = await hkdf(eph.salt, ikm, enc.encode("Content-Encoding: nonce\0"), 12);
  const key = await crypto.subtle.importKey("raw", cek, "AES-GCM", false, ["encrypt"]);
  // One record: the message, then the last-record delimiter, no padding.
  const sealed = new Uint8Array(await crypto.subtle.encrypt({ name: "AES-GCM", iv: nonce }, key, concat(plaintext, new Uint8Array([2]))));
  const rs = new Uint8Array([0, 0, 0x10, 0]); // record size 4096
  return concat(eph.salt, rs, new Uint8Array([eph.publicKey.length]), eph.publicKey, sealed);
}

// vapidHeader is the Authorization header that identifies the hub to a push
// service: a JWT for the endpoint's origin, signed with the VAPID key.
export async function vapidHeader(endpoint: string, vapid: Vapid, now = Date.now()): Promise<string> {
  const pub = b64urlDecode(vapid.publicKey);
  const key = await crypto.subtle.importKey(
    "jwk",
    { kty: "EC", crv: "P-256", x: b64urlEncode(pub.slice(1, 33)), y: b64urlEncode(pub.slice(33, 65)), d: vapid.privateKey, ext: true },
    { name: "ECDSA", namedCurve: "P-256" },
    false,
    ["sign"],
  );
  const part = (o: unknown) => b64urlEncode(enc.encode(JSON.stringify(o)));
  const unsigned = `${part({ typ: "JWT", alg: "ES256" })}.${part({
    aud: new URL(endpoint).origin,
    exp: Math.floor(now / 1000) + 12 * 3600,
    sub: vapid.subject,
  })}`;
  // Web Crypto's ECDSA signature is r and s side by side, as JWS wants.
  const sig = new Uint8Array(await crypto.subtle.sign({ name: "ECDSA", hash: "SHA-256" }, key, enc.encode(unsigned)));
  return `vapid t=${unsigned}.${b64urlEncode(sig)}, k=${vapid.publicKey}`;
}

// sendPush sends one device a message. The push service answers 201 when it
// has it; 404 or 410 when the subscription is gone.
export async function sendPush(sub: Subscription, message: unknown, vapid: Vapid, opts: PushOptions = {}): Promise<Response> {
  const body = await encrypt(enc.encode(JSON.stringify(message)), sub);
  return fetch(sub.endpoint, {
    method: "POST",
    headers: {
      Authorization: await vapidHeader(sub.endpoint, vapid),
      "Content-Encoding": "aes128gcm",
      "Content-Type": "application/octet-stream",
      TTL: String(opts.ttl ?? 24 * 3600),
      Urgency: opts.urgency ?? "normal",
    },
    body,
  });
}
