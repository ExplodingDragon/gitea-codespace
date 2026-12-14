// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

import * as vscode from "vscode";
import {
  EndpointClient,
  type Endpoint,
  type EndpointVisibility,
} from "./cli.js";
import { showOperationError } from "./errors.js";

class PortItem extends vscode.TreeItem {
  constructor(readonly endpoint: Endpoint) {
    super(
      endpoint.label || String(endpoint.port),
      vscode.TreeItemCollapsibleState.None,
    );
    this.description = `${endpoint.port} · ${visibilityLabel(endpoint.visibility)}`;
    this.id = endpoint.id;
    this.contextValue =
      endpoint.visibility === "public"
        ? "codespacePortPublic"
        : "codespacePort";
    this.iconPath = new vscode.ThemeIcon(
      endpoint.visibility === "public" ? "globe" : "lock",
    );
    this.tooltip = `${endpoint.label} (${endpoint.id})\n${endpoint.open_url}`;
  }
}

export function registerPorts(
  context: vscode.ExtensionContext,
  output: vscode.OutputChannel,
): void {
  const client = new EndpointClient((message) => output.appendLine(message));
  const changes = new vscode.EventEmitter<void>();
  let items: PortItem[] = [];
  let busy = false;
  let disposed = false;
  let loading: Promise<void> | undefined;
  const view = vscode.window.createTreeView<PortItem>("giteaCodespace.ports", {
    treeDataProvider: {
      onDidChangeTreeData: changes.event,
      getTreeItem: (item) => item,
      getChildren: () => items,
    },
  });
  view.message = vscode.l10n.t("Loading ports...");

  const display = (endpoints: Endpoint[]) => {
    items = endpoints
      .sort((a, b) => a.port - b.port || a.id.localeCompare(b.id))
      .map((endpoint) => new PortItem(endpoint));
    view.message = undefined;
    changes.fire();
  };

  const load = (): Promise<void> => {
    if (loading) return loading;
    loading = (async () => {
      try {
        const endpoints = await client.list();
        if (disposed) return;
        display(endpoints);
      } catch (error) {
        if (disposed) return;
        view.message = vscode.l10n.t(
          "Port status is out of date. Refresh to continue.",
        );
        throw error;
      } finally {
        loading = undefined;
      }
    })();
    return loading;
  };

  const refresh = async (notify = false) => {
    if (busy || disposed) return;
    try {
      await load();
    } catch (error) {
      if (notify)
        showOperationError(
          output,
          vscode.l10n.t("Could not refresh ports"),
          error,
        );
      else output.appendLine(String(error));
    }
  };

  const selectEndpoint = async (id?: string): Promise<Endpoint | undefined> => {
    await load();
    if (id !== undefined) {
      const endpoint = items.find((item) => item.endpoint.id === id)?.endpoint;
      if (!endpoint)
        throw new Error(
          vscode.l10n.t(
            "Port {0} is no longer published. Refresh and select it again.",
            id,
          ),
        );
      return endpoint;
    }
    if (items.length === 0) {
      void vscode.window.showInformationMessage(
        vscode.l10n.t("No ports are published"),
      );
      return;
    }
    return (
      await vscode.window.showQuickPick(
        items.map(({ endpoint }) => ({
          label: endpoint.label,
          description: `${endpoint.port} · ${visibilityLabel(endpoint.visibility)}`,
          detail: endpoint.id,
          endpoint,
        })),
        { title: vscode.l10n.t("Select a port") },
      )
    )?.endpoint;
  };

  const run =
    (operation: (item?: PortItem) => Promise<Endpoint[] | undefined>) =>
    async (item?: PortItem) => {
      if (busy || disposed) return;
      busy = true;
      try {
        await vscode.commands.executeCommand(
          "setContext",
          "giteaCodespace.portsBusy",
          true,
        );
        await loading;
        const updated = await operation(item);
        if (updated && !disposed) display(updated);
      } catch (error) {
        if (!disposed)
          showOperationError(
            output,
            vscode.l10n.t("Codespace port operation failed"),
            error,
          );
        // A failed reply does not prove the endpoint declaration was unchanged.
        try {
          await load();
        } catch (error) {
          output.appendLine(String(error));
        }
      } finally {
        busy = false;
        await vscode.commands.executeCommand(
          "setContext",
          "giteaCodespace.portsBusy",
          false,
        );
      }
    };

  context.subscriptions.push(
    {
      dispose() {
        disposed = true;
        client.dispose();
      },
    },
    changes,
    view,
    view.onDidChangeVisibility((event) => {
      if (event.visible) void refresh();
    }),
    vscode.window.onDidChangeWindowState((state) => {
      if (state.focused && view.visible) void refresh();
    }),
    vscode.commands.registerCommand("giteaCodespace.ports.refresh", () =>
      refresh(true),
    ),
    vscode.commands.registerCommand(
      "giteaCodespace.ports.add",
      run(async () => {
        const port = await readPort();
        if (port === undefined) return;
        const label = await vscode.window.showInputBox({
          title: vscode.l10n.t("Publish port"),
          prompt: vscode.l10n.t("Port label"),
          value: String(port),
          validateInput: validateLabel,
        });
        if (label === undefined) return;
        const visibility = await selectVisibility();
        if (visibility)
          return client.set({ port, label: label.trim(), visibility });
      }),
    ),
    vscode.commands.registerCommand(
      "giteaCodespace.ports.remove",
      run(async (item) => {
        const endpoint = await selectEndpoint(item?.endpoint.id);
        if (!endpoint) return;
        const confirmed = await vscode.window.showWarningMessage(
          vscode.l10n.t(
            "Unpublish port {0}? This removes its Codespace publication and does not stop the application.",
            endpoint.port,
          ),
          { modal: true },
          vscode.l10n.t("Unpublish port"),
        );
        if (confirmed) return client.delete(endpoint.id);
      }),
    ),
  );
  for (const field of ["label", "visibility"] as const) {
    context.subscriptions.push(
      vscode.commands.registerCommand(
        `giteaCodespace.ports.${field === "label" ? "rename" : "visibility"}`,
        run(async (item) => {
          const endpoint = await selectEndpoint(item?.endpoint.id);
          if (!endpoint) return;
          const value =
            field === "label"
              ? await vscode.window.showInputBox({
                  title: vscode.l10n.t("Rename port"),
                  prompt: vscode.l10n.t("Port label"),
                  value: endpoint.label,
                  validateInput: validateLabel,
                })
              : await selectVisibility(endpoint.visibility);
          if (value === undefined) return;
          // Preserve fields that may have changed while the input was open.
          const current = await selectEndpoint(endpoint.id);
          if (current)
            return client.set(
              field === "label"
                ? { ...current, label: value.trim() }
                : { ...current, visibility: value as EndpointVisibility },
            );
        }),
      ),
    );
  }
  for (const action of ["open", "copy", "copyPublic"] as const) {
    context.subscriptions.push(
      vscode.commands.registerCommand(
        `giteaCodespace.ports.${action}`,
        async (item?: PortItem) => {
          try {
            const endpoint = item?.endpoint ?? (await selectEndpoint());
            if (!endpoint) return;
            if (action === "copyPublic" && endpoint.visibility !== "public") {
              throw new Error(vscode.l10n.t("This port is private"));
            }
            const address =
              action === "copyPublic" ? endpoint.url : endpoint.open_url;
            if (!address)
              throw new Error(vscode.l10n.t("Port address is not available"));
            if (action === "open")
              await vscode.env.openExternal(vscode.Uri.parse(address));
            else await vscode.env.clipboard.writeText(address);
          } catch (error) {
            showOperationError(
              output,
              vscode.l10n.t("Could not open or copy port address"),
              error,
            );
          }
        },
      ),
    );
  }
  void refresh();
}

