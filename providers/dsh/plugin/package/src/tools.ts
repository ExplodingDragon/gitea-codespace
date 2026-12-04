import { defineTool, type ToolDefinition } from '@deepseek-ai/dsh-tools'
import { formatEndpoints } from './commands.ts'
import type { EndpointClient } from './endpoint.ts'

const endpointSchema = {
  type: 'object',
  additionalProperties: false,
  properties: {
    id: { type: 'string', required: true },
    port: { type: 'integer', required: true },
    label: { type: 'string', required: true },
    visibility: { type: 'string', required: true, enum: ['authenticated', 'public'] },
    url: { type: 'string', required: true },
    open_url: { type: 'string', required: true },
  },
} as const

/** Create the model tools over one endpoint client. */
export function endpointTools(endpointClient: EndpointClient): ToolDefinition[] {
  return [
    defineTool({
      name: 'codespace_list_ports',
      description: 'List ports currently published from this Codespace and their access visibility.',
      parameters: {},
      output: {
        schema: { type: 'array', items: endpointSchema },
        render: (_args, endpoints) => [{ type: 'text', text: formatEndpoints(endpoints) }],
      },
      isConcurrencySafe: () => true,
      execute: (_args, exec) => endpointClient.list(exec.signal),
    }),
    defineTool({
      name: 'codespace_publish_port',
      description: 'Publish or update a port from this Codespace. Authenticated visibility is used unless public access is explicitly requested.',
      parameters: {
        id: { type: 'string', description: 'Existing endpoint ID when editing a specific service.' },
        port: { type: 'integer', required: true, description: 'Container port from 1 through 65535.' },
        label: { type: 'string', required: true, description: 'Short service label.' },
        visibility: {
          type: 'string',
          enum: ['authenticated', 'public'],
          description: 'Use authenticated by default. Public exposes the service without a Codespace user session.',
        },
      },
      output: {
        schema: { type: 'array', items: endpointSchema },
        render: (_args, endpoints) => [{
          type: 'text',
          text: formatEndpoints(endpoints),
        }],
      },
      execute: (args, exec) => endpointClient.publish({
        id: args.id,
        port: args.port,
        label: args.label,
        visibility: args.visibility ?? 'authenticated',
      }, exec.signal),
    }),
    defineTool({
      name: 'codespace_unpublish_port',
      description: 'Remove a published Codespace port without stopping the application that listens on it.',
      parameters: {
        id: { type: 'string', required: true, description: 'Endpoint ID returned by codespace_list_ports.' },
      },
      output: {
        schema: { type: 'array', items: endpointSchema },
        render: (_args, endpoints) => [{ type: 'text', text: formatEndpoints(endpoints) }],
      },
      execute: (args, exec) => endpointClient.unpublish(args.id, exec.signal),
    }),
  ]
}
