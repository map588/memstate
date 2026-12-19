/**
 * The write rules: what the proxy refuses, and the hint for a memory that
 * a search will not find. This is the only copy. The memstate CLI does not
 * apply them: it is the way for a person to store what the proxy refuses.
 */

export const AREAS = ["decisions", "todo", "notes", "gotchas", "questions", "files", "config", "arch"];

// A hint appears when the memory will be hard to find. A search finds a
// short memory with one fact. In a field test of 2026-11-19 a list of 13
// facts at "gotchas" hid each of its facts, and that parent memory came
// before its own child.
const HINT_LIST_ITEMS = 5;
const HINT_BYTES = 1500;
// A memory of at most HINT_INDEX_BYTES that names HINT_INDEX_REFS keypaths
// is a list of other memories. A longer memory has text of its own.
const HINT_INDEX_REFS = 3;
const HINT_INDEX_BYTES = 400;
const KEYPATH_REF = new RegExp(`\\b(?:${AREAS.join("|")})\\.[a-z0-9_]+`, "g");

// A keypath is lowercase snake_case segments joined by dots. Reads and
// deletes take any name, because stores hold names from older clients.
const KEYPATH_FORMAT = /^[a-z0-9_]+(?:\.[a-z0-9_]+)*$/;

// fixedKeypath gives the keypath in the correct format, or undefined when
// no simple change gives one.
function fixedKeypath(keypath: string): string | undefined {
  const fixed = keypath
    .toLowerCase()
    .replace(/[^a-z0-9_.]+/g, "_")
    .replace(/\.{2,}/g, ".")
    .replace(/^[._]+|[._]+$/g, "");
  return KEYPATH_FORMAT.test(fixed) ? fixed : undefined;
}

export function checkKeypathFormat(keypath: string, field: string): void {
  if (KEYPATH_FORMAT.test(keypath)) return;
  const fixed = fixedKeypath(keypath);
  throw new Error(
    `${field} "${keypath}" must be lowercase snake_case segments [a-z0-9_] joined by dots` +
      (fixed ? `: use "${fixed}".` : ".")
  );
}

// A memory at the bare name of an area takes the place of the facts that
// belong below it, and comes before them in a search.
export function checkNotArea(keypath: string): void {
  if (AREAS.includes(keypath)) {
    throw new Error(
      `"${keypath}" is an area, not a fact, and nothing was written. Use ${keypath}.<topic>, named after the fact.`
    );
  }
}

// SECRET_SHAPES are texts that are a credential with near certainty. A
// word such as "password" is not in the list: notes about a login flow
// hold it.
const SECRET_SHAPES: [string, RegExp][] = [
  ["a private key block", /-----BEGIN [A-Z ]*PRIVATE KEY-----/],
  ["an API key (sk-...)", /\bsk-[A-Za-z0-9_-]{20,}/],
  ["a GitHub token", /\b(?:gh[pousr]_[A-Za-z0-9]{36,}|github_pat_[A-Za-z0-9_]{22,})/],
  ["an AWS access key id", /\bAKIA[0-9A-Z]{16}\b/],
  ["a Slack token", /\bxox[baprs]-[A-Za-z0-9-]{10,}/],
  ["a JSON Web Token", /\beyJ[A-Za-z0-9_-]{10,}\.eyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}/],
  // The key that memstate v0.14 and v0.15 made for an encrypted memory
  // directory: msk1_ and 43 base64url characters.
  ["a memstate repository key", /\bmsk1_[A-Za-z0-9_-]{43}/],
];

// secretKind names the kind of credential that text holds. Nothing here
// returns or prints the text itself.
export function secretKind(text: string): string | undefined {
  return SECRET_SHAPES.find(([, shape]) => shape.test(text))?.[0];
}

export function checkNoSecret(text: string): void {
  const kind = secretKind(text);
  if (kind) {
    throw new Error(
      `The text holds ${kind}, and nothing was written. Memories are not a place for credentials: store where the secret is kept, not the secret.`
    );
  }
}

// areaHint is the hint for a memory at the name of an area, and for text
// that had no heading. The proxy refuses a write to an area; the hint is
// for a daemon from before the refusal of a heading split.
export function areaHint(keypaths: string[]): string | undefined {
  if (keypaths.some(isPreamble)) {
    return 'The text before the first heading went to "preamble". Give it a "## <area>" and "### <topic>" heading, or pass keypath.';
  }
  const areas = keypaths.filter((k) => AREAS.includes(k));
  if (areas.length === 0) return undefined;
  const names = areas.map((k) => `"${k}"`).join(", ");
  return (
    `${names} is an area, not a fact. Give each fact its keypath: <area>.<topic>, ` +
    'or a "### <topic>" heading below the area heading.'
  );
}

function isPreamble(keypath: string): boolean {
  return keypath === "preamble" || keypath.endsWith(".preamble");
}

// factRule gives the name of the rule and the hint for one memory whose
// text is known. A task summary is long by design and gets none.
function factRule(keypath: string, content: string): { rule: string; detail: string } | undefined {
  if (keypath.startsWith("task.")) return undefined;
  const items = content.split("\n").filter((line) => /^\s*(?:[-*]|\d+\.)\s+/.test(line)).length;
  if (items >= HINT_LIST_ITEMS) {
    return {
      rule: "list_items",
      detail: `${items} list items in one memory. If a search can ask for one item alone, write one memory for each item.`,
    };
  }
  const bytes = Buffer.byteLength(content, "utf8");
  const refs = new Set(content.match(KEYPATH_REF) ?? []).size;
  if (refs >= HINT_INDEX_REFS && bytes <= HINT_INDEX_BYTES) {
    return {
      rule: "index",
      detail: `This memory names ${refs} other keypaths and holds little else. The keypath tree is the index: a memory that lists other memories comes before them in a search.`,
    };
  }
  if (bytes > HINT_BYTES) {
    return {
      rule: "size",
      detail: `${bytes} bytes in one memory. A search finds a short memory with one fact: split this one if it holds more than one fact.`,
    };
  }
  return undefined;
}

export function factHint(keypath: string, content: string): string | undefined {
  return factRule(keypath, content)?.detail;
}

export interface Finding {
  rule: string;
  detail: string;
  use?: string; // the corrected keypath
}

// auditMemory applies the rules to a memory that the store holds already:
// one finding for each rule that it breaks. A finding never holds the text
// of the memory.
export function auditMemory(keypath: string, content: string, shared: boolean): Finding[] {
  const found: Finding[] = [];
  const kind = secretKind(content);
  if (kind) found.push({ rule: "credential", detail: `The text holds ${kind}.` });
  if (!KEYPATH_FORMAT.test(keypath)) {
    const use = fixedKeypath(keypath);
    found.push({
      rule: "keypath_format",
      detail: "The keypath is not lowercase snake_case segments joined by dots.",
      ...(use && { use }),
    });
  }
  // The daemon has its own keypath rule for the shared scope.
  if (!shared && AREAS.includes(keypath)) {
    found.push({
      rule: "area_keypath",
      detail: `"${keypath}" is an area, not a fact. Its facts belong at ${keypath}.<topic>, one memory for each fact.`,
    });
  }
  if (isPreamble(keypath)) {
    found.push({ rule: "preamble", detail: "Text that had no heading. Give it a keypath named after its fact." });
  }
  const fact = factRule(keypath, content);
  if (fact) found.push(fact);
  return found;
}
