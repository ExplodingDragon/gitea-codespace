import { describe, expect, it, vi } from 'vitest'
import { executePortsCommand } from '../src/commands.ts'
import { EndpointClient } from '../src/endpoint.ts'
import type { CommandRunner } from '../src/cli.ts'
import { endpointTools } from '../src/tools.ts'

function fixture(): { client: EndpointClient; runner: ReturnType<typeof vi.fn<CommandRunner>> } {
  const runner = vi.fn<CommandRunner>(async () => ({
    stdout: JSON.stringify({ version: 1, endpoints: [endpoint] }),
    stderr: '',
  }))
  return { client: new EndpointClient(runner), runner }
}

const endpoint = { id: 'app-3000', port: 3000, label: 'App', visibility: 'authenticated',
  url: 'https://app-3000-workspace.example.test/',
  open_url: 'https://workspace.example.test/.gitea-codespace/ports/app-3000' }
const summary = `app-3000 (3000, authenticated): App\n${endpoint.open_url}`

describe('Codespace DSH commands and tools', () => {
  it('executes slash commands through the endpoint client', async () => {
    const { client, runner } = fixture()
    await expect(executePortsCommand(client, '')).resolves.toEqual({
      kind: 'success', text: summary,
    })
    await expect(executePortsCommand(client, ' publish 8080 public Docs ')).resolves.toEqual({
      kind: 'success', text: `Port publication updated.\n${summary}`,
    })
    await expect(executePortsCommand(client, 'remove 8080')).resolves.toEqual({
      kind: 'success', text: 'Unpublished 8080.',
    })
    await expect(executePortsCommand(client, 'url app-3000')).resolves.toEqual({ kind: 'success', text: endpoint.open_url })
    await expect(executePortsCommand(client, 'publish 0 public Invalid')).resolves.toMatchObject({ kind: 'error' })
    await expect(executePortsCommand(client, 'publish invalid')).resolves.toMatchObject({ kind: 'error' })
    expect(runner).toHaveBeenCalledTimes(4)
    expect(runner.mock.calls[1]?.[0]).toEqual(['set', '8080', '--label', 'Docs', '--public=true', '--format', 'json'])
  })

  it('registers three structured model operations over the same client', async () => {
    const { client, runner } = fixture()
    const tools = endpointTools(client)
    expect(tools.map(tool => tool.name)).toEqual([
      'codespace_list_ports', 'codespace_publish_port', 'codespace_unpublish_port',
    ])
    const exec = { signal: new AbortController().signal } as never
    await expect(tools[0]?.execute({}, exec)).resolves.toEqual([
      endpoint,
    ])
    await expect(tools[1]?.execute({ id: 'docs-8080', port: 8080, label: 'Docs' }, exec)).resolves.toEqual([endpoint])
    await expect(tools[2]?.execute({ id: 'docs-8080' }, exec)).resolves.toEqual([endpoint])
    expect(runner.mock.calls[1]?.[0]).toEqual(['set', 'docs-8080', '--label', 'Docs', '--public=false', '--format', 'json'])
  })
})
