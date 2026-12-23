import { cp, mkdir, readFile, rm } from 'node:fs/promises';
import path from 'node:path';
import { fileURLToPath } from 'node:url';

const source = fileURLToPath(new URL('../dist/', import.meta.url));
const destination = fileURLToPath(
  new URL('../../cmd/server/spa/dist/', import.meta.url),
);
const index = await readFile(path.join(source, 'index.html'), 'utf8');

if (!index.includes('<div id="root"></div>') || !index.includes('/assets/')) {
  throw new Error('web/dist/index.html is not a complete Vite SPA entry.');
}

await rm(destination, { recursive: true, force: true });
await mkdir(path.dirname(destination), { recursive: true });
await cp(source, destination, { recursive: true });

console.log(`Copied the production SPA to ${destination}`);
