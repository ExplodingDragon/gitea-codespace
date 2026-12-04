import { runtimeCommand, type CommandRunner } from './cli.ts'
import type { Endpoint, EndpointInput } from './types.ts'

const ENDPOINT_CLI = '/usr/local/bin/gitea-codespace-endpoint'

/** Validate the CLI result once for Remote, commands, and model tools. */
export function parseEndpointList(output: string): Endpoint[] {
  const document = JSON.parse(output) as { version?: unknown; endpoints?: unknown } | null
  if (!document || document.version !== 1 || !Array.isArray(document.endpoints)) {
    throw new Error('The Codespace endpoint command returned an unsupported response')
  }
  const ids = new Set<string>()
  const endpoints = document.endpoints.map((value: unknown): Endpoint => {
    if (!value || typeof value !== 'object') throw new Error('Invalid endpoint')
    const endpoint = value as Endpoint
    validateEndpoint(endpoint)
    if (typeof endpoint.id !== 'string' || !endpoint.id || ids.has(endpoint.id)
      || !validAddress(endpoint.url) || !validAddress(endpoint.open_url)) {
      throw new Error('The Codespace endpoint command returned an invalid endpoint address or ID')
    }
    ids.add(endpoint.id)
    return endpoint
  })
  return endpoints.toSorted((a, b) => a.port - b.port || a.id.localeCompare(b.id))
}

/** Runtime endpoint operations shared by Remote, commands, and tools. */
export class EndpointClient {
  constructor(private readonly run: CommandRunner = runtimeCommand(ENDPOINT_CLI, 5000)) {}

  async list(signal?: AbortSignal): Promise<Endpoint[]> {
    return parseEndpointList((await this.run(['list', '--format', 'json'], signal)).stdout)
  }

  async publish(endpoint: EndpointInput, signal?: AbortSignal): Promise<Endpoint[]> {
    validateEndpoint(endpoint)
    return parseEndpointList((await this.run([
      'set', endpoint.id ?? String(endpoint.port), '--label', endpoint.label.trim(),
      `--public=${endpoint.visibility === 'public'}`, '--format', 'json',
    ], signal)).stdout)
  }

  async unpublish(id: string, signal?: AbortSignal): Promise<Endpoint[]> {
    return parseEndpointList((await this.run(['delete', id, '--format', 'json'], signal)).stdout)
  }
}

function validateEndpoint(endpoint: { port: unknown; label: unknown; visibility: unknown }): void {
  if (typeof endpoint.port !== 'number' || !Number.isSafeInteger(endpoint.port) || endpoint.port < 1 || endpoint.port > 65535) {
    throw new Error('Endpoint port must be an integer between 1 and 65535')
  }
  if (typeof endpoint.label !== 'string' || !endpoint.label.trim() || Array.from(endpoint.label.trim()).length > 64 || /[\p{Cc}<>]/u.test(endpoint.label)) {
    throw new Error('Endpoint label must contain 1 to 64 characters without control characters or angle brackets')
  }
  if (endpoint.visibility !== 'authenticated' && endpoint.visibility !== 'public') {
    throw new Error('Endpoint visibility must be authenticated or public')
  }
}

function validAddress(value: unknown): value is string {
  if (value === '') return true
  if (typeof value !== 'string') return false
  try {
    const url = new URL(value)
    return (url.protocol === 'https:' || url.protocol === 'http:') && !url.username && !url.password
  } catch { return false }
}
