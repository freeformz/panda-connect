import { createHash } from 'node:crypto';
import { copyFile, mkdir, readFile, rm, writeFile } from 'node:fs/promises';
import { compile } from 'svelte/compiler';

const dist = new URL('./dist/ui/', import.meta.url);
const source = (path) => new URL(path, import.meta.url);

// Connect beta.4 versions the entry URL, but relative imports don't inherit its query string.
function versionImport(code, file, contents) {
  const specifier = `from './${file}'`;
  const parts = code.split(specifier);
  if (parts.length !== 2) throw new Error(`Expected one import ${specifier}`);
  const version = createHash('sha256').update(contents).digest('hex');
  return parts.join(`from './${file}?v=${version}'`);
}

async function compileSvelte(file) {
  const { js, warnings } = compile(await readFile(source(file), 'utf8'), {
    filename: file,
    generate: 'client',
    css: 'injected',
  });
  if (warnings.length) throw new Error(warnings.map((warning) => warning.toString()).join('\n'));
  return js.code;
}

const pageSource = await compileSvelte('Page.svelte');
const cameraViewSource = await compileSvelte('camera-view.svelte');
const dispatchViewSource = await compileSvelte('Dispatch.svelte');
const jobPlate = await compileSvelte('job-plate.svelte');
const reader = await readFile(source('reader.js'));
const upload = await readFile(source('upload.js'));
const camera = await readFile(source('camera.js'));
const controls = await readFile(source('controls.js'));
const dispatch = versionImport(await readFile(source('dispatch.js'), 'utf8'), 'controls.js', controls);
const dispatchView = versionImport(dispatchViewSource, 'dispatch.js', dispatch);
const plates = versionImport(await readFile(source('plates.js'), 'utf8'), 'dispatch.js', dispatch);
const pageImports = [['reader.js', reader], ['upload.js', upload], ['camera.js', camera], ['controls.js', controls],
  ['dispatch.js', dispatch], ['dispatch-view.js', dispatchView]];
const page = pageImports.reduce((code, [file, contents]) => versionImport(code, file, contents), pageSource);
const cameraView = versionImport(cameraViewSource, 'camera.js', camera);
const indexImports = [['page.js', page], ['camera-view.js', cameraView], ['plates.js', plates],
  ['job-plate.js', jobPlate]];
const index = indexImports.reduce((code, [file, contents]) => versionImport(code, file, contents),
  await readFile(source('index.js'), 'utf8'));

await rm(dist, { recursive: true, force: true });
await mkdir(new URL('locales/', dist), { recursive: true });
await writeFile(new URL('reader.js', dist), reader);
await writeFile(new URL('upload.js', dist), upload);
await writeFile(new URL('camera.js', dist), camera);
await writeFile(new URL('controls.js', dist), controls);
await writeFile(new URL('dispatch.js', dist), dispatch);
await writeFile(new URL('dispatch-view.js', dist), dispatchView);
await writeFile(new URL('page.js', dist), page);
await writeFile(new URL('plates.js', dist), plates);
await writeFile(new URL('job-plate.js', dist), jobPlate);
await writeFile(new URL('camera-view.js', dist), cameraView);
await writeFile(new URL('index.js', dist), index);
for (const file of ['locales/en.json', 'locales/de.json']) {
  await copyFile(source(file), new URL(file, dist));
}
