import { Group, Stack, Text, type ComboboxItem, type ComboboxLikeRenderOptionInput, type OptionsFilter } from '@mantine/core'
import { IconCheck } from '@tabler/icons-react'
import { assetHostnameAside, assetName } from '~/lib/assetType'
import { FS } from '~/theme'

type ServerLike = { id: string; hostname: string; alias?: string }

interface Options<A extends ServerLike> {
  /** What the picker's value is: the asset's id unless said otherwise. */
  value?: (a: A) => string
  /** Words after the name, such as " (production)". */
  suffix?: (a: A) => string | undefined
  /** Secondary text under the name. Defaults to the hostname when an alias is shown. */
  aside?: (a: A) => string | undefined
  disabled?: (a: A) => boolean
}

/**
 * Select / MultiSelect props for picking servers: each one by the name people
 * know it by (its alias), the hostname under it, and search matching either.
 * Before it, every picker listed raw hostnames such as
 * ip-10-0-2-113.ap-southeast-3.compute.internal, so an alias set on the asset
 * page was nowhere to be seen where a server is chosen.
 *
 * Spread the result onto the input: `<Select {...serverPicker(servers)} />`.
 */
export function serverPicker<A extends ServerLike>(servers: readonly A[], o: Options<A> = {}) {
  const valueOf = o.value ?? ((a: A) => a.id)
  const asides = new Map<string, string>()
  const data: ComboboxItem[] = servers.map((a) => {
    const value = valueOf(a)
    const aside = o.aside ? o.aside(a) : assetHostnameAside(a)
    if (aside) asides.set(value, aside)
    return { value, label: `${assetName(a)}${o.suffix?.(a) ?? ''}`, disabled: o.disabled?.(a) }
  })

  const filter: OptionsFilter = ({ options, search, limit }) => {
    const needle = search.trim().toLowerCase()
    const out: ComboboxItem[] = []
    for (const opt of options) {
      if (out.length >= limit) break
      if (!('value' in opt)) continue
      const hay = `${opt.label} ${asides.get(String(opt.value)) ?? ''}`.toLowerCase()
      if (!needle || hay.includes(needle)) out.push(opt)
    }
    return out
  }

  const renderOption = ({ option, checked }: ComboboxLikeRenderOptionInput<ComboboxItem>) => {
    const aside = asides.get(option.value)
    return (
      <Group gap="xs" wrap="nowrap" w="100%">
        {checked && <IconCheck size={14} style={{ flexShrink: 0 }} aria-hidden />}
        <Stack gap={0} style={{ minWidth: 0 }}>
          <Text size="sm" truncate>{option.label}</Text>
          {aside && <Text size={FS.micro} c="dimmed" ff="monospace" truncate>{aside}</Text>}
        </Stack>
      </Group>
    )
  }

  return { data, filter, renderOption }
}
