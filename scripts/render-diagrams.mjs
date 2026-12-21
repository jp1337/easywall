// Exports every docs/_diagrams/*.drawio to two committed SVGs, one per theme.
//
//   npm run build:diagrams     export everything (needs the draw.io desktop app)
//   npm run check:diagrams     fail if a diagram is missing or out of date (CI;
//                              reads files only, needs no draw.io)
//
// A source is drawn in the light palette. Every colour in it must be one of
// TOKENS from web/src/docs.css; the dark file is the same drawing with each
// token swapped for its dark value. See docs/_diagrams/README.md.

import { execFileSync } from 'node:child_process';
import { createHash } from 'node:crypto';
import { existsSync } from 'node:fs';
import { mkdtemp, mkdir, readFile, readdir, rm, writeFile } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import path from 'node:path';

const ROOT = path.resolve(import.meta.dirname, '..');
const SRC_DIR = path.join(ROOT, 'docs', '_diagrams');
const OUT_DIR = path.join(ROOT, 'docs', 'assets', 'diagrams');
const FONT_DIR = path.join(ROOT, 'docs', 'assets', 'fonts');
const STAMP = 'data-source-digest';

const FONTS = { Inter: 'inter-var.woff2', 'JetBrains Mono': 'jetbrains-mono-var.woff2' };
const TOKENS = [
  '--bg', '--surface', '--surface-2', '--border', '--control-edge', '--text', '--text-muted',
  '--state-ok', '--state-warn', '--state-crit',
];

const css = await readFile(path.join(ROOT, 'web', 'src', 'docs.css'), 'utf8');
function palette(opener) {
  const start = css.indexOf(opener + ' {');
  if (start < 0) throw new Error(`docs.css has no ${opener} block`);
  const block = css.slice(start, css.indexOf('\n}', start));
  return TOKENS.map((token) => {
    const m = block.match(new RegExp(`${token}:\\s*(#[0-9a-f]{6});`));
    if (!m) throw new Error(`docs.css ${opener} has no ${token}`);
    return m[1];
  });
}
const PALETTE = { light: palette('[data-theme="easywall-light"]'), dark: palette(':root') };

const fontBytes = {};
for (const [family, file] of Object.entries(FONTS)) fontBytes[family] = await readFile(path.join(FONT_DIR, file));

// Everything the picture is made of that this repository holds. The draw.io
// version is not in it: CI has no draw.io to ask.
const digest = (source) => {
  const h = createHash('sha256').update(JSON.stringify(PALETTE)).update(source.trim());
  for (const bytes of Object.values(fontBytes)) h.update(bytes);
  return h.digest('hex').slice(0, 16);
};

async function sources() {
  const names = (await readdir(SRC_DIR)).filter((n) => n.endsWith('.drawio')).sort();
  if (names.length === 0) throw new Error(`no .drawio files in ${SRC_DIR}`);
  return Promise.all(names.map(async (n) => ({
    name: path.basename(n, '.drawio'),
    source: await readFile(path.join(SRC_DIR, n), 'utf8'),
  })));
}

