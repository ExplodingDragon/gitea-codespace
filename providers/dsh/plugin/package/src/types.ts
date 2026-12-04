/** Visibility enforced by the Codespace Gateway for a published port. */
export type EndpointVisibility = 'authenticated' | 'public'

/** One port published from the current Codespace. */
export interface Endpoint {
  id: string
  /** TCP port inside the Dev Container. */
  port: number
  /** User-facing service name. */
  label: string
  /** Whether Gateway access requires the Codespace user session. */
  visibility: EndpointVisibility
  url: string
  open_url: string
}

export type EndpointInput = Pick<Endpoint, 'port' | 'label' | 'visibility'> & { id?: string | undefined }

/** Public Gateway connection for the current Codespace. */
export interface SSHConnection {
  user: string
  host: string
  port: number
}

export interface USBDevice {
  source: string
  busId: string
  description: string
}

export interface USBImportedDevice extends USBDevice {
  port: number
  state: string
}

export interface USBList {
  sources: { name: string; error?: string }[]
  devices: USBDevice[]
}

export interface USBStatus extends USBList {
  devices: USBImportedDevice[]
}
