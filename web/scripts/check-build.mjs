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

// Look for the texts in the scripts themselves, because Paraglide compiles them
// without writing files. Most of them must be there. Some never are: the build
// leaves out a text that no page shows.
let code = "";
if (existsSync("dist/_app")) {
  for (const file of readdirSync("dist/_app", { recursive: true })) {
    if (file.endsWith(".js"))
      code += readFileSync(resolve("dist/_app", file), "utf8");
  }
}
code = code.replace(/\\u([0-9a-f]{4})/gi, (_, hex) =>
  String.fromCharCode(parseInt(hex, 16)),
);
for (const locale of readJSON("project.inlang/settings.json").languageTags) {
  // A placeholder, a quote or an escaped character looks different in a script.
  const texts = Object.values(readJSON(`messages/${locale}.json`)).filter(
    (text) => !/[{}`$"'\\\n]/.test(text),
  );
  const found = texts.filter((text) => code.includes(text)).length;
  if (found <= texts.length / 2) {
    problems.push(
      `only ${found} of ${texts.length} texts for "${locale}" are in the scripts`,
    );
  }
}

if (problems.length > 0) {
  console.error(`The web build is not complete:\n- ${problems.join("\n- ")}`);
  process.exit(1);
}
