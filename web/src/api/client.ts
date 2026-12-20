let unauthorized: (() => void) | undefined
let paused: (() => boolean) | undefined
export const setAuthHandling = (onUnauthorized: () => void, isPaused: () => boolean) => { unauthorized = onUnauthorized; paused = isPaused }

export class ApiError extends Error {
  constructor(readonly status: number, message: string, readonly body?: unknown) { super(message) }
}

export async function request<T>(path: string, init?: RequestInit, raw = false): Promise<T> {
  if (!raw && paused?.()) throw new ApiError(401, 'Sign in to Shelf')
  const res = await fetch(path, init)
  if (!raw && res.status === 401) unauthorized?.()
  if (res.ok) return (await res.json()) as T
  let message = res.statusText
  let body: { error?: string } | undefined
  try {
    body = (await res.json()) as { error?: string }
    if (body.error) message = body.error
  } catch { /* non-JSON error body */ }
  throw new ApiError(res.status, message, body)
}

const json = (method: string, body?: unknown): RequestInit => ({
  method,
  headers: { 'Content-Type': 'application/json' },
  body: body === undefined ? undefined : JSON.stringify(body),
})

export const get = <T>(path: string, signal?: AbortSignal) => request<T>(path, signal ? { signal } : undefined)
export const post = <T>(path: string, body?: unknown, signal?: AbortSignal) => request<T>(path, signal ? { ...json('POST', body), signal } : json('POST', body))
export const put = <T>(path: string, body: unknown) => request<T>(path, json('PUT', body))
export const del = <T>(path: string) => request<T>(path, { method: 'DELETE' })
export const upload = <T>(path: string, file: Blob) => request<T>(path, { method: 'POST', headers: { 'Content-Type': file.type }, body: file })
export const putChunk = <T>(path: string, chunk: Blob, signal?: AbortSignal) =>
  request<T>(path, { method: 'PUT', headers: { 'Content-Type': 'application/octet-stream' }, body: chunk, signal })
export const errorText = (err: unknown) => (err instanceof Error ? err.message : String(err))
