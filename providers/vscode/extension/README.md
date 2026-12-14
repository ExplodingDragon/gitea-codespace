# Gitea Codespace

This extension adds a **Codespace Ports** view to the browser IDE. Use it to
publish and open an application port, copy its address, change its name or access
level, and stop publishing it. These actions are also available in the command palette.
The port list refreshes when opened or when the editor regains focus; a failed
refresh keeps the previous list and marks its status as out of date.
Open and copy actions use the workspace opening address, so private ports reuse
the browser's workspace session. To share a public port directly, choose
**Codespace: Copy Public Address** from its context menu.

Use **Codespace: Copy SSH Command** in the view toolbar to connect from your
local computer. Codespace installs and updates the extension automatically.
