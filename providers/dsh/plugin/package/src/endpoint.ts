import { execFile } from 'node:child_process'
import { promisify } from 'node:util'
import type { Endpoint, EndpointInput } from './types.ts'

const execFileAsync = promisify(execFile)
const ENDPOINT_CLI = '/usr/local/bin/gitea-codespace-endpoint'

export type CommandRunner = (args: readonly string[], signal?: AbortSignal) => Promise<string>

async function runEndpoint(args: readonly string[], signal?: AbortSignal): Promise<string> {
  try {
    const { stdout } = await execFileAsync(ENDPOINT_CLI, args, { encoding: 'utf8', signal, timeout: 5000 })
    return stdout
  } catch (error) {
    if (!signal?.aborted) console.error('Codespace command failed', error)
    const stderr = (error as { stderr?: unknown } | null)?.stderr
    const detail = typeof stderr === 'string' && stderr.trim() ? stderr.trim() : error instanceof Error ? error.message : String(error)
    throw new Error(`${args.join(' ')}: ${detail}`, { cause: error })
  }
}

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
  constructor(private readonly run: CommandRunner = runEndpoint) {}

  private async request(args: string[], signal?: AbortSignal): Promise<Endpoint[]> {
    return parseEndpointList(await this.run([...args, '--format', 'json'], signal))
  }

  list(signal?: AbortSignal): Promise<Endpoint[]> {
    return this.request(['list'], signal)
  }

  async publish(endpoint: EndpointInput, signal?: AbortSignal): Promise<Endpoint[]> {
    validateEndpoint(endpoint)
    return this.request([
      'set', endpoint.id ?? String(endpoint.port), '--label', endpoint.label.trim(),
      `--public=${endpoint.visibility === 'public'}`,
    ], signal)
  }

  unpublish(id: string, signal?: AbortSignal): Promise<Endpoint[]> {
    return this.request(['delete', id], signal)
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
