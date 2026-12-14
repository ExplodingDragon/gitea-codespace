// @vitest-environment jsdom

import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { afterEach, expect, it, vi } from 'vitest'
import { CodespacePanel, type CodespacePanelProps } from '../src/client/CodespacePanel.tsx'
import { apply } from '../src/client/index.tsx'

afterEach(() => { cleanup(); vi.restoreAllMocks(); vi.unstubAllGlobals() })

it('shows and copies the SSH command, then restores modal focus', async () => {
  const writeText = vi.fn(async (_value: string) => {})
  vi.stubGlobal('navigator', { clipboard: { writeText } })
  const connection = { user: 'cs-933ef4a9-54c7-4f36-aad9-32ea72c4c986', host: 'ssh.example.com', port: 2222 }
  const props = {
    connection, t: (key: string) => key,
    portsT: (key: string) => `ports.${key}`,
    ports: { list: async () => [], publish: vi.fn(), unpublish: vi.fn() },
  } as unknown as CodespacePanelProps
  const { rerender } = render(<CodespacePanel {...props} />)
  await screen.findByText('ports.empty')
  const trigger = screen.getByRole('button', { name: 'help' })
  trigger.focus()
  fireEvent.click(trigger)
  const ssh = `ssh -p 2222 -l ${connection.user} ssh.example.com`
  expect(screen.getByLabelText<HTMLTextAreaElement>('SSH command').value).toBe(ssh)
  fireEvent.click(screen.getByRole('button', { name: 'copy SSH' }))
  await waitFor(() => { expect(writeText).toHaveBeenCalledWith(ssh) })
  expect((await screen.findByRole('status')).textContent).toBe('copied')

  writeText.mockRejectedValueOnce(new Error('Clipboard requires HTTPS'))
  fireEvent.click(screen.getByRole('button', { name: 'copy SSH' }))
  expect((await screen.findByRole('alert')).textContent).toBe('copyManually')
  fireEvent.keyDown(document, { key: 'Escape' })
  expect(document.activeElement).toBe(trigger)
  rerender(<CodespacePanel {...props} connection={null} />)
  fireEvent.click(trigger)
  expect(screen.getByRole('dialog').textContent).toContain('unavailable')
})

it('registers one management entry', async () => {
  const registered: { key?: string; id?: string; inject?: () => unknown }[] = []
  const disposeRemote = vi.fn()
  const disposeUI = vi.fn()
  vi.spyOn(console, 'warn').mockImplementation(() => {})
  const scope = {
    remote: {
      $mount: async () => disposeRemote,
      codespace: { sshConnection: async () => ({ ok: true, value: null }) },
    },
    locale: { register: () => {}, bind: () => (key: string) => key },
    slots: {
      inject: (_name: string, callback: () => void) => { callback() },
      register: (slot: typeof registered[number]) => { registered.push(slot) },
    },
    effect: (callback: () => void) => { callback() },
    inject: (_names: string[], callback: (context: unknown) => Promise<void>) =>
      Object.assign(Promise.resolve().then(() => callback(scope)), { dispose: disposeUI }),
  }
  const dispose = await apply(scope as unknown as Parameters<typeof apply>[0])
  expect(registered.map(slot => slot.key ?? slot.id)).toEqual(['codespace', 'codespace'])
  await dispose()
  expect(disposeUI).toHaveBeenCalledTimes(1)
  expect(disposeRemote).toHaveBeenCalledTimes(1)
})
