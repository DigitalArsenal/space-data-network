// Local convenience wrapper for a producer's stream + bare SDK INGQ outputs.
// The CLI receives only the standard source fields. It checks the exact
// stream digest again at ingest, after any intervening file replacement.
import { createHash, randomUUID } from "node:crypto";
import { existsSync, readFileSync, renameSync, unlinkSync, writeFileSync } from "node:fs";
import { createRequire } from "node:module";
import { resolve } from "node:path";
import { pathToFileURL } from "node:url";

import { setTimeout as delay } from "node:timers/promises";

const [binary, ...options] = process.argv.slice(2);
if (!binary) throw Error("Expected the stage-publications executable path");
const resolveFrom = createRequire(resolve(process.env.SDN_MODULES_ROOT ?? ".", "package.json"));
const { decodeIngestRequest } = await import(
  pathToFileURL(resolveFrom.resolve("space-data-module-sdk/runtime-contracts"))
);
const append = binary === "--append" ? resolve(options.shift(), "inbox") : null;
const args = [];
for (let i = 0; i < options.length; i++) {
  if (options[i] === "-asset") {
    args.push("-asset", resolve(options[++i]));
    continue;
  }
  if (options[i] !== "--feed") {
    args.push(options[i]);
    continue;
  }
  const stream = resolve(options[++i]),
    request = options[++i];
  const { schema, tags, provenance: p } = decodeIngestRequest(readFileSync(request));
  const bytes = readFileSync(stream);
  let count = 0;
  for (let at = 0; at < bytes.length; count++) {
    const size = bytes.readUInt32LE(at);
    at += size + 4;
    if (!size || at > bytes.length) throw Error("Invalid SDS framing in " + stream);
  }
  if (
    !p ||
    !p.retrievedMs ||
    !tags.batchId ||
    tags.contentKeyId ||
    p.normalizedCount !== count ||
    createHash("sha256").update(bytes).digest("hex") !== p.normalizedSha256
  ) {
    throw Error("Expected unencrypted SDS records matching SDK provenance in " + request);
  }
  args.push(
    "-stream",
    stream,
    "-schema",
    schema.replace(/\.fbs$/, ""),
    "-provider",
    tags.providerId,
    "-source",
    tags.sourceName,
    "-batch",
    tags.batchId,
    "-normalized",
    p.normalizedSha256,
    "-url",
    tags.sourceUrl || p.sourceUrl,
    ...(p.etag ? ["-etag", p.etag] : []),
    ...(p.lastModified ? ["-last-modified", p.lastModified] : []),
    "-retrieved",
    new Date(p.retrievedMs).toISOString(),
    "-raw-sha256",
    p.sourceSha256,
    "-parser",
    p.parserVersion || p.parser,
    "-license",
    tags.license,
    "-license-url",
    tags.licenseUrl,
    "-citation",
    tags.citation,
    "-share-alike",
    String(tags.shareAlike),
  );
}
if (!append) {
  const cmd = resolve(binary);
  process.execve(cmd, [cmd, ...args], process.env);
} else {
  if (!existsSync(append)) throw Error("Start the host with -reload before appending");
  if (!args.length || args.some((arg) => arg.includes("\0"))) throw Error("Invalid CLI arguments");
  const path = resolve(append, randomUUID() + ".args");
  writeFileSync(path + ".tmp", args.join("\0") + "\0", { mode: 0o600, flag: "wx" });
  renameSync(path + ".tmp", path);
  const deadline = Date.now() + 180_000;
  while (!existsSync(path + ".result")) {
    if (Date.now() > deadline) throw Error("Timed out awaiting stage result in " + append);
    await delay(125);
  }
  const status = readFileSync(path + ".result", "utf8");
  unlinkSync(path + ".result");
  if (status !== "ok") throw Error(status);
  console.log("Staged by", readFileSync(resolve(append, "..", "peer-id"), "utf8").trim());
}
