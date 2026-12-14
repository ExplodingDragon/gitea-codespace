// @vitest-environment jsdom

import { act, cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { afterEach, describe, expect, it, vi } from 'vitest'
import { PortsPanel } from '../src/client/PortsPanel.tsx'
import type { Endpoint, EndpointInput } from '../src/types.ts'

afterEach(() => { cleanup(); vi.unstubAllGlobals() })

describe('Codespace Ports panel', () => {
  it('serializes refresh and mutations while preserving the editor draft', async () => {
    const endpoint: Endpoint = { id: 'app-3000', port: 3000, label: 'Application', visibility: 'authenticated',
      url: 'https://app-3000-workspace.example.test/', open_url: 'https://workspace.example.test/.gitea-codespace/ports/app-3000' }
    const list = vi.fn(async () => [endpoint])
    const publish = vi.fn(async (value: EndpointInput) => [{ ...endpoint, ...value }])
    const unpublish = vi.fn(async () => [])
    render(<PortsPanel {...{
      list,
      publish,
      unpublish,
      t: (key: string) => key,
    }} />)

    expect(await screen.findByText('Application')).toBeDefined()
    const open = vi.spyOn(window, 'open').mockImplementation(() => null)
    fireEvent.click(screen.getByRole('button', { name: 'open' }))
    expect(open).toHaveBeenCalledWith(endpoint.open_url, '_blank', 'noopener,noreferrer')
    open.mockRestore()
    fireEvent.click(screen.getByRole('button', { name: 'more' }))
    fireEvent.click(await screen.findByText('edit'))
    fireEvent.change(screen.getByDisplayValue('Application'), { target: { value: 'Web application' } })
    const refresh = Promise.withResolvers<Endpoint[]>()
    list.mockReturnValueOnce(refresh.promise)
    fireEvent.click(screen.getByRole('button', { name: 'refresh' }))
    expect(screen.getByRole('button', { name: 'save' }).hasAttribute('disabled')).toBe(true)
    expect(screen.getByRole('button', { name: 'more' }).hasAttribute('disabled')).toBe(true)
    await act(async () => { refresh.resolve([endpoint]) })
    expect(screen.getByDisplayValue('Web application')).toBeDefined()
    publish.mockRejectedValueOnce(new Error('Reply timed out'))
    fireEvent.click(screen.getByText('save'))
    expect(await screen.findByText('Reply timed out')).toBeDefined()
    expect(screen.getByDisplayValue('Web application')).toBeDefined()
    vi.stubGlobal('navigator', { clipboard: { writeText: async () => { throw new Error('Clipboard requires HTTPS') } } })
    fireEvent.click(screen.getByRole('button', { name: 'copyAddress' }))
    expect(await screen.findByDisplayValue(endpoint.open_url)).toBeDefined()
    list.mockResolvedValueOnce([{ ...endpoint, label: 'Saved remotely' }])
    fireEvent.click(screen.getByRole('button', { name: 'retry' }))
    expect(await screen.findByText('Saved remotely')).toBeDefined()
    fireEvent.click(screen.getByText('save'))
    await waitFor(() => {
      expect(publish).toHaveBeenCalledWith({ id: 'app-3000', port: 3000, label: 'Web application', visibility: 'authenticated' })
    })
    expect(await screen.findByText('Web application')).toBeDefined()
    fireEvent.click(screen.getByRole('button', { name: 'more' }))
    fireEvent.click(await screen.findByText('unpublish'))
    await screen.findByText('empty')
    expect(unpublish).toHaveBeenCalledWith('app-3000')
  })
})
