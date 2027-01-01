// Runs after "vite build". A broken build can end with exit code 0: when an
// inlang plugin could not be downloaded, Paraglide compiles no messages and
// every page that shows a text fails in the browser.
import { existsSync, readdirSync, readFileSync } from "node:fs";
import { resolve } from "node:path";

const problems = [];

const page = resolve("dist/index.html");
if (existsSync(page)) {
  const html = readFileSync(page, "utf8");
  const files = new Set(html.match(/\/_app\/immutable\/[\w./-]+/g));
  if (files.size === 0) problems.push("dist/index.html loads no scripts");
  for (const file of files) {
    if (!existsSync(`dist${file}`)) problems.push(`dist${file} is missing`);
  }
} else {
  problems.push("dist/index.html is missing");
}

function readJSON(path) {
  return JSON.parse(readFileSync(path, "utf8"));
}

// Read the compiled messages as text: Node cannot import them, because the code
// that Paraglide writes during a Vite build uses modules that only Vite knows.
const compiled = resolve("src/lib/paraglide");
let code = "";
if (existsSync(compiled)) {
  for (const file of readdirSync(compiled, { recursive: true })) {
    if (file.startsWith("messages") && file.endsWith(".js"))
      code += readFileSync(resolve(compiled, file), "utf8");
  }
}
const names = new Set(code.match(/\w+/g));
for (const locale of readJSON("project.inlang/settings.json").languageTags) {
  const texts = Object.entries(readJSON(`messages/${locale}.json`));
  const wrong = [];
  for (const [key, text] of texts) {
    // A placeholder or an escaped character looks different in the code.
    const plain = !/[{}`$\\\n]/.test(text);
    if (!names.has(key) || (plain && !code.includes(text))) wrong.push(key);
  }
  if (texts.length === 0 || wrong.length > 0) {
    const some = wrong.slice(0, 3).join(", ");
    problems.push(
      `${wrong.length} of ${texts.length} messages were not compiled for "${locale}" (${some})`,
    );
  }
}

if (problems.length > 0) {
  console.error(`The web build is not complete:\n- ${problems.join("\n- ")}`);
  process.exit(1);
}
