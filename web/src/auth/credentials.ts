// SPDX-License-Identifier: AGPL-3.0-only

// The browser side of the two device credentials of passkeys (WebAuthn) and the phone key of the
// sign-in approval (WebCrypto ECDSA P-256 kept in IndexedDB,). Binary members travel as base64url.
import { ApiError, write, type ApprovalDevice } from "@/api/client";
import type { paths } from "@/api/schema";

type Json<P extends keyof paths, M extends "post"> = paths[P][M] extends { responses: { 200: { content: { "application/json": infer T } } } } ? T : never;
export type CreateOptions = Json<"/me/passkeys/options", "post">;
export type GetOptions = Json<"/auth/passkey/options", "post">;

export function b64u(data: ArrayBuffer | Uint8Array): string {
  const bytes = data instanceof Uint8Array ? data : new Uint8Array(data);
  let s = "";
  for (const b of bytes) s += String.fromCharCode(b);
  return btoa(s).replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/, "");
}

export function unb64u(s: string): Uint8Array<ArrayBuffer> {
  const plain = s.replace(/-/g, "+").replace(/_/g, "/");
  return Uint8Array.from(atob(plain.padEnd(Math.ceil(plain.length / 4) * 4, "=")), (c) => c.charCodeAt(0));
}

/** The browser refused or the user cancelled: a DOMException becomes an error the interface can translate. */
function ceremonyError(e: unknown): never {
  if (e instanceof DOMException) throw new ApiError(0, e.name === "InvalidStateError" ? "passkey_exists" : "passkey_cancelled");
  throw e;
}

export const passkeysSupported = () => typeof window.PublicKeyCredential === "function";

/** A passkey answers only for the interface name it was made for: the browser must be on that name. */
export const onInterfaceName = (rpId: string) => rpId !== "" && rpId === location.hostname;

/** navigator.credentials.create with the options of POST /me/passkeys/options; the body of POST /me/passkeys. */
export async function createPasskey(o: CreateOptions, name: string) {
  const cred = (await navigator.credentials
    .create({
      publicKey: {
        challenge: unb64u(o.challenge),
        rp: o.rp,
        user: { id: unb64u(o.user.id), name: o.user.name, displayName: o.user.display_name },
        pubKeyCredParams: o.algorithms.map((alg) => ({ type: "public-key" as const, alg })),
        excludeCredentials: o.exclude.map((id) => ({ type: "public-key" as const, id: unb64u(id) })),
        authenticatorSelection: { residentKey: "required", requireResidentKey: true, userVerification: "required" },
        attestation: "none",
        timeout: o.timeout_ms,
      },
    })
    .catch(ceremonyError)) as PublicKeyCredential | null;
  if (!cred) throw new ApiError(0, "passkey_cancelled");
  const r = cred.response as AuthenticatorAttestationResponse;
  return { name, client_data_json: b64u(r.clientDataJSON), attestation_object: b64u(r.attestationObject) };
}

/** navigator.credentials.get for a discoverable passkey (no user name asked); the body of POST /auth/passkey/login. */
export async function getPasskey(o: GetOptions) {
  const cred = (await navigator.credentials
    .get({ publicKey: { challenge: unb64u(o.challenge), rpId: o.rp_id, userVerification: o.user_verification, allowCredentials: [], timeout: o.timeout_ms } })
    .catch(ceremonyError)) as PublicKeyCredential | null;
  if (!cred) throw new ApiError(0, "passkey_cancelled");
  const r = cred.response as AuthenticatorAssertionResponse;
  return {
    credential_id: b64u(cred.rawId),
    client_data_json: b64u(r.clientDataJSON),
    authenticator_data: b64u(r.authenticatorData),
    signature: b64u(r.signature),
    ...(r.userHandle ? { user_handle: b64u(r.userHandle) } : {}),
  };
}

// ---- The phone key of the sign-in approval ----

/** A phone enrolled from this browser: the private key never leaves it (not extractable). */
export interface LocalDevice {
  id: number;
  name: string;
  username: string;
  key: CryptoKey;
}

function store<T>(mode: IDBTransactionMode, op: (s: IDBObjectStore) => IDBRequest<T>): Promise<T> {
  return new Promise((resolve, reject) => {
    const open = indexedDB.open("ananas", 1);
    open.onupgradeneeded = () => open.result.createObjectStore("devices", { keyPath: "id" });
    open.onerror = () => reject(open.error);
    open.onsuccess = () => {
      const req = op(open.result.transaction("devices", mode).objectStore("devices"));
      req.onsuccess = () => resolve(req.result);
      req.onerror = () => reject(req.error);
    };
  });
}

export const localDevices = () => store<LocalDevice[]>("readonly", (s) => s.getAll()).catch(() => [] as LocalDevice[]);
export const forgetDevice = (id: number) => store("readwrite", (s) => s.delete(id));

/** Makes the key here, enrols its public half with a current TOTP code, then keeps the pair for this origin. */
export async function enrolDevice(name: string, code: string, username: string): Promise<ApprovalDevice> {
  const pair = await crypto.subtle.generateKey({ name: "ECDSA", namedCurve: "P-256" }, false, ["sign"]);
  const spki = await crypto.subtle.exportKey("spki", pair.publicKey);
  const device = await write<ApprovalDevice>("/me/devices", { body: { name, public_key: b64u(spki), code } }, ["devices"]);
  await store("readwrite", (s) => s.put({ id: device.id, name: device.name, username, key: pair.privateKey } satisfies LocalDevice));
  return device;
}

/** The phone's answer to an approval: its signature of `ananas-approval:<id>:approve|deny` (raw r||s). */
export async function signApproval(device: LocalDevice, id: string, approve: boolean) {
  const text = new TextEncoder().encode(`ananas-approval:${id}:${approve ? "approve" : "deny"}`);
  const sig = await crypto.subtle.sign({ name: "ECDSA", hash: "SHA-256" }, device.key, text);
  return { device_id: device.id, approve, signature: b64u(sig) };
}
