#!/usr/bin/env node
/**
 * sdn-scenario — Headless $SCN Scenario Validator, Pipeline Runner & Handoff CLI.
 *
 * Commands:
 *   sdn-scenario validate --safe <scenario.json>   Zero-execution static validation
 *   sdn-scenario --safe <scenario.json>            Shorthand for safe validation
 *   sdn-scenario run <scenario.json> [--out <dir>] Execute pipeline via WasmEdge
 *   sdn-scenario handoff <runDir> [--spec <json>] [--out <continuation.json>]
 */
import path from "node:path";
import {
  createContinuationHandoff,
  runScenarioPipeline,
  validateScenarioSafe,
} from "../src/scenario-runner.mjs";
import { readFileNoFollow } from "../src/fs-safe.mjs";

const USAGE = `sdn-scenario — Headless $SCN Scenario Orchestrator

Usage:
  sdn-scenario validate --safe <scenario.json>
  sdn-scenario --safe <scenario.json>
  sdn-scenario run <scenario.json> [--out <runDir>]
  sdn-scenario handoff <runDir> [--spec <handoff.json>] [--out <continuation.json>]
`;

function parseCli(argv) {
  const flags = {};
  const positional = [];
  for (let i = 0; i < argv.length; i++) {
    const a = argv[i];
    if (a === "--help" || a === "-h") {
      flags.help = true;
    } else if (a === "--safe") {
      flags.safe = true;
    } else if (a === "--out" || a === "--spec" || a === "--wasmedge") {
      flags[a.slice(2)] = argv[++i];
    } else {
      positional.push(a);
    }
  }
  return { flags, positional };
}

async function main() {
  const { flags, positional } = parseCli(process.argv.slice(2));
  if (flags.help || (positional.length === 0 && !flags.safe)) {
    process.stdout.write(USAGE);
    return;
  }

  let cmd = positional[0];
  let target = positional[1];
  if (flags.safe && cmd !== "validate" && cmd !== "run" && cmd !== "handoff") {
    target = cmd;
    cmd = "validate";
  }

  if (cmd === "validate") {
    if (!target) {
      throw new Error("validate requires a <scenario.json> path.");
    }
    const result = await validateScenarioSafe(path.resolve(target));
    process.stdout.write(`${JSON.stringify(result, null, 2)}\n`);
    process.exitCode = result.ok ? 0 : 1;
    return;
  }

  if (cmd === "run") {
    if (!target) {
      throw new Error("run requires a <scenario.json> path.");
    }
    const result = await runScenarioPipeline(path.resolve(target), {
      runDir: flags.out ? path.resolve(flags.out) : undefined,
      wasmEdgeBinary: flags.wasmedge,
    });
    process.stdout.write(
      `${JSON.stringify(
        {
          ok: true,
          runDir: result.runDir,
          receiptPath: result.receiptPath,
          receiptDigest: result.receipt.receiptDigest,
          deterministicDigest: result.receipt.deterministicDigest,
          steps: result.receipt.steps.length,
          outputs: result.receipt.outputs.length,
        },
        null,
        2,
      )}\n`,
    );
    return;
  }

  if (cmd === "handoff") {
    if (!target) {
      throw new Error("handoff requires a <runDir> path.");
    }
    const spec = flags.spec
      ? JSON.parse(await readFileNoFollow(path.resolve(flags.spec), "utf8"))
      : {};
    if (flags.out) spec.outputPath = path.resolve(flags.out);
    const result = await createContinuationHandoff(path.resolve(target), spec);
    process.stdout.write(
      `${JSON.stringify(
        {
          ok: true,
          scenarioId: result.scenario.scenarioId,
          scenarioDigest: result.scenarioDigest,
          provenance: result.provenance,
          checkpointSha256: result.checkpointSha256,
          stateHashSha256: result.stateHashSha256,
          outputPath: spec.outputPath ?? null,
        },
        null,
        2,
      )}\n`,
    );
    return;
  }

  throw new Error(`Unknown command: ${cmd}\n\n${USAGE}`);
}

main().catch((err) => {
  process.stderr.write(`${err?.message ?? String(err)}\n`);
  process.exit(1);
});
