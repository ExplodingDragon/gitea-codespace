import type { Context } from '@deepseek-ai/cordis'
import { Remote, TypertRemoteService } from '@deepseek-ai/dsh-typert-protocol'
import type {} from '@deepseek-ai/dsh-commands'
import type {} from '@deepseek-ai/dsh-tools'
import { registerPortsCommand } from './commands.ts'
import { EndpointClient } from './endpoint.ts'
import { endpointTools } from './tools.ts'
import type { Endpoint, EndpointInput, SSHConnection } from './types.ts'
import { readSSHConnection } from './connection.ts'

export type * from './types.ts'

declare module '@deepseek-ai/cordis' {
  interface Context {
    /** Codespace runtime operations. */
    codespaceEndpoints: CodespaceEndpointService
  }
}

/** Host runtime service shared by the browser, direct commands, and model tools. */
export class CodespaceEndpointService extends TypertRemoteService {
  static inject = ['commands', 'tools']

  private readonly endpoints = new EndpointClient()

  /** Install the service and its non-browser entry points. */
  constructor(ctx: Context) {
    super(ctx, 'codespaceEndpoints', { namespace: 'codespace' })
    registerPortsCommand(ctx, this.endpoints)
    for (const tool of endpointTools(this.endpoints)) ctx.tools.register(tool)
  }

  /** List the current runtime endpoint declarations. */
  @Remote
  list(): Promise<Endpoint[]> {
    return this.endpoints.list(this.ctx.invocation?.signal)
  }

  /** Add or replace a runtime endpoint, then return the authoritative set. */
  @Remote
  publish(endpoint: EndpointInput): Promise<Endpoint[]> {
    return this.endpoints.publish(endpoint, this.ctx.invocation?.signal)
  }

  /** Remove a runtime endpoint, then return the authoritative set. */
  @Remote
  unpublish(id: string): Promise<Endpoint[]> {
    return this.endpoints.unpublish(id, this.ctx.invocation?.signal)
  }

  @Remote
  sshConnection(): SSHConnection | null {
    return readSSHConnection(process.env)
  }
}

export default CodespaceEndpointService
