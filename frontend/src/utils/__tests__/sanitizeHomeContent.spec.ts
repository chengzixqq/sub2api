import { describe, expect, it } from 'vitest'
import { sanitizeHomeContent } from '../sanitize'

describe('sanitizeHomeContent', () => {
  it('preserves inline styles, ordinary HTML and iframe display attributes', () => {
    const root = document.createElement('div')
    root.innerHTML = sanitizeHomeContent(`
      <style>.home { color: green; }</style>
      <main class="home" style="padding: 1rem"><h1>Welcome</h1></main>
      <iframe src="https://example.com/home" allowfullscreen frameborder="0"></iframe>
    `)

    expect(root.querySelector('style')?.textContent).toContain('.home')
    expect(root.querySelector('main')?.getAttribute('style')).toBe('padding: 1rem')
    expect(root.querySelector('h1')?.textContent).toBe('Welcome')
    const frame = root.querySelector('iframe')
    expect(frame?.getAttribute('src')).toBe('https://example.com/home')
    expect(frame?.hasAttribute('allowfullscreen')).toBe(true)
    expect(frame?.getAttribute('frameborder')).toBe('0')
  })

  it('preserves link behavior and iframe restrictions while removing linked stylesheets', () => {
    const root = document.createElement('div')
    root.innerHTML = sanitizeHomeContent(`
      <link rel="stylesheet" href="/home.css">
      <a href="/help" target="_blank" rel="noopener">Help</a>
      <iframe src="/embed" sandbox="allow-scripts" allow="fullscreen" referrerpolicy="no-referrer"></iframe>
      <iframe src="/isolated" sandbox></iframe>
    `)

    const link = root.querySelector('a')
    expect(link?.getAttribute('target')).toBe('_blank')
    expect(link?.getAttribute('rel')).toBe('noopener')
    const frame = root.querySelector('iframe[src="/embed"]')
    expect(frame?.getAttribute('sandbox')).toBe('allow-scripts')
    expect(frame?.getAttribute('allow')).toBe('fullscreen')
    expect(frame?.getAttribute('referrerpolicy')).toBe('no-referrer')
    expect(root.querySelector('iframe[src="/isolated"]')?.getAttribute('sandbox')).toBe('')
    expect(root.querySelector('link')).toBeNull()
  })

  it('removes scripts, event attributes, executable URLs and inline frame documents', () => {
    const root = document.createElement('div')
    root.innerHTML = sanitizeHomeContent(`
      <script type="text/plain">example</script>
      <img src="/icon.png" onerror="">
      <a href="javascript:void(0)">link</a>
      <iframe srcdoc="example"></iframe>
    `)

    expect(root.querySelector('script')).toBeNull()
    expect(root.querySelector('img')?.hasAttribute('onerror')).toBe(false)
    expect(root.querySelector('a')?.hasAttribute('href')).toBe(false)
    expect(root.querySelector('iframe')?.hasAttribute('srcdoc')).toBe(false)
  })
})
