// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

import { execFile } from "node:child_process";
import { promisify } from "node:util";

const execFileAsync = promisify(execFile);
const endpointCLI = "/usr/local/bin/gitea-codespace-endpoint";

export type EndpointVisibility = "authenticated" | "public";

export interface Endpoint {
  id: string;
  port: number;
  label: string;
  visibility: EndpointVisibility;
  url: string;
  open_url: string;
}

export type EndpointInput = Pick<Endpoint, "port" | "label" | "visibility"> & {
  id?: string;
};

interface EndpointList {
  version: number;
  endpoints: unknown;
}

export function parseEndpointList(output: string): Endpoint[] {
  let document: EndpointList;
  try {
    document = JSON.parse(output) as EndpointList;
  } catch {
    throw new Error("The Codespace endpoint command returned invalid JSON");
  }
  if (
    !document ||
    document.version !== 1 ||
    !Array.isArray(document.endpoints)
  ) {
    throw new Error(
      "The Codespace endpoint command returned an unsupported response",
    );
  }
  const ids = new Set<string>();
  return document.endpoints.map((value) => {
    if (!value || typeof value !== "object") {
      throw new Error(
        "The Codespace endpoint command returned an invalid endpoint",
      );
    }
    const endpoint = value as Partial<Endpoint>;
    const port = endpoint.port;
    if (
      typeof port !== "number" ||
      !Number.isInteger(port) ||
      port < 1 ||
      port > 65535 ||
      typeof endpoint.id !== "string" ||
      !endpoint.id ||
      typeof endpoint.label !== "string" ||
      !validAddress(endpoint.url) ||
      !validAddress(endpoint.open_url) ||
      (endpoint.visibility !== "authenticated" &&
        endpoint.visibility !== "public")
    ) {
      throw new Error(
        "The Codespace endpoint command returned an invalid endpoint",
      );
    }
    if (ids.has(endpoint.id)) {
      throw new Error(
        `The Codespace endpoint command returned duplicate ID ${endpoint.id}`,
      );
    }
    ids.add(endpoint.id);
    return endpoint as Endpoint;
  });
}

function validAddress(value: unknown): value is string {
  if (value === "") return true;
  if (typeof value !== "string") return false;
  try {
    const url = new URL(value);
    return (
      (url.protocol === "https:" || url.protocol === "http:") &&
      !url.username &&
      !url.password
    );
  } catch {
    return false;
  }
}

export class EndpointClient {
  private readonly abortController = new AbortController();

  constructor(private readonly log: (message: string) => void) {}

  dispose(): void {
    this.abortController.abort();
  }

  list(): Promise<Endpoint[]> {
    return this.run(["list"]);
  }

  set(endpoint: EndpointInput): Promise<Endpoint[]> {
    return this.run([
      "set",
      endpoint.id ?? String(endpoint.port),
      "--label",
      endpoint.label,
      `--public=${endpoint.visibility === "public"}`,
    ]);
  }

  delete(id: string): Promise<Endpoint[]> {
    return this.run(["delete", id]);
  }

  private async run(args: string[]): Promise<Endpoint[]> {
    const argv = [...args, "--format", "json"];
    const command = argv.map(shellQuote).join(" ");
    this.log(`$ ${endpointCLI} ${command}`);
    try {
      const { stdout, stderr } = await execFileAsync(endpointCLI, argv, {
        encoding: "utf8",
        signal: this.abortController.signal,
        timeout: 5000,
        maxBuffer: 1024 * 1024,
      });
      if (stderr.trim()) this.log(stderr.trimEnd());
      return parseEndpointList(stdout);
    } catch (error) {
      const stderr = (error as { stderr?: unknown } | null)?.stderr;
      const detail =
        typeof stderr === "string" && stderr.trim()
          ? stderr.trim()
          : error instanceof Error
            ? error.message
            : String(error);
      const message = `${command}: ${detail}`;
      this.log(message);
      throw new Error(message, { cause: error });
    }
  }
}

function shellQuote(value: string): string {
  return /^[A-Za-z0-9_./:@+-]+$/.test(value)
    ? value
    : `'${value.replaceAll("'", "'\\''")}'`;
}
