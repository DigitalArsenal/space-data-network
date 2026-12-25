#!/usr/bin/env node
// Generate node-internal publication bindings, and the sdn-js readers of them, with the pinned wasm compiler.
import { promises as fs } from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { FlatcRunner } from "flatc-wasm";

const root = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");
const base = path.join(root, "sdn-server/internal/publicationstate");
const flatc = await FlatcRunner.init();
flatc.Module.FS.mkdirTree("/schema");
flatc.Module.FS.mkdirTree("/out");
// Each schema and the Go package (its namespace) it generates.
for (const [schema, pkg] of [["PublicationState.fbs", "pst"], ["PublicationMark.fbs", "pmk"]]) {
  flatc.Module.FS.writeFile(`/schema/${schema}`, await fs.readFile(path.join(base, "schema", schema), "utf8"));
  const result = flatc.runCommand(["--preserve-case", "--go", "--gen-object-api", "-o", "/out", `/schema/${schema}`]);
  if (result.code !== 0 || (result.stderr || "").includes("error:")) {
    throw new Error(result.stderr || result.stdout);
  }
  await fs.mkdir(path.join(base, pkg), { recursive: true });
  for (const file of flatc.Module.FS.readdir(`/out/${pkg}`)) {
    if (!file.endsWith(".go")) continue;
    const source = flatc.Module.FS.readFile(`/out/${pkg}/${file}`, { encoding: "utf8" });
    await fs.writeFile(path.join(base, pkg, file), source.replace(/[ \t]+$/gm, "").replace(/\n+$/u, "\n"));
  }
}
// The TypeScript readers of PublicationState.fbs: sdn-js reads a published shard's index (ExportIndex) with them.
const client = path.join(root, "sdn-js/src/publication-state/generated");
flatc.Module.FS.mkdirTree("/ts");
const ts = flatc.runCommand(["--preserve-case", "--ts", "-o", "/ts", "/schema/PublicationState.fbs"]);
if (ts.code !== 0 || (ts.stderr || "").includes("error:")) throw new Error(ts.stderr || ts.stdout);
await fs.mkdir(path.join(client, "pst"), { recursive: true });
for (const file of flatc.Module.FS.readdir("/ts/pst").filter((name) => name.endsWith(".ts"))) {
  const source = flatc.Module.FS.readFile(`/ts/pst/${file}`, { encoding: "utf8" });
  // The generated union readers import more than they use, which sdn-js's compiler settings refuse.
  await fs.writeFile(path.join(client, "pst", file), `// @ts-nocheck\n${source.replace(/[ \t]+$/gm, "").replace(/\n+$/u, "\n")}`);
}
console.log("Generated publication state Go bindings and their sdn-js readers.");
