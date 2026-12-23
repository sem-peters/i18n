import { readFile, writeFile } from "node:fs/promises";
import { fileURLToPath } from "node:url";

const lockfilePath = fileURLToPath(
  new URL("../../web/package-lock.json", import.meta.url),
);
const reportPath = fileURLToPath(
  new URL("../../web/.license-report.json", import.meta.url),
);

// Exact SPDX IDs and expressions are allowlisted only after review. New or
// compound expressions fail closed instead of being parsed optimistically.
// MPL-2.0 applies to unmodified transitive Vite/lightningcss packages; P8-010
// must still review its source and notice obligations before release.
const allowedLicenses = [
  "0BSD",
  "Apache-2.0",
  "BSD-2-Clause",
  "BSD-3-Clause",
  "BSL-1.0",
  "BlueOak-1.0.0",
  "CC0-1.0",
  "ISC",
  "MIT",
  "MPL-2.0",
  "Unlicense",
  "Zlib",
];
const allowed = new Set(allowedLicenses);
const lockfile = JSON.parse(await readFile(lockfilePath, "utf8"));

if (!lockfile.packages || typeof lockfile.packages !== "object") {
  throw new Error("web/package-lock.json has no packages object");
}

const packages = [];
const unapproved = [];
for (const [path, details] of Object.entries(lockfile.packages)) {
  if (path === "" || details.link === true) {
    continue;
  }
  const name = details.name ?? path.split("node_modules/").at(-1) ?? path;
  const license = typeof details.license === "string" ? details.license : null;
  const entry = {
    name,
    path,
    version: details.version ?? null,
    license,
    dev: details.dev === true,
  };
  packages.push(entry);
  if (license === null || !allowed.has(license)) {
    unapproved.push(entry);
  }
}

packages.sort((left, right) => left.path.localeCompare(right.path));
unapproved.sort((left, right) => left.path.localeCompare(right.path));
const report = {
  schemaVersion: "i18n.dependency-licenses.v1",
  source: "web/package-lock.json",
  allowedLicenses,
  packageCount: packages.length,
  packages,
  unapproved,
};
await writeFile(reportPath, `${JSON.stringify(report, null, 2)}\n`);

if (unapproved.length > 0) {
  for (const entry of unapproved) {
    console.error(
      `error: ${entry.path}@${entry.version ?? "unknown"} has missing or unapproved license ${entry.license ?? "null"}`,
    );
  }
  console.error(`error: license report written to ${reportPath}`);
  process.exitCode = 1;
} else {
  console.log(
    `web licenses: ${packages.length} locked packages approved; report written to ${reportPath}`,
  );
}
