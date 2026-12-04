/** The browser's own IANA time zone, or UTC when it gives none. */
export function browserZone(): string {
  try {
    return Intl.DateTimeFormat().resolvedOptions().timeZone || 'UTC'
  } catch {
    return 'UTC'
  }
}

/** Every IANA time zone the browser knows, UTC first; a short list on an old browser. */
export function allZones(): string[] {
  try {
    const z = (Intl as unknown as { supportedValuesOf?: (k: string) => string[] }).supportedValuesOf?.('timeZone')
    if (z?.length) return z.includes('UTC') ? z : ['UTC', ...z]
  } catch { /* older browsers */ }
  return ['UTC', 'Asia/Jakarta', 'Asia/Singapore', 'Asia/Tokyo', 'Australia/Sydney', 'Europe/Berlin', 'Europe/London', 'America/New_York', 'America/Los_Angeles']
}
