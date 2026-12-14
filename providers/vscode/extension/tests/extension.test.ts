// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

import assert from "node:assert/strict";
import { registerHooks } from "node:module";
import { readdir, readFile } from "node:fs/promises";
import { resolve } from "node:path";
import { it } from "node:test";
import type * as vscode from "vscode";
import { EndpointClient, type Endpoint } from "../src/cli.js";
import { readSSHConnection, sshCommand } from "../src/connection.js";

const root = resolve(__dirname, "..");

it("declares the ports view and validates its localized welcome message", async () => {
  const manifest = JSON.parse(
    await readFile(resolve(root, "package.json"), "utf8"),
  );
  const welcome = manifest.contributes.viewsWelcome.find(
    (item: { view: string }) => item.view === "giteaCodespace.ports",
  );
  assert.match(welcome.contents, /^%[^%]+%$/);
  for (const name of (await readdir(root)).filter((name) =>
    /^package\.nls.*\.json$/.test(name),
  )) {
    const messages = JSON.parse(await readFile(resolve(root, name), "utf8"));
    const text = messages[welcome.contents.slice(1, -1)];
    assert.match(text, /command:giteaCodespace\.ports\.add/);
  }
});

it("builds a standard SSH command from the workspace connection", () => {
  const environment = {
    CODESPACE_SSH_HOST: "ssh.example.com",
    CODESPACE_SSH_PORT: "2222",
    CODESPACE_SSH_USER: "cs-933ef4a9-54c7-4f36-aad9-32ea72c4c986",
  };
  const connection = readSSHConnection(environment);
  assert.deepEqual(connection, {
    host: "ssh.example.com",
    port: 2222,
    user: environment.CODESPACE_SSH_USER,
  });
  assert.equal(
    sshCommand(connection!),
    "ssh -p 2222 -l cs-933ef4a9-54c7-4f36-aad9-32ea72c4c986 ssh.example.com",
  );
  assert.equal(readSSHConnection({}), null);
});

it("keeps port actions usable when refresh fails", async (t) => {
  const commands = new Map<string, (...args: unknown[]) => unknown>();
  const disposable = { dispose() {} };
  let opened = "";
  let copied = "";
  let input: string | undefined = "Renamed";
  let failed = false;
  let tree: vscode.TreeDataProvider<vscode.TreeItem>;
  const view = {
    ...disposable,
    visible: true,
    message: undefined as string | undefined,
    onDidChangeVisibility: () => disposable,
  };
  const endpoint: Endpoint = {
    id: "app-3000",
    port: 3000,
    label: "App",
    visibility: "public",
    url: "https://app.example.test/",
    open_url: "https://workspace.example.test/.gitea-codespace/ports/app-3000",
  };
  let endpoints = [{ ...endpoint }];
  const api = {
    Uri: { parse: (value: string) => value },
    TreeItem: class {
      description = "";
      id = "";
      contextValue = "";
      iconPath: unknown;
      tooltip = "";
      constructor(readonly label: string) {}
    },
    ThemeIcon: class {
      constructor(readonly id: string) {}
    },
    TreeItemCollapsibleState: { None: 0 },
    EventEmitter: class {
      event = () => disposable;
      fire() {}
      dispose() {}
    },
    l10n: {
      t: (text: string, ...args: unknown[]) =>
        text.replace(/\{(\d+)\}/g, (_, i) => String(args[Number(i)])),
    },
    env: {
      openExternal: async (value: string) => {
        opened = value;
        return true;
      },
      clipboard: {
        writeText: async (value: string) => {
          copied = value;
        },
      },
    },
    commands: {
      executeCommand: async () => {},
      registerCommand: (
        name: string,
        handler: (...args: unknown[]) => unknown,
      ) => {
        commands.set(name, handler);
        return disposable;
      },
    },
    window: {
      createTreeView: (
        _id: string,
        options: { treeDataProvider: typeof tree },
      ) => {
        tree = options.treeDataProvider;
        return view;
      },
      onDidChangeWindowState: () => disposable,
      showInputBox: async () => input,
      showQuickPick: async () => undefined,
      showInformationMessage: async () => undefined,
      showWarningMessage: async () => undefined,
      showErrorMessage: async () => undefined,
    },
  };
  const key = Symbol.for("codespace.test.vscode");
  Object.defineProperty(globalThis, key, { value: api, configurable: true });
  const hooks = registerHooks({
    resolve(specifier, context, next) {
      return specifier === "vscode"
        ? { url: "codespace-test:vscode", shortCircuit: true }
        : next(specifier, context);
    },
    load(url, context, next) {
      return url === "codespace-test:vscode"
        ? {
            format: "commonjs",
            source:
              'module.exports = globalThis[Symbol.for("codespace.test.vscode")]',
            shortCircuit: true,
          }
        : next(url, context);
    },
  });
  t.after(() => {
    hooks.deregister();
    Reflect.deleteProperty(globalThis, key);
  });
  t.mock.method(EndpointClient.prototype, "list", async () => {
    if (failed) throw new Error("Ports unavailable");
    return endpoints.map((item) => ({ ...item }));
  });
  const set = t.mock.method(
    EndpointClient.prototype,
    "set",
    async (item: Endpoint) => {
      endpoints = [{ ...item }];
      return endpoints;
    },
  );
  const { registerPorts } = await import("../src/ports-view.js");
  const context = { subscriptions: [] } as unknown as vscode.ExtensionContext;
  registerPorts(context, {
    appendLine() {},
  } as unknown as vscode.OutputChannel);
  await new Promise<void>((resolve) => setImmediate(resolve));

  const oldItems = (await tree!.getChildren!())!;
  await commands.get("giteaCodespace.ports.open")!(oldItems[0]);
  assert.equal(opened, endpoint.open_url);
  await commands.get("giteaCodespace.ports.copy")!(oldItems[0]);
  assert.equal(copied, endpoint.open_url);
  await commands.get("giteaCodespace.ports.copyPublic")!(oldItems[0]);
  assert.equal(copied, endpoint.url);

  failed = true;
  await commands.get("giteaCodespace.ports.refresh")!();
  assert.equal(await tree!.getChildren!(), oldItems);
  assert.match(view.message!, /out of date/);

  failed = false;
  await commands.get("giteaCodespace.ports.rename")!(oldItems[0]);
  assert.equal((await tree!.getChildren!())![0].label, "Renamed");
  input = undefined;
  await commands.get("giteaCodespace.ports.rename")!(oldItems[0]);
  assert.equal(set.mock.callCount(), 1);
});
