import { execFileSync } from 'node:child_process';
import { mkdirSync, readdirSync, readFileSync, unlinkSync, writeFileSync } from 'node:fs';
import { join } from 'node:path';

// Resolve the same module as the backend, including go.work and local replacements.
const sdk = execFileSync('go', [
  'list', '-find', '-f', '{{.Module.Dir}}', 'github.com/DevilGenius/airgate-sdk/sdkgo',
], { cwd: join(import.meta.dir, '../backend'), encoding: 'utf8' }).trim();
const source = join(sdk, 'theme/src');
const target = join(import.meta.dir, '.airgate-sdk');
if (!sdk || !await Bun.file(join(source, 'index.ts')).exists()) {
  throw new Error(`Missing AirGate Web SDK: ${source}`);
}
// Compile against this project's React and types, never the Go module cache's parents.
mkdirSync(target, { recursive: true });
const stale = new Set(readdirSync(target).filter(file => /\.tsx?$/.test(file)));
for (const file of readdirSync(source)) {
  if (!/\.tsx?$/.test(file)) continue;
  const output = join(target, file);
  const content = readFileSync(join(source, file));
  if (!stale.delete(file) || !content.equals(readFileSync(output))) writeFileSync(output, content);
}
for (const file of stale) unlinkSync(join(target, file));
