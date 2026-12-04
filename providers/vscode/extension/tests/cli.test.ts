// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

import assert from "node:assert/strict";
import { describe, it } from "node:test";
import { parseEndpointList, RuntimeCommand } from "../src/cli.js";

describe("Codespace endpoint CLI adapter", () => {
  it("preserves endpoint identities and opening addresses for shared ports", () => {
    const endpoints = ["app-3000", "docs-3000"].map((id) => ({
      id,
      port: 3000,
      label: id,
      visibility: "public",
      url: `https://${id}-workspace.example.test/`,
      open_url: `https://workspace.example.test/.gitea-codespace/ports/${id}`,
    }));
    assert.deepEqual(
      parseEndpointList(JSON.stringify({ version: 1, endpoints })),
      endpoints,
    );
    assert.throws(() => parseEndpointList("null"), /unsupported response/);
    assert.throws(() => parseEndpointList('{"version":2,"endpoints":[]}'));
    assert.throws(() =>
      parseEndpointList(
        JSON.stringify({ version: 1, endpoints: [endpoints[0], endpoints[0]] }),
      ),
    );
  });

  it("reports command stderr and retains the process failure", async () => {
    class Command extends RuntimeCommand {
      execute() {
        return this.run([
          "-e",
          "process.stderr.write('runtime unavailable'); process.exit(1)",
        ]);
      }
    }
    const messages: string[] = [];
    const command = new Command(process.execPath, 5000, (message) =>
      messages.push(message),
    );
    try {
      await assert.rejects(command.execute(), (error: Error) => {
        assert.match(error.message, /: runtime unavailable$/);
        assert.ok(error.cause instanceof Error);
        assert.equal(messages.at(-1), error.message);
        return true;
      });
    } finally {
      command.dispose();
    }
  });
});
