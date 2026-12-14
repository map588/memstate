#!/usr/bin/env node
/**
 * Regression test for the full stack:
 *
 *   MCP client (this file) --stdio--> dist/index.js --HTTP--> memstated --> SQLite
 *
 * The test spawns the built proxy in child mode with a temporary database,
 * calls each MCP tool, and checks the response contracts: write actions
 * (created / superseded / unchanged), heading extraction, tree and keypath
 * reads, FTS search and filters, history with tombstones, recursive delete,
 * project soft-delete and revival, error paths, and the `memstated recall`
 * hook against a second daemon in shared mode (found through daemon.addr).
 * It also checks that the MCP instructions and the `init` rule files tell
 * the agent to never save a denied prompt.
 *
 * The test is hermetic: MEMSTATE_EMBEDDING_URL points at a closed port, so
 * embedding is unreachable. Writes must still succeed (fire-and-forget) and
 * semantic search must fail fast — both are asserted below.
 *
 * Run: node client/test/regression.mjs   (after `make build`)
 */
import { execFileSync, spawn, spawnSync } from "child_process";
import * as fs from "fs";
import * as http from "http";
import * as net from "net";
import * as os from "os";
import * as path from "path";
import { fileURLToPath, pathToFileURL } from "url";
import { Client } from "@modelcontextprotocol/sdk/client/index.js";
import { StdioClientTransport } from "@modelcontextprotocol/sdk/client/stdio.js";
import { ListRootsRequestSchema } from "@modelcontextprotocol/sdk/types.js";

const __dirname = path.dirname(fileURLToPath(import.meta.url));
const PROXY = path.resolve(__dirname, "..", "dist", "index.js");
const PROJECT = "regress_test";
const DENIED_RULE = "Never save a denied prompt";
const DAEMON =
  process.env.MEMSTATE_BIN ||
  path.resolve(__dirname, "..", "..", "server",
    "memstated" + (process.platform === "win32" ? ".exe" : ""));

let failures = 0;
function check(name, cond, detail = "") {
  if (cond) {
    process.stdout.write(`  ok  ${name}\n`);
  } else {
    failures++;
    process.stdout.write(`FAIL  ${name}${detail ? ` — ${detail}` : ""}\n`);
  }
}

// readyLines counts the daemon start banners in a daemon log file.
function readyLines(file) {
  if (!fs.existsSync(file)) return 0;
  return fs.readFileSync(file, "utf-8").split("\n").filter((l) => l.includes("MEMSTATE_READY")).length;
}

// call invokes one MCP tool and parses the JSON payload the proxy embeds in
// content[0].text. Errors come back as { isError, message }.
async function call(client, name, args) {
  const res = await client.callTool({ name, arguments: args });
  const text = res.content?.[0]?.text ?? "";
  if (res.isError) return { isError: true, message: text };
  return { isError: false, data: JSON.parse(text), text };
}

// outlineKeypaths reads the outline that memstate_get returns as `tree` and
// returns the keypaths that hold a value, sorted. A line "a, b" lists leaves;
// a line "name: a, b" is a branch with its leaves; "name*:" is a branch that
// also holds a value; two spaces of indent are one level.
function outlineKeypaths(outline) {
  const out = [];
  const stack = [];
  for (const line of String(outline ?? "").split("\n")) {
    if (!line.trim()) continue;
    const depth = (line.length - line.trimStart().length) / 2;
    stack.length = depth;
    const prefix = stack.length ? stack.join(".") + "." : "";
    const text = line.trim();
    const colon = text.indexOf(":");
    if (colon < 0) {
      for (const leaf of text.split(", ")) out.push(prefix + leaf);
      continue;
    }
    let name = text.slice(0, colon);
    if (name.endsWith("*")) {
      name = name.slice(0, -1);
      out.push(prefix + name);
    }
    stack[depth] = name;
    const leaves = text.slice(colon + 1).trim();
    if (leaves) for (const leaf of leaves.split(", ")) out.push(prefix + name + "." + leaf);
  }
  return out.sort();
}

// outlineTop returns the top-level names of an outline, sorted.
function outlineTop(outline) {
  return [...new Set(outlineKeypaths(outline).map((k) => k.split(".")[0]))].sort();
}

