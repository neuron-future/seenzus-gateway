import { readdir, readFile } from "node:fs/promises";
import { gzipSync } from "node:zlib";
const dist = new URL("../dist/", import.meta.url);
let raw = 0,
  gzip = 0;
for (const item of await readdir(dist, {
  recursive: true,
  withFileTypes: true,
})) {
  if (!item.isFile()) continue;
  const data = await readFile(item.parentPath + "/" + item.name);
  raw += data.length;
  gzip += gzipSync(data).length;
}
console.log(
  JSON.stringify({ bytes: raw, gzip_bytes: gzip, budget_bytes: 80000 }),
);
if (gzip >= 80000) process.exitCode = 1;
