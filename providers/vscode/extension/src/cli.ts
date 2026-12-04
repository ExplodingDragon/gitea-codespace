// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

import { execFile } from "node:child_process";
import { constants } from "node:fs";
import { access } from "node:fs/promises";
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

export class RuntimeCommand {
  private readonly abortController = new AbortController();

  constructor(
    private readonly file: string,
    private readonly timeout: number,
    private readonly log: (message: string) => void,
  ) {}

  async available(): Promise<boolean> {
    try {
      await access(this.file, constants.X_OK);
      return true;
    } catch (error) {
      const code = (error as NodeJS.ErrnoException).code;
      if (code === "ENOENT" || code === "EACCES") return false;
      throw error;
    }
  }

  dispose(): void {
    this.abortController.abort();
  }

  protected async run(
    arguments_: string[],
  ): Promise<{ stdout: string; stderr: string }> {
    this.log(`$ ${this.file} ${arguments_.map(shellQuote).join(" ")}`);
    try {
      const result = await execFileAsync(this.file, arguments_, {
        encoding: "utf8",
        signal: this.abortController.signal,
        timeout: this.timeout,
        maxBuffer: 1024 * 1024,
      });
      if (result.stderr.trim()) this.log(result.stderr.trimEnd());
      return result;
    } catch (error) {
      const stderr = (error as { stderr?: unknown } | null)?.stderr;
      const detail =
        typeof stderr === "string" && stderr.trim()
          ? stderr.trim()
          : error instanceof Error
            ? error.message
            : String(error);
      const message = `${arguments_.map(shellQuote).join(" ")}: ${detail}`;
      this.log(message);
      throw new Error(message, { cause: error });
    }
  }
}

export class EndpointClient extends RuntimeCommand {
  constructor(log: (message: string) => void) {
    super(endpointCLI, 5000, log);
  }

  async list(): Promise<Endpoint[]> {
    const { stdout } = await this.run(["list", "--format", "json"]);
    return parseEndpointList(stdout);
  }

  async set(endpoint: EndpointInput): Promise<Endpoint[]> {
    const arguments_ = [
      "set",
      endpoint.id ?? String(endpoint.port),
      "--label",
      endpoint.label,
      `--public=${endpoint.visibility === "public"}`,
      "--format",
      "json",
    ];
    return parseEndpointList((await this.run(arguments_)).stdout);
  }

  async delete(id: string): Promise<Endpoint[]> {
    return parseEndpointList(
      (await this.run(["delete", id, "--format", "json"])).stdout,
    );
  }
}

function shellQuote(value: string): string {
  return /^[A-Za-z0-9_./:@+-]+$/.test(value)
    ? value
    : `'${value.replaceAll("'", "'\\''")}'`;
}
