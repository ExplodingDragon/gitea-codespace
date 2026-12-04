import type { Context } from '@deepseek-ai/cordis'
import type { CommandResult } from '@deepseek-ai/dsh-commands'
import type { EndpointClient } from './endpoint.ts'
import type { Endpoint, EndpointVisibility } from './types.ts'

const USAGE = 'Usage: /ports [list | publish <port> <authenticated|public> <label> | remove <id> | url <id>]'

/** Execute `/ports` through the same endpoint client as Remote and model tools. */
export async function executePortsCommand(
  endpointClient: EndpointClient,
  rawInput: string,
  signal?: AbortSignal,
): Promise<CommandResult> {
  try {
    const input = rawInput.trim()
    if (input === '' || input === 'list') {
      return { kind: 'success', text: formatEndpoints(await endpointClient.list(signal)) }
    }
    const selected = /^(remove|url)\s+(\S+)$/u.exec(input)
    if (selected?.[2]) {
      const id = selected[2]
      if (selected[1] === 'remove') {
        await endpointClient.unpublish(id, signal)
        return { kind: 'success', text: `Unpublished ${id}.` }
      }
      const endpoints = await endpointClient.list(signal)
      const matches = endpoints.filter(endpoint => endpoint.id === id || String(endpoint.port) === id)
      const endpoint = matches[0]
      if (matches.length !== 1 || !endpoint) throw new Error('Select one endpoint ID from /ports list')
      if (!endpoint.open_url) throw new Error('Port address is not available')
      return { kind: 'success', text: endpoint.open_url }
    }
    const publish = /^publish\s+(\d+)\s+(authenticated|public)\s+(.+)$/u.exec(input)
    if (publish !== null) {
      const endpoints = await endpointClient.publish({
        port: Number(publish[1]),
        visibility: publish[2] as EndpointVisibility,
        label: publish[3]?.trim() ?? '',
      }, signal)
      return { kind: 'success', text: `Port publication updated.\n${formatEndpoints(endpoints)}` }
    }
    throw new Error(USAGE)
  } catch (error: unknown) {
    return { kind: 'error', text: error instanceof Error ? error.message : String(error) }
  }
}

/** Register the human-facing `/ports` command. */
export function registerPortsCommand(ctx: Context, endpointClient: EndpointClient): void {
  ctx.commands.register({
    name: 'ports',
    description: 'List and manage ports published from this Codespace',
    input: { hint: '[list | publish <port> <authenticated|public> <label> | remove <id> | url <id>]' },
    handler: invocation => executePortsCommand(endpointClient, invocation.rawInput, invocation.signal),
  })
}

/** Render the endpoint set for direct human and model output. */
export function formatEndpoints(endpoints: readonly Endpoint[]): string {
  if (endpoints.length === 0) return 'No ports are published.'
  return endpoints.map(endpoint => `${endpoint.id} (${endpoint.port}, ${endpoint.visibility}): ${endpoint.label}\n${endpoint.open_url}`).join('\n')
}
