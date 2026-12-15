import { type ChangeEvent, type FocusEvent, useCallback, useEffect, useId, useState } from 'react'
import {
  Button,
  IconEditOutlineRegular,
  IconCopyOutlineRegular,
  IconChevronDownOutlineRegular,
  IconGlobeOutlineRegular,
  IconLinkOutlineRegular,
  IconPlusOutlineRegular,
  IconRefreshOutlineRegular,
  IconTrashOutlineRegular,
  Input,
  Menu,
  Tooltip,
  writeClipboard,
} from '@deepseek-ai/dsh-client-ui-primitives/client'
import type { PropsLocale } from '@deepseek-ai/dsh-client-ui-slots/client'
import type { Endpoint, EndpointInput, EndpointVisibility } from '../types.ts'
import type { CodespacePortsKey } from './locales.ts'
import css from './PortsPanel.module.css'
import page from './CodespacePanel.module.css'

declare module '@deepseek-ai/dsh-client-ui-slots/client' {
  interface LocaleNamespaceMap {
    /** Codespace endpoint management copy. */
    'codespace.ports': CodespacePortsKey
  }
}

/** Browser operations injected into the Ports panel. */
export interface PortsPanelInjected {
  list: () => Promise<Endpoint[]>
  publish: (endpoint: EndpointInput) => Promise<Endpoint[]>
  unpublish: (id: string) => Promise<Endpoint[]>
}

export type PortsPanelProps = PortsPanelInjected & PropsLocale<'codespace.ports'>

interface EditorState {
  id?: string
  port: string
  label: string
  visibility: EndpointVisibility
}

const EMPTY_EDITOR: EditorState = { port: '', label: '', visibility: 'authenticated' }

/** Render the current endpoint set and its direct management controls. */
export function PortsPanel({ list, publish, unpublish, t }: PortsPanelProps) {
  const visibilityId = useId()
  const [visibilityMenu, setVisibilityMenu] = useState(false)
  const [endpoints, setEndpoints] = useState<Endpoint[]>([])
  const [editor, setEditor] = useState<EditorState | null>(null)
  const [status, setStatus] = useState<'loading' | 'saving' | 'ready' | 'error'>('loading')
  const [error, setError] = useState('')
  const [menuID, setMenuID] = useState<string | null>(null)
  const [clipboard, setClipboard] = useState<{ address: string; copied: boolean } | null>(null)
  const pending = status === 'saving'
  const busy = pending || status === 'loading'

  // Mutations return the complete list. Refreshing after an uncertain reply
  // leaves the draft intact so users can compare it with the current state.
  const update = useCallback(async (mutation?: () => Promise<Endpoint[]>, closeEditor = false) => {
    setStatus(mutation ? 'saving' : 'loading')
    setError('')
    setClipboard(null)
    try {
      setEndpoints(await (mutation ?? list)())
      if (closeEditor) setEditor(null)
      setStatus('ready')
    } catch (problem: unknown) {
      setError(problem instanceof Error ? problem.message : String(problem))
      setStatus('error')
    }
  }, [list])

  const refresh = useCallback(() => { void update() }, [update])
  useEffect(refresh, [refresh])

  const edit = useCallback((draft: EditorState | null) => {
    setEditor(draft)
    setVisibilityMenu(false)
    setError('')
    setClipboard(null)
  }, [])
  const create = useCallback(() => { edit(EMPTY_EDITOR) }, [edit])
  const cancel = useCallback(() => { edit(null) }, [edit])
  const changeField = useCallback(({ currentTarget: { name, value } }: ChangeEvent<HTMLInputElement>) => {
    setEditor(draft => draft && { ...draft, [name]: value })
  }, [])
  const toggleVisibility = useCallback(() => { setVisibilityMenu(open => !open) }, [])
  const closeVisibility = useCallback(() => { setVisibilityMenu(false) }, [])
  const selectVisibility = useCallback((visibility: string) => {
    setEditor(draft => draft && { ...draft, visibility: visibility as EndpointVisibility })
    setVisibilityMenu(false)
  }, [])

  const save = useCallback(() => {
    if (editor === null || busy) return
    const port = Number(editor.port)
    if (!Number.isSafeInteger(port) || port < 1 || port > 65535) {
      setError(t('invalidPort'))
      return
    }
    const label = editor.label.trim()
    if (!label || Array.from(label).length > 64 || /[\p{Cc}<>]/u.test(label)) {
      setError(t('invalidLabel'))
      return
    }
    void update(() => publish({ id: editor.id, port, label, visibility: editor.visibility }), true)
  }, [busy, editor, publish, t, update])

  const onAction = useCallback((endpoint: Endpoint, action: string) => {
    setMenuID(null)
    if (action === 'edit') {
      edit({ id: endpoint.id, port: String(endpoint.port), label: endpoint.label, visibility: endpoint.visibility })
    } else if (action === 'remove') {
      void update(() => unpublish(endpoint.id), editor?.id === endpoint.id)
    } else if (action === 'copyPublic' || action === 'copyAddress') {
      const address = action === 'copyPublic' ? endpoint.url : endpoint.open_url
      void writeClipboard(address).then((copied) => { setClipboard({ address, copied }) })
    }
  }, [edit, editor?.id, unpublish, update])

  return <section aria-label={t('title')}>
    <div className={css.toolbar}>
      <h2>{t('title')}</h2>
      {clipboard?.copied && <span role="status">{t('copied')}</span>}
      <div className={css.actions}>
        <Tooltip label={t('refresh')} portal>
          <Button className={page.iconButton} size="sm" variant="ghost" aria-label={t('refresh')}
            onClick={refresh} disabled={busy} aria-busy={status === 'loading'}>
            <IconRefreshOutlineRegular size={16} />
          </Button>
        </Tooltip>
        <Button size="sm" variant="primary" icon={<IconPlusOutlineRegular size={14} />} onClick={create} disabled={busy}>
          {t('publish')}
        </Button>
      </div>
    </div>

    {editor !== null && <div className={css.editor}>
      <label>
        <span>{t('port')}</span>
        <Input name="port" type="number" min={1} max={65535} value={editor.port} disabled={editor.id !== undefined || pending}
          onChange={changeField} />
      </label>
      <label>
        <span>{t('label')}</span>
        <Input name="label" value={editor.label} disabled={pending} onChange={changeField} />
      </label>
      <div className={css.field}>
        <span id={visibilityId}>{t('visibility')}</span>
        <Menu open={visibilityMenu} onClose={closeVisibility} selectedId={editor.visibility}
          items={(['authenticated', 'public'] as const).map(value => ({ id: value, label: t(value) }))}
          onSelect={selectVisibility}
          anchor={<Button variant="outline" disabled={pending} aria-labelledby={visibilityId}
            aria-haspopup="menu" aria-expanded={visibilityMenu}
            onClick={toggleVisibility}>
            {t(editor.visibility)}<IconChevronDownOutlineRegular size={14} />
          </Button>} />
      </div>
      <div className={css.editorActions}>
        <Button size="sm" variant="primary" onClick={save} disabled={busy}>{t('save')}</Button>
        <Button size="sm" variant="ghost" onClick={cancel} disabled={pending}>{t('cancel')}</Button>
      </div>
    </div>}

    {error !== '' && <div className={css.error} role="alert">
      <span>{error}</span>
      {status === 'error' && <Button size="sm" variant="outline" disabled={pending} onClick={refresh}>{t('retry')}</Button>}
    </div>}
    {clipboard && !clipboard.copied && <label className={css.field}>
      {t('copyManually')}
      <Input value={clipboard.address} readOnly onFocus={selectAddress} />
    </label>}

    {status === 'loading' && endpoints.length === 0
      ? <p className={css.feedback}>{t('loading')}</p>
      : endpoints.length === 0
        ? status === 'ready' && <p className={css.feedback}>{t('empty')}</p>
        : <div className={css.list}>
          {endpoints.map(endpoint => <PortRow key={endpoint.id} endpoint={endpoint} busy={busy} t={t}
            menuOpen={menuID === endpoint.id} setMenuID={setMenuID} onAction={onAction} />)}
        </div>}
  </section>
}

