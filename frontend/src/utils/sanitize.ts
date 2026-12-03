import DOMPurify from 'dompurify'

export function sanitizeSvg(svg: string): string {
  if (!svg) return ''
  return DOMPurify.sanitize(svg, { USE_PROFILES: { svg: true, svgFilters: true } })
}

export function sanitizeHomeContent(html: string): string {
  return DOMPurify.sanitize(html, {
    FORCE_BODY: true,
    // Keep inline styles. External stylesheet links remain outside the allowlist.
    ADD_TAGS: ['iframe', 'style'],
    ADD_ATTR: ['allowfullscreen', 'frameborder', 'src', 'style', 'target', 'rel', 'sandbox', 'allow', 'referrerpolicy'],
    FORBID_ATTR: ['srcdoc']
  })
}
