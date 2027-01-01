// Runs after "vite build". A broken build can end with exit code 0: when an
// inlang plugin could not be downloaded, Paraglide compiles no messages and
// every page that shows a text fails in the browser.
import { existsSync, readFileSync } from "node:fs";
import { resolve } from "node:path";
import { pathToFileURL } from "node:url";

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

const compiled = resolve("src/lib/paraglide/messages.js");
let messages = {};
if (existsSync(compiled)) {
  messages = await import(pathToFileURL(compiled).href);
}
for (const locale of readJSON("project.inlang/settings.json").languageTags) {
  const texts = Object.entries(readJSON(`messages/${locale}.json`));
  const wrong = [];
  for (const [key, text] of texts) {
    const message = messages[key];
    if (typeof message !== "function") {
      wrong.push(key);
    } else if (!text.includes("{") && message({}, { locale }) !== text) {
      wrong.push(key); // A text with a placeholder depends on its value.
    }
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
