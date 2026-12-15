# Selkies Web IDE provider

Select `ghcr.io/explodingdragon/gitea-codespace-web-ide-selkies:latest` as the
Web IDE image in an environment template. Leave the options empty to start the
built-in Selkies desktop. Open the Web IDE from Gitea: the Gateway authenticates
the browser and forwards HTTP and WebSocket traffic to the same loopback
listener. Keep that listener private because Selkies uses the Gateway login.

Use a [glibc Dev Container](../README.md#official-providers) with a writable home
for `remoteUser`. The provider ships the extracted AppImage, including the
display server and desktop, so it runs without a FUSE mount. Install the GUI
applications and fonts you need in the Dev Container. They use the same home
and XDG configuration as the remote user in a terminal.

If the image starts systemd as PID 1, use `"overrideCommand": false` and
`"init": false` to preserve its entrypoint. Selkies runs as the remote user
alongside systemd and manages its own graphical session.

## Choose a desktop or application

Set `session` in the template options or in `customizations.selkies` in
`.devcontainer/devcontainer.json`. The repository overrides the template's
session and any matching settings; other template settings still apply.

- `"builtin"` starts the bundled desktop.
- `"xfce"` selects the installed `xfce.desktop` session. Use the name of an
  entry in `xsessions`, or in `wayland-sessions` with `"wayland": true` in
  `settings`.
- `["idea", "."]` opens the repository in a graphical application installed
  in the Dev Container. Each argument is passed literally, with the workspace
  as the working directory. Use a foreground command so Selkies can track the
  application's lifetime.

For example, to open the repository in IDEA and adjust the stream:

```json
{
  "customizations": {
    "selkies": {
      "session": ["idea", "."],
      "settings": {
        "framerate": "30,8-60",
        "video-bitrate": 4000,
        "audio-enabled": true
      }
    }
  }
}
```

Use [Selkies option names](https://github.com/selkies-project/selkies/blob/2.3.0/docs/settings.md)
without the leading `--` and supply strings, numbers, or booleans. The provider
manages listener, authentication, transport, session selection, and user
directory settings to keep the session accessible through the Gateway.