function selectAddress(event: FocusEvent<HTMLInputElement>) {
  event.currentTarget.select()
}

function PortRow({ endpoint, busy, menuOpen, setMenuID, onAction, t }: {
  endpoint: Endpoint
  busy: boolean
  menuOpen: boolean
  setMenuID: (id: string | null) => void
  onAction: (endpoint: Endpoint, action: string) => void
  t: PortsPanelProps['t']
}) {
  const openAddress = useCallback(() => { window.open(endpoint.open_url, '_blank', 'noopener,noreferrer') }, [endpoint.open_url])
  const copyAddress = useCallback(() => { onAction(endpoint, 'copyAddress') }, [endpoint, onAction])
  const closeMenu = useCallback(() => { setMenuID(null) }, [setMenuID])
  const toggleMenu = useCallback(() => { setMenuID(menuOpen ? null : endpoint.id) }, [endpoint.id, menuOpen, setMenuID])
  const selectAction = useCallback((action: string) => { onAction(endpoint, action) }, [endpoint, onAction])

  return <div className={css.row}>
    <div className={css.portIcon} aria-hidden><IconLinkOutlineRegular size={18} /></div>
    <div className={css.endpoint}>
      <strong title={endpoint.id}>{endpoint.label}</strong>
      <span>:{endpoint.port}</span>
    </div>
    <span className={css.visibility}>
      {endpoint.visibility === 'public' && <IconGlobeOutlineRegular size={13} />}
      {t(endpoint.visibility)}
    </span>
    <div className={css.rowActions}>
      <Tooltip label={t('open')} portal>
        <Button className={page.iconButton} size="sm" variant="ghost" aria-label={t('open')} disabled={busy || !endpoint.open_url}
          onClick={openAddress}>
          <IconLinkOutlineRegular size={16} />
        </Button>
      </Tooltip>
      <Tooltip label={t('copyAddress')} portal>
        <Button className={page.iconButton} size="sm" variant="ghost" aria-label={t('copyAddress')} disabled={busy || !endpoint.open_url}
          onClick={copyAddress}>
          <IconCopyOutlineRegular size={16} />
        </Button>
      </Tooltip>
      <Menu open={menuOpen} onClose={closeMenu} align="end" portal
        items={[
          { id: 'edit', label: t('edit'), icon: <IconEditOutlineRegular size={16} /> },
          ...(endpoint.visibility === 'public' && endpoint.url ? [{ id: 'copyPublic', label: t('copyPublic'), icon: <IconCopyOutlineRegular size={16} /> }] : []),
          { id: 'remove', label: t('unpublish'), icon: <IconTrashOutlineRegular size={16} /> },
        ]}
        onSelect={selectAction}
        anchor={<Button className={page.iconButton} size="sm" variant="ghost" aria-label={t('more')} disabled={busy}
          aria-haspopup="menu" aria-expanded={menuOpen} onClick={toggleMenu}>
          <IconChevronDownOutlineRegular size={16} />
        </Button>} />
    </div>
  </div>
}
