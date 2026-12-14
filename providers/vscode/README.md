# VS Code Web IDE provider

This image provides code-server and the Gitea Codespace extension through the
`vscode` provider. The extension is released with the editor because it uses VS
Code APIs, while the Codespace platform only depends on the provider protocol.

Use a Dev Container that meets the [official provider requirements](../README.md#official-providers).

## Configuration

Use `settings` and `extensions` for initial setup and `extensionsGallery` to
select an extension marketplace.
Environment-template values are applied first and repository
`customizations.vscode` values are applied afterwards. Repository settings
override matching template keys, while an extension with the same identifier
replaces the template version. Resume preserves user settings and comments,
adds missing provider defaults, and keeps telemetry disabled. Bundled extensions
are installed from the provider image and refreshed when their contents change,
so ordinary resumes do not reinstall them. The Gitea Codespace extension supplies
the platform's port management integration.

```json
{
  "settings": {"editor.tabSize": 2},
  "extensions": ["golang.go", "redhat.vscode-yaml"]
}
```

### Extension marketplace

Set `extensionsGallery` alongside `settings` and `extensions` in the
environment-template provider options, or under `customizations.vscode` in
`devcontainer.json`:

```json
{
  "customizations": {
    "vscode": {
      "extensionsGallery": {
        "serviceUrl": "https://extensions.example.com/api",
        "controlUrl": "",
        "recommendationsUrl": ""
      },
      "extensions": ["golang.go"]
    }
  }
}
```

The service must implement the [VS Code Extension Gallery API](https://coder.com/docs/code-server/FAQ#how-do-i-use-my-own-extensions-marketplace).
The provider passes the complete JSON object to code-server's
`EXTENSIONS_GALLERY`, preserving all fields, empty strings, nested values, and URL
placeholders. code-server interprets the fields: for example, an empty `controlUrl`
skips fetching the extension control list, including malicious and deprecated
extension information. Use HTTPS for browser access to avoid mixed-content
restrictions. Gallery configuration can reach the browser and code-server debug
logs, so treat it as client-visible configuration rather than a secret store.

Repository configuration replaces the complete template gallery object so query
and resource addresses from different markets are not accidentally combined.
If neither specifies a gallery, the provider parses the inherited
`EXTENSIONS_GALLERY` environment variable as strict JSON. Only the selected source
is checked, and its value must be an object; malformed JSON, `null`, arrays, and
other top-level types fail preparation with an error that omits the input value.
Field semantics and service availability are handled by code-server.

An explicit `{}` supplies an empty gallery configuration. To use code-server's
default Open VSX marketplace, omit `extensionsGallery` from both sources and leave
`EXTENSIONS_GALLERY` unset or empty. In that case the provider leaves code-server's
defaults unchanged and clears only its previous generated gallery configuration.
The selected gallery applies to initial extension installation and the running
IDE, including after restart. Existing extensions are preserved.

The marketplace's responses and redirects determine VSIX download addresses;
`serviceUrl` alone does not redirect all downloads to that host. To serve packages
locally, configure the marketplace to return local download and resource URLs.
The Dev Container must reach its download endpoints, and browsers must reach and
trust endpoints used by web extensions with suitable cross-origin access.
Container CA configuration does not install certificates in users' browsers.
Bundled VSIX files still install locally. Downloads made by extensions themselves,
such as language servers, follow those extensions' own configuration.

## Editor defaults

The IDE session trusts its workspaces automatically because Codespace already
builds and executes the repository's Dev Container configuration. This enables
tasks, debugging, and extensions without another trust prompt; repository code
still needs to be trusted before creating the Codespace.

Built-in AI features, including GitHub Copilot, are disabled by default with
`chat.disableAIFeatures`. Set it to `false` in `settings` or in the editor to
enable them explicitly.

The provider includes Czech, German, Spanish, French, Italian, Japanese, Korean,
Polish, Brazilian Portuguese, Russian, Turkish, Simplified Chinese, and Traditional
Chinese language packs. They are installed locally before the IDE starts, so
startup does not need the extension marketplace for translations. The interface
uses the browser language unless a display language has been selected manually
with **Configure Display Language**. English is the fallback for unavailable
languages and untranslated messages. Language pack versions are pinned separately
from code-server because their release schedules differ.

Both extension installation and the IDE server run with telemetry disabled.
Preparation sets `telemetry.telemetryLevel` to `off`, including on resume.
Third-party extensions can have independent telemetry controls; consult their
documentation when installing them. These editor settings do not restrict network
access by workspace programs or extensions.

## SSH access

Use **Codespace: Copy SSH Command** in the **Codespace Ports** view or command
palette. Run the command on your local computer. The [SSH guide](../../docs/ssh.md)
also covers SFTP, desktop editors, port forwarding, and connection variables.

## Development

Run `make -C providers/vscode check` for focused validation. See the [provider
development guide](../DEVELOPMENT.md) for build, image, and publishing details.
