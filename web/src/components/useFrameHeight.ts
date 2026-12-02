import { useLayoutEffect, useState, type RefObject } from 'react'

/*
A database page's frame fills the window below wherever it starts. Each
workspace used to subtract its own guess at what sits above it (120px here,
the header offset plus 45px there), and a wrong guess either left a strip
under the page or pushed its foot past the window, where the panel's last
controls could not be reached. Measuring the frame's own top needs no guess.
*/

/** The frame's height: the window below the frame's top, or auto while `off` (a phone, where the page scrolls). */
export function useFrameHeight(ref: RefObject<HTMLElement | null>, off: boolean, fallback: string): string {
  const [top, setTop] = useState<number | null>(null)
  useLayoutEffect(() => {
    const el = ref.current
    if (off || !el) return
    const measure = () => setTop(Math.max(0, Math.round(el.getBoundingClientRect().top + window.scrollY)))
    measure()
    window.addEventListener('resize', measure)
    return () => window.removeEventListener('resize', measure)
  }, [ref, off])
  if (off) return 'auto'
  return top === null ? fallback : `calc(100dvh - ${top}px)`
}