async function main() {
  if (!fs.existsSync(PROXY)) {
    throw new Error(`${PROXY} not found — run \`make build\` first`);
  }
  const tmp = fs.mkdtempSync(path.join(os.tmpdir(), "memstate-regress-"));
  const watchdog = setTimeout(() => {
    process.stderr.write("regression test timed out after 120s\n");
    process.exit(1);
  }, 120_000);

  const env = { ...process.env };
  delete env.MEMSTATE_ADDR;
  delete env.MEMSTATE_CHILD;
  // A custom MEMSTATE_DB with no daemon.addr next to it gives the proxy a
  // private child daemon, so the suite never touches a user's daemon.
  env.MEMSTATE_DB = path.join(tmp, "regress.db");
  env.MEMSTATE_NO_UPDATE_CHECK = "1";
  env.MEMSTATE_CONFIG = "off"; // never read the developer's config.env
  env.MEMSTATE_EMBEDDING_URL = "http://127.0.0.1:9"; // closed port: no network

  const transport = new StdioClientTransport({
    command: process.execPath,
    args: [PROXY],
    env,
    stderr: "ignore",
  });
  const client = new Client({ name: "regression-test", version: "0.0.0" });
  await client.connect(transport);

  try {
    // ---- tool surface ---------------------------------------------------
    const { tools } = await client.listTools();
    const names = tools.map((t) => t.name).sort();
    const expected = [
      "memstate_delete",
      "memstate_delete_project",
      "memstate_get",
      "memstate_history",
      "memstate_remember",
      "memstate_search",
      "memstate_set",
    ];
    check(
      "tools/list exposes exactly the 7 memstate tools",
      JSON.stringify(names) === JSON.stringify(expected),
      `got ${names.join(", ")}`
    );

    // ---- context budget ---------------------------------------------------
    // Claude Code cuts the instructions of an MCP server at 4,096 characters.
    // Measured 2026-11-17: the text was 7,816 characters, so the host tag and
    // the session project rules never reached the model. A loaded tool schema
    // is part of each request. These limits keep later edits inside that room.
    // The instructions name the host slug, so their size follows the host
    // name. The budget counts a slug of 8 characters, or a machine with a
    // long name fails a check that is about the text. The schemas must not
    // name the host: on 2026-11-17 the CI runner had a longer name than the
    // machine of the author and the schemas were 9,504 characters there.
    const budgetText = client.getInstructions() ?? "";
    const budgetSlug = /host slug is "([a-z0-9_]+)"/.exec(budgetText)?.[1] ?? "";
    const slugUses = budgetSlug === "" ? 0
      : budgetText.split(`host.${budgetSlug}.`).length - 1 +
        budgetText.split(`"${budgetSlug}"`).length - 1 +
        budgetText.split(`host_${budgetSlug}`).length - 1;
    const instructionChars = budgetText.length - slugUses * (budgetSlug.length - 8);
    check("budget: the instructions fit below the 4,096-character cut of the client",
      budgetText.length > 0 && slugUses === 4 && instructionChars <= 3900,
      `${instructionChars} chars with an 8-character host slug (${slugUses} uses), ${budgetText.length} here`);
    const schemaText = JSON.stringify(tools);
    check("budget: the tool schemas stay within 9,500 characters",
      schemaText.length <= 9500,
      `${schemaText.length} chars`);
    // The form of a memory decides if a search finds it (field test of
    // 2026-11-19). The tool list must say how to write one, because an
    // agent reads the tool list and not SKILL.md.
    const propOf = (tool, name) => tools.find((t) => t.name === tool)?.inputSchema.properties[name]?.description ?? "";
    const descOf = (tool) => tools.find((t) => t.name === tool)?.description ?? "";
    check("wording: memstate_set tells the model to start with the question or symptom",
      /question or (the )?symptom/.test(propOf("memstate_set", "value")) && /gotcha/.test(propOf("memstate_set", "value")),
      propOf("memstate_set", "value"));
    check("wording: the keypath field says how to name a keypath, the value field says not to list memories",
      /after the fact/.test(propOf("memstate_set", "keypath")) && /list other memories/.test(propOf("memstate_set", "value")),
      propOf("memstate_set", "keypath") + " | " + propOf("memstate_set", "value"));
    check("wording: memstate_remember says that a heading is one fact",
      /ONE fact/.test(descOf("memstate_remember")) && /### /.test(descOf("memstate_remember")),
      descOf("memstate_remember"));
    check("wording: the recursive field of memstate_get says what false does",
      /only this keypath/.test(propOf("memstate_get", "recursive")), propOf("memstate_get", "recursive"));
    check("wording: the rerank field says what false does",
      /reranker/.test(propOf("memstate_search", "rerank")), propOf("memstate_search", "rerank"));
    check("wording: the instructions keep session state out of decisions and gotchas",
      /changes (in )?each session/.test(budgetText), "");
    check("budget: the tool schemas do not name this host",
      budgetSlug !== "" && !schemaText.includes(`host_${budgetSlug}`),
      "a schema carries the host topic, so its size follows the host name");

    // ---- denied prompts ---------------------------------------------------
    // Each text that tells the agent to save must also forbid saving a
    // denied prompt.
    check("instructions: forbid saving a denied prompt",
      (client.getInstructions() ?? "").includes(DENIED_RULE),
      "");

    const initDir = path.join(tmp, "init");
    fs.mkdirSync(initDir);
    execFileSync(process.execPath, [PROXY, "init"], { cwd: initDir, stdio: "ignore" });
    check("init: rule files forbid saving a denied prompt",
      fs.readFileSync(path.join(initDir, "CLAUDE.md"), "utf-8").includes(DENIED_RULE),
      "");

    // ---- versioned writes ------------------------------------------------
    // The first write to a project that does not exist needs new_project.
    let r = await call(client, "memstate_set", {
      project_id: PROJECT,
      keypath: "config.alpha",
      value: "first value with zanzibar token",
      category: "config",
      topics: ["regress"],
      new_project: true,
    });
    check("set: first write is created v1",
      !r.isError && r.data.action === "created" && r.data.version === 1,
      JSON.stringify(r));

    // The proxy writes the daemon log next to MEMSTATE_DB. A test daemon on a
    // temp DB must not write to the log of the user's daemon.
    const daemonLog = path.join(tmp, "memstated.log");
    check("log: the proxy writes the daemon log next to MEMSTATE_DB",
      readyLines(daemonLog) > 0,
      `no MEMSTATE_READY line in ${daemonLog}`);

    r = await call(client, "memstate_set", {
      project_id: PROJECT,
      keypath: "config.alpha",
      value: "second value",
    });
    check("set: rewrite supersedes and returns prior version",
      !r.isError &&
        r.data.action === "superseded" &&
        r.data.version === 2 &&
        r.data.keypath === "config.alpha" &&
        r.data.prior === "first value with zanzibar token",
      JSON.stringify(r));
    // The model sent the content, the source and the topics: the result
    // names the write and does not repeat them.
    check("set: the result is one line of JSON without the request's fields",
      !r.isError && !r.text.includes("\n") &&
        r.data.stored === undefined && r.data.superseded === undefined &&
        r.data.topics === undefined && r.data.created_at === undefined,
      r.text);

    r = await call(client, "memstate_set", {
      project_id: PROJECT,
      keypath: "config.alpha",
      value: "second value",
    });
    check("set: identical rewrite is unchanged (no new version)",
      !r.isError && r.data.action === "unchanged" && r.data.version === 2,
      JSON.stringify(r));

    // ---- host tag ---------------------------------------------------------
    // host=true adds the topic host_<slug> to every memory the call writes,
    // once, next to the caller's topics. The slug is the one INSTRUCTIONS
    // prints, so the test never re-derives the hostname rule. The block
    // writes to its own project and deletes it, so later checks that count
    // PROJECT's memories see no trace of it.
    const hostTopic = `host_${
      /host slug is "([a-z0-9_]+)"/.exec(client.getInstructions() ?? "")?.[1] ?? ""
    }`;
    check("host tag: INSTRUCTIONS names the host slug",
      hostTopic !== "host_", "no host slug in INSTRUCTIONS");
    const HOST_PROJECT = "host_tag_test";
    r = await call(client, "memstate_set", {
      project_id: HOST_PROJECT,
      new_project: true,
      keypath: "config.host_only",
      value: "a fact true on this machine only",
      topics: ["build"],
      host: true,
    });
    r = await call(client, "memstate_get", { project_id: HOST_PROJECT, keypath: "config.host_only" });
    check("set: host=true adds the host topic next to the caller's topics",
      !r.isError && JSON.stringify(r.data.memories[0].topics) === JSON.stringify(["build", hostTopic]),
      JSON.stringify(r));

    r = await call(client, "memstate_set", {
      project_id: HOST_PROJECT,
      keypath: "config.host_only",
      value: "a fact true on this machine only",
      topics: ["build", hostTopic],
      host: true,
    });
    check("set: host=true never adds the host topic twice",
      !r.isError && r.data.action === "unchanged",
      JSON.stringify(r));

    r = await call(client, "memstate_set", {
      project_id: HOST_PROJECT,
      keypath: "config.host_only",
      value: "a fact true on this machine only",
      host: "radxa",
    });
    check("set: a non-boolean host is an error",
      r.isError && r.message.includes("host must be true or false"),
      JSON.stringify(r));

    r = await call(client, "memstate_remember", {
      project_id: HOST_PROJECT,
      content: "## Build\nneeds the arm toolchain\n\n## Ports\n8080 is taken\n",
      host: true,
    });
    const tagged = await Promise.all(["build", "ports"].map((keypath) =>
      call(client, "memstate_get", { project_id: HOST_PROJECT, keypath })));
    check("remember: host=true tags every section",
      !r.isError && r.data.items.length === 2 &&
        r.data.items.every((i) => i.action === "created" && i.version === 1 && i.stored === undefined) &&
        tagged.every((g) => !g.isError &&
          JSON.stringify(g.data.memories[0].topics) === JSON.stringify([hostTopic])),
      JSON.stringify({ r, tagged }));

    r = await call(client, "memstate_set", {
      project_id: HOST_PROJECT,
      keypath: "config.everywhere",
      value: "the toolchain fact that holds on every machine",
    });
    r = await call(client, "memstate_search", {
      project_id: HOST_PROJECT,
      query: "toolchain",
      mode: "fts",
      topics: [hostTopic],
    });
    check("search: topics=[host topic] finds only tagged memories",
      !r.isError && r.data.results.length === 1 && r.data.results[0].keypath === "build",
      JSON.stringify(r));

    r = await call(client, "memstate_delete_project", { project_id: HOST_PROJECT });
    check("host tag: test project deleted", !r.isError, JSON.stringify(r));

    // ---- tree outline -----------------------------------------------------
    // memstate_get without a keypath returns the names as an outline. The
    // outline must name each keypath that holds a value, and no other. The
    // keypaths come from a fixed seed: 1 to 4 segments, shared prefixes, and
    // branches that hold a value of their own.
    const OUTLINE_PROJECT = "outline_test";
    // mulberry32: 32-bit integer steps only, so the sequence is the same on
    // every machine. A multiply above 2^53 loses bits in a JS number.
    let seed = 20261117;
    const rand = (n) => {
      seed = (seed + 0x6d2b79f5) | 0;
      let x = Math.imul(seed ^ (seed >>> 15), 1 | seed);
      x = (x + Math.imul(x ^ (x >>> 7), 61 | x)) ^ x;
      return ((x ^ (x >>> 14)) >>> 0) % n;
    };
    const segments = ["alpha", "beta", "gamma_2", "delta", "x", "task", "y_2026_11_17"];
    const written = new Set();
    while (written.size < 40) {
      const depth = 1 + rand(4);
      const parts = [];
      for (let i = 0; i < depth; i++) parts.push(segments[rand(segments.length)]);
      written.add(parts.join("."));
    }
    let outlineWrites = true;
    for (const keypath of written) {
      const w = await call(client, "memstate_set", {
        project_id: OUTLINE_PROJECT, new_project: true, keypath, value: `value of ${keypath}`,
      });
      outlineWrites = outlineWrites && !w.isError;
    }
    r = await call(client, "memstate_get", { project_id: OUTLINE_PROJECT });
    const outlined = r.isError ? [] : outlineKeypaths(r.data.tree);
    check("get: the outline names each stored keypath and no other",
      outlineWrites && !r.isError &&
        JSON.stringify(outlined) === JSON.stringify([...written].sort()) &&
        r.data.total_memories === written.size && r.data.domains === undefined,
      JSON.stringify({ outlined, tree: r.data?.tree }));
    r = await call(client, "memstate_delete_project", { project_id: OUTLINE_PROJECT });
    check("outline: test project deleted", !r.isError, JSON.stringify(r));

    // ---- read guard -------------------------------------------------------
    // The input that showed the problem: memstate_get keypath="decisions"
    // returned 29 KB in one session (2026-11). Above 8,000 bytes of content
    // a subtree read answers with a preview per memory. One keypath still
    // reads in full.
    const GUARD_PROJECT = "guard_test";
    const bigValue = (name) => (name + " " + "lorem ipsum dolor sit amet ".repeat(150)).trim();
    let guardWrites = true;
    for (const name of ["auth", "naming", "storage"]) {
      const w = await call(client, "memstate_set", {
        project_id: GUARD_PROJECT, new_project: true, keypath: `decisions.${name}`, value: bigValue(name),
      });
      guardWrites = guardWrites && !w.isError;
    }
    r = await call(client, "memstate_get", { project_id: GUARD_PROJECT, keypath: "decisions" });
    check("get: a subtree above the content budget returns previews",
      guardWrites && !r.isError && r.data.truncated === true && r.data.total_count === 3 &&
        r.data.memories.every((m) => m.content === undefined && m.content_bytes > 4000 &&
          typeof m.preview === "string" && m.preview.split(" ").length <= 41) &&
        typeof r.data.note === "string" && r.text.length < 3000,
      (r.text ?? JSON.stringify(r)).slice(0, 500));
    r = await call(client, "memstate_get", { project_id: GUARD_PROJECT, keypath: "decisions.auth" });
    check("get: one keypath above the budget reads in full",
      !r.isError && r.data.truncated === undefined && r.data.memories.length === 1 &&
        r.data.memories[0].content === bigValue("auth"),
      (r.text ?? JSON.stringify(r)).slice(0, 300));
    r = await call(client, "memstate_delete_project", { project_id: GUARD_PROJECT });
    check("read guard: test project deleted", !r.isError, JSON.stringify(r));

    r = await call(client, "memstate_search", {
      project_id: PROJECT,
      query: "second value",
      mode: "fts",
    });
    check("search: hits carry a preview and no content",
      !r.isError &&
        r.data.results.some((h) =>
          h.keypath === "config.alpha" && h.preview === "second value" && h.content === undefined),
      JSON.stringify(r));

    // ---- remember: explicit keypath and heading extraction ---------------
    r = await call(client, "memstate_remember", {
      project_id: PROJECT,
      keypath: "notes.explicit",
      content: "one explicit memory",
    });
    check("remember: explicit keypath stores one item",
      !r.isError && r.data.method === "explicit" && r.data.items.length === 1 &&
        r.data.items[0].keypath === "notes.explicit",
      JSON.stringify(r));

    r = await call(client, "memstate_remember", {
      project_id: PROJECT,
      content:
        "intro prose before headings\n\n" +
        "## Decisions\n\n### Storage\nuse sqlite\n\n" +
        "### Auth\ntokens only\n\n" +
        "## TODOs\n\n### Ship\nship it\n",
      category: "note",
    });
    const kps = r.isError ? [] : r.data.items.map((i) => i.keypath).sort();
    check("remember: heading extraction maps sections and aliases",
      !r.isError &&
        r.data.method === "headings" &&
        JSON.stringify(kps) ===
          JSON.stringify(["decisions.auth", "decisions.storage", "preamble", "todo.ship"]),
      JSON.stringify(kps));

    r = await call(client, "memstate_remember", {
      project_id: PROJECT,
      content: "prose with no headings at all",
    });
    check("remember: headingless prose lands at preamble",
      !r.isError &&
        r.data.items.length === 1 &&
        r.data.items[0].keypath === "preamble",
      JSON.stringify(r));

    r = await call(client, "memstate_remember", {
      project_id: PROJECT,
      content: "\n\n",
    });
    check("remember: whitespace-only content with no keypath is an error",
      r.isError && r.message.includes("headings"),
      JSON.stringify(r));

    r = await call(client, "memstate_remember", {
      project_id: PROJECT,
      keypath: "notes.explicit",
      content: "one explicit memory",
      bogus_field: "daemon must reject unknown fields",
    });
    check("remember: unknown request field is rejected",
      r.isError && r.message.includes("bogus_field"),
      JSON.stringify(r));

    // ---- reads ------------------------------------------------------------
    r = await call(client, "memstate_get", { project_id: PROJECT });
    const domains = r.isError ? [] : outlineTop(r.data.tree);
    check("get: tree lists top-level domains and counts memories",
      !r.isError &&
        JSON.stringify(domains) ===
          JSON.stringify(["config", "decisions", "notes", "preamble", "todo"]) &&
        r.data.total_memories === 6,
      JSON.stringify({ domains, total: r.data?.total_memories }));

    r = await call(client, "memstate_get", {
      project_id: PROJECT,
      keypath: "config",
    });
    check("get: keypath read returns content",
      !r.isError &&
        r.data.memories.length === 1 &&
        r.data.memories[0].content === "second value",
      JSON.stringify(r));
    check("get: a memory carries a date and no row fields",
      !r.isError && /^\d{4}-\d{2}-\d{2}$/.test(r.data.memories[0].updated) &&
        r.data.memories[0].id === undefined && r.data.memories[0].created_at === undefined &&
        r.data.memories[0].project_id === undefined && r.data.memories[0].version === 2,
      JSON.stringify(r));

    r = await call(client, "memstate_get", {
      project_id: PROJECT,
      keypath: "config",
      include_content: false,
    });
    check("get: include_content=false strips content",
      !r.isError && r.data.memories[0].content === "",
      JSON.stringify(r));

    // ---- search -----------------------------------------------------------
    r = await call(client, "memstate_search", {
      project_id: PROJECT,
      query: "sqlite",
    });
    check("search: default mode is hybrid and degrades to fts without Ollama",
      !r.isError &&
        r.data.mode === "hybrid" &&
        typeof r.data.degraded === "string" &&
        r.data.results.some((h) => h.keypath === "decisions.storage" &&
          h.sources.length === 1 && h.sources[0] === "fts"),
      JSON.stringify(r));

    r = await call(client, "memstate_search", { project_id: PROJECT, query: "sqlite", rerank: false });
    check("search: rerank=false is accepted when the daemon has no reranker",
      !r.isError && r.data.results.some((h) => h.keypath === "decisions.storage") && r.data.reranker === undefined,
      JSON.stringify(r));
    r = await call(client, "memstate_search", { project_id: PROJECT, query: "sqlite", rerank: true });
    check("search: rerank=true is not an error when the daemon has no reranker, and the result says why",
      !r.isError && r.data.results.some((h) => h.keypath === "decisions.storage") &&
      r.data.reranker === undefined && String(r.data.rerank_degraded).includes("MEMSTATE_RERANK_MODEL"),
      JSON.stringify(r));

    // ---- write hints -----------------------------------------------------
    // A memory of several facts is not found by a search for one of them
    // (field test of 2026-11-19: a list of 13 facts at "gotchas"). The
    // result of such a write says so.
    const HINTS = "hint_checks";
    const bullets = (n) => Array.from({ length: n }, (_, i) => `- fact number ${i} about the build`).join("\n");
    r = await call(client, "memstate_set", { project_id: HINTS, new_project: true, keypath: "gotchas.build_list", value: bullets(5) });
    check("hint: a value with five list items gets a hint",
      !r.isError && /5 list items/.test(r.data.hint ?? ""), JSON.stringify(r));
    r = await call(client, "memstate_set", { project_id: HINTS, keypath: "gotchas.build_pair", value: "The build has two steps:\n" + bullets(2) });
    check("hint: a short value with a short list gets no hint",
      !r.isError && r.data.hint === undefined, JSON.stringify(r));
    r = await call(client, "memstate_set", { project_id: HINTS, keypath: "notes.long_text", value: "word ".repeat(400) });
    check("hint: a value above 1500 bytes gets a hint",
      !r.isError && /2000 bytes/.test(r.data.hint ?? ""), JSON.stringify(r));
    // ---- refused writes ---------------------------------------------------
    // User decisions of 2026-11-19, after a test agent on a second project
    // stored each of these through MCP with no complaint.
    r = await call(client, "memstate_set", { project_id: HINTS, keypath: "gotchas", value: "all the traps of the build" });
    check("refuse: a write to the name of an area",
      r.isError && /"gotchas" is an area/.test(r.message) && /gotchas\.<topic>/.test(r.message), JSON.stringify(r));
    r = await call(client, "memstate_remember", { project_id: HINTS, keypath: "decisions", content: "every decision in one memory" });
    check("refuse: memstate_remember with the name of an area as keypath",
      r.isError && /"decisions" is an area/.test(r.message), JSON.stringify(r));
    for (const [bad, good] of [
      ["notes.selftest-2026-11-19", "notes.selftest_2026_11_19"],
      ["Notes.SelfTest", "notes.selftest"],
      ["notes..double dot", "notes.double_dot"],
    ]) {
      r = await call(client, "memstate_set", { project_id: HINTS, keypath: bad, value: "a fact" });
      check(`refuse: keypath ${bad} is not snake_case, and the error gives ${good}`,
        r.isError && r.message.includes(`"${good}"`), JSON.stringify(r));
    }
    r = await call(client, "memstate_remember", { project_id: HINTS, root: "My-Notes", content: "## A\n\n### B\ntext\n" });
    check("refuse: a root that is not snake_case", r.isError && /root "My-Notes"/.test(r.message), JSON.stringify(r));
    r = await call(client, "memstate_set", { project_id: HINTS, keypath: "selftest", value: "one segment is a valid keypath" });
    check("refuse: one lowercase segment is not refused (format only, any depth)", !r.isError, JSON.stringify(r));
    // The texts are put together here, so that this file holds no text
    // with the shape of a credential.
    const fakeSecrets = {
      "an API key": "sk-" + "a1B2c3D4e5".repeat(3),
      "a GitHub token": "ghp_" + "a1B2c3D4e5F6".repeat(3),
      "an AWS access key id": "AKIA" + "ABCDEFGHIJKLMNOP",
      "a Slack token": "xoxb-" + "1234567890-abcdefghij",
      "a private key block": "-----BEGIN OPENSSH " + "PRIVATE KEY-----",
      "a JSON Web Token": ["eyJhbGciOiJIUzI1NiJ9", "eyJzdWIiOiIxMjM0NTY3ODkwIn0", "c2lnbmF0dXJlX3RleHQ"].join("."),
      "a memstate repository key": "msk1_" + "a1B2c3D4e5_-".repeat(4).slice(0, 43),
    };
    for (const [kind, text] of Object.entries(fakeSecrets)) {
      r = await call(client, "memstate_set", { project_id: HINTS, keypath: "config.deploy_login", value: `The deploy uses ${text} for the upload.` });
      check(`refuse: a value with ${kind}, and the error does not repeat it`,
        r.isError && r.message.includes(kind) && !r.message.includes(text), JSON.stringify(r).replace(text, "<cut>"));
    }
    r = await call(client, "memstate_remember", { project_id: HINTS, content: "## Config\n\n### Deploy\nkey " + fakeSecrets["a GitHub token"] + "\n" });
    check("refuse: a summary with a credential", r.isError && /GitHub token/.test(r.message), "");
    r = await call(client, "memstate_get", { project_id: HINTS, keypath: "config" });
    check("refuse: a refused write stored nothing", !r.isError && r.data.total_count === 0, JSON.stringify(r));
    r = await call(client, "memstate_set", { project_id: HINTS, keypath: "config.deploy_login", value: "The login flow asks for a password and a token. The password is in the vault of the team, entry deploy." });
    check("refuse: a note that names a password, with no credential in it, is stored", !r.isError, JSON.stringify(r));
    r = await call(client, "memstate_remember", { project_id: HINTS, keypath: "task.summary.2026_11_19", content: "## Done\n" + bullets(9) + "\n" + "word ".repeat(400) });
    check("hint: a task summary is long by design and gets no hint",
      !r.isError && r.data.hint === undefined, JSON.stringify(r));
    r = await call(client, "memstate_remember", { project_id: HINTS, content: "## Gotchas\n" + bullets(3) + "\n\n## Decisions\n\n### Use sqlite\nOne file.\n" });
    check("refuse: a heading that is an area with text below it, before any write",
      r.isError && /"gotchas" is an area/.test(r.message) && /### <topic>/.test(r.message), JSON.stringify(r));
    r = await call(client, "memstate_get", { project_id: HINTS, keypath: "decisions.use_sqlite" });
    check("refuse: the refused summary wrote none of its sections", !r.isError && r.data.total_count === 0, JSON.stringify(r));
    r = await call(client, "memstate_remember", { project_id: HINTS, content: "## Decisions\n\n### Use wal\nReads do not wait.\n" });
    check("hint: one fact below each heading gets no hint",
      !r.isError && r.data.hint === undefined, JSON.stringify(r));
    // A memory that only names other memories came before the memory with
    // the answer in the field test. A memory with text of its own can name
    // other memories.
    r = await call(client, "memstate_set", { project_id: HINTS, keypath: "notes.where_to_look", value: "See notes.fixture_contents, notes.verification_commands and decisions.test_library." });
    check("hint: a short memory that names three keypaths gets a hint",
      !r.isError && /names 3 other keypaths/.test(r.data.hint ?? ""), JSON.stringify(r));
    r = await call(client, "memstate_set", { project_id: HINTS, keypath: "notes.build_order", value: "The build runs the daemon first and the proxy second, because the proxy test starts the daemon binary. " + "The order is in the Makefile target build. ".repeat(8) + "See notes.fixture_contents, notes.verification_commands and decisions.test_library." });
    check("hint: a memory with text of its own can name three keypaths",
      !r.isError && r.data.hint === undefined, JSON.stringify(r));
    r = await call(client, "memstate_remember", { project_id: HINTS, content: "Loose text with no heading and no keypath." });
    check("hint: text with no heading says where it went",
      !r.isError && r.data.items[0].keypath === "preamble" && /preamble/.test(r.data.hint ?? ""), JSON.stringify(r));
    r = await call(client, "memstate_set", { project_id: HINTS, keypath: "notes.parent", value: "a memory with a memory below it" });
    r = await call(client, "memstate_set", { project_id: HINTS, keypath: "notes.parent.child", value: "the memory below it" });
    r = await call(client, "memstate_get", { project_id: HINTS, keypath: "notes.parent", recursive: false });
    check("get: recursive=false reads one memory that has memories below it",
      !r.isError && r.data.memories.length === 1 && r.data.memories[0].content === "a memory with a memory below it",
      JSON.stringify(r));
    r = await call(client, "memstate_delete_project", { project_id: HINTS });
    check("hint: test project deleted", !r.isError, JSON.stringify(r));

    r = await call(client, "memstate_search", {
      project_id: PROJECT,
      query: "sqlite",
      mode: "fts",
    });
    check("search: fts finds current content",
      !r.isError &&
        r.data.mode === "fts" &&
        r.data.results.some((h) => h.keypath === "decisions.storage"),
      JSON.stringify(r));

    r = await call(client, "memstate_search", {
      project_id: PROJECT,
      query: "sqlite zzzznonsense",
      mode: "fts",
    });
    check("search: fts requires every word",
      !r.isError && r.data.total_found === 0,
      JSON.stringify(r));

    r = await call(client, "memstate_search", {
      project_id: PROJECT,
      query: "sqlite zzzznonsense",
      mode: "hybrid",
    });
    check("search: hybrid matches on any word",
      !r.isError && r.data.results.some((h) => h.keypath === "decisions.storage"),
      JSON.stringify(r));

    r = await call(client, "memstate_search", {
      project_id: PROJECT,
      query: "zanzibar",
    });
    check("search: superseded content is not indexed",
      !r.isError && r.data.total_found === 0,
      JSON.stringify(r));
    check("search: zero hits is an empty array, never null",
      !r.isError && Array.isArray(r.data.results) && r.data.results.length === 0,
      JSON.stringify(r));

    r = await call(client, "memstate_search", {
      project_id: PROJECT,
      query: "sqlite",
      category: "note",
    });
    check("search: category filter matches",
      !r.isError && r.data.results.some((h) => h.keypath === "decisions.storage"),
      JSON.stringify(r));

    r = await call(client, "memstate_search", {
      project_id: PROJECT,
      query: "sqlite",
      category: "gotcha",
    });
    check("search: category filter excludes other categories",
      !r.isError && r.data.total_found === 0,
      JSON.stringify(r));

    r = await call(client, "memstate_search", {
      project_id: PROJECT,
      query: "sqlite",
      keypath_prefix: "notes",
    });
    check("search: keypath_prefix filter excludes other subtrees",
      !r.isError && r.data.total_found === 0,
      JSON.stringify(r));

    r = await call(client, "memstate_search", {
      project_id: PROJECT,
      query: "sqlite",
      mode: "semantic",
    });
    check("search: semantic fails fast when embedder is unreachable",
      r.isError && r.message.includes("embed query"),
      JSON.stringify(r));

    // ---- history and delete -----------------------------------------------
    r = await call(client, "memstate_history", {
      project_id: PROJECT,
      keypath: "config.alpha",
    });
    check("history: two versions after one supersede",
      !r.isError && r.data.total_versions === 2,
      JSON.stringify(r));

    r = await call(client, "memstate_delete", {
      project_id: PROJECT,
      keypath: "config.alpha",
    });
    check("delete: single keypath tombstoned",
      !r.isError && r.data.deleted_count === 1,
      JSON.stringify(r));

    r = await call(client, "memstate_get", { project_id: PROJECT, keypath: "config" });
    check("delete: tombstoned keypath gone from reads",
      !r.isError && Array.isArray(r.data.memories) && r.data.memories.length === 0,
      JSON.stringify(r));

    r = await call(client, "memstate_history", {
      project_id: PROJECT,
      keypath: "config.alpha",
    });
    check("delete: history keeps all versions plus tombstone",
      !r.isError && r.data.total_versions === 3,
      JSON.stringify(r));

    r = await call(client, "memstate_set", {
      project_id: PROJECT,
      keypath: "config.alpha",
      value: "revived value",
    });
    const revived = await call(client, "memstate_get", {
      project_id: PROJECT,
      keypath: "config.alpha",
    });
    check("delete: rewrite resurrects a tombstoned keypath",
      !r.isError &&
        !revived.isError &&
        revived.data.memories[0]?.content === "revived value",
      JSON.stringify(revived));

    // ---- recursive delete ---------------------------------------------------
    await call(client, "memstate_set", {
      project_id: PROJECT, keypath: "branches.tmp.todo", value: "a",
    });
    await call(client, "memstate_set", {
      project_id: PROJECT, keypath: "branches.tmp.notes", value: "b",
    });
    r = await call(client, "memstate_delete", {
      project_id: PROJECT,
      keypath: "branches.tmp",
      recursive: true,
    });
    check("delete: recursive removes the whole subtree",
      !r.isError &&
        r.data.deleted_count === 2 &&
        r.data.deleted_keypaths.sort().join(",") ===
          "branches.tmp.notes,branches.tmp.todo",
      JSON.stringify(r));

    // ---- project soft-delete and revival ------------------------------------
    r = await call(client, "memstate_delete_project", { project_id: PROJECT });
    check("delete_project: reports deleted memory count",
      !r.isError && r.data.deleted_count > 0,
      JSON.stringify(r));

    r = await call(client, "memstate_get", { project_id: PROJECT });
    check("delete_project: reads on a soft-deleted project fail",
      r.isError && r.message.includes("soft-deleted"),
      JSON.stringify(r));

    r = await call(client, "memstate_set", {
      project_id: PROJECT,
      keypath: "config.beta",
      value: "revive project",
    });
    check("delete_project: a write to a soft-deleted project needs new_project",
      r.isError && r.message.includes("new_project") && r.message.includes("revive"),
      JSON.stringify(r));
    r = await call(client, "memstate_set", {
      project_id: PROJECT,
      keypath: "config.beta",
      value: "revive project",
      new_project: true,
    });
    const tree = await call(client, "memstate_get", { project_id: PROJECT });
    check("delete_project: a write with new_project revives the project with memories intact",
      !r.isError && !tree.isError && tree.data.total_memories > 1,
      JSON.stringify(tree));

    // ---- shared scope ----------------------------------------------------------
    // The reserved project `_shared` holds facts that hold in every
    // repository. The daemon allows only preferences.*, profile.*,
    // practices.*, lessons.*, host.<slug>.env.* and host.<slug>.tools.*
    // there.
    const instr = client.getInstructions() ?? "";
    const hostSlug = /host slug is "([a-z0-9_]+)"/.exec(instr)?.[1] ?? "";
    check("instructions: describe the shared scope and this host's slug",
      instr.includes("Shared scope") && hostSlug !== "",
      "");
    r = await call(client, "memstate_set", {
      scope: "shared", keypath: "preferences.commit_style",
      value: "short subjects, no trailers",
    });
    check("shared scope: preferences write is accepted",
      !r.isError && r.data.action === "created",
      JSON.stringify(r));
    r = await call(client, "memstate_set", { scope: "shared", keypath: "todo.x", value: "nope" });
    check("shared scope: todo write is rejected with the allowed shapes",
      r.isError && r.message.includes("allowed"),
      JSON.stringify(r));
    r = await call(client, "memstate_set", { scope: "shared", keypath: "lessons.zsh_word_splitting", value: "quote it" });
    check("shared scope: a lesson is accepted",
      !r.isError && r.data.project_id === "_shared",
      JSON.stringify(r));
    r = await call(client, "memstate_set", { scope: "shared", keypath: "practices.go_table_tests", value: "name subtests after the input" });
    check("shared scope: a practice is accepted",
      !r.isError && r.data.project_id === "_shared",
      JSON.stringify(r));
    r = await call(client, "memstate_set", { scope: "user", keypath: "preferences.x", value: "v" });
    check("shared scope: the old scope name is refused with the new one",
      r.isError && r.message.includes('scope="shared"'),
      JSON.stringify(r));
    r = await call(client, "memstate_set", { project_id: "_scratch", keypath: "preferences.x", value: "nope", new_project: true });
    check("shared scope: other reserved ids are rejected",
      r.isError && r.message.includes("reserved"),
      JSON.stringify(r));
    r = await call(client, "memstate_set", {
      scope: "shared", project_id: PROJECT, keypath: "preferences.x", value: "nope",
    });
    check("shared scope: scope and project_id together is an error",
      r.isError,
      JSON.stringify(r));
    r = await call(client, "memstate_set", {
      scope: "shared", keypath: `host.${hostSlug}.env.go_bin`,
      value: "go binaries live in ~/.go/bin",
    });
    check("shared scope: this host's env write is accepted",
      !r.isError && r.data.action === "created",
      JSON.stringify(r));
    r = await call(client, "memstate_set", {
      scope: "shared", keypath: "host.other_box.env.go_bin",
      value: "go binaries live in /opt/go/bin on the other box",
    });
    check("shared scope: another host's env write is accepted",
      !r.isError,
      JSON.stringify(r));
    r = await call(client, "memstate_get", { project_id: PROJECT });
    const sharedKeys = outlineKeypaths(r.data?.shared?.tree);
    const hostKeys = sharedKeys.filter((k) => k.startsWith("host."));
    check("get: tree carries the shared scope pruned to this host",
      !r.isError && r.data.shared.host === hostSlug &&
        sharedKeys.some((k) => k.startsWith("preferences.")) &&
        hostKeys.length > 0 && hostKeys.every((k) => k.startsWith(`host.${hostSlug}.`)) &&
        sharedKeys.length === 4 &&
        r.data.shared.total_memories === 4,
      JSON.stringify(r.data?.shared));
    r = await call(client, "memstate_search", { scope: "shared", query: "go binaries live", mode: "fts" });
    check("search: shared scope drops other hosts",
      !r.isError && r.data.results.length === 1 &&
        r.data.results[0].keypath === `host.${hostSlug}.env.go_bin`,
      JSON.stringify(r));
    r = await call(client, "memstate_remember", {
      scope: "shared", content: "## Preferences\nanswer tersely\n\n## Todo\nfinish\n",
    });
    check("remember: shared scope rejects a summary with a todo section",
      r.isError,
      JSON.stringify(r));
    r = await call(client, "memstate_get", { scope: "shared", keypath: "preferences" });
    check("remember: the rejected summary wrote nothing",
      !r.isError && r.data.memories.length === 1 &&
        r.data.memories[0].content.includes("no trailers"),
      JSON.stringify(r));
    // A soft-deleted _shared project must not break every project read.
    r = await call(client, "memstate_delete_project", { project_id: "_shared" });
    check("shared scope: the reserved project can be soft-deleted",
      !r.isError,
      JSON.stringify(r));
    r = await call(client, "memstate_get", { project_id: PROJECT });
    check("get: a deleted shared scope yields an empty shared block, not an error",
      !r.isError && r.data.tree.length > 0 && r.data.shared.total_memories === 0,
      JSON.stringify(r));
    r = await call(client, "memstate_set", {
      scope: "shared", keypath: "preferences.commit_style",
      value: "short subjects, no trailers, imperative mood",
    });
    const userTree = await call(client, "memstate_get", { scope: "shared" });
    check("shared scope: a write revives the reserved project",
      !r.isError && r.data.action === "superseded" &&
        !userTree.isError && userTree.data.total_memories >= 1,
      JSON.stringify([r, userTree]));

    // ---- session project ------------------------------------------------------
    // The cwd project stays the default. project_name pins a session once,
    // with caution rules against misspelled or invented names.
    check("instructions: describe the session project override",
      instr.includes("Session project") && instr.includes("new_project"),
      "");
    r = await call(client, "memstate_set", { project_id: "other_proj", keypath: "notes.a", value: "seed", new_project: true });
    check("session: seed another project", !r.isError, JSON.stringify(r));
    r = await call(client, "memstate_get", { project_name: "nope_project" });
    check("session: an unknown project_name needs new_project",
      r.isError && r.message.includes("new_project") && r.message.includes("list_projects"),
      JSON.stringify(r));
    r = await call(client, "memstate_get", { project_name: "regress_tests", new_project: true });
    check("session: a near-duplicate name is refused even with new_project",
      r.isError && r.message.includes(`"${PROJECT}"`),
      JSON.stringify(r));
    r = await call(client, "memstate_get", { project_name: "otherproj", new_project: true });
    check("session: a name equal after normalization is refused",
      r.isError && r.message.includes('"other_proj"'),
      JSON.stringify(r));
    r = await call(client, "memstate_get", { project_name: "_shared" });
    check("session: a reserved name is refused with a pointer to scope=shared",
      r.isError && r.message.includes('scope="shared"'),
      JSON.stringify(r));
    r = await call(client, "memstate_get", { project_name: "Bad-Name" });
    check("session: a malformed name is refused",
      r.isError && r.message.includes("snake_case"),
      JSON.stringify(r));
    r = await call(client, "memstate_set", {
      project_name: "other_proj", scope: "shared", keypath: "preferences.x", value: "v",
    });
    check("session: project_name with scope=shared is an error",
      r.isError,
      JSON.stringify(r));
    r = await call(client, "memstate_get", { project_name: "taxes_2026", new_project: true });
    check("session: a clearly new name with new_project pins the session",
      !r.isError && r.data.session_project === "taxes_2026" && r.data.project_id === "taxes_2026",
      JSON.stringify(r));
    r = await call(client, "memstate_set", { keypath: "notes.b", value: "pinned write" });
    check("session: later calls without project_id use the pinned project",
      !r.isError && r.data.project_id === "taxes_2026" && r.data.session_project === "taxes_2026",
      JSON.stringify(r));
    r = await call(client, "memstate_get", { project_name: "other_proj" });
    check("session: a second different project_name is an error",
      r.isError && r.message.includes("pinned"),
      JSON.stringify(r));
    r = await call(client, "memstate_get", { project_name: "taxes_2026" });
    check("session: the same project_name again is fine",
      !r.isError,
      JSON.stringify(r));
    r = await call(client, "memstate_set", { project_id: PROJECT, keypath: "config.gamma", value: "explicit id beats the pin" });
    check("session: explicit project_id still reaches another project",
      !r.isError && r.data.project_id === PROJECT,
      JSON.stringify(r));
    const projects = await call(client, "memstate_get", { list_projects: true });
    const ids = projects.data.projects.map((p) => p.id);
    check("session: refused names created no project",
      !ids.includes("nope_project") && !ids.includes("regress_tests") && !ids.includes("otherproj") &&
        ids.includes("taxes_2026"),
      ids.join(","));
    // A fresh proxy has no pin; an existing id pins it directly. Its cwd
    // basename slugs to PROJECT.
    const freshCwd = path.join(tmp, "regress_test");
    fs.mkdirSync(freshCwd);
    await withProxy(env, freshCwd, async (fresh) => {
      let f = await call(fresh, "memstate_get", {});
      check("session: a new proxy starts on the cwd default without a pin",
        !f.isError && f.data.project_id === PROJECT && f.data.session_project === undefined,
        JSON.stringify(f));
      f = await call(fresh, "memstate_get", { project_name: "other_proj" });
      check("session: an existing project_name pins without new_project",
        !f.isError && f.data.session_project === "other_proj" && f.data.project_id === "other_proj",
        JSON.stringify(f));
      f = await call(fresh, "memstate_search", { query: "seed", mode: "fts" });
      check("session: search without project_id uses the pin",
        !f.isError && f.data.results.length === 1 && f.data.project_id === "other_proj" &&
          f.data.results[0].project_id === undefined && f.data.results[0].id === undefined,
        JSON.stringify(f));
      // The pin is published for the recall hook: one file per proxy
      // process under <db dir>/recall/pins, "cwd\nproject\n".
      const pinned = readPins(tmp);
      check("session: a pin writes a pin file for the recall hook",
        pinned.some((l) => l[0] === fs.realpathSync(freshCwd) && l[1] === "other_proj"),
        JSON.stringify(pinned));
    });
    // Only the closed proxy's file goes; the main proxy's own pin stays.
    const freshPin = (l) => l[0] === fs.realpathSync(freshCwd);
    await waitFor(() => !readPins(tmp).some(freshPin), 3000);
    check("session: the pin file is removed when the proxy exits",
      !readPins(tmp).some(freshPin),
      JSON.stringify(readPins(tmp)));

    // ---- project creation gate ------------------------------------------------
    // Outside a git repository the directory name is not a project. A write
    // to the cwd default is refused until that project exists, unless the
    // call carries new_project=true. Reads, explicit project_id and a pinned
    // session are free. The home directory never gets a default for writes.
    const gateCwd = path.join(tmp, "gate_dir");
    fs.mkdirSync(gateCwd);
    await withProxy(env, gateCwd, async (g) => {
      let f = await call(g, "memstate_get", {});
      check("gate: a read from a non-repo dir with no project is free",
        !f.isError && f.data.project_id === "gate_dir" && f.data.total_memories === 0,
        JSON.stringify(f));
      f = await call(g, "memstate_set", { keypath: "notes.a", value: "v" });
      check("gate: a write that would create the cwd project is refused",
        f.isError && f.message.includes("new_project") && f.message.includes('"gate_dir"'),
        JSON.stringify(f));
      f = await call(g, "memstate_remember", { content: "## Notes\n\n### Topic\nbody\n" });
      check("gate: remember is gated like set",
        f.isError && f.message.includes("new_project"),
        JSON.stringify(f));
      f = await call(g, "memstate_set", { project_id: PROJECT, keypath: "config.delta", value: "explicit" });
      check("gate: explicit project_id bypasses the gate",
        !f.isError && f.data.project_id === PROJECT,
        JSON.stringify(f));
      f = await call(g, "memstate_set", { keypath: "notes.a", value: "v", new_project: true });
      check("gate: new_project=true creates the cwd project",
        !f.isError && f.data.project_id === "gate_dir",
        JSON.stringify(f));
      f = await call(g, "memstate_set", { keypath: "notes.b", value: "w" });
      check("gate: once the project exists, writes need no flag",
        !f.isError && f.data.project_id === "gate_dir",
        JSON.stringify(f));
    });
    // After "memstate join", the id of the joined project names the project
    // of the join (user decision 2026-12-13). A plain directory with the old
    // name writes with no flag, and the write lands in the project of the
    // join, because /projects lists the old id with joined_into.
    const joinCwd = path.join(tmp, "joined_dir");
    fs.mkdirSync(joinCwd);
    await withProxy(env, joinCwd, async (j) => {
      await call(j, "memstate_set", { keypath: "notes.old_dir", value: "from the old directory", new_project: true });
      await call(j, "memstate_set", { project_id: "join_target", keypath: "notes.target", value: "t", new_project: true });
    });
    execFileSync(DAEMON, ["join", "joined_dir", "join_target", "--yes", "--newest", "--db", env.MEMSTATE_DB], { env, stdio: "ignore" });
    await withProxy(env, joinCwd, async (j) => {
      let f = await call(j, "memstate_set", { keypath: "notes.after_join", value: "written after the join" });
      check("join: a write from the directory of a joined project needs no flag and lands in the project of the join",
        !f.isError && f.data.project_id === "join_target",
        JSON.stringify(f));
      f = await call(j, "memstate_get", { keypath: "notes.old_dir" });
      check("join: a read from the directory of a joined project reads the project of the join",
        !f.isError && f.data.memories?.[0]?.content === "from the old directory",
        JSON.stringify(f));
      f = await call(j, "memstate_get", { list_projects: true });
      check("join: list_projects names the project of the join for the old id",
        !f.isError && f.data.projects.some((p) => p.id === "joined_dir" && p.joined_into === "join_target"),
        JSON.stringify(f));
    });

    // The cwd basename resembles an existing project: refused, the existing
    // id named, and new_project does not override that.
    const nearCwd = path.join(tmp, "regress_tests");
    fs.mkdirSync(nearCwd);
    await withProxy(env, nearCwd, async (n) => {
      let f = await call(n, "memstate_set", { keypath: "notes.a", value: "v", new_project: true });
      check("gate: a cwd that looks like an existing project is refused",
        f.isError && f.message.includes(`"${PROJECT}"`) && f.message.includes("project_name"),
        JSON.stringify(f));
      f = await call(n, "memstate_set", { project_name: PROJECT, keypath: "notes.near", value: "pinned" });
      check("gate: pinning the existing project is the way out",
        !f.isError && f.data.project_id === PROJECT && f.data.session_project === PROJECT,
        JSON.stringify(f));
    });
    // ---- system directory ------------------------------------------------------
    // A desktop app that is not started from a project runs its MCP servers
    // from C:\WINDOWS\system32. Such a directory names no project: writes to
    // the default are refused with the way out, reads and explicit ids work.
    // The real system directory: a faked SystemRoot never reaches a child on
    // Windows (libuv puts the real one back), and running the proxy from
    // there writes nothing there.
    const sysCwd = process.platform === "win32"
      ? path.join(process.env.SystemRoot || process.env.windir || "C:\\Windows", "System32")
      : "/usr";
    const sysSlug = process.platform === "win32" ? "system32" : "usr";
    const sysEnv = env;
    await withProxy(sysEnv, sysCwd, async (s) => {
      // Here the instructions name the directory and the way out, which is
      // their longest form. They must still be below the cut of the client.
      const sysChars = (s.getInstructions() ?? "").length;
      check("budget: the instructions of a system directory fit below 4,096 characters",
        sysChars > 0 && sysChars <= 4096, `${sysChars} chars`);
      let f = await call(s, "memstate_set", { keypath: "notes.a", value: "v" });
      check("system dir: a write to the default project is refused",
        f.isError && f.message.includes("system directory") && f.message.includes("project_name"),
        JSON.stringify(f));
      f = await call(s, "memstate_set", { keypath: "notes.a", value: "v", new_project: true });
      check("system dir: new_project does not open it",
        f.isError && f.message.includes("system directory"),
        JSON.stringify(f));
      f = await call(s, "memstate_set", { project_id: sysSlug, keypath: "notes.a", value: "v" });
      check("system dir: its name is refused as an explicit target",
        f.isError && f.message.includes("not a project"),
        JSON.stringify(f));
      f = await call(s, "memstate_set", { project_id: PROJECT, keypath: "config.sys", value: "explicit" });
      check("system dir: an explicit project_id works",
        !f.isError && f.data.project_id === PROJECT,
        JSON.stringify(f));
      f = await call(s, "memstate_set", { project_name: PROJECT, keypath: "config.sys2", value: "pinned" });
      check("system dir: pinning an existing project works",
        !f.isError && f.data.project_id === PROJECT,
        JSON.stringify(f));
    });
    // A client that offers workspace roots names the directory the session
    // works in; the proxy derives the default from it, not from its cwd.
    const rootDir = path.join(tmp, "roots_proj");
    fs.mkdirSync(rootDir);
    {
      const transport = new StdioClientTransport({
        command: process.execPath, args: [PROXY], env: sysEnv, cwd: sysCwd, stderr: "ignore",
      });
      const rc = new Client({ name: "regression-roots", version: "0.0.0" }, { capabilities: { roots: {} } });
      rc.setRequestHandler(ListRootsRequestSchema, async () => ({
        roots: [{ uri: pathToFileURL(rootDir).href, name: "roots_proj" }],
      }));
      await rc.connect(transport);
      try {
        const f = await call(rc, "memstate_get", {});
        check("roots: the default project follows the client's workspace root",
          !f.isError && f.data.project_id === "roots_proj",
          JSON.stringify(f));
        const w = await call(rc, "memstate_set", { keypath: "notes.r", value: "v", new_project: true });
        check("roots: a write creates the root's project, not the cwd's",
          !w.isError && w.data.project_id === "roots_proj",
          JSON.stringify(w));
      } finally {
        await rc.close();
      }
    }
    // A linked worktree belongs to the project of its main repository, in
    // the proxy and in the scripts. Before 2026-12-12 each worktree got a
    // project named after its own directory.
    {
      const wtMain = path.join(tmp, "wt_main");
      const wtDir = path.join(tmp, "wt_feature");
      fs.mkdirSync(wtMain);
      const git = (...args) => execFileSync("git", ["-C", wtMain, "-c", "core.hooksPath=", ...args], { stdio: "ignore" });
      git("init", "-q");
      git("-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "--allow-empty", "-m", "first");
      git("worktree", "add", "-q", wtDir);
      await withProxy(env, wtDir, async (w) => {
        const f = await call(w, "memstate_get", {});
        check("worktree: the default project is the main repository's",
          !f.isError && f.data.project_id === "wt_main",
          JSON.stringify(f));
      });
      const wtPy = process.platform === "win32" ? "python" : "python3";
      const wtSet = path.resolve(__dirname, "..", "skill", "scripts", "memstate_set.py");
      const ws = spawnSync(wtPy, [wtSet, "--keypath", "notes.worktree", "--value", "v"], { cwd: wtDir, env, encoding: "utf8" });
      check("worktree (python): a write lands in the main repository's project",
        ws.status === 0 && ws.stdout.includes("wt_main") && !ws.stdout.includes("wt_feature"),
        JSON.stringify({ code: ws.status, out: ws.stdout, err: ws.stderr }));
    }
    // Skipped when the home directory itself is a git repository.
    let homeIsRepo = true;
    try {
      execFileSync("git", ["-C", os.homedir(), "rev-parse", "--show-toplevel"], { stdio: "ignore" });
    } catch {
      homeIsRepo = false;
    }
    const homeId = path.basename(os.homedir()).toLowerCase().replace(/[^a-z0-9]+/g, "_").replace(/^_+|_+$/g, "");
    if (!homeIsRepo) {
      await withProxy(env, os.homedir(), async (h) => {
        let f = await call(h, "memstate_set", { keypath: "notes.a", value: "v", new_project: true });
        check("gate: a write from the home directory is refused even with new_project",
          f.isError && f.message.includes("home directory") && f.message.includes("project_name") &&
            f.message.includes('scope="shared"'),
          JSON.stringify(f));
        f = await call(h, "memstate_set", { keypath: "notes.a", value: "v", strict_scope: false });
        check("loose: a write from the home directory stays refused",
          f.isError && f.message.includes("home directory"),
          JSON.stringify(f));
        f = await call(h, "memstate_get", { project_name: homeId, new_project: true });
        check("home: the home directory's name is refused as a pin",
          f.isError && f.message.includes("home directory") && f.message.includes('scope="shared"'),
          JSON.stringify(f));
        f = await call(h, "memstate_set", { scope: "shared", keypath: "preferences.gate", value: "v" });
        check("gate: the shared scope is open from the home directory",
          !f.isError && f.data.project_id === "_shared",
          JSON.stringify(f));
        f = await call(h, "memstate_set", { project_name: "other_proj", keypath: "notes.home", value: "v" });
        check("gate: a pin from the home directory writes to the pinned project",
          !f.isError && f.data.project_id === "other_proj" && f.data.session_project === "other_proj",
          JSON.stringify(f));
      });
    }
    // Explicit project_id follows the same rule: no creation without
    // new_project=true, and a near-duplicate is refused outright.
    r = await call(client, "memstate_set", { project_id: "fresh_explicit", keypath: "notes.a", value: "v" });
    check("gate: an explicit project_id that does not exist is refused without new_project",
      r.isError && r.message.includes("new_project") && r.message.includes('"fresh_explicit"'),
      JSON.stringify(r));
    r = await call(client, "memstate_set", { project_id: "regress_tests", keypath: "notes.a", value: "v", new_project: true });
    check("gate: an explicit near-duplicate id is refused even with new_project",
      r.isError && r.message.includes(`"${PROJECT}"`) && r.message.includes("memstate CLI"),
      JSON.stringify(r));
    r = await call(client, "memstate_remember", { project_id: "fresh_explicit", content: "## Notes\n\n### Topic\nbody\n", new_project: true });
    check("gate: new_project=true creates an explicit project",
      !r.isError && r.data.project_id === "fresh_explicit",
      JSON.stringify(r));
    r = await call(client, "memstate_set", { project_id: "fresh_explicit", keypath: "notes.b", value: "w" });
    check("gate: an existing explicit project needs no flag",
      !r.isError && r.data.project_id === "fresh_explicit",
      JSON.stringify(r));

    // The Python skill scripts apply the same rule, one-shot, with
    // --new-project. Each run spawns its own child daemon on the same DB.
    const PY = process.platform === "win32" ? "python" : "python3";
    const SET_PY = path.resolve(__dirname, "..", "skill", "scripts", "memstate_set.py");
    const py = (cwd, args) => {
      const out = spawnSync(PY, [SET_PY, ...args], { cwd, env, encoding: "utf8" });
      return { code: out.status, err: out.stderr, out: out.stdout };
    };
    const pyCwd = path.join(tmp, "gate_py");
    fs.mkdirSync(pyCwd);
    const readyBeforePy = readyLines(daemonLog);
    let p = py(pyCwd, ["--keypath", "notes.a", "--value", "v"]);
    check("gate (python): a write that would create the cwd project is refused",
      p.code !== 0 && p.err.includes("--new-project") && p.err.includes('"gate_py"'),
      JSON.stringify(p));
    p = py(pyCwd, ["--keypath", "notes.a", "--value", "v", "--new-project"]);
    check("gate (python): --new-project creates the cwd project",
      p.code === 0 && p.out.includes('"gate_py"'),
      JSON.stringify(p));
    p = py(pyCwd, ["--keypath", "notes.b", "--value", "w"]);
    check("gate (python): once the project exists, writes need no flag",
      p.code === 0,
      JSON.stringify(p));
    // The scripts make the same three refusals and give the same hints as
    // the proxy (user request of 2026-11-19). The rules are a second
    // implementation in _client.py, so each one has a check here.
    const REM_PY = path.resolve(__dirname, "..", "skill", "scripts", "memstate_remember.py");
    const pyRem = (args) => {
      const out = spawnSync(PY, [REM_PY, ...args], { cwd: pyCwd, env, encoding: "utf8" });
      return { code: out.status, err: out.stderr, out: out.stdout };
    };
    const pyBullets = Array.from({ length: 5 }, (_, i) => `- fact number ${i} about the build`).join("\n");
    p = py(pyCwd, ["--keypath", "gotchas", "--value", "all the traps"]);
    check("refuse (python): a write to the name of an area",
      p.code === 1 && p.err.includes('"gotchas" is an area') && p.err.includes("gotchas.<topic>"), JSON.stringify(p));
    p = py(pyCwd, ["--keypath", "Notes.Self-Test", "--value", "a fact"]);
    check("refuse (python): a keypath that is not snake_case, and the error gives the corrected one",
      p.code === 1 && p.err.includes('"notes.self_test"'), JSON.stringify(p));
    const pyToken = "ghp_" + "a1B2c3D4e5F6".repeat(3);
    p = py(pyCwd, ["--keypath", "config.deploy_login", "--value", `the deploy uses ${pyToken}`]);
    check("refuse (python): a value with a credential, and the error does not repeat it",
      p.code === 1 && p.err.includes("a GitHub token") && !p.err.includes(pyToken), JSON.stringify(p).replace(pyToken, "<cut>"));
    const pyRepoKey = "msk1_" + "a1B2c3D4e5_-".repeat(4).slice(0, 43);
    p = py(pyCwd, ["--keypath", "config.repo_key", "--value", `the key of .memstate is ${pyRepoKey}`]);
    check("refuse (python): a value with a memstate repository key, and the error does not repeat it",
      p.code === 1 && p.err.includes("a memstate repository key") && !p.err.includes(pyRepoKey), JSON.stringify(p).replace(pyRepoKey, "<cut>"));
    p = py(pyCwd, ["--keypath", "config.deploy_login", "--value", "The password is in the vault of the team."]);
    check("refuse (python): a note that names a password is stored, with no hint",
      p.code === 0 && !p.out.includes('"hint"'), JSON.stringify(p));
    p = py(pyCwd, ["--keypath", "notes.build_list", "--value", pyBullets]);
    check("hint (python): a value with five list items gets a hint",
      p.code === 0 && /"hint": "5 list items/.test(p.out), JSON.stringify(p));
    p = py(pyCwd, ["--keypath", "notes.long_text", "--value", "word ".repeat(400)]);
    check("hint (python): a value above 1500 bytes gets a hint",
      p.code === 0 && /"hint": "2000 bytes/.test(p.out), JSON.stringify(p).slice(0, 300));
    p = py(pyCwd, ["--keypath", "notes.where_to_look", "--value", "See notes.a, notes.b and decisions.c."]);
    check("hint (python): a short memory that names three keypaths gets a hint",
      p.code === 0 && /names 3 other keypaths/.test(p.out), JSON.stringify(p));
    p = pyRem(["--content", "## Gotchas\nloose text\n\n## Decisions\n\n### Use sqlite\nOne file.\n"]);
    check("refuse (python): a heading that is an area with text below it",
      p.code === 1 && p.err.includes("gotchas") && p.err.includes("is an area"), JSON.stringify(p));
    p = pyRem(["--keypath", "decisions", "--content", "every decision"]);
    check("refuse (python): memstate_remember.py with the name of an area as keypath",
      p.code === 1 && p.err.includes('"decisions" is an area'), JSON.stringify(p));
    p = pyRem(["--root", "My-Notes", "--content", "## A\n\n### B\ntext\n"]);
    check("refuse (python): a root that is not snake_case",
      p.code === 1 && p.err.includes('root "My-Notes"'), JSON.stringify(p));
    p = pyRem(["--content", "## Decisions\n\n### Use sqlite\nOne file.\n"]);
    check("refuse (python): one fact below each heading is stored, so the refused summary wrote nothing",
      p.code === 0 && p.out.includes('"action": "created"') && !p.out.includes('"hint"'), JSON.stringify(p));
    p = pyRem(["--content", "Loose text with no heading."]);
    check("hint (python): text with no heading says where it went",
      p.code === 0 && /"hint": "The text before the first heading/.test(p.out), JSON.stringify(p));
    p = pyRem(["--keypath", "task.summary.2026_11_19", "--content", "## Done\n" + pyBullets + "\n" + "word ".repeat(400)]);
    check("hint (python): a task summary gets no hint",
      p.code === 0 && !p.out.includes('"hint"'), JSON.stringify(p).slice(0, 300));
    // memstate_audit.py applies the write rules to the memories that the
    // store holds. The project gate_py holds one memory for each hint rule
    // from the checks above.
    const AUDIT_PY = path.resolve(__dirname, "..", "skill", "scripts", "memstate_audit.py");
    const au = spawnSync(PY, [AUDIT_PY], { cwd: pyCwd, env, encoding: "utf8" });
    const audit = au.status === 0 ? JSON.parse(au.stdout) : { findings: [], by_rule: {} };
    const auditRule = (kp) => audit.findings.filter((f) => f.keypath === kp).map((f) => f.rule).join(",");
    check("audit (python): each stored memory that breaks a hint rule is a finding, and no other memory is",
      au.status === 0 && audit.project_id === "gate_py" &&
      auditRule("notes.build_list") === "list_items" && auditRule("notes.long_text") === "size" &&
      auditRule("notes.where_to_look") === "index" && auditRule("preamble") === "preamble" &&
      auditRule("task.summary.2026_11_19") === "" && auditRule("notes.a") === "" &&
      audit.findings.length === 4 && audit.by_rule.size === 1 && !au.stdout.includes("fact number"),
      JSON.stringify({ code: au.status, err: au.stderr, out: (au.stdout || "").slice(0, 900) }));
    // The scripts cannot store a memory that breaks a refusal rule, so
    // these rules are checked on audit_memory directly.
    const auditUnit = spawnSync(PY, ["-c", [
      "import json, sys",
      "sys.path.insert(0, sys.argv[1])",
      "from _client import audit_memory",
      "rules = lambda k, c, s=False: [f['rule'] for f in audit_memory(k, c, s)]",
      "print(json.dumps({",
      "  'area': rules('gotchas', 'one trap'),",
      "  'area_shared': rules('preferences', 'x', True),",
      "  'format': audit_memory('Notes.Self-Test', 'a fact'),",
      "  'secret': audit_memory('config.login', 'the deploy uses ' + sys.argv[2]),",
      "  'clean': rules('decisions.use_sqlite', 'One file.'),",
      "}))",
    ].join("\n"), path.dirname(AUDIT_PY), pyToken], { env, encoding: "utf8" });
    const unit = auditUnit.status === 0 ? JSON.parse(auditUnit.stdout) : null;
    check("audit (python): an area keypath, a bad keypath and a credential are findings, and the credential is not printed",
      unit !== null && unit.area.join() === "area_keypath" && unit.area_shared.length === 0 &&
      unit.format[0].rule === "keypath_format" && unit.format[0].use === "notes.self_test" &&
      unit.secret[0].rule === "credential" && unit.secret[0].detail.includes("a GitHub token") &&
      !auditUnit.stdout.includes(pyToken) && unit.clean.length === 0,
      JSON.stringify({ code: auditUnit.status, err: auditUnit.stderr, out: (auditUnit.stdout || "").replace(pyToken, "<cut>") }));
    check("log (python): the scripts write the daemon log next to MEMSTATE_DB",
      readyLines(daemonLog) > readyBeforePy,
      `${readyLines(daemonLog)} MEMSTATE_READY lines, ${readyBeforePy} before the Python runs`);
    p = py(nearCwd, ["--keypath", "notes.a", "--value", "v", "--new-project"]);
    check("gate (python): a cwd that looks like an existing project is refused",
      p.code !== 0 && p.err.includes(`"${PROJECT}"`),
      JSON.stringify(p));
    p = py(pyCwd, ["--project", "fresh_py", "--keypath", "notes.a", "--value", "v"]);
    check("gate (python): an explicit project that does not exist is refused without --new-project",
      p.code !== 0 && p.err.includes("--new-project"),
      JSON.stringify(p));
    if (!homeIsRepo) {
      p = py(os.homedir(), ["--keypath", "notes.a", "--value", "v", "--new-project"]);
      check("gate (python): a write from the home directory is refused",
        p.code !== 0 && p.err.includes("home directory"),
        JSON.stringify(p));
      p = py(os.homedir(), ["--scope", "shared", "--keypath", "preferences.gate_py", "--value", "v"]);
      check("gate (python): the shared scope is open from the home directory",
        p.code === 0,
        JSON.stringify(p));
    }

    if (!homeIsRepo) {
      r = await call(client, "memstate_set", { project_id: homeId, keypath: "notes.a", value: "v", new_project: true });
      check("home: the home directory's name is refused as an explicit write target",
        r.isError && r.message.includes("home directory"),
        JSON.stringify(r));
      r = await call(client, "memstate_get", { project_id: homeId });
      check("home: reading the home directory's name stays possible for migration",
        !r.isError,
        JSON.stringify(r));
      p = py(pyCwd, ["--project", homeId, "--keypath", "notes.a", "--value", "v", "--new-project"]);
      check("home (python): the home directory's name is refused as an explicit write target",
        p.code !== 0 && p.err.includes("home directory"),
        JSON.stringify(p));
    }

    // Ids that start with "_" are reserved; the shared scope is scope="shared".
    r = await call(client, "memstate_get", { project_id: "_shared" });
    check("reserved: project_id _shared is refused with a pointer to scope=shared",
      r.isError && r.message.includes('scope="shared"'),
      JSON.stringify(r));
    const listed = await call(client, "memstate_get", { list_projects: true });
    check("reserved: list_projects hides _shared",
      !listed.isError && listed.data.projects.length > 0 && !listed.data.projects.some((q) => q.id.startsWith("_")),
      JSON.stringify(listed.data.projects.map((q) => q.id)));
    p = py(pyCwd, ["--project", "_shared", "--keypath", "preferences.x", "--value", "v"]);
    check("reserved (python): --project _shared is refused with a pointer to --scope shared",
      p.code !== 0 && p.err.includes("--scope shared"),
      JSON.stringify(p));
    const GET_PY = path.resolve(__dirname, "..", "skill", "scripts", "memstate_get.py");
    const pl = spawnSync(PY, [GET_PY, "--list-projects"], { cwd: pyCwd, env, encoding: "utf8" });
    check("reserved (python): --list-projects hides _shared",
      pl.status === 0 && !JSON.parse(pl.stdout).projects.some((q) => q.id.startsWith("_")),
      JSON.stringify({ code: pl.status, out: pl.stdout.slice(0, 200), err: pl.stderr }));

    // ---- loose mode -----------------------------------------------------------
    // strict_scope=false lifts the one creation rule for a proxy process and
    // nothing else.
    const looseCwd = path.join(tmp, "loose_dir");
    fs.mkdirSync(looseCwd);
    await withProxy(env, looseCwd, async (l) => {
      let f = await call(l, "memstate_set", { keypath: "notes.a", value: "v" });
      check("loose: strict by default, the cwd project is not created",
        f.isError && f.message.includes("new_project"),
        JSON.stringify(f));
      f = await call(l, "memstate_get", { strict_scope: "yes" });
      check("loose: a non-boolean strict_scope is an error",
        f.isError && f.message.includes("strict_scope"),
        JSON.stringify(f));
      f = await call(l, "memstate_get", { strict_scope: false });
      check("loose: strict_scope=false is acknowledged in the result",
        !f.isError && f.data.strict_scope === false,
        JSON.stringify(f));
      f = await call(l, "memstate_set", { keypath: "notes.a", value: "v" });
      check("loose: a write creates the cwd project without new_project",
        !f.isError && f.data.project_id === "loose_dir" && f.data.strict_scope === false,
        JSON.stringify(f));
      f = await call(l, "memstate_set", { project_id: "regress_tests", keypath: "notes.a", value: "v" });
      check("loose: a near-duplicate is still refused",
        f.isError && f.message.includes(`"${PROJECT}"`),
        JSON.stringify(f));
      f = await call(l, "memstate_set", { scope: "shared", keypath: "todo.x", value: "v" });
      check("loose: the shared-scope allowlist still applies",
        f.isError && f.message.includes("allowed"),
        JSON.stringify(f));
      f = await call(l, "memstate_get", { project_name: "pinned_scratch_area" });
      check("loose: a pin to a new project needs no new_project",
        !f.isError && f.data.session_project === "pinned_scratch_area",
        JSON.stringify(f));
      f = await call(l, "memstate_set", { strict_scope: true, project_id: "fresh_loose", keypath: "notes.a", value: "v" });
      check("loose: strict_scope=true restores the gate",
        f.isError && f.message.includes("new_project"),
        JSON.stringify(f));
      f = await call(l, "memstate_get", {});
      check("loose: a strict session carries no strict_scope field",
        !f.isError && !("strict_scope" in f.data),
        JSON.stringify(Object.keys(f.data ?? {})));
    });

    // new_project where nothing can be created is a mistake, not a no-op.
    r = await call(client, "memstate_get", { new_project: true });
    check("new_project: refused on a read without project_name",
      r.isError && r.message.includes("no effect"),
      JSON.stringify(r));
    r = await call(client, "memstate_set", { scope: "shared", keypath: "preferences.flag", value: "v", new_project: true });
    check("new_project: refused with scope=shared",
      r.isError && r.message.includes("no effect"),
      JSON.stringify(r));
    const repoCwd = path.resolve(__dirname, "..", "..");
    await withProxy(env, repoCwd, async (repo) => {
      const f = await call(repo, "memstate_set", { keypath: "notes.flag", value: "v", new_project: true });
      check("new_project: refused for the git repository's own project",
        f.isError && f.message.includes("no effect"),
        JSON.stringify(f));
    });
    const pr = spawnSync(PY, [SET_PY, "--keypath", "notes.flag", "--value", "v", "--new-project"], { cwd: repoCwd, env, encoding: "utf8" });
    check("new_project (python): refused for the git repository's own project",
      pr.status !== 0 && pr.stderr.includes("no effect"),
      JSON.stringify({ code: pr.status, err: pr.stderr }));

    const after = await call(client, "memstate_get", { list_projects: true });
    const afterIds = after.data.projects.map((p) => p.id);
    check("gate: refused writes created no project",
      afterIds.includes("gate_dir") && afterIds.includes("fresh_explicit") && afterIds.includes("gate_py") &&
        !afterIds.includes("regress_tests") && !afterIds.includes("fresh_py") &&
        (homeIsRepo || !afterIds.includes(homeId)),
      afterIds.join(","));

    // ---- error path -----------------------------------------------------------
    const bad = await client.callTool({ name: "memstate_set", arguments: {} });
    check("set: missing required fields is an error",
      bad.isError === true,
      JSON.stringify(bad));
    // The parameter is "value". The error named "content", the name of the
    // field of the daemon (report of a test agent, 2026-11-19).
    const noValue = await client.callTool({ name: "memstate_set", arguments: { project_id: PROJECT, keypath: "notes.empty", value: "" } });
    check("set: an empty value gets an error that names the parameter",
      noValue.isError === true && /value/.test(noValue.content?.[0]?.text ?? "") && !/content/.test(noValue.content?.[0]?.text ?? ""),
      JSON.stringify(noValue));

    // ---- default daemon mode --------------------------------------------------
    // One shared daemon per database is the default: a daemon that published
    // daemon.addr next to the DB is attached to; MEMSTATE_CHILD=1 keeps a
    // private daemon; a custom DB with no published daemon gets one too.
    {
      const smoke = async (extra) => {
        const e = { ...env, ...extra };
        const proxy = spawn(process.execPath, [PROXY, "--test"], { env: e, stdio: ["ignore", "pipe", "pipe"] });
        let out = "";
        proxy.stdout.on("data", (d) => (out += d));
        proxy.stderr.on("data", (d) => (out += d));
        await new Promise((resolve) => proxy.on("exit", resolve));
        return out;
      };
      await withSharedDaemon(env, async (addr) => {
        const out = await smoke({});
        check("mode: a proxy attaches to the daemon published in daemon.addr",
          out.includes("mode=shared") && out.includes(`http://${addr} `) && !out.includes("MEMSTATE_DB is ignored"),
          JSON.stringify(out));
        const child = await smoke({ MEMSTATE_CHILD: "1" });
        check("mode: MEMSTATE_CHILD=1 ignores daemon.addr and starts a private daemon",
          child.includes("mode=child") && !child.includes(`http://${addr} `),
          JSON.stringify(child));
      });
      const alone = await smoke({});
      check("mode: a custom DB with no published daemon gets a private daemon",
        alone.includes("mode=child"),
        JSON.stringify(alone));
    }

    // ---- recall hook ----------------------------------------------------------
    // A shared-mode daemon on the same DB publishes daemon.addr next to it;
    // `memstated recall` has no MEMSTATE_ADDR here, so it must discover the
    // daemon through that file. The cwd basename slugs to PROJECT.
    await withSharedDaemon(env, async () => {
      const cwd = path.join(tmp, "regress-test");
      fs.mkdirSync(cwd);
      const recall = (session, prompt = "why did we choose sqlite for the store") =>
        execFileSync(DAEMON, ["recall"], {
          env,
          input: JSON.stringify({ session_id: session, cwd, prompt }),
        }).toString();
      const first = recall("regress_s1");
      check("recall: finds the shared daemon via daemon.addr and injects a hit",
        first.includes(`<memstate-recall project="${PROJECT}">`) &&
          first.includes("### decisions"),
        JSON.stringify(first));
      check("recall: the scope block says whether the cwd project exists",
        first.includes(`<memstate-scope cwd_project="${PROJECT}" exists="true">`),
        JSON.stringify(first));
      check("recall: same session does not repeat a keypath",
        recall("regress_s1") === "",
        JSON.stringify(first));
      check("recall: a new session sees the keypath again",
        recall("regress_s2").includes("### decisions"),
        "");
      // A live pin file for this cwd redirects recall to the pinned project;
      // a dead one is pruned.
      const pinsDir = path.join(tmp, "recall", "pins");
      fs.mkdirSync(pinsDir, { recursive: true });
      fs.writeFileSync(path.join(pinsDir, String(process.pid)), `${cwd}\nother_proj\n`);
      fs.writeFileSync(path.join(pinsDir, "999999999"), `${cwd}\ndead_pin\n`);
      const pinnedOut = recall("regress_s3", "the seed note for the other project please");
      check("recall: a live pin file redirects recall to the pinned project",
        pinnedOut.includes(`<memstate-recall project="other_proj">`) && pinnedOut.includes("seed"),
        JSON.stringify(pinnedOut));
      check("recall: a dead pin file is pruned",
        !fs.existsSync(path.join(pinsDir, "999999999")),
        "");
      fs.rmSync(path.join(pinsDir, String(process.pid)), { force: true });
    });
  } finally {
    clearTimeout(watchdog);
    await client.close();
    fs.rmSync(tmp, { recursive: true, force: true });
  }

  await attachToSlowDaemon();
  await readFromOlderDaemon();
  await attachRetriesHealth();
  await noDaemonForRemoteAddr();
  await reconnectAfterDaemonStop();

  if (failures > 0) {
    process.stdout.write(`\n${failures} regression check(s) FAILED\n`);
    process.exit(1);
  }
  process.stdout.write("\nall regression checks passed\n");
}

// readPins lists the recall pin files under <db dir>/recall/pins as
// [cwd, project] pairs.
function readPins(dbDir) {
  const dir = path.join(dbDir, "recall", "pins");
  if (!fs.existsSync(dir)) return [];
  return fs.readdirSync(dir).map((n) => fs.readFileSync(path.join(dir, n), "utf8").split("\n"));
}

// waitFor polls cond until it holds or ms elapse.
async function waitFor(cond, ms) {
  const end = Date.now() + ms;
  while (!cond() && Date.now() < end) await new Promise((r) => setTimeout(r, 50));
}

// withProxy connects a second, fresh proxy (own process, own session pin)
// to the same DB in child mode, runs fn, and closes it.
async function withProxy(env, cwd, fn) {
  const transport = new StdioClientTransport({
    command: process.execPath,
    args: [PROXY],
    env,
    cwd,
    stderr: "ignore",
  });
  const fresh = new Client({ name: "regression-test-2", version: "0.0.0" });
  await fresh.connect(transport);
  try {
    await fn(fresh);
  } finally {
    await fresh.close();
  }
}

// withSharedDaemon starts `memstated --addr 127.0.0.1:0` with env, waits
// for its READY banner, runs fn, then stops it and waits for exit.
async function withSharedDaemon(env, fn) {
  const child = spawn(DAEMON, ["--addr", "127.0.0.1:0"], {
    env,
    stdio: ["ignore", "ignore", "pipe"],
  });
  const addr = await new Promise((resolve, reject) => {
    let buf = "";
    const timer = setTimeout(() => reject(new Error("shared daemon: no READY banner")), 5000);
    child.stderr.on("data", (chunk) => {
      buf += chunk.toString();
      const m = /MEMSTATE_READY addr=(\S+)/.exec(buf);
      if (m) {
        clearTimeout(timer);
        child.stderr.removeAllListeners("data");
        child.stderr.resume();
        resolve(m[1]);
      }
    });
    child.on("exit", (code) => reject(new Error(`shared daemon exited early (${code})`)));
  });
  const exited = new Promise((resolve) => child.on("exit", resolve));
  try {
    await fn(addr);
  } finally {
    execFileSync(DAEMON, ["stop", "--addr", addr], { env, stdio: "ignore" });
    await Promise.race([exited, new Promise((r) => setTimeout(r, 5000))]);
    if (child.exitCode === null) child.kill("SIGKILL");
  }
}

// readFromOlderDaemon: a daemon from before the read guard refuses the
// request field max_content_bytes, as it refuses each field it does not
// know. A newer proxy then got HTTP 400 for each keypath read (a client
// machine whose daemon is on another machine, or a daemon that was not
// restarted after an upgrade). The proxy must read again without the field,
// and must not ask that daemon a second time.
async function readFromOlderDaemon() {
  const home = fs.mkdtempSync(path.join(os.tmpdir(), "memstate-older-"));
  let refused = 0;
  const fake = http.createServer((req, res) => {
    let body = "";
    req.on("data", (chunk) => { body += chunk; });
    req.on("end", () => {
      const answer = (status, obj) => {
        res.writeHead(status, { "content-type": "application/json" });
        res.end(JSON.stringify(obj));
      };
      if (req.url.endsWith("/health")) {
        answer(200, { service: "memstate", version: "0.10.1", embed_model: "" });
      } else if (req.url.endsWith("/keypaths") && body.includes("max_content_bytes")) {
        refused++;
        answer(400, { error: 'json: unknown field "max_content_bytes"' });
      } else if (req.url.endsWith("/projects")) {
        answer(200, { projects: [{ id: "older", memory_count: 1 }] });
      } else if (req.url.endsWith("/memories/remember") && body.includes("deny_keypaths")) {
        refused++;
        answer(400, { error: 'json: unknown field "deny_keypaths"' });
      } else if (req.url.endsWith("/memories/remember")) {
        answer(200, { method: "headings", items: [{ keypath: "gotchas", action: "created", stored: { id: 2, project_id: "older", keypath: "gotchas", version: 1 } }] });
      } else if (req.url.endsWith("/memories/search") && body.includes('"rerank"')) {
        refused++;
        answer(400, { error: 'json: unknown field "rerank"' });
      } else if (req.url.endsWith("/memories/search")) {
        answer(200, { mode: "hybrid", query: "x", results: [{ id: 1, project_id: "older", keypath: "notes.a", preview: "from the older daemon" }], total_found: 1 });
      } else if (req.url.endsWith("/keypaths")) {
        answer(200, {
          memories: [{ id: 1, project_id: "older", keypath: "notes.a", content: "from the older daemon", version: 1, created_at: 1794900000 }],
          total_count: 1,
        });
      } else {
        answer(404, { error: `no route ${req.url}` });
      }
    });
  });
  await new Promise((resolve) => fake.listen(0, "127.0.0.1", resolve));
  const env = {
    ...process.env,
    MEMSTATE_ADDR: `127.0.0.1:${fake.address().port}`,
    HOME: home,
    MEMSTATE_NO_UPDATE_CHECK: "1",
    MEMSTATE_CONFIG: "off",
  };
  try {
    await withProxy(env, home, async (older) => {
      let r = await call(older, "memstate_get", { project_id: "older", keypath: "notes" });
      check("older daemon: a keypath read works without the content budget",
        !r.isError && r.data.memories?.[0]?.content === "from the older daemon" && refused === 1,
        JSON.stringify({ r, refused }));
      r = await call(older, "memstate_get", { project_id: "older", keypath: "notes" });
      check("older daemon: the proxy sends the field one time only",
        !r.isError && refused === 1,
        JSON.stringify({ r, refused }));
      // The same daemon has no reranker and refuses the field rerank.
      r = await call(older, "memstate_search", { project_id: "older", query: "daemon", rerank: false });
      check("older daemon: a search with rerank=false works without the field",
        !r.isError && r.data.results?.[0]?.keypath === "notes.a" && refused === 2,
        JSON.stringify({ r, refused }));
      r = await call(older, "memstate_search", { project_id: "older", query: "daemon", rerank: true });
      check("older daemon: rerank=true works without the field, and the result says why",
        !r.isError && r.data.results?.[0]?.keypath === "notes.a" && refused === 3 &&
        String(r.data.rerank_degraded).includes("no reranker"),
        JSON.stringify({ r, refused }));
      // The same daemon does not know deny_keypaths. The summary is stored
      // as that daemon stores it, and the result has the hint.
      r = await call(older, "memstate_remember", { project_id: "older", content: "## Gotchas\nloose text\n" });
      check("older daemon: a summary is stored without deny_keypaths, with the area hint",
        !r.isError && refused === 4 && /"gotchas" is an area/.test(r.data.hint ?? ""),
        JSON.stringify({ r, refused }));
    });
    // The script has the same rule for that daemon.
    const remPy = path.resolve(__dirname, "..", "skill", "scripts", "memstate_remember.py");
    // Not spawnSync: the fake daemon is in this process and must answer.
    const out = await new Promise((resolve) => {
      const child = spawn(process.platform === "win32" ? "python" : "python3",
        [remPy, "--project", "older", "--content", "## Gotchas\nloose text\n"], { cwd: home, env });
      let stdout = "", stderr = "";
      child.stdout.on("data", (d) => (stdout += d));
      child.stderr.on("data", (d) => (stderr += d));
      const timer = setTimeout(() => child.kill(), 15000);
      child.on("exit", (status) => { clearTimeout(timer); resolve({ status, stdout, stderr }); });
    });
    check("older daemon (python): a summary is stored without deny_keypaths, with the area hint",
      out.status === 0 && refused === 5 && /"gotchas\\" is an area/.test(out.stdout),
      JSON.stringify({ code: out.status, out: out.stdout, err: out.stderr, refused }));
  } finally {
    fake.close();
    fs.rmSync(home, { recursive: true, force: true });
  }
}

// attachToSlowDaemon: a daemon on another machine answers /health late,
// because a new connection costs two round trips. On 2026-09-25 a daemon at
// 10.66.0.1 over WireGuard (280 ms round trip) took 680 ms, the proxy gave up
// after 500 ms, and it tried to start its own daemon on an address that was
// not local. The proxy must wait for the daemon and attach to it. A proxy that
// starts a daemon writes the daemon log next to the DB. runProxy removes
// MEMSTATE_DB, so the DB is under $HOME, and an empty $HOME shows that no
// daemon was started.
async function attachToSlowDaemon() {
  const home = fs.mkdtempSync(path.join(os.tmpdir(), "memstate-attach-"));
  const fake = http.createServer((req, res) => {
    setTimeout(() => {
      if (req.url === "/health") {
        res.writeHead(200, { "content-type": "application/json" });
        res.end(JSON.stringify({ service: "memstate", version: "test", embed_model: "" }));
      } else {
        res.writeHead(404);
        res.end();
      }
    }, 800);
  });
  await new Promise((resolve) => fake.listen(0, "127.0.0.1", resolve));
  const addr = `127.0.0.1:${fake.address().port}`;
  try {
    const out = await runProxy(addr, home);
    check("attach: a daemon that answers /health slowly is attached",
      out.includes("mode=attach"),
      out.trim());
    check("attach: no second daemon is started for it",
      !fs.existsSync(path.join(home, ".memstate", "memstated.log")),
      "the proxy started a daemon");
  } finally {
    fake.close();
    fs.rmSync(home, { recursive: true, force: true });
  }
}

// attachRetriesHealth: on 2026-09-26 the VPS behind 10.66.0.1 dropped most new
// TCP connections, because its conntrack table was full. One /health probe
// timed out, and the proxy started its own daemon at once. The proxy must probe
// again before it gives up. The fake daemon holds the first /health request
// past the probe timeout, and answers the next request at once.
async function attachRetriesHealth() {
  const home = fs.mkdtempSync(path.join(os.tmpdir(), "memstate-retry-"));
  let requests = 0;
  const fake = http.createServer((req, res) => {
    requests++;
    setTimeout(() => {
      res.writeHead(200, { "content-type": "application/json" });
      res.end(JSON.stringify({ service: "memstate", version: "test", embed_model: "" }));
    }, requests === 1 ? 4000 : 0);
  });
  await new Promise((resolve) => fake.listen(0, "127.0.0.1", resolve));
  const addr = `127.0.0.1:${fake.address().port}`;
  try {
    const out = await runProxy(addr, home);
    check("retry: a daemon that misses one /health probe is attached",
      out.includes("mode=attach"),
      out.trim());
    check("retry: no second daemon is started for it",
      !fs.existsSync(path.join(home, ".memstate", "memstated.log")),
      "the proxy started a daemon");
  } finally {
    fake.closeAllConnections();
    fake.close();
    fs.rmSync(home, { recursive: true, force: true });
  }
}

// noDaemonForRemoteAddr: a daemon cannot listen on an address of another
// machine. On 2026-09-26 the proxy tried to start one on 10.66.0.1:8767 and
// the daemon failed with "bind: The requested address is not valid in its
// context". When nothing answers at an IP address that this machine does not
// have, the proxy must fail with a clear message and start no daemon.
// 192.0.2.1 is in TEST-NET-1 (RFC 5737), so no machine has it.
async function noDaemonForRemoteAddr() {
  const home = fs.mkdtempSync(path.join(os.tmpdir(), "memstate-remote-"));
  try {
    const out = await runProxy("192.0.2.1:8767", home);
    check("remote: the proxy says that it does not start a daemon there",
      out.includes("not an address of this machine"),
      out.trim());
    check("remote: no daemon is started for an address of another machine",
      !fs.existsSync(path.join(home, ".memstate", "memstated.log")),
      "the proxy started a daemon");
  } finally {
    fs.rmSync(home, { recursive: true, force: true });
  }
}

// reconnectAfterDaemonStop: a shared daemon with an idle timeout stops
// during a long turn. The proxy looked for its daemon one time, at startup,
// so each tool call of each open session then failed with "fetch failed"
// until someone started the daemon by hand (58 idle stops in one daemon log
// on 2026-11-15). When a request cannot connect, the proxy must find or
// start the daemon again and send the request one more time. Calls that
// fail together must start one daemon.
async function reconnectAfterDaemonStop() {
  const tmp = fs.mkdtempSync(path.join(os.tmpdir(), "memstate-reconnect-"));
  const addr = await new Promise((resolve) => {
    const srv = net.createServer();
    srv.listen(0, "127.0.0.1", () => {
      const { port } = srv.address();
      srv.close(() => resolve(`127.0.0.1:${port}`));
    });
  });
  const env = {
    ...process.env,
    MEMSTATE_ADDR: addr,
    MEMSTATE_DB: path.join(tmp, "reconnect.db"),
    MEMSTATE_NO_UPDATE_CHECK: "1",
    MEMSTATE_CONFIG: "off",
    MEMSTATE_EMBEDDING_URL: "http://127.0.0.1:9",
  };
  delete env.MEMSTATE_CHILD;
  delete env.MEMSTATE_IDLE_TIMEOUT;
  const log = path.join(tmp, "memstated.log");
  const answers = async () => {
    try {
      return (await fetch(`http://${addr}/health`)).ok;
    } catch {
      return false;
    }
  };
  const stopDaemon = async () => {
    execFileSync(DAEMON, ["stop", "--addr", addr], { env, stdio: "ignore" });
    for (let i = 0; i < 100 && (await answers()); i++) await new Promise((r) => setTimeout(r, 50));
    if (await answers()) throw new Error("reconnect: the daemon did not stop");
  };
  try {
    await withProxy(env, process.cwd(), async (client) => {
      let r = await call(client, "memstate_set", {
        project_id: "reconnect_test", keypath: "notes.before", value: "written before the stop", new_project: true,
      });
      check("reconnect: the proxy starts the daemon of MEMSTATE_ADDR",
        !r.isError && readyLines(log) === 1,
        JSON.stringify(r));

      await stopDaemon();
      r = await call(client, "memstate_get", { project_id: "reconnect_test", keypath: "notes.before" });
      check("reconnect: a read after the daemon stopped starts it again and succeeds",
        !r.isError && r.data.memories?.[0]?.content === "written before the stop" && readyLines(log) === 2,
        JSON.stringify(r));

      await stopDaemon();
      const many = await Promise.all([1, 2, 3, 4].map((n) =>
        call(client, "memstate_set", { project_id: "reconnect_test", keypath: `notes.after_${n}`, value: `value ${n}` })));
      check("reconnect: four writes that fail together all succeed",
        many.every((m) => !m.isError && m.data.action === "created"),
        JSON.stringify(many));
      check("reconnect: four writes that fail together start one daemon",
        readyLines(log) === 3,
        `${readyLines(log)} daemon starts in the log`);
      r = await call(client, "memstate_get", { project_id: "reconnect_test", keypath: "notes" });
      check("reconnect: each write is stored one time",
        !r.isError && r.data.total_count === 5 && r.data.memories.every((m) => m.version === 1),
        JSON.stringify(r));
    });
  } finally {
    if (await answers()) {
      try {
        execFileSync(DAEMON, ["stop", "--addr", addr], { env, stdio: "ignore" });
      } catch {}
      for (let i = 0; i < 100 && (await answers()); i++) await new Promise((r) => setTimeout(r, 50));
    }
    fs.rmSync(tmp, { recursive: true, force: true });
  }
}

// runProxy runs the proxy smoke test (`--test`) with MEMSTATE_ADDR=addr and
// HOME=home, and returns its stdout and stderr. MEMSTATE_DB is removed, so the
// DB and the daemon log of a started daemon are under home. The exit code is
// not checked: on Windows, Node can abort in process.exit while a fetch socket
// closes (libuv assertion in src\win\async.c), and the smoke test `--test`
// shows the same with any daemon.
async function runProxy(addr, home) {
  const env = { ...process.env, MEMSTATE_ADDR: addr, HOME: home, MEMSTATE_NO_UPDATE_CHECK: "1", MEMSTATE_CONFIG: "off" };
  delete env.MEMSTATE_DB;
  const proxy = spawn(process.execPath, [PROXY, "--test"], {
    env,
    stdio: ["ignore", "pipe", "pipe"],
  });
  let out = "";
  proxy.stdout.on("data", (d) => (out += d));
  proxy.stderr.on("data", (d) => (out += d));
  await new Promise((resolve) => proxy.on("exit", resolve));
  return out;
}

main().catch((err) => {
  process.stderr.write(`regression test error: ${err?.stack ?? err}\n`);
  process.exit(1);
});
