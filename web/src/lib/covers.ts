const qobuzSizes = [50, 100, 230, 600]
const shelfSizes = [128, 256, 512, 1024]

// albumCoverUrl builds an album cover URL carrying cover_v when indexed so the
// browser can cache thumbnails immutably until the cover changes.
export function albumCoverUrl(id: number | undefined, coverV?: string, fallbackRev?: number): string {
  if (!id) return ''
  if (coverV) return `/api/library/albums/${id}/cover?v=${encodeURIComponent(coverV)}`
  if (fallbackRev !== undefined) return `/api/library/albums/${id}/cover?v=${fallbackRev}`
  return `/api/library/albums/${id}/cover`
}

// coverUrl asks for the size a cell shows, times the device pixel ratio.
export function coverUrl(url: string | undefined, px: number, ratio = window.devicePixelRatio || 1): string {
  if (!url) return ''
  const want = Math.ceil(px * ratio)
  // Apple's artwork URLs end in the size, such as 600x600bb.jpg.
  const apple = url.replace(/\/\d+x\d+(bb)?\.(jpg|jpeg|png|webp)$/, `/${want}x${want}$1.$2`)
  if (apple !== url) return apple
  if (url.includes('static.qobuz.com')) {
    const fit = qobuzSizes.find((s) => s >= want) ?? 600
    return url.replace(/_(\d+|max|org)\.jpg$/, `_${fit}.jpg`)
  }
  if (/^\/api\/library\/(albums\/\d+\/cover|covers\/[^/?]+)(\?|$)/.test(url) && !/[?&]size=/.test(url)) {
    const fit = shelfSizes.find((s) => s >= want) ?? 1024
    const sep = url.includes('?') ? '&' : '?'
    return `${url}${sep}size=${fit}`
  }
  return url
}
