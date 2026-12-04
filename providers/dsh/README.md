# DeepSeek Harness Web IDE provider

This image provides DeepSeek Harness through the `dsh` provider. It runs inside
the Dev Container, keeps its profile with the codespace, and relies on
Codespace Gateway for browser authentication. The upstream build and its
Codespace startup integration are released with this image rather than the
Codespace platform.

Use a Dev Container that meets the [official provider requirements](../README.md#official-providers).
DSH extracts native modules into the remote user's temporary directory before
loading them. That directory (`/tmp` by default, or `TMPDIR` when configured)
must be writable and permit executable mappings. When using a tmpfs for it,
include the `exec` mount option so Node can load those modules.

## Workspace startup

DSH opens the current repository as a workspace and uses its root as the process
working directory. The registration persists across provider and codespace
restarts while other workspaces created in DSH remain unchanged.

## Configuration

The provider accepts `plugins` and `settings` options. Settings are keyed by an
existing top-level DSH profile entry ID and contain that entry's complete
configuration. Repository `customizations.dsh.settings` replaces the template
configuration for a matching entry ID, following DSH profile semantics. The
provider installs plugin packages with the official DSH package command.

```json
{
  "plugins": ["@example/dsh-plugin"],
  "settings": {
    "ui-theme": {"preference": "dark", "fontSize": 14}
  }
}
```

The provider validates and initializes the profile once, then preserves changes
made through DSH. A setting for an unavailable plugin entry produces a warning
and is skipped; an invalid setting for an active entry reports an initialization
error.

### Use an OpenAI-compatible service

A repository can supply the address, API protocol, and model catalog for an
OpenAI-compatible service while asking Gitea to provide the API token as a
Codespace secret. This keeps the shared Dev Container configuration useful to
every contributor without storing a token in Git.

Add the following structure to `.devcontainer/devcontainer.json`, replacing
the example address and model ID with values accepted by the service:

```jsonc
{
  "secrets": {
    "COMPANY_OPENAI_TOKEN": {
      "description": "API token for the company OpenAI-compatible service"
    }
  },
  "customizations": {
    "dsh": {
      "settings": {
        "llm-pi-ai": {
          "providers": {
            "company-openai": {
              "apiKeyEnv": "COMPANY_OPENAI_TOKEN",
              "api": "openai-completions",
              "baseURL": "https://llm.example.com/v1",
              "models": [{"id": "company-model"}]
            }
          }
        }
      }
    }
  }
}
```

`apiKeyEnv` names the environment variable that DSH reads; its value comes
from the Codespace secret rather than this file. Use `openai-completions` when
the service implements OpenAI Chat Completions, or `openai-responses` when it
implements the OpenAI Responses API. The `baseURL` and every model `id` must
match the service's API documentation.

When creating the Codespace:

1. Select an available saved `COMPANY_OPENAI_TOKEN`, or enter a custom value on
   the creation page. To save a reusable value first, open **User settings →
   Codespaces → Secrets** and add the name and value.
2. Confirm the secret selection and create the Codespace. An empty custom value
   leaves the variable out, so an authenticated model service needs a value.
3. Once the workspace is available, open DSH and select `company-openai` and the
   configured model.

The selected value is saved for this instance; later changes to a personal
saved secret do not change it. See the [creation guide](../../README.md#create-a-codespace)
for selection permissions and how values are retained.

Place all required model providers in the same `llm-pi-ai.providers` object,
following the [configuration merge rules](#configuration). Create a new codespace
to apply changed repository defaults, or use **Settings → Models** in DSH to
adjust an existing codespace.

## Codespace ports

The bundled Codespace plugin provides a **Codespace → Ports** tab for listing,
publishing, opening, copying, editing, and removing Gateway endpoints. Changes
are shared with the Dev Container command and other Codespace IDE plugins.

Use `/ports` in a DSH conversation to manage ports or print their opening addresses:

```text
/ports
/ports publish 3000 authenticated Web application
/ports publish 8080 public Public preview
/ports url 3000
/ports remove 8080
```

The model can use `codespace_list_ports`, `codespace_publish_port`, and
`codespace_unpublish_port` when a task needs to inspect or change published
ports. Authenticated access is the default; public access must be selected
explicitly because it allows requests without a Codespace user session.
Opening a private port reuses the current browser's workspace session. The
normal copy action returns this opening address; public ports also offer
**Copy public address** for sharing the application directly. Command and model
output includes the opening address and endpoint ID. Use the ID for removal or
URL lookup when Compose services share a port number. The CLI's JSON output
provides both addresses; see [Publish application ports](../../README.md#publish-application-ports).

## SSH access

Open **Connection help** in the Codespace page to view and copy the current
workspace's SSH command. Run it on your local computer. The command remains
available for manual copying when the browser cannot access the clipboard. Help
is available independently of USB support; see the [SSH guide](../../docs/ssh.md)
for connection variables, SFTP, desktop editors, and port forwarding.

## USB devices

Compatible Kata runtimes expose a **USB Devices** tab in the Codespace page,
with devices grouped by source and attach and detach actions. First establish
the workstation's [SSH reverse tunnel](../../docs/usbip.md#connect-a-source)
using the USB/IP command in **Connection help** and a source name (default:
`workstation`). The tab and USB commands appear when the runtime provides the USB
CLI; the tab remains available if the tunnel disconnects so you can inspect or
detach imported devices.

The tab refreshes automatically while open and provides a manual **Refresh**
action. Imported devices are marked **Imported**. A failed source displays its
error alongside the last device list while other sources remain usable. Unmount
disks before confirming detach. See the
[USB guide](../../docs/usbip.md#attach-and-detach-devices) for device status,
refresh failures, and reconnecting a source.

The conversation command uses the same CLI as the page:

```text
/usb status
/usb sources
/usb list
/usb list --source workstation
/usb attach 1-1 --source workstation
/usb detach 0
```

`attach` takes a source name and remote bus ID from `list`; the source can be
omitted when only one is registered. `detach` takes the VHCI port from
`status`, which can be zero. Supported runtimes also provide the model tools
`codespace_usb_sources`, `codespace_usb_list`, `codespace_usb_status`,
`codespace_usb_attach`, and `codespace_usb_detach`. The list tool accepts an
optional `source` to query one server.

## Development

Run `make -C providers/dsh check` for focused validation. See the [provider
development guide](../DEVELOPMENT.md) for build, image, and publishing details.
