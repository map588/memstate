import { execFileSync } from "child_process";
import { resolveDaemonBin } from "./config.js";

export interface Memory {
  project_id: string;
  keypath: string;
  content: string;
  category?: string;
  topics?: string[];
  created_at: number; // seconds
}

/**
 * readMemories reads the current memories of a project through "memstated
 * get --json". That verb reads the SQLite file, so no daemon is needed. It
 * derives the project of the working directory and hides the shared facts
 * of other hosts. A project with no memories is an error of the verb, so the
 * result holds at least one memory. When the verb fails, its reason is on
 * stderr already: the function sets exit code 1 and gives undefined.
 */
export function readMemories(scope: string[]): Memory[] | undefined {
  try {
    const out = execFileSync(resolveDaemonBin(), ["get", "--json", ...scope], {
      encoding: "utf8",
      maxBuffer: 1 << 30,
      stdio: ["ignore", "pipe", "inherit"],
    });
    return (JSON.parse(out) as { memories: Memory[] }).memories;
  } catch (err) {
    if (typeof (err as { status?: unknown }).status !== "number") throw err;
    process.exitCode = 1;
    return undefined;
  }
}
