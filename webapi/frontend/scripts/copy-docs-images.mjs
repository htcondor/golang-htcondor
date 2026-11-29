// Copy docs/images into public/docs/images, so that the exported site
// serves the pictures the documentation pages reference.
//
// A documentation page links its picture by a path that resolves on
// disk and on GitHub -- `../images/workflow-graph.svg` from
// docs/user/workflows.md. Served at /docs/user/workflows, the browser
// resolves that same relative path to /docs/images/workflow-graph.svg,
// so putting the files at public/docs/images makes the one link in the
// Markdown correct everywhere, with no rewriting in the renderer.
//
// The documentation tree is outside this app (see src/lib/docsContent.ts
// for why), and DOCS_ROOT points at it in the container build. The
// copy is regenerated on every build, so public/docs/ is not checked in.
//
// A tree with no images is not an error: this runs before every build,
// and most of the pages are prose.

import fs from 'node:fs';
import path from 'node:path';

const root = process.env.DOCS_ROOT
  ? path.resolve(process.env.DOCS_ROOT)
  : path.resolve(process.cwd(), '..', '..', 'docs');

const from = path.join(root, 'images');
const to = path.resolve(process.cwd(), 'public', 'docs', 'images');

fs.rmSync(to, { recursive: true, force: true });
if (!fs.existsSync(from)) {
  console.log(`docs images: none at ${from}`);
  process.exit(0);
}
fs.cpSync(from, to, { recursive: true });
const files = fs.readdirSync(to);
console.log(`docs images: copied ${files.length} file(s) from ${from}`);
