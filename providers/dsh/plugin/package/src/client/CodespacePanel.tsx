import { useCallback, useState } from 'react'
import { Button, IconLinkOutlineRegular, IconQuestionOutlineRegular, Tooltip } from '@deepseek-ai/dsh-client-ui-primitives/client'
import type { InjectFace, PropsLocale, PropsRuntime, TranslateNS } from '@deepseek-ai/dsh-client-ui-slots/client'
import type {} from '@deepseek-ai/dsh-client-ui-layout/client'
import type { SSHConnection } from '../types.ts'
import { ConnectionHelp } from './ConnectionHelp.tsx'
import type { ConnectionKey } from './connection-locales.ts'
import { PortsPanel, type PortsPanelInjected } from './PortsPanel.tsx'
import css from './CodespacePanel.module.css'

declare module '@deepseek-ai/dsh-client-ui-slots/client' {
  interface LocaleNamespaceMap {
    'codespace.connection': ConnectionKey
  }
}

export interface CodespacePanelInjected {
  connection: SSHConnection | null
  ports: PortsPanelInjected
  portsT: TranslateNS<'codespace.ports'>
}

export type CodespacePanelProps = PropsRuntime<'main'> & InjectFace<CodespacePanelInjected> & PropsLocale<'codespace.connection'>

export function CodespacePanel({ connection, ports, portsT, t }: CodespacePanelProps) {
  const [help, setHelp] = useState(false)
  const openHelp = useCallback(() => { setHelp(true) }, [])
  const closeHelp = useCallback(() => { setHelp(false) }, [])

  return <section className={css.page} aria-label="Codespace">
    <div className={css.content}>
      <header className={css.header}>
        <h1>Codespace</h1>
        <Tooltip label={t('help')} portal>
          <Button className={css.iconButton} variant="ghost" size="sm" aria-label={t('help')} onClick={openHelp}>
            <IconQuestionOutlineRegular size={18} />
          </Button>
        </Tooltip>
      </header>
      <PortsPanel {...ports} t={portsT} />
    </div>
    <ConnectionHelp open={help} onClose={closeHelp} connection={connection} t={t} />
  </section>
}

export function CodespacePanelIcon({ size }: PropsRuntime<'sidebar.panellist'>) {
  return <IconLinkOutlineRegular size={size} />
}
