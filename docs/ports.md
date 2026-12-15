# Publish application ports

Start your HTTP service, then use **Codespace Ports** in VS Code or the
**Codespace** page in DeepSeek Harness. Publishing a port makes a running
service reachable through Gateway. Unpublishing it leaves the service running.

## Open or share a service

New ports require authentication. Open a port in the IDE or copy its opening
address to reuse the browser's workspace session. Each private port also has
its own session. If neither session is valid, opening the link in a browser
sends you to Gitea to sign in. A new route can take a moment to reach Gateway;
retry the opening address if the port is not yet available.

Public ports allow access without signing in. For a service you intend to share
publicly, select public visibility and copy the **public address**. This direct
address goes to the application. Changing the port back to private restores the
Gateway authentication requirement.

## Manage ports from the primary Dev Container

```sh
gitea-codespace-endpoint list
gitea-codespace-endpoint set 3000 --label "Web application"
gitea-codespace-endpoint url 3000
gitea-codespace-endpoint set 8080 --label "Public preview" --public
gitea-codespace-endpoint url 8080 --direct
gitea-codespace-endpoint set 8080 --public=false
gitea-codespace-endpoint delete 8080
```

`set` creates a port or updates only the flags you specify. When several Compose
services use the same port, pass the endpoint ID from `list` instead of the
ambiguous number to `set`, `url`, or `delete`.

For scripts, `list --format json` returns a `version` and an `endpoints` array.
Each entry contains `id`, `port`, `label`, `visibility` (`authenticated` or
`public`), `open_url` (the result of `url`), and `url` (the result of
`url --direct`). Both addresses are empty until available. Use `open_url` for
browser navigation and the direct `url` for sharing a public service.
