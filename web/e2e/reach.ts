import type { Page } from '@playwright/test'

/** A control a person cannot bring into view: clipped by a box that does not scroll. */
export interface Unreachable {
  what: string
  /** The element that clips it, as a short selector-ish label. */
  by: string
  /** How many pixels of it are cut off. */
  cut: number
}

/**
 * Every visible control on the page that a person could not reach, however
 * they scrolled.
 *
 * Walks each control's containing-block chain (not its DOM parents: an
 * absolutely positioned child escapes a clipping parent that is not
 * positioned). A box that scrolls -- overflow auto or scroll -- can bring
 * anything inside it into view, so the question moves up to whether that box
 * itself is reachable. A box that clips without scrolling -- overflow hidden
 * or clip -- cuts off whatever sticks out of it for good. So does the window
 * for anything fixed, and the document when the root does not scroll.
 *
 * `within` limits the check to one subtree, such as an open dialog.
 */
export async function unreachable(page: Page, within?: string): Promise<Unreachable[]> {
  return page.evaluate((scope) => {
    const SLACK = 3
    const root = scope ? document.querySelector(scope) : document.body
    if (!root) return []
    const sel = 'button, a[href], input:not([type=hidden]), select, textarea, [role=button], [role=tab], [role=switch], [role=checkbox], [role=radio], [role=menuitem], [tabindex]:not([tabindex="-1"])'
    const label = (el: Element) => {
      const h = el as HTMLElement
      const text = (h.getAttribute('aria-label') || h.innerText || (h as HTMLInputElement).placeholder || h.getAttribute('name') || h.title || '').trim().replace(/\s+/g, ' ').slice(0, 50)
      const cls = typeof h.className === 'string' ? h.className.split(' ').find((c) => c.startsWith('mantine-') || c.startsWith('argus-')) : ''
      return `${el.tagName.toLowerCase()}${cls ? '.' + cls : ''}${text ? ` "${text}"` : ''}`
    }
    // A clipping box is named by its classes, not its text, which is all of
    // its content.
    const boxLabel = (el: Element) => {
      const cls = typeof (el as HTMLElement).className === 'string' ? (el as HTMLElement).className.split(' ').filter((c) => c.startsWith('mantine-') || c.startsWith('argus-')).slice(0, 2).join('.') : ''
      const head = el.querySelector('h1, h2, h3, [class*=title]')?.textContent?.trim().slice(0, 40)
      return `${el.tagName.toLowerCase()}${cls ? '.' + cls : ''}${head ? ` (under "${head}")` : ''}`
    }
    const out: Array<{ what: string; by: string; cut: number }> = []
    const view = { top: 0, left: 0, bottom: innerHeight, right: innerWidth }
    const rootScrolls = (axis: 'x' | 'y') => {
      const o = getComputedStyle(document.documentElement)[axis === 'y' ? 'overflowY' : 'overflowX']
      const b = getComputedStyle(document.body)[axis === 'y' ? 'overflowY' : 'overflowX']
      return o !== 'hidden' && o !== 'clip' && b !== 'hidden' && b !== 'clip'
    }
    // Whether a box starts a containing block for an absolutely or fixed
    // positioned descendant.
    const containsAbs = (cs: CSSStyleDeclaration) => cs.position !== 'static' || containsFixed(cs)
    const containsFixed = (cs: CSSStyleDeclaration) => cs.transform !== 'none' || cs.filter !== 'none' || cs.perspective !== 'none'
      || /paint|layout|strict|content/.test(cs.contain) || cs.containerType !== 'normal' && cs.containerType !== '' || /transform|filter/.test(cs.willChange)
    const hiddenTree = (el: Element) => !!el.closest('[aria-hidden=true], [inert], [hidden]')

    for (const el of root.querySelectorAll(sel)) {
      const h = el as HTMLElement
      if (hiddenTree(h)) continue
      if (!h.checkVisibility({ opacityProperty: true, visibilityProperty: true })) continue
      const r = h.getBoundingClientRect()
      if (r.width < 4 || r.height < 4) continue
      // A control drawn entirely off the page on purpose (a skip link waits
      // above or left of the page until it is focused).
      if (r.right <= 0 || r.bottom <= 0) continue
      let cur = { top: r.top, left: r.left, bottom: r.bottom, right: r.right }
      const own = getComputedStyle(h).position
      let mode = own === 'absolute' || own === 'fixed' ? own : 'static'
      let p: Element | null = h.parentElement
      let found: { by: string; cut: number } | null = null
      while (p && p !== document.documentElement && p !== document.body) {
        const cs = getComputedStyle(p)
        const isCB = mode === 'fixed' ? containsFixed(cs) : mode === 'absolute' ? containsAbs(cs) : true
        if (isCB) {
          const box = p.getBoundingClientRect()
          // The padding box: borders do not hold content.
          const b = {
            top: box.top + (parseFloat(cs.borderTopWidth) || 0),
            left: box.left + (parseFloat(cs.borderLeftWidth) || 0),
            bottom: box.top + (parseFloat(cs.borderTopWidth) || 0) + p.clientHeight,
            right: box.left + (parseFloat(cs.borderLeftWidth) || 0) + p.clientWidth,
          }
          for (const axis of ['y', 'x'] as const) {
            const ov = axis === 'y' ? cs.overflowY : cs.overflowX
            if (ov === 'visible') continue
            const [lo, hi] = axis === 'y' ? (['top', 'bottom'] as const) : (['left', 'right'] as const)
            if (ov === 'auto' || ov === 'scroll') {
              // Scrolls: anything inside can be brought to its viewport.
              cur = { ...cur, [lo]: Math.max(b[lo], Math.min(cur[lo], b[hi])), [hi]: Math.min(b[hi], Math.max(cur[hi], b[lo])) }
              continue
            }
            const cut = Math.max(0, b[lo] - cur[lo]) + Math.max(0, cur[hi] - b[hi])
            if (cut > SLACK && !found) found = { by: boxLabel(p), cut: Math.round(cut) }
            cur = { ...cur, [lo]: Math.max(cur[lo], b[lo]), [hi]: Math.min(cur[hi], b[hi]) }
          }
          if (found) break
          // The next box to place is this one.
          mode = cs.position === 'absolute' || cs.position === 'fixed' ? cs.position : 'static'
        }
        p = p.parentElement
      }
      if (!found) {
        // At the top: fixed boxes are held against the window, and so is
        // everything when the document itself does not scroll.
        const fixed = mode === 'fixed'
        for (const axis of ['y', 'x'] as const) {
          if (!fixed && rootScrolls(axis)) continue
          const [lo, hi] = axis === 'y' ? (['top', 'bottom'] as const) : (['left', 'right'] as const)
          const cut = Math.max(0, view[lo] - cur[lo]) + Math.max(0, cur[hi] - view[hi])
          if (cut > SLACK) { found = { by: fixed ? 'the window (fixed)' : 'the page (does not scroll)', cut: Math.round(cut) }; break }
        }
      }
      if (found) out.push({ what: label(h), ...found })
    }
    return out
  }, within ?? null)
}
