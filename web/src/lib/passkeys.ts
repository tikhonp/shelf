import { accountCall, useAuth, type AuthStatus } from '../stores/auth'

const decode = (v: string) => Uint8Array.from(atob(v.replace(/-/g, '+').replace(/_/g, '/')), (c) => c.charCodeAt(0)).buffer
const encode = (v: ArrayBuffer | null) => v ? btoa(String.fromCharCode(...new Uint8Array(v))).replace(/\+/g, '-').replace(/\//g, '_').replace(/=+$/, '') : null
function serialize(c: PublicKeyCredential) {
  const r = c.response, common = { id: c.id, rawId: encode(c.rawId), type: c.type, authenticatorAttachment: c.authenticatorAttachment, clientExtensionResults: c.getClientExtensionResults() }
  if (r instanceof AuthenticatorAttestationResponse) return { ...common, response: { clientDataJSON: encode(r.clientDataJSON), attestationObject: encode(r.attestationObject), transports: r.getTransports() } }
  const a = r as AuthenticatorAssertionResponse
  return { ...common, response: { clientDataJSON: encode(r.clientDataJSON), authenticatorData: encode(a.authenticatorData), signature: encode(a.signature), userHandle: encode(a.userHandle) } }
}
export async function addPasskey(name: string) {
  const { publicKey: pk } = await accountCall<{ publicKey: PublicKeyCredentialCreationOptions }>('/passkeys/begin')
  pk.challenge = decode(pk.challenge as unknown as string); pk.user.id = decode(pk.user.id as unknown as string)
  pk.excludeCredentials = pk.excludeCredentials?.map((c) => ({ ...c, id: decode(c.id as unknown as string) }))
  const cred = await navigator.credentials.create({ publicKey: pk }) as PublicKeyCredential | null
  if (!cred) throw new Error('Passkey registration was canceled')
  await accountCall(`/passkeys/finish?name=${encodeURIComponent(name)}`, serialize(cred))
}
export async function passkeyLogin(apply = true, signal?: AbortSignal): Promise<AuthStatus> {
  const { publicKey: pk } = await accountCall<{ publicKey: PublicKeyCredentialRequestOptions }>('/passkey/begin')
  pk.challenge = decode(pk.challenge as unknown as string)
  pk.allowCredentials = pk.allowCredentials?.map((c) => ({ ...c, id: decode(c.id as unknown as string) }))
  const cred = await navigator.credentials.get({ publicKey: pk, signal }) as PublicKeyCredential | null
  if (!cred) throw new Error('Passkey sign-in was canceled')
  const v = await accountCall<AuthStatus>('/passkey/finish', serialize(cred))
  if (apply) useAuth().signedIn(v)
  return v
}
export const supportsPasskeys = () => window.isSecureContext && typeof PublicKeyCredential !== 'undefined'