async function readPort(): Promise<number | undefined> {
  const value = await vscode.window.showInputBox({
    title: vscode.l10n.t("Publish port"),
    prompt: vscode.l10n.t("Port number"),
    validateInput: (input) => {
      const port = Number(input);
      return Number.isInteger(port) && port >= 1 && port <= 65535
        ? undefined
        : vscode.l10n.t("Enter a number between 1 and 65535");
    },
  });
  return value === undefined ? undefined : Number(value);
}

async function selectVisibility(
  current?: EndpointVisibility,
): Promise<EndpointVisibility | undefined> {
  const choices = (["authenticated", "public"] as const).map((value) => ({
    label: visibilityLabel(value),
    value,
    description: value === current ? vscode.l10n.t("Current") : undefined,
  }));
  choices.sort(
    (a, b) => Number(b.value === current) - Number(a.value === current),
  );
  return (
    await vscode.window.showQuickPick(choices, {
      title: vscode.l10n.t("Change visibility"),
    })
  )?.value;
}

function visibilityLabel(visibility: EndpointVisibility): string {
  return visibility === "public"
    ? vscode.l10n.t("Public")
    : vscode.l10n.t("Authenticated");
}

function validateLabel(value: string): string | undefined {
  const label = value.trim();
  if (!label || [...label].length > 64 || /[\p{Cc}<>]/u.test(label))
    return vscode.l10n.t(
      "Enter a label of 1 to 64 characters without control characters or angle brackets",
    );
  return undefined;
}