// What draw.io would export without complaint and the site would show wrong.
function sourceProblems({ name, source }) {
  if (!source.includes('<mxGraphModel')) {
    return [`${name}.drawio is saved compressed — in draw.io: File → Properties, untick Compressed`];
  }
  const problems = [];
  for (const [hex] of new Set([...source.matchAll(/#[0-9a-fA-F]{6}\b/g)].map((m) => [m[0]]))) {
    if (!PALETTE.light.includes(hex.toLowerCase())) problems.push(`${name}.drawio uses ${hex}, which is no light token of docs.css`);
  }
  for (const [, family] of source.matchAll(/fontFamily=([^;"]+)/g)) {
    if (!FONTS[family]) problems.push(`${name}.drawio uses the font ${family}; only ${Object.keys(FONTS).join(' and ')} are embedded`);
  }
  // An <img> parses SVG strictly, and draw.io writes HTML labels as foreignObject.
  if (source.includes('html=1')) problems.push(`${name}.drawio has a formatted (HTML) label — untick Text → Formatted Text`);
  return [...new Set(problems)];
}

function fail(problems) {
  if (problems.length === 0) return;
  console.error('Diagrams need attention:\n');
  for (const p of problems) console.error('  ' + p);
  process.exit(1);
}

async function check(diagrams) {
  const problems = diagrams.flatMap(sourceProblems);
  const expected = new Set();
  for (const d of diagrams) {
    for (const theme of Object.keys(PALETTE)) {
      const file = `${d.name}-${theme}.svg`;
      expected.add(file);
      const svg = existsSync(path.join(OUT_DIR, file)) ? await readFile(path.join(OUT_DIR, file), 'utf8') : '';
      if (!svg.includes(`${STAMP}="${digest(d.source)}"`)) problems.push(`${file} is missing or stale — run: npm run build:diagrams`);
    }
  }
  for (const f of await readdir(OUT_DIR)) if (!expected.has(f)) problems.push(`${f} has no source in docs/_diagrams`);
  fail(problems);
  console.log(`${diagrams.length} diagram(s), all current`);
}

// $DRAWIO, a drawio on PATH, or the Flatpak.
function drawio(dir, args) {
  const FONTCONFIG_FILE = path.join(dir, 'fonts', 'fonts.conf');
  const flatpak = ['flatpak', ['run', `--filesystem=${dir}`, `--env=FONTCONFIG_FILE=${FONTCONFIG_FILE}`, 'com.jgraph.drawio.desktop']];
  const candidates = process.env.DRAWIO ? [[process.env.DRAWIO, []]] : [['drawio', []], flatpak];
  for (const [cmd, pre] of candidates) {
    try {
      return execFileSync(cmd, [...pre, ...args], { stdio: ['ignore', 'pipe', 'pipe'], env: { ...process.env, FONTCONFIG_FILE } });
    } catch (err) {
      if (err.code !== 'ENOENT') throw err;
    }
  }
  throw new Error('draw.io not found — flatpak install flathub com.jgraph.drawio.desktop, or set DRAWIO');
}

// draw.io sizes the gap a label cuts into its line by measuring the text. Without
// these fonts it measures a fallback, and the line runs into the label.
async function provideFonts(dir) {
  const { default: subsetFont } = await import('subset-font');
  await mkdir(dir);
  const ascii = String.fromCharCode(...Array.from({ length: 95 }, (_, i) => i + 32)) + '·—';
  for (const [family, bytes] of Object.entries(fontBytes)) {
    await writeFile(path.join(dir, `${family}.ttf`), await subsetFont(bytes, ascii, { targetFormat: 'sfnt' }));
  }
  await writeFile(path.join(dir, 'fonts.conf'),
    `<?xml version="1.0"?><fontconfig><include ignore_missing="yes">/etc/fonts/fonts.conf</include>` +
    // The variable file calls itself "Inter Variable"; the sources ask for Inter.
    `<match target="scan"><test name="family"><string>Inter Variable</string></test>` +
    `<edit name="family" mode="assign"><string>Inter</string></edit></match>` +
    `<dir>${dir}</dir><cachedir>${dir}/cache</cachedir></fontconfig>`);
}

// An SVG in an <img> cannot use the page's fonts, so it carries the glyphs it needs.
async function fontFaces(svg) {
  const { default: subsetFont } = await import('subset-font');
  const text = [...new Set(svg.replace(/<[^>]+>/g, ''))].sort().join('');
  let out = '';
  for (const [family, bytes] of Object.entries(fontBytes)) {
    if (!new RegExp(`font-family="[^"]*${family}`).test(svg)) continue;
    const subset = await subsetFont(bytes, text, { targetFormat: 'woff2', variationAxes: { wght: { min: 400, max: 700 } } });
    out += `@font-face{font-family:'${family}';font-weight:400 700;src:url(data:font/woff2;base64,${subset.toString('base64')}) format('woff2')}`;
  }
  return `<style>${out}</style>`;
}

async function build(diagrams) {
  fail(diagrams.flatMap(sourceProblems));
  await mkdir(OUT_DIR, { recursive: true });
  const tmp = await mkdtemp(path.join(tmpdir(), 'easywall-diagrams-'));
  try {
    for (const d of diagrams) {
      for (const theme of Object.keys(PALETTE)) {
        const themed = d.source.replace(/#[0-9a-fA-F]{6}\b/g, (hex) => PALETTE[theme][PALETTE.light.indexOf(hex.toLowerCase())]);
        await writeFile(path.join(tmp, `${d.name}-${theme}.drawio`), themed);
      }
    }
    await provideFonts(path.join(tmp, 'fonts'));
    await mkdir(path.join(tmp, 'out')); // draw.io refuses a folder export into a path that does not exist
    // --theme light for both: the colours are already the theme's, and draw.io's
    // own dark mode would invert them again.
    drawio(tmp, ['-x', '-f', 'svg', '--theme', 'light', '-b', '8', '-o', path.join(tmp, 'out'), tmp]);
    for (const d of diagrams) {
      for (const theme of Object.keys(PALETTE)) {
        const file = `${d.name}-${theme}.svg`;
        let svg = await readFile(path.join(tmp, 'out', file), 'utf8');
        svg = svg.slice(svg.indexOf('<svg')).replace('<svg ', `<svg ${STAMP}="${digest(d.source)}" `).replace('<defs/>', await fontFaces(svg));
        if (svg.includes('<foreignObject') || !svg.includes('@font-face')) throw new Error(`${file}: draw.io's output changed shape`);
        await writeFile(path.join(OUT_DIR, file), svg.trimEnd() + '\n');
      }
      console.log(`  ${d.name}`);
    }
  } finally {
    await rm(tmp, { recursive: true });
  }
}

const diagrams = await sources();
await (process.argv.includes('--check') ? check(diagrams) : build(diagrams));
