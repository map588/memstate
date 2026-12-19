/**
 * memstate-mcp audit: list the memories of a project that break the write
 * rules (rules.ts). The proxy refuses a bad write or gives a hint, but the
 * store can hold memories from before those rules. The command writes
 * nothing. The memstate-rectify skill uses it to find and verify the work.
 */
import { parseArgs } from "util";
import { readMemories } from "./memories.js";
import { auditMemory } from "./rules.js";

export function main(argv: string[]): void {
  const { values } = parseArgs({
    args: argv,
    options: { project: { type: "string" }, shared: { type: "boolean", default: false } },
  });
  const scope = values.shared ? ["--shared"] : [];
  if (values.project !== undefined) scope.push("--project", values.project);
  const memories = readMemories(scope);
  if (!memories) return;
  const findings = memories.flatMap((m) =>
    auditMemory(m.keypath, m.content, values.shared === true).map((f) => ({
      keypath: m.keypath,
      bytes: Buffer.byteLength(m.content, "utf8"),
      ...f,
    }))
  );
  const byRule: Record<string, number> = {};
  for (const f of findings) byRule[f.rule] = (byRule[f.rule] ?? 0) + 1;
  const report = { project_id: memories[0].project_id, total_memories: memories.length, findings, by_rule: byRule };
  process.stdout.write(JSON.stringify(report, null, 2) + "\n");
}
