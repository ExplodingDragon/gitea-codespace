import { useCallback, useEffect, useState } from 'react'
import { Button, IconCheckOutlineRegular, IconCopyOutlineRegular, Modal, Tooltip, writeClipboard } from '@deepseek-ai/dsh-client-ui-primitives/client'
import { sshCommand } from '../connection.ts'
import type { SSHConnection } from '../types.ts'
import type { ConnectionKey } from './connection-locales.ts'
import css from './ConnectionHelp.module.css'

export function ConnectionHelp({ open, onClose, connection, t }: {
  open: boolean
  onClose: () => void
  connection: SSHConnection | null
  t: (key: ConnectionKey) => string
}) {
  const [copyStatus, setCopyStatus] = useState<'idle' | 'copied' | 'failed'>('idle')
  useEffect(() => { setCopyStatus('idle') }, [open])

  const command = connection ? sshCommand(connection) : ''
  const copyCommand = useCallback(() => {
    void writeClipboard(command).then((success) => { setCopyStatus(success ? 'copied' : 'failed') })
  }, [command])

  return <Modal open={open} onClose={onClose} title={t('help')} closeLabel={t('close')} className={css.dialog as string}>
    {!connection ? <p>{t('unavailable')}</p> : <>
      <p className={css.address}>{connection.user}@{connection.host}:{connection.port}</p>
      <p className={css.hint}>{t('local')}</p>
      <section className={css.section}>
        <h3>SSH</h3>
        <div className={css.command}>
          <textarea aria-label={`SSH ${t('command')}`} readOnly rows={3}
            value={command} onFocus={(event) => { event.target.select() }} />
          <Tooltip label={t(copyStatus === 'copied' ? 'copied' : 'copy')} portal>
            <Button size="sm" variant="ghost" className={css.copy} aria-label={`${t('copy')} SSH`}
              onClick={copyCommand}>
              {copyStatus === 'copied' ? <IconCheckOutlineRegular size={16} /> : <IconCopyOutlineRegular size={16} />}
            </Button>
          </Tooltip>
        </div>
      </section>
      {copyStatus === 'copied' && <p className={css.hint} role="status">{t('copied')}</p>}
      {copyStatus === 'failed' && <p className={css.error} role="alert">{t('copyManually')}</p>}
    </>}
  </Modal>
}
