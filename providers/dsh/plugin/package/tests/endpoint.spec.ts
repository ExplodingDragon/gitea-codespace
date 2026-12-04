import { describe, expect, it, vi } from 'vitest'
import {
  EndpointClient,
  parseEndpointList,
} from '../src/endpoint.ts'
import { runtimeCommand, type CommandRunner } from '../src/cli.ts'

describe('Codespace endpoint client', () => {
  it('parses, validates, sorts, and rejects duplicate versioned endpoints', () => {
    const endpoints = ['docs-3000', 'app-3000'].map(id => ({
      id, port: 3000, label: id, visibility: 'authenticated',
      url: `https://${id}-workspace.example.test/`,
      open_url: `https://workspace.example.test/.gitea-codespace/ports/${id}`,
    }))
    expect(parseEndpointList(JSON.stringify({ version: 1, endpoints }))).toEqual([...endpoints].reverse())
    expect(() => parseEndpointList('{')).toThrow(SyntaxError)
    expect(() => parseEndpointList('null')).toThrow(/unsupported response/)
    expect(() => parseEndpointList(JSON.stringify({ version: 2, endpoints: [] }))).toThrow(/unsupported response/)
    expect(() => parseEndpointList(JSON.stringify({ version: 1, endpoints: [
      { ...endpoints[0], label: '' },
    ] }))).toThrow(/label/)
    expect(() => parseEndpointList(JSON.stringify({ version: 1, endpoints: [
      endpoints[0], endpoints[0],
    ] }))).toThrow(/ID/)
  })

  it('builds exact mutation arguments and forwards cancellation', async () => {
    const runner = vi.fn<CommandRunner>(async () => ({
      stdout: JSON.stringify({ version: 1, endpoints: [] }), stderr: '',
    }))
    const client = new EndpointClient(runner)
    const controller = new AbortController()
    await client.list(controller.signal)
    await client.publish({ port: 3000, label: ' App ', visibility: 'public' }, controller.signal)
    await client.publish({ id: 'docs-3000', port: 3000, label: 'Docs', visibility: 'authenticated' }, controller.signal)
    await client.unpublish('docs-3000', controller.signal)
    expect(runner.mock.calls).toEqual([
      [['list', '--format', 'json'], controller.signal],
      [['set', '3000', '--label', 'App', '--public=true', '--format', 'json'], controller.signal],
      [['set', 'docs-3000', '--label', 'Docs', '--public=false', '--format', 'json'], controller.signal],
      [['delete', 'docs-3000', '--format', 'json'], controller.signal],
    ])
    await expect(client.publish({ port: 0, label: 'App', visibility: 'authenticated' })).rejects.toThrow(/port/)
    await expect(client.publish({ port: 3000, label: '', visibility: 'authenticated' })).rejects.toThrow(/label/)
    const failure = new Error('runtime agent unavailable')
    runner.mockRejectedValueOnce(failure)
    await expect(client.list()).rejects.toBe(failure)
  })

  it('reports command stderr', async () => {
    const log = vi.spyOn(console, 'error').mockImplementation(() => {})
    try {
      const run = runtimeCommand(process.execPath, 5000)
      await expect(run(['-e', "process.stderr.write('runtime unavailable'); process.exit(1)"])).rejects.toThrow(/: runtime unavailable$/u)
      expect(log).toHaveBeenCalledWith('Codespace command failed', expect.any(Error))
    } finally {
      log.mockRestore()
    }
  })
})
