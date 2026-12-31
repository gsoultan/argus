/*
Which statements refused with 42501 in a query tab are worth offering to run
as the owner (pg.as_owner, internal/tunnel/maint_owner.go).

This only decides whether to show the offer. What Argus will actually run,
and as whose owner, is read by the control plane from the statement itself
(a check that makes nothing), so the console never has its own copy of the
rules to drift from them. A statement the offer was shown for and the
control plane refuses gets the control plane's words.
*/

/** The words a statement only an owner may run starts with. */
const OWNER_VERBS = /^\s*(?:(?:--[^\n]*\n|\/\*[\s\S]*?\*\/)\s*)*(alter|comment|grant|revoke|create|drop|refresh)\b/i

/** Says a refused statement may be one Argus runs as its owner. */
export function mayRunAsOwner(sql: string | undefined): boolean {
  if (!sql) return false
  const m = OWNER_VERBS.exec(sql)
  if (!m) return false
  const rest = sql.slice(m.index + m[0].length)
  switch (m[1]!.toLowerCase()) {
    case 'alter':
      // ALTER SYSTEM is the postgres account's (Apply as postgres), and a
      // role's attributes are Roles & access's.
      return !/^\s*system\b/i.test(rest)
    case 'create':
      return /^\s*(?:(?:unlogged\s+)?table|(?:or\s+replace\s+)?(?:unique\s+)?(?:index|policy|trigger|constraint\s+trigger))\b/i.test(rest)
    case 'drop':
      return /^\s*(?:index|policy|trigger)\b/i.test(rest)
    case 'refresh':
      return /^\s*materialized\s+view\b/i.test(rest)
  }
  return true
}

const NAME = String.raw`(?:"(?:[^"]|"")+"|[\w$]+)`
const HAND_OVER = new RegExp(String.raw`^\s*(?:materialized\s+view|foreign\s+table|table|view|sequence|index|schema)\s+(?:if\s+exists\s+)?(?:only\s+)?` +
  `${NAME}(?:\\s*\\.\\s*${NAME})?\\s+owner\\s+to\\s+${NAME}\\s*;?\\s*$`, 'i')

/** Says a statement hands its object to another role (ALTER … OWNER TO), which the offer words as changing the owner. */
export function changesOwner(sql: string | undefined): boolean {
  if (!sql) return false
  const m = OWNER_VERBS.exec(sql)
  return Boolean(m && m[1]!.toLowerCase() === 'alter' && HAND_OVER.test(sql.slice(m.index + m[0].length)))
}

/** Says a statement makes a table (CREATE TABLE schema.name), which Argus makes as the schema's owner. */
export function makesTable(sql: string | undefined): boolean {
  if (!sql) return false
  const m = OWNER_VERBS.exec(sql)
  return Boolean(m && m[1]!.toLowerCase() === 'create' && /^\s*(?:unlogged\s+)?table\b/i.test(sql.slice(m.index + m[0].length)))
}
