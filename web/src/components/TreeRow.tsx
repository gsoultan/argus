import './tree.css'
import { Box, UnstyledButton } from '@mantine/core'
import { IconChevronRight } from '@tabler/icons-react'
import type { CSSProperties, ReactNode } from 'react'

/*
One row of the SQL editor's object tree. Every row, at every depth, is the
same grid: a fixed chevron slot, an optional icon, the name, a muted note that
gives way first, a right-aligned count, and a fixed-width slot for its
actions. Because the count and action columns have one width at every depth,
the numbers of schemas, groups and tables line up in one column, and the + of
a schema sits exactly over the ▷ of the tables inside it.
*/

/** Pixels each level of the tree is indented by. */
export const TREE_INDENT = 14
/** Width of the trailing action slot, the same on every row: two xs icons. */
export const TREE_TRAIL = 40

/** The x position of a row's chevron centre, where its children's guide runs. */
export function treeGuide(depth: number): number {
  return 4 + depth * TREE_INDENT + 7
}

export function TreeRow({ depth, open, icon, label, mono, small, strong, meta, metaTone, count, countLabel, actions, title,
  onClick, onDoubleClick, ariaLabel, ariaExpanded }: {
  depth: number
  /** true or false draws a chevron; undefined leaves its slot empty. */
  open?: boolean
  icon?: ReactNode
  label: ReactNode
  mono?: boolean
  /** One size down, for a column under a table. */
  small?: boolean
  /** The name in a heavier weight: an open schema. */
  strong?: boolean
  /** A muted note after the name; it is the first thing to give way. */
  meta?: ReactNode
  /** A note that marks something unusual, such as a different owner. */
  metaTone?: 'pending'
  count?: ReactNode
  /** What the count means, for a screen reader. */
  countLabel?: string
  actions?: ReactNode
  title?: string
  onClick?: () => void
  onDoubleClick?: () => void
  ariaLabel?: string
  ariaExpanded?: boolean
}) {
  const style = { '--tree-pad': `${4 + depth * TREE_INDENT}px` } as CSSProperties
  return (
    <Box className="argus-tree-row" data-small={small || undefined} style={style}>
      <UnstyledButton className="argus-tree-main" onClick={onClick} onDoubleClick={onDoubleClick} title={title}
        aria-label={ariaLabel} aria-expanded={ariaExpanded}>
        <span className="argus-tree-chevron" aria-hidden>
          {open !== undefined && <IconChevronRight size={12} stroke={2} data-open={open || undefined} />}
        </span>
        {icon && <span className="argus-tree-icon" aria-hidden>{icon}</span>}
        <span className="argus-tree-label" data-mono={mono || undefined} data-strong={strong || undefined}>{label}</span>
        <span className="argus-tree-meta" data-tone={metaTone}>{meta}</span>
        {count !== undefined && count !== null && count !== '' && (
          <span className="argus-tree-count" aria-label={countLabel}>{count}</span>
        )}
      </UnstyledButton>
      <span className="argus-tree-actions" style={{ width: TREE_TRAIL }}>{actions}</span>
    </Box>
  )
}

/** The children of a row, with a faint guide down from its chevron. */
export function TreeChildren({ depth, children }: { depth: number; children: ReactNode }) {
  return (
    <Box className="argus-tree-children" style={{ '--tree-guide': `${treeGuide(depth)}px` } as CSSProperties}>
      {children}
    </Box>
  )
}
