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

## Use GPU acceleration

Selkies automatically selects a GPU by default and can start a software desktop
when hardware rendering is unavailable. [Map the GPU into the Dev Container](../../charts/gitea-codespace/README.md#map-native-devices)
and give `remoteUser` read and write access to its render node. The bundled
display server uses the container's GBM and EGL drivers. Install matching GLX
libraries for X11 OpenGL applications and a Vulkan driver for Vulkan applications.
If the image provides Mesa's EGL library without its vendor file, the provider
supplies the missing registration for this session.

Leave `settings.auto-gpu` at `true` to select the first visible DRM render node,
or set it to `false` to disable automatic selection. To pick a GPU, use a
Selkies selector such as `intel`, `amd`, `nvidia`, or a PCI vendor ID. On ARM64
boards, select by device tree or by the kernel driver reported in `/sys/class/drm`:

| GPU | Example `auto-gpu` values |
| --- | --- |
| Arm Mali | `mali`, `panfrost`, `panthor`, `lima` |
| Qualcomm Adreno | `adreno`, `qcom`, `msm` |
| Broadcom VideoCore | `videocore`, `brcm`, `v3d` |
| Imagination PowerVR | `powervr`, `img` |

For example, `"settings": {"auto-gpu": "panthor"}` selects a node driven by
Panthor. If the container cannot see the device identity in sysfs, specify
`"render-dri": "/dev/dri/renderD129"` in `settings` instead. An explicit node
takes precedence. A board exposing only `/dev/mali0` needs a DRM driver to
provide the render node Selkies uses.

Video encoding is separate from rendering. `encode-dri` selects the encoder
device. On boards without a compatible VA-API or NVENC encoder, `"use-cpu": true`
keeps GPU rendering while encoding the stream in software.

When the first browser connects, the default `run-after-connect` hook logs a
`webide.gpu` event with the selected node, kernel driver, GL vendor, Mesa
rendering path and whether Selkies' renderer initialized with acceleration.
To check an application's graphics stack, run `glxinfo -B` and
`vulkaninfo --summary` in a terminal on the Selkies desktop. If Blender fails
with Vulkan, try `blender --gpu-backend opengl` to isolate the backend issue.
