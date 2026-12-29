#!/usr/bin/env node
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.
//
// SPDX-License-Identifier: MPL-2.0
// Copyright (c) 2026 Wago authors and contributors

// Refresh ../website's hardcoded performance section from benchmark results.
//
// The website intentionally ships static fallback numbers in index.html. This
// script keeps those numbers aligned with bench/out/bench.json when available
// (the same source as the SVG charts), falling back to bench/.bench-run.txt.
// It then runs the website's normal stats sync and build if npm is available.
//
// The section is rendered as a tabbed control (General / Compile / Instantiate /
// Memory / Exec): each tab sorts its payloads into grouped wago-vs-wazero rows.
// Tabs are driven by src/tabs.ts on the website side; the markup here is the
// source of truth for which benchmarks land in which tab.

import { access, readFile, writeFile } from "node:fs/promises";
import { constants } from "node:fs";
import { dirname, join, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import { spawnSync } from "node:child_process";

const __dirname = dirname(fileURLToPath(import.meta.url));
const root = resolve(__dirname, "..");
const benchJSON = resolve(process.env.WAGO_BENCH_JSON || join(root, "bench", "out", "bench.json"));
const benchFile = resolve(process.env.WAGO_BENCH_IN || join(root, "bench", ".bench-run.txt"));
const websiteDir = resolve(process.env.WAGO_WEBSITE_DIR || join(root, "..", "website"));
const indexPath = join(websiteDir, "index.html");
const requestedUpdateArch = process.env.WAGO_BENCH_UPDATE_ARCH || "";
const ENGINES = [
  { id: "railshot", label: "wago" },
  { id: "wazero", label: "wazero" },
];
const benchmarkSets = await loadBenchmarkSets();

// Row/group spec helpers. A spec is pure data (no metric access) — buildRow
// resolves it against `metrics` at render time and drops the row if a key is
// missing, so a corpus rename can't break the whole website build.
const grp = (title) => ({ group: title });
const rs = (label, sub, wagoKey, wazeroKey, winWord = "faster", kind = "ns", forcedDelta = "") =>
  ({ label, sub, wagoKey, wazeroKey, winWord, kind, forcedDelta });
const mergedExecution = (name, label) => ({
  label,
  sub: "serialize + deserialize · geometric mean",
  wagoKeys: [`Exec/${name}.serializeN`, `Exec/${name}.deserializeN`],
  wazeroKeys: [`WazeroExec/${name}.serializeN`, `WazeroExec/${name}.deserializeN`],
});
const displayName = (name) => name.endsWith("-simd") ? `${name.slice(0, -5)} (simd)` : name;
// dv is a wago-only "front-end at scale" row: the combined Decode+Validate time
// for one real-world binary, with its parse throughput. The bar is sized by the
// binary's byte length, so the visual shows wago's front-end absorbing ever-
// larger real programs. (These same binaries also appear in the Compile tab as a
// full wago-vs-wazero compile race; this tab isolates just the parse throughput.)
const dv = (label, sub, decodeKey, validateKey, bytes) =>
  ({ dv: true, label, sub, decodeKey, validateKey, bytes });

// Each tab sorts its payloads (micro → compute kernel → real-world) into the
// stage it exercises. General is the headline overview shown by default.
const TABS = [
  {
    id: "general",
    label: "General",
    items: [
      rs("Compile latency", "fib_rec module", "CompileFull/fib_rec", "WazeroCompile/fib_rec"),
      rs("Instantiate latency", "fib_rec startup + mapping", "Instantiate/fib_rec", "WazeroInstantiate/fib_rec"),
      rs("Call overhead", "raw Instance.Invoke (i32) → i32", "ExecInstanceCall_wago", "ExecCallOverhead_wazero"),
      rs("Exec latency", "fib_rec recursion", "Exec/fib_rec.fib", "WazeroExec/fib_rec.fib"),
      rs("N-body", "leapfrog solar-system integrator", "Exec/nbody.step", "WazeroExec/nbody.step"),
      rs("Ray tracer", "recursive Whitted, depth-4 mirrors", "Exec/raytrace.render", "WazeroExec/raytrace.render"),
      rs("SHA-256", "hash 8 KiB", "Exec/sha256.hashN", "WazeroExec/sha256.hashN"),
      rs("JSON deserialize", "json-as, SWAR", "Exec/json-as.deserializeN", "WazeroExec/json-as.deserializeN"),
    ],
  },
];

// The detailed tables are derived from the benchmark corpus instead of a
// hand-picked shortlist. This keeps every available module/export visible when
// the manifest grows and makes missing benchmark pairs obvious during review.
TABS.push(...buildCorpusTabs(benchmarkSets));

function buildCorpusTabs(sets) {
  const modules = [];
  const seenModules = new Set();
  for (const set of sets) {
    for (const [name, info] of Object.entries(set.modules ?? {})) {
      if (seenModules.has(name)) continue;
      seenModules.add(name);
      modules.push({
        name,
        category: info.category || "other",
        suite: info.suite || "",
        desc: info.desc || "",
      });
    }
  }
  const categoryLabels = new Map([
    ["micro", "Micro modules"], ["loop", "Loops"], ["calls", "Calls"],
    ["calls+memory", "Calls and memory"], ["alu", "Integer arithmetic"],
    ["fp", "Floating point"], ["memory", "Memory"], ["globals", "Globals"],
    ["control", "Control flow"], ["scale", "Scale"], ["compute", "Compute kernels"],
    ["real", "Real-world programs"], ["real-simd", "Real-world SIMD"],
    ["semantic", "Semantic corpus"], ["real-large", "Large real-world programs"],
    ["application", "Application corpora"],
    ["statistics", "Statistics"], ["blas", "BLAS"],
    ["linear-algebra", "Linear algebra"], ["solver", "Solvers"],
    ["stencil", "Stencils"], ["graph", "Graph algorithms"],
    ["dynamic-programming", "Dynamic programming"],
    ["image-processing", "Image processing"],
    ["regression-only", "Regression corpus"], ["other", "Other"],
  ]);
  const categoryOrder = [
    "micro", "calls", "calls+memory", "memory", "globals", "control", "loop",
    "alu", "fp", "scale", "compute", "real", "real-simd", "semantic",
    "statistics", "blas", "linear-algebra", "solver", "stencil", "graph",
    "dynamic-programming", "image-processing", "application", "real-large",
    "regression-only", "other",
  ];
  const rank = new Map(categoryOrder.map((category, index) => [category, index]));
  modules.sort((a, b) =>
    (rank.get(a.category) ?? categoryOrder.length) - (rank.get(b.category) ?? categoryOrder.length) ||
    a.suite.localeCompare(b.suite) || a.name.localeCompare(b.name),
  );
  const grouped = (makeItems) => {
    const groups = new Map();
    for (const module of modules) {
      const items = makeItems(module);
      if (items.length === 0) continue;
      const group = groups.get(module.category) ?? [];
      group.push(...items);
      groups.set(module.category, group);
    }
    return [...groups].flatMap(([category, items]) => [grp(categoryLabels.get(category) ?? category), ...items]);
  };
  const moduleRows = (wagoPrefix, wazeroPrefix, kind = "ns") => grouped(({ name, category, suite, desc }) => [
    rs(suite ? `${suite} · ${name.replace(/^[^-]+-/, "")}` : displayName(name), desc || `${category} corpus`, `${wagoPrefix}${name}`, `${wazeroPrefix}${name}`,
      kind === "ns" ? "faster" : "smaller", kind),
  ]);
  const execRows = grouped(({ name, category, suite, desc }) => {
    if (name === "json-as-simd") {
      return [mergedExecution(name, displayName(name))];
    }
    const keys = new Set();
    let hasCommand = false;
    for (const set of sets) {
      for (const key of set.metrics.keys()) {
        for (const prefix of ["Exec/", "WazeroExec/"]) {
          if (key.startsWith(`${prefix}${name}.`)) keys.add(key.slice(prefix.length));
        }
        if (key === `CommandExec/${name}` || key === `WazeroCommandExec/${name}`) hasCommand = true;
      }
    }
    const rows = [...keys].sort().map((tail) => {
      const exportName = tail.slice(name.length + 1);
      return rs(displayName(name), `${exportName} · ${category} corpus`, `Exec/${tail}`, `WazeroExec/${tail}`);
    });
    if (hasCommand) {
      rows.push(rs(suite ? `${suite} · ${name.replace(/^[^-]+-/, "")}` : name,
        desc || "fresh instance + fixed command", `CommandExec/${name}`, `WazeroCommandExec/${name}`));
    }
    return rows;
  });
  return [
    { id: "compile", label: "Compile latency", items: moduleRows("CompileFull/", "WazeroCompile/") },
    { id: "compile-memory", label: "Compile memory", items: moduleRows("CompileFull/", "WazeroCompile/", "bytes") },
    { id: "instantiate", label: "Instantiate latency", items: moduleRows("Instantiate/", "WazeroInstantiate/") },
    { id: "machine-code", label: "Machine code", items: moduleRows("CompileFull/", "WazeroCompile/", "code") },
    { id: "execution", label: "Execution", items: execRows },
  ];
}

const html = await readFile(indexPath, "utf8");
const updateArch = requestedUpdateArch || (
  benchmarkSets.length === 1 &&
  benchmarkSets[0].arch &&
  html.includes(`id="arch-panel-${benchmarkSets[0].arch}"`)
    ? benchmarkSets[0].arch
    : ""
);
const perfAnchor = "            <!-- ░░░ PERFORMANCE ░░░ -->";
const pluginsAnchor = "            <!-- ░░░ PLUGINS ░░░ -->";
const perfStart = html.indexOf(perfAnchor);
const pluginsStart = html.indexOf(pluginsAnchor, perfStart + perfAnchor.length);
if (perfStart < 0 || pluginsStart < 0) {
  throw new Error("could not find website performance section boundaries");
}
let updated;
if (updateArch) {
  const set = benchmarkSets.find((candidate) => candidate.arch === updateArch);
  if (!set) {
    throw new Error(`benchmark data does not contain requested architecture ${updateArch}`);
  }
  updated = replaceDivByID(
    html,
    `arch-panel-${updateArch}`,
    renderExistingArchitecture(TABS, set),
  );
} else {
  updated = replaceDivByClassWithin(
    html,
    "vs",
    renderBenchmark(TABS, benchmarkSets),
    perfStart,
    pluginsStart,
  );
}

await writeFile(indexPath, updated);
console.log(`wago: updated website performance numbers${updateArch ? ` for ${updateArch}` : ""} from ${benchmarkSets.map((s) => s.source).join(", ")}`);

if (!process.env.WAGO_SITE_NOBUILD && (await exists(join(websiteDir, "package.json")))) {
  run("npm", ["run", "sync"], websiteDir);
  run("npm", ["run", "build"], websiteDir);
}

async function loadBenchmarkSets() {
  if (process.env.WAGO_BENCH_JSON && !process.env.WAGO_BENCH_JSON_AMD64 && !process.env.WAGO_BENCH_JSON_ARM64) {
    return [await loadRunMetrics(benchJSON)];
  }
  if (process.env.WAGO_BENCH_IN && !process.env.WAGO_BENCH_JSON && !process.env.WAGO_BENCH_JSON_AMD64 && !process.env.WAGO_BENCH_JSON_ARM64) {
    const benchText = await readFile(benchFile, "utf8");
    const arch = /^goarch:\s+(\S+)/m.exec(benchText)?.[1] || "";
    return [{ metrics: parseBench(benchText), source: benchFile, arch }];
  }
  const amd64 = resolve(process.env.WAGO_BENCH_JSON_AMD64 || join(root, "bench", "out", "amd64", "bench.json"));
  const arm64 = resolve(process.env.WAGO_BENCH_JSON_ARM64 || join(root, "bench", "out", "arm64", "bench.json"));
  const hasAMD64 = await exists(amd64);
  const hasARM64 = await exists(arm64);
  if (requestedUpdateArch === "amd64" && hasAMD64) {
    return [await loadRunMetrics(amd64, "amd64")];
  }
  if (requestedUpdateArch === "arm64" && hasARM64) {
    return [await loadRunMetrics(arm64, "arm64")];
  }
  if (hasAMD64 && hasARM64) {
    return [await loadRunMetrics(amd64, "amd64"), await loadRunMetrics(arm64, "arm64")];
  }
  if (await exists(benchJSON)) {
    return [await loadRunMetrics(benchJSON)];
  }
  const benchText = await readFile(benchFile, "utf8");
  const arch = /^goarch:\s+(\S+)/m.exec(benchText)?.[1] || "";
  return [{ metrics: parseBench(benchText), source: benchFile, arch }];
}

async function loadRunMetrics(path, fallbackArch = "") {
  const run = JSON.parse(await readFile(path, "utf8"));
  const metrics = new Map();
  for (const [key, m] of Object.entries(run.metrics ?? {})) {
    metrics.set(key, { ns: Number(m.ns ?? 0), bytes: Number(m.bytes ?? 0), allocs: Number(m.allocs ?? 0), codeBytes: Number(m.codeBytes ?? 0) });
  }
  const arch = run.goarch || fallbackArch;
  const generalPath =
    arch === "amd64"
      ? resolve(process.env.WAGO_GENERAL_JSON_AMD64 || join(root, "bench", "out", "amd64", "general.json"))
      : arch === "arm64"
        ? resolve(process.env.WAGO_GENERAL_JSON_ARM64 || join(root, "bench", "out", "arm64", "general.json"))
        : arch
          ? resolve(join(root, "bench", "out", arch, "general.json"))
          : "";
  const generalRaw = generalPath && (await exists(generalPath)) ? JSON.parse(await readFile(generalPath, "utf8")) : null;
  if (generalRaw?.goarch && generalRaw.goarch !== arch) {
    throw new Error(`general benchmark architecture ${generalRaw.goarch} does not match ${arch}`);
  }
  if (generalRaw?.commit && run.commit && !String(run.commit).startsWith(generalRaw.commit) && !String(generalRaw.commit).startsWith(run.commit)) {
    throw new Error(`general benchmark commit ${generalRaw.commit} does not match ${run.commit}`);
  }
  const modules = run.modules ?? {};
  const general = buildGeneralSummary(metrics, generalRaw, modules);
  return { metrics, modules, general, external: generalRaw, source: path, arch, goos: run.goos || "", commit: run.commit || "", cpu: run.cpu || "" };
}

function buildGeneralSummary(metrics, raw, modules) {
  const compileNames = new Map([
    ["railshot-native", "railshot"],
    ["wazero", "wazero"],
  ]);
  const compile = new Map();
  for (const report of raw?.compile ?? []) {
    const byEngine = new Map();
    for (const run of report.runs ?? []) {
      const engine = compileNames.get(run.engine);
      if (!engine) continue;
      const values = byEngine.get(engine) ?? { wall: [] };
      values.wall.push(Number(run.wall_nanos));
      byEngine.set(engine, values);
    }
    for (const [engine, values] of byEngine) {
      const aggregate = compile.get(engine) ?? { wall: [] };
      aggregate.wall.push(median(values.wall));
      compile.set(engine, aggregate);
    }
  }
  // Summary means use only exact Wago/wazero pairs from the catalog recorded in
  // the benchmark run. Missing pairs never enter one side as zero-valued data.
  const catalogModules = new Set(Object.keys(modules));
  const includedModules = catalogModules.size === 0 ? null : catalogModules;
  const instantiate = pairedMetricGeomeans(metrics, "Instantiate/", "WazeroInstantiate/", false, includedModules);
  const execution = pairedMetricGeomeans(metrics, "Exec/", "WazeroExec/", true, includedModules);
  const machineCode = pairedMetricGeomeans(
    metrics,
    "CompileFull/",
    "WazeroCompile/",
    false,
    includedModules,
    "codeBytes",
  );
  const compileTime = pairedMetricGeomeans(metrics, "CompileFull/", "WazeroCompile/", false, includedModules);
  const summary = [
    ["Compile", "per compile", "ns", compileTime],
    ["Compile heap", "per compile", "bytes",
      pairedMetricGeomeans(metrics, "CompileFull/", "WazeroCompile/", false, includedModules, "bytes")],
    ["Machine code", "compiled corpus", "code", machineCode],
    ["Instantiate", "runnable corpus", "ns", instantiate],
    ["Execution", "runnable corpus", "ns", execution],
    ["Compile + instantiate", "sum of geometric means", "ns", Object.fromEntries(
      ENGINES.map(({ id }) => [id, Number(compileTime[id] ?? 0) + Number(instantiate[id] ?? 0)]),
    )],
  ].map(([label, sub, kind, values]) => ({ label, sub, kind, values }));
  const boundary = [
    generalPairedMetric(metrics, "Host → Wasm", "raw Instance.Invoke (i32) → i32", "ExecInstanceCall_wago", "ExecCallOverhead_wazero"),
    generalPairedMetric(metrics, "Wasm → host", "Instance.Invoke typed import callback", "ExecHostCallbackInstance_wago", "ExecHostRoundtrip_wazero"),
  ].filter(Boolean);
  return [...summary, ...boundary];
}

function generalPairedMetric(metrics, label, sub, railshotKey, wazeroKey) {
  const railshot = Number(metrics.get(railshotKey)?.ns ?? 0);
  const wazero = Number(metrics.get(wazeroKey)?.ns ?? 0);
  if (!(railshot > 0) || !(wazero > 0)) return null;
  return { label, sub, kind: "ns", values: { railshot, wazero } };
}

function pairedMetricGeomeans(metrics, wagoPrefix, wazeroPrefix, groupExports, includedModules, field = "ns") {
  const wagoGroups = new Map();
  const wazeroGroups = new Map();
  for (const [key, wagoMetric] of metrics) {
    if (!key.startsWith(wagoPrefix)) continue;
    const tail = key.slice(wagoPrefix.length);
    const module = tail.split(".", 1)[0];
    if (includedModules && !includedModules.has(module)) continue;
    const wazeroMetric = metrics.get(`${wazeroPrefix}${tail}`);
    const wago = Number(wagoMetric[field]);
    const wazero = Number(wazeroMetric?.[field]);
    if (!(wago > 0) || !(wazero > 0)) continue;
    const group = groupExports ? module : tail;
    const wagoValues = wagoGroups.get(group) ?? [];
    const wazeroValues = wazeroGroups.get(group) ?? [];
    wagoValues.push(wago);
    wazeroValues.push(wazero);
    wagoGroups.set(group, wagoValues);
    wazeroGroups.set(group, wazeroValues);
  }
  return {
    railshot: geomean([...wagoGroups.values()].map(geomean)),
    wazero: geomean([...wazeroGroups.values()].map(geomean)),
  };
}

function externalRuntimeGeomean(rows, stage, groupExports = false, engine = "wasmtime") {
  const samples = new Map();
  for (const row of rows) {
    if (normalizedExternalEngine(row.engine) !== engine || row.stage !== stage || !(Number(row.ns_per_op) > 0)) continue;
    const module = basenameWithoutWasm(row.module);
    const key = groupExports ? `${module}.${row.export}` : module;
    const values = samples.get(key) ?? [];
    values.push(Number(row.ns_per_op));
    samples.set(key, values);
  }
  const entries = new Map([...samples].map(([key, values]) => [key, median(values)]));
  if (!groupExports) return geomean([...entries.values()]);
  const modules = new Map();
  for (const [key, value] of entries) {
    const module = key.split(".", 1)[0];
    const values = modules.get(module) ?? [];
    values.push(value);
    modules.set(module, values);
  }
  return geomean([...modules.values()].map(geomean));
}

function normalizedExternalEngine(engine) {
  return engine === "cranelift" ? "wasmtime" : engine;
}

function externalRuntimeMetric(rows, engine, stage, module, exportName = "") {
  const values = (rows ?? [])
    .filter((row) => normalizedExternalEngine(row.engine) === engine && row.stage === stage &&
      basenameWithoutWasm(row.module) === module && (!exportName || row.export === exportName))
    .map((row) => Number(row.ns_per_op))
    .filter((value) => value > 0);
  return median(values);
}

function basenameWithoutWasm(path) {
  return String(path).replaceAll("\\", "/").split("/").at(-1).replace(/\.wasm$/, "");
}

function median(values) {
  if (values.length === 0) return 0;
  const sorted = [...values].sort((a, b) => a - b);
  const middle = Math.floor(sorted.length / 2);
  return sorted.length % 2 ? sorted[middle] : (sorted[middle - 1] + sorted[middle]) / 2;
}

function geomean(values) {
  const positive = values.filter((value) => value > 0);
  return positive.length ? Math.exp(positive.reduce((sum, value) => sum + Math.log(value), 0) / positive.length) : 0;
}

function parseBench(text) {
  const samples = new Map();
  const re = /^Benchmark(\S+?)(?:-\d+)?\s+\d+\s+(.+)$/gm;
  for (const m of text.matchAll(re)) {
    const name = m[1];
    const fields = m[2].trim().split(/\s+/);
    let gotNs = false;
    let ns = 0;
    let bytes = 0;
    let allocs = 0;
    let codeBytes = 0;
    for (let i = 0; i + 1 < fields.length; i++) {
      const v = Number(fields[i]);
      if (!Number.isFinite(v)) continue;
      switch (fields[i + 1]) {
        case "ns/op":
          ns = v;
          gotNs = true;
          break;
        case "B/op":
          bytes = Math.trunc(v);
          break;
        case "allocs/op":
          allocs = Math.trunc(v);
          break;
        case "code-B":
          codeBytes = Math.trunc(v);
          break;
      }
    }
    if (!gotNs) continue;
    const list = samples.get(name) ?? [];
    list.push({ ns, bytes, allocs, codeBytes });
    samples.set(name, list);
  }
  const out = new Map();
  for (const [name, list] of samples) {
    out.set(name, {
      ns: median(list.map((s) => s.ns)),
      bytes: Math.trunc(median(list.map((s) => s.bytes))),
      allocs: Math.trunc(median(list.map((s) => s.allocs))),
      codeBytes: Math.trunc(median(list.map((s) => s.codeBytes))),
    });
  }
  return out;
}

// buildRow resolves a spec against the loaded metrics. Returns null (and warns)
// when either side is missing so the row is skipped rather than crashing.
function backendMetricKey(key, backend) {
  if (backend === "railshot") return key;
  return "";
}

function buildRow(spec, metrics, backend) {
  const wagoKey = backendMetricKey(spec.wagoKey, backend);
  const w = wagoKey ? metrics.get(wagoKey) : null;
  const z = metrics.get(spec.wazeroKey);
  if (!w || !z) {
    console.warn(`wago: skipping ${backend} row "${spec.label}" — missing metric ${!w ? wagoKey || spec.wagoKey : spec.wazeroKey}`);
    return null;
  }
  const kind = spec.kind ?? "ns";
  const pick = (m) => (kind === "bytes" ? m.bytes : kind === "count" ? m.allocs : m.ns);
  const fmt = kind === "bytes" ? fmtBytes : kind === "count" ? fmtCount : fmtNs;
  const wv = pick(w);
  const zv = pick(z);
  const max = Math.max(wv, zv, 1);
  const wWins = wv <= zv;
  const magnitude = Math.max(wv, zv) / Math.max(Math.min(wv, zv), 1);
  const same = Math.abs(wv - zv) / Math.max(wv, zv, 1) < 0.03 || Number(ratio(magnitude)) === 1;
  const winWord = spec.winWord ?? "faster";
  const delta =
    spec.forcedDelta ||
    (same ? "parity" : `${ratio(magnitude)}×${wWins ? ` ${winWord}` : " slower"}`);
  return {
    label: spec.label,
    sub: spec.sub,
    wago: fmt(wv),
    wazero: fmt(zv),
    wWidth: barWidth(wv, max),
    zWidth: barWidth(zv, max),
    delta,
    deltaClass: same ? "tie" : wWins ? "win" : "behind",
  };
}

function barWidth(value, max) {
  if (value <= 0) return 4;
  if (value === max) return 100;
  return Math.max(4, Math.min(99, Math.round((value / max) * 100)));
}

// buildDVRow resolves a wago-only Decode+Validate "scale" row: combined front-end
// time + parse throughput for one real-world binary.
function buildDVRow(spec, metrics) {
  const d = metrics.get(spec.decodeKey);
  const v = metrics.get(spec.validateKey);
  if (!d || !v) {
    console.warn(`wago: skipping scale row "${spec.label}" — missing ${!d ? spec.decodeKey : spec.validateKey}`);
    return null;
  }
  const ns = d.ns + v.ns;
  const mbps = ns > 0 ? spec.bytes / (ns / 1e9) / (1 << 20) : 0;
  return { label: spec.label, sub: spec.sub, time: fmtNs(ns), thru: `${mbps.toFixed(0)} MB/s`, bytes: spec.bytes };
}

// renderDVRow is a single-bar (wago-only) row: the bar is sized by the binary's
// byte length (relative to the largest in the tab), the value is the decode+
// validate time, and the badge is the parse throughput.
function renderDVRow(r, maxBytes, indent) {
  const pad = " ".repeat(indent);
  const w = r.bytes === maxBytes
    ? 100
    : Math.max(4, Math.min(99, Math.round((r.bytes / maxBytes) * 100)));
  return `${pad}<div class="vs__row">
${pad}    <div class="vs__meta">
${pad}        <span class="vs__label">${esc(r.label)}</span
${pad}        ><span class="vs__sub">${esc(r.sub)}</span>
${pad}    </div>
${pad}    <div class="vs__bars">
${pad}        <div class="vs__line">
${pad}            <span class="vs__track"
${pad}                ><span
${pad}                    class="vs__fill vs__fill--wago"
${pad}                    data-bar
${pad}                    data-width="${w}"
${pad}                ></span></span
${pad}            ><span class="vs__val vs__val--wago"
${pad}                >${esc(r.time)}</span
${pad}            >
${pad}        </div>
${pad}    </div>
${pad}    <span class="vs__delta vs__delta--win">${esc(r.thru)}</span>
${pad}</div>`;
}

function ratio(v) {
  return v.toFixed(1);
}

function fmtNs(ns) {
  if (ns >= 1e6) return trim(ns / 1e6, ns >= 10e6 ? 1 : 2) + "ms";
  if (ns >= 1e3) return trim(ns / 1e3, ns >= 100e3 ? 0 : 1) + "µs";
  return trim(ns, ns < 10 ? 1 : 1) + "ns";
}

function fmtBytes(bytes) {
  if (bytes >= 1 << 20) return trim(bytes / (1 << 20), 1) + " MB";
  if (bytes >= 1 << 10) return trim(bytes / (1 << 10), bytes >= 100 << 10 ? 0 : 1) + " KB";
  return `${trim(bytes, bytes >= 100 ? 0 : 1)} B`;
}

function fmtCount(n) {
  return String(n);
}

function trim(v, digits) {
  return v.toFixed(digits).replace(/\.0$/, "");
}

function renderBenchmark(tabs, sets) {
  const archTabs = sets.map((set, i) => `                            <button class="vs__archbtn" role="tab" id="arch-tab-${set.arch}" aria-controls="arch-panel-${set.arch}" aria-selected="${i === 0 ? "true" : "false"}" tabindex="${i === 0 ? "0" : "-1"}">${esc(set.arch || "host")}</button>`).join("\n");
  const archPanels = sets.map((set, i) => renderArchitecture(tabs, set, i)).join("\n");
  const out = `                <div class="vs">
                    <div class="vs__body">
                        <div class="vs__side" role="tablist" aria-label="Benchmark platform" data-arch-toggle>
${archTabs}
                        </div>
                        <div class="vs__stage">
${archPanels}
                        </div>
                    </div>
                </div>`;
  for (const marker of ["vs__body", "vs__side", "data-arch-toggle", "vs__stage"]) {
    if (!out.includes(marker)) {
      throw new Error(`benchmark section renderer lost required ${marker} markup`);
    }
  }
  return out;
}

function renderArchitecture(tabs, set, index) {
  return renderArchitecturePanel(tabs, set, index);
}

function renderComparison(tabs, set) {
  const arch = set.arch || "host";
  const tablist = tabs
    .map(
      (t, i) => `                            <button
                            class="vs__tab"
                            role="tab"
                            id="perf-${arch}-tab-${t.id}"
                            aria-controls="perf-${arch}-panel-${t.id}"
                            aria-selected="${i === 0 ? "true" : "false"}"
                            tabindex="${i === 0 ? "0" : "-1"}"
                        >${esc(t.label)}</button>`
    )
    .join("\n");
  const panels = tabs.map((t, i) => renderPanel(t, i, set, arch)).join("\n");
  return `                        <div
                            class="vs__backendpanel"
                            id="engine-panel-${arch}"
                        >
                            <div class="vs__main">
                                <div class="vs__toprow">
                                    <div class="vs__tabs" role="tablist" aria-label="Benchmark categories" data-tabs>
${tablist}
                                    </div>
                                </div>
${panels}
                            </div>
                        </div>`;
}

// The website may already contain architecture tabs whose other panel came from
// a different machine. Update one measured panel in place so refreshing ARM64
// does not rewrite or round-trip the committed AMD64 reference numbers.
function renderExistingArchitecture(tabs, set) {
  return renderArchitecturePanel(tabs, set, (set.arch || "host") === "amd64" ? 0 : 1);
}

// Keep the platform rail, category tabs, and capped row viewport separate. The
// website CSS and tabs controller target this exact structure; flattening it
// makes long Compile/Exec tabs expand the whole card after every regeneration.
function renderArchitecturePanel(tabs, set, index) {
  const arch = set.arch || "host";
  const spec = [set.goos, set.arch, set.cpu, set.commit ? `wago ${set.commit}` : ""].filter(Boolean).join(" · ");
  const out = `                    <div
                        class="vs__archpanel"
                        role="tabpanel"
                        id="arch-panel-${arch}"
                        aria-labelledby="arch-tab-${arch}"${index === 0 ? "" : "\n                        hidden"}
                    >
                        <div class="vs__backendstage">
${renderComparison(tabs, set)}
                        </div>
                        <div class="vs__specs">${esc(spec)}</div>
                    </div>`;
  for (const marker of ["vs__archpanel", "vs__backendstage", "vs__main", "vs__toprow", "vs__tabs", "vs__specs"]) {
    if (!out.includes(marker)) {
      throw new Error(`benchmark architecture renderer lost required ${marker} markup`);
    }
  }
  return out;
}

function replaceDivByID(html, id, replacement) {
  const idAt = html.indexOf(`id="${id}"`);
  if (idAt < 0) throw new Error(`could not find website element ${id}`);
  const start = html.lastIndexOf("<div", idAt);
  const lineStart = html.lastIndexOf("\n", start) + 1;
  const replaceStart = /^\s*$/.test(html.slice(lineStart, start)) ? lineStart : start;
  const tags = /<\/?div\b[^>]*>/g;
  tags.lastIndex = start;
  let depth = 0;
  for (let match; (match = tags.exec(html)); ) {
    depth += match[0].startsWith("</") ? -1 : 1;
    if (depth === 0) {
      return `${html.slice(0, replaceStart)}${replacement}${html.slice(tags.lastIndex)}`;
    }
  }
  throw new Error(`unterminated website element ${id}`);
}

function replaceDivByClassWithin(html, className, replacement, rangeStart, rangeEnd) {
  const open = new RegExp(`<div\\b[^>]*class="[^"]*\\b${className}\\b[^"]*"[^>]*>`, "g");
  open.lastIndex = rangeStart;
  const match = open.exec(html);
  if (!match || match.index >= rangeEnd) {
    throw new Error(`could not find website .${className} inside performance section`);
  }
  const start = match.index;
  const lineStart = html.lastIndexOf("\n", start) + 1;
  const replaceStart = /^\s*$/.test(html.slice(lineStart, start)) ? lineStart : start;
  const tags = /<\/?div\b[^>]*>/g;
  tags.lastIndex = start;
  let depth = 0;
  for (let tag; (tag = tags.exec(html)); ) {
    depth += tag[0].startsWith("</") ? -1 : 1;
    if (depth === 0) {
      if (tags.lastIndex > rangeEnd) {
        throw new Error(`website .${className} extends beyond performance section`);
      }
      return `${html.slice(0, replaceStart)}${replacement}${html.slice(tags.lastIndex)}`;
    }
  }
  throw new Error(`unterminated website .${className}`);
}

function renderPanel(tab, index, set, arch) {
  if (tab.id === "general" && set.general) {
    return renderGeneralPanel(tab, index, set.general, arch);
  }
  const metrics = set.metrics;
  const dvMax = Math.max(1, ...tab.items.filter((i) => i.dv).map((i) => i.bytes));
  const parts = tab.items.map((item) => {
    if (item.group) return { group: true, html: renderGroup(item.group) };
    if (item.dv) {
      const r = buildDVRow(item, metrics);
      return { group: false, html: r ? renderDVRow(r, dvMax, 24) : null };
    }
    const r = buildEngineRow(item, set, tab.id);
    return { group: false, html: r ? renderEngineRow(r, 24) : null };
  });
  const body = parts
    .filter((part, i) => {
      if (!part.html) return false;
      if (!part.group) return true;
      for (let j = i + 1; j < parts.length && !parts[j].group; j++) {
        if (parts[j].html) return true;
      }
      return false;
    })
    .map((part) => part.html)
    .join("\n");
  return `                    <div
                        class="vs__panel"
                        role="tabpanel"
                        id="perf-${arch}-panel-${tab.id}"
                        aria-labelledby="perf-${arch}-tab-${tab.id}"${index === 0 ? "" : "\n                        hidden"}
                    >
${body}
                    </div>`;
}

function renderGeneralPanel(tab, index, summary, arch) {
  const rows = summary.map((metric) => renderEngineRow({
    label: metric.label,
    sub: metric.sub,
    kind: metric.kind,
    values: ENGINES.map((engine) => ({ engine, value: Number(metric.values[engine.id] ?? 0) })).filter((entry) => entry.value > 0),
  }, 24)).join("\n");
  return `                    <div
                        class="vs__panel"
                        role="tabpanel"
                        id="perf-${arch}-panel-${tab.id}"
                        aria-labelledby="perf-${arch}-tab-${tab.id}"${index === 0 ? "" : "\n                        hidden"}
                    >
                        <div class="vs__generalkicker">Summary metrics · lower is better</div>
${rows}
                    </div>`;
}

function buildEngineRow(spec, set, tabID) {
  const kind = spec.kind ?? "ns";
  const pick = (metric) => kind === "bytes" ? metric.bytes : kind === "count" ? metric.allocs : kind === "code" ? metric.codeBytes : metric.ns;
  const metricValue = (keys) => {
    const values = keys.map((key) => pick(set.metrics.get(key) ?? {}));
    return values.every((value) => value > 0) ? geomean(values) : 0;
  };
  const values = [];
  for (const engine of ENGINES) {
    let value = 0;
    if (engine.id === "railshot" || engine.id === "wazero") {
      const keys = engine.id === "wazero" ? spec.wazeroKeys ?? [spec.wazeroKey] : spec.wagoKeys ?? [spec.wagoKey];
      value = metricValue(keys.filter(Boolean));
    } else if (kind === "ns") {
      const keys = spec.wagoKeys ?? [spec.wagoKey];
      const samples = keys.map((key) => externalRowMetric(set.external, engine.id, tabID, key));
      value = samples.every((sample) => sample > 0) ? geomean(samples) : 0;
    }
    if (value > 0) values.push({ engine, value });
  }
  const paired = values.some(({ engine }) => engine.id === "railshot") &&
    values.some(({ engine }) => engine.id === "wazero");
  return paired ? { label: spec.label, sub: spec.sub, kind, values } : null;
}

function externalRowMetric(raw, engine, tabID, key) {
  if (!raw) return 0;
  const runtime = raw.runtime ?? raw.wasmtimeRuntime ?? [];
  if (tabID === "compile") {
    const module = key.replace(/^CompileFull\//, "");
    const report = (raw.compile ?? []).find((candidate) => basenameWithoutWasm(candidate.wasm_path) === module);
    const values = (report?.runs ?? [])
      .filter((run) => normalizedExternalEngine(run.engine) === engine)
      .map((run) => Number(run.wall_nanos)).filter((value) => value > 0);
    return median(values);
  }
  if (tabID === "instantiate") {
    return externalRuntimeMetric(runtime, engine, "instantiate", key.replace(/^Instantiate\//, ""));
  }
  if (tabID === "exec") {
    const tail = key.replace(/^Exec\//, "");
    const dot = tail.indexOf(".");
    return externalRuntimeMetric(runtime, engine, "exec", tail.slice(0, dot), tail.slice(dot + 1));
  }
  return 0;
}

function renderEngineRow(row, indent) {
  const pad = " ".repeat(indent);
  const max = Math.max(1, ...row.values.map(({ value }) => value));
  const format = row.kind === "bytes" || row.kind === "code" ? fmtBytes : row.kind === "count" ? fmtCount : fmtNs;
  const delta = comparisonDelta(row);
  const lines = row.values.map(({ engine, value }) => `${pad}        <div class="vs__line" data-engine="${engine.id}">
${pad}            <span class="vs__engine">${esc(engine.label)}</span>
${pad}            <span class="vs__track"><span class="vs__fill vs__fill--${engine.id}" data-bar data-value="${value}" data-width="${barWidth(value, max)}"></span></span>
${pad}            <span class="vs__val">${format(value)}</span>
${pad}        </div>`).join("\n");
  return `${pad}<div class="vs__row" data-engine-row>
${pad}    <div class="vs__meta"><span class="vs__label">${esc(row.label)}</span><span class="vs__sub">${esc(row.sub)}</span></div>
${pad}    <div class="vs__bars">
${lines}
${pad}    </div>
${delta ? `${pad}    <span class="vs__delta vs__delta--${delta.className}">${delta.text}</span>\n` : ""}${pad}</div>`;
}

function comparisonDelta(row) {
  const railshot = row.values.find(({ engine }) => engine.id === "railshot")?.value;
  const wazero = row.values.find(({ engine }) => engine.id === "wazero")?.value;
  if (!(railshot > 0) || !(wazero > 0)) return null;
  const ratioValue = Math.max(railshot, wazero) / Math.min(railshot, wazero);
  const same = Math.abs(railshot - wazero) / Math.max(railshot, wazero) < 0.03 || Number(trim(ratioValue, 1)) === 1;
  if (same) return { text: "parity", className: "tie" };
  const railshotWins = railshot < wazero;
  const magnitude = trim(ratioValue, 1);
  const resource = row.kind === "bytes" || row.kind === "code" || row.kind === "count";
  const word = resource
    ? railshotWins ? "less" : "more"
    : railshotWins ? "faster" : "slower";
  return { text: `${magnitude}× ${word}`, className: railshotWins ? "win" : "behind" };
}

function renderGroup(title) {
  return `                        <div class="vs__group">${esc(title)}</div>`;
}

function renderRow(r, indent) {
  const pad = " ".repeat(indent);
  return `${pad}<div class="vs__row">
${pad}    <div class="vs__meta">
${pad}        <span class="vs__label">${esc(r.label)}</span
${pad}        ><span class="vs__sub">${esc(r.sub)}</span>
${pad}    </div>
${pad}    <div class="vs__bars">
${pad}        <div class="vs__line">
${pad}            <span class="vs__track"
${pad}                ><span
${pad}                    class="vs__fill vs__fill--wago"
${pad}                    data-bar
${pad}                    data-width="${r.wWidth}"
${pad}                ></span></span
${pad}            ><span class="vs__val vs__val--wago"
${pad}                >${r.wago}</span
${pad}            >
${pad}        </div>
${pad}        <div class="vs__line">
${pad}            <span class="vs__track"
${pad}                ><span
${pad}                    class="vs__fill vs__fill--wazero"
${pad}                    data-bar
${pad}                    data-width="${r.zWidth}"
${pad}                ></span></span
${pad}            ><span class="vs__val">${r.wazero}</span>
${pad}        </div>
${pad}    </div>
${pad}    <span class="vs__delta vs__delta--${r.deltaClass}"
${pad}        >${r.delta}</span
${pad}    >
${pad}</div>`;
}

function esc(s) {
  return String(s).replaceAll("&", "&amp;").replaceAll("<", "&lt;").replaceAll(">", "&gt;");
}

async function exists(path) {
  try {
    await access(path, constants.R_OK);
    return true;
  } catch {
    return false;
  }
}

function run(cmd, args, cwd) {
  const res = spawnSync(cmd, args, { cwd, stdio: "inherit" });
  if (res.error) throw res.error;
  if (res.status !== 0) throw new Error(`${cmd} ${args.join(" ")} failed with exit ${res.status}`);
}
