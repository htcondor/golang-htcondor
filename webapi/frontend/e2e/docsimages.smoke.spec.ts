import { expect, test, type Page } from '@playwright/test';
import fs from 'node:fs';
import path from 'node:path';

import { installApiFixtures } from './fixtures/api';

// The pictures in docs/, drawn by the app that the documentation is
// about.
//
// Why here and not a screenshot tool: these panels draw SVG, so the
// picture can be LIFTED rather than photographed. The workflow graph
// comes out around 2 KB of text instead of 25-100 KB of PNG, it stays
// sharp at any size (the HTCondor manual renders to PDF), and a change
// to it shows up in review as a diff rather than as "binary file
// changed". Nothing here needs an image optimiser in the build.
//
// Why the smoke suite and not the demo pool: a documentation picture
// has to be the same picture every time it is regenerated, or every
// release rewrites every image for no reason. The smoke fixtures are
// frozen (src/lib/batchPage.fixture.ts) and the clock is pinned, so
// this run draws the same graph next year.
//
// This test ALWAYS checks that the picture renders. It only WRITES it
// when DOCS_IMAGES is set:
//
//     DOCS_IMAGES=1 npm run e2e:smoke -- docsimages
//
// or `make docs-images` from the repository root. Regenerating is a
// deliberate act at release time; it never gates a merge. If the
// assertions below fail, the drawing has changed shape -- fix the code
// or the fixture, then regenerate so the shipped picture agrees again.

const docsRoot = path.resolve(__dirname, '..', '..', '..', 'docs');
const writing = !!process.env.DOCS_IMAGES;

// The properties Tailwind sets through a class and an SVG file cannot
// carry: a standalone file has no stylesheet, so a `fill-red-100` box
// renders black. Everything else the component already writes as a
// presentation attribute (x, width, rx, stroke-width, text-anchor) and
// survives untouched.
//
// Each is INHERITED in SVG, so it is written only where it differs from
// what the element would inherit anyway. Writing all four on all sixty
// elements is most of the file and none of the picture.
const INLINE = ['fill', 'stroke', 'font-size', 'font-weight'] as const;

// What an SVG element inherits when nothing sets it, which is the
// baseline the root is compared against.
const ROOT_STYLE: Record<string, string> = {
  fill: '#000000',
  stroke: 'none',
  'font-size': '16',
  'font-weight': '400',
};

// Elements that draw nothing. <defs> and <marker> are containers whose
// children are drawn through a reference, and <title> is text for a
// reader, not for the canvas -- styling any of them is bytes for
// nothing. The <path> inside the marker is drawn and is not in here.
const UNDRAWN = ['defs', 'marker', 'title', 'desc', 'metadata'];

// Attributes that only mean something in a live page. A documentation
// picture is not clickable, and a <g role="button" tabindex="0"> in a
// static file is a focus stop that leads nowhere. The <title> inside
// each group says what aria-label said; data-group-id is the hook the
// app's own tests use.
const DROP = ['class', 'role', 'tabindex', 'aria-pressed', 'aria-label', 'data-group-id', 'style'] as const;

/**
 * standaloneSVG lifts the panel's <svg> out of the page as a file that
 * renders on its own, and returns it as text.
 */
