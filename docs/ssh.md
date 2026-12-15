# Connect over SSH

The Codespace page in Gitea shows the SSH connection details. The bundled
VS Code extension provides **Codespace: Copy SSH Command** in the
**Codespace Ports** view.
DeepSeek Harness provides it through **Codespace → Connection help**.
Run the copied command on your local computer with an SSH key registered in Gitea.
Use the SSH username shown for this Codespace: it tells Gateway which workspace
to open. Inside the workspace, commands run as the Dev Container's remote user.

## Connection information inside the Dev Container

The platform supplies these variables to SSH sessions, Web IDE processes,
lifecycle commands, login shells, and systemd system services:

| Variable | Value |
| --- | --- |
| `CODESPACE_SSH_HOST` | Public Gateway DNS name, without a scheme or port |
| `CODESPACE_SSH_PORT` | Public SSH port as a decimal number |
| `CODESPACE_SSH_USER` | The SSH username assigned by the Codespace platform |
| `CODESPACE_WEB_URL` | Workspace base URL on Gateway, including the scheme and trailing slash |

Scripts can use these values to generate connection instructions without
asking users to enter the address again. For [application port addresses](ports.md),
use `gitea-codespace-endpoint list`. A shell that does not read login profiles
can load the same environment:

```sh
. /var/lib/gitea-codespace/environment/env.sh
```

This file also contains access credentials; source it rather than printing or
publishing its contents. System services receive the corresponding
`systemd.env` through the platform's service configuration.

The values come from the site's Gateway when the Runtime Pod is created and
take precedence over secrets with the same names. After an operator changes
the public address, stop and resume the Codespace to refresh them.

## Reuse a local SSH configuration

Use the host, port, and user shown by Gitea or the IDE to create a local
`~/.ssh/config` entry. Replace the example values:

```sshconfig
Host my-codespace
    HostName ssh.example.com
    Port 2222
    User cs-933ef4a9-54c7-4f36-aad9-32ea72c4c986
    ServerAliveInterval 30
    ServerAliveCountMax 3
```

Gateway applies its SSH session idle timeout to shells and port-forwarding
sessions alike. Keeping a listener open does not count as activity. The
keepalive requests keep an otherwise idle tunnel active and let the client
detect an unresponsive connection; they do not reconnect a closed session.
Choose an interval shorter than the Gateway's configured SSH idle timeout.

That entry works with ordinary SSH clients and desktop editors supporting
Remote SSH. From your local computer:

| Task | Command |
| --- | --- |
| Open a shell | `ssh my-codespace` |
| Transfer files | `sftp my-codespace` |
| Reach Dev Container port 8080 locally | `ssh -NT -L 127.0.0.1:8080:127.0.0.1:8080 my-codespace` |
| Reach local port 3000 from the Dev Container | `ssh -NT -R 127.0.0.1:3000:127.0.0.1:3000 my-codespace` |