async function standaloneSVG(page: Page, testId: string, title: string): Promise<string> {
  return page.evaluate(
    ({ testId, title, INLINE, DROP, UNDRAWN, ROOT_STYLE }) => {
      const panel = document.querySelector(`[data-testid="${testId}"]`);
      const svg = panel?.querySelector('svg');
      if (!svg) throw new Error(`no <svg> inside [data-testid="${testId}"]`);

      // Tailwind v4 states its palette in oklch, which an SVG renderer
      // outside a browser -- rsvg, cairosvg, whatever turns the
      // HTCondor manual into a PDF -- does not know, and draws as
      // black. So every colour is resolved here, by the browser, to the
      // #rrggbb that every renderer since 2001 understands.
      //
      // It is resolved by PAINTING it and reading the pixel back, not
      // by asking the canvas to serialise it: `ctx.fillStyle` hands an
      // oklch colour straight back as oklch, which is the trap this
      // took. A painted pixel is the colour the browser actually drew,
      // whatever notation named it.
      const canvas = document.createElement('canvas');
      canvas.width = 1;
      canvas.height = 1;
      const ctx = canvas.getContext('2d', { willReadFrequently: true })!;
      const seen = new Map<string, string>();
      const asHex = (v: string): string => {
        const value = v.trim();
        if (!value || value === 'none' || /^#[0-9a-f]{6}$/i.test(value)) return value;
        const hit = seen.get(value);
        if (hit !== undefined) return hit;
        // An unparseable colour leaves fillStyle at the sentinel, which
        // is how a typo'd or unsupported notation is caught rather than
        // silently painted.
        const sentinel = '#010203';
        ctx.fillStyle = sentinel;
        ctx.fillStyle = value;
        if (ctx.fillStyle === sentinel && value.toLowerCase() !== sentinel) {
          throw new Error(`cannot parse colour ${value}`);
        }
        ctx.clearRect(0, 0, 1, 1);
        ctx.fillRect(0, 0, 1, 1);
        const [r, g, b, a] = ctx.getImageData(0, 0, 1, 1).data;
        // A translucent colour would need fill-opacity beside the hex,
        // and nothing in this drawing has one. Say so rather than
        // dropping the alpha.
        if (a !== 255) throw new Error(`colour ${value} is not opaque (alpha ${a})`);
        const out = `#${[r, g, b].map((n) => n.toString(16).padStart(2, '0')).join('')}`;
        seen.set(value, out);
        return out;
      };

      const copy = svg.cloneNode(true) as SVGSVGElement;

      // The clone is not in the document and has no computed style, so
      // every element is read from its live twin. Both trees have the
      // same shape, so one walk drives both.
      const visit = (live: Element, made: Element, inherited: Record<string, string>) => {
        for (const a of DROP) made.removeAttribute(a);
        let next = inherited;
        if (!UNDRAWN.includes(made.tagName.toLowerCase())) {
          const cs = getComputedStyle(live);
          next = { ...inherited };
          for (const prop of INLINE) {
            let value = cs.getPropertyValue(prop).trim();
            if (!value) continue;
            if (prop === 'fill' || prop === 'stroke') value = asHex(value);
            else value = value.replace(/px$/, '');
            if (value === inherited[prop]) continue;
            made.setAttribute(prop, value);
            next[prop] = value;
          }
        }
        const liveKids = Array.from(live.children);
        const madeKids = Array.from(made.children);
        for (let i = 0; i < liveKids.length; i++) visit(liveKids[i], madeKids[i], next);
      };
      visit(svg, copy, ROOT_STYLE);

      // One font stack for the whole file rather than the page's own
      // stack repeated on every <text>. The drawing does not depend on
      // which of these the reader has: the component truncates its
      // labels by character count before they are drawn, so none of
      // them can overflow its box in a font this file did not pick.
      copy.setAttribute('xmlns', 'http://www.w3.org/2000/svg');
      copy.setAttribute(
        'font-family',
        "system-ui, -apple-system, 'Segoe UI', Roboto, 'Helvetica Neue', Arial, sans-serif",
      );

      const ns = 'http://www.w3.org/2000/svg';

      // The drawing's own background, painted into the file. In the app
      // the box behind it is white and the <svg> is transparent; in a
      // file, transparent means the viewer's background shows through,
      // and this picture is dark text and pale fills. On GitHub in dark
      // mode that is unreadable. One rect is what it costs not to be.
      const behind = svg.parentElement
        ? getComputedStyle(svg.parentElement).backgroundColor
        : '#ffffff';
      const back = document.createElementNS(ns, 'rect');
      back.setAttribute('width', '100%');
      back.setAttribute('height', '100%');
      back.setAttribute('fill', asHex(behind) || '#ffffff');
      copy.insertBefore(back, copy.firstChild);

      // The accessible name of the file itself, for anyone who opens it
      // rather than reading the page that embeds it -- where the alt
      // text does this job. <title> must be the first child.
      const name = document.createElementNS(ns, 'title');
      name.textContent = title;
      copy.insertBefore(name, copy.firstChild);

      return copy.outerHTML;
    },
    { testId, title, INLINE: [...INLINE], DROP: [...DROP], UNDRAWN, ROOT_STYLE },
  );
}

/**
 * writeImage stores one picture under docs/images and reports its size,
 * which is the number this whole approach exists to keep small.
 */
function writeImage(name: string, body: string) {
  const dir = path.join(docsRoot, 'images');
  fs.mkdirSync(dir, { recursive: true });
  const file = path.join(dir, name);
  // One element per line. It costs a byte per tag and it is what makes
  // a regenerated picture reviewable: the diff says which box moved
  // rather than "the line changed". Only adjacent tags are split, so no
  // element's text content is touched.
  const out = `${body.replace(/></g, '>\n<')}\n`;
  fs.writeFileSync(file, out);
  console.log(`docs/images/${name}: ${Buffer.byteLength(out)} bytes`);
}

test.beforeEach(async ({ page }) => {
  await installApiFixtures(page);
});

test('the workflow graph draws docs/images/workflow-graph.svg', async ({ page }) => {
  // The batch page's own route file, as batchpage.smoke.spec.ts serves
  // it: the static export has one page for every /batches/<id>.
  const placeholder = path.join(__dirname, '..', 'out', 'batches', '_.html');
  await page.route(/\/batches\/\d+$/, async (route) => {
    if (route.request().resourceType() !== 'document') {
      await route.fallback();
      return;
    }
    await route.fulfill({ path: placeholder, contentType: 'text/html; charset=utf-8' });
  });
  await page.goto('/batches/500');

  const panel = page.getByTestId('workflow-graph-panel');
  await expect(panel).toBeVisible();
  // The panel loads nothing until it is asked to: reading a workflow's
  // spool is the expensive half of the batch page.
  await panel.getByRole('button', { name: 'Load graph' }).click();

  // The drawing, not just the panel. Each of these is a part of the
  // picture the documentation points at, so the picture cannot quietly
  // lose one.
  const svg = panel.locator('svg').first();
  await expect(svg).toBeVisible();
  for (const group of ['prepare', 'align', 'qc', 'assemble', 'report']) {
    await expect(svg.locator(`[data-group-id="${group}"]`)).toHaveCount(1);
  }
  // The collapsed group's count and a split status bar: the two things
  // that make this drawing worth a picture rather than a list.
  await expect(svg.getByText('×4')).toBeVisible();
  await expect(svg.locator('[data-group-id="align"] rect')).toHaveCount(3);

  const body = await standaloneSVG(
    page,
    'workflow-graph-panel',
    'A workflow graph on the batch page',
  );
  // Black text means the class stripping ran without the computed
  // colours replacing it, which is how a lifted SVG fails: it renders,
  // and it renders wrong.
  expect(body).toContain('fill="#');
  expect(body).not.toContain('class=');

  if (writing) writeImage('workflow-graph.svg', body);
});
