// Writes the README visuals next to this file: node .github/assets/build.mjs
// The gear comes from assets/readme/logo-dark.svg, so a new logo only needs a rerun.
import { readFileSync, writeFileSync } from 'node:fs';

const here = new URL('.', import.meta.url);
const source = readFileSync(new URL('../../assets/readme/logo-dark.svg', here), 'utf8');

// Accent, text and muted are the dashboard's two themes (server/static/assets/css/app.css).
const THEMES = {
  dark: { bg: '#0e181d', bg2: '#15333a', card: '#131f25', line: '#35505a', text: '#eef1f4', muted: '#cbd2da', accent: '#2dd4bf', blobs: ['#2dd4bf', '#3b82f6', '#0f766e'], glow: 0.26 },
  light: { bg: '#f1f7f8', bg2: '#d3ebe9', card: '#ffffff', line: '#b9cbd0', text: '#1f262e', muted: '#4f5965', accent: '#0f766e', blobs: ['#5eead4', '#93c5fd', '#99f6e4'], glow: 0.5 },
};
const FONT = `font-family="system-ui, -apple-system, 'Segoe UI', Roboto, sans-serif"`;
// The markup itself is the finished picture; keyframes only say where motion starts.
const STILL = '@media (prefers-reduced-motion: reduce){*{animation:none!important}}';

const svg = (w, h, title, desc, css, body) => `<svg xmlns="http://www.w3.org/2000/svg" width="${w}" height="${h}" viewBox="0 0 ${w} ${h}" role="img" aria-labelledby="title desc">
<title id="title">${title}</title>
<desc id="desc">${desc}</desc>
<style>
${css}
${STILL}
</style>
${body}
</svg>
`;
const grid = (t) => `<pattern id="grid" width="32" height="32" patternUnits="userSpaceOnUse"><path d="M32 0H0V32" fill="none" stroke="${t.text}" opacity=".06"/></pattern>`;

// The logo without its dimension labels, with heavier lines for small sizes.
// Solid lines draw themselves (.d), dashed and filled parts fade in (.f).
function gear(t) {
  const [, defs, body] = source.match(/<defs>(.*)<\/defs>(.*)<\/svg>/s);
  const mark = body
    .replace(/<path[^>]*(scale\(0\.01[01]00 |d="M(362\.3|375\.5|84\.5|12 70))[^>]*\/>/g, '')
    .replace(/<(path|circle|rect)(?=[^>]*(stroke-dasharray|fill="#))/g, '<$1 class="f"')
    .replace(/<(path|circle)(?! class)/g, '<$1 class="d" pathLength="100"')
    .replace(/stroke-width="([\d.]+)"/g, (_, w) => `stroke-width="${+(w * 1.5).toFixed(2)}"`);
  return { defs, mark: mark.replaceAll('#2dd4bf', t.accent) };
}

const TAGLINE = 'Patch your Linux fleet, one host at a time';
function banner(t) {
  const { defs, mark } = gear(t);
  const x = 366, width = 836; // textLength keeps the caret at the end in every system font
  const blob = (i, cx, cy, rx, ry) => `<ellipse class="b${i}" cx="${cx}" cy="${cy}" rx="${rx}" ry="${ry}" fill="${t.blobs[i]}" filter="url(#blur)"/>`;
  return svg(1280, 320, 'rpatch', TAGLINE, `@keyframes wash{50%{transform:translateX(-640px)}}
@keyframes drift0{50%{transform:translate(-90px,34px)}}
@keyframes drift1{50%{transform:translate(110px,-30px)}}
@keyframes drift2{50%{transform:translate(70px,26px)}}
@keyframes draw{from{stroke-dashoffset:101}}
@keyframes fade{from{opacity:0}}
@keyframes rise{from{opacity:0;transform:translateY(24px)}}
@keyframes type{from{transform:translateX(-${width}px)}}
@keyframes blink{50%{opacity:.1}}
.wash{animation:wash 8s ease-in-out infinite}
.b0{animation:drift0 12s ease-in-out infinite}.b1{animation:drift1 10s ease-in-out infinite}.b2{animation:drift2 11s ease-in-out infinite}
.d{stroke-dasharray:101;animation:draw 1.5s ease-out both}.f{animation:fade .7s ease-out .9s backwards}
.name{animation:rise .6s ease-out .8s backwards}
.type{animation:type 1.8s steps(${TAGLINE.length}) 1.5s backwards}
.caret{animation:blink 1.4s ease-in-out 3.4s infinite}`,
  `<defs>${defs}
<linearGradient id="wash"><stop stop-color="${t.bg}"/><stop offset=".5" stop-color="${t.bg2}"/><stop offset="1" stop-color="${t.bg}"/></linearGradient>
<filter id="blur" x="-30%" y="-80%" width="160%" height="260%"><feGaussianBlur stdDeviation="40"/></filter>
${grid(t)}
<clipPath id="card"><rect width="1280" height="320" rx="20"/></clipPath>
<clipPath id="typed"><rect class="type" x="${x - 4}" y="180" width="${width + 8}" height="70"/></clipPath></defs>
<g clip-path="url(#card)">
<rect class="wash" width="1920" height="320" fill="url(#wash)"/>
<g opacity="${t.glow}">${blob(0, 1090, 20, 230, 80)}${blob(1, 760, 320, 260, 70)}${blob(2, 150, 160, 190, 110)}</g>
<rect width="1280" height="320" fill="url(#grid)"/>
</g>
<g transform="translate(36 16) scale(.626)">${mark}</g>
<g ${FONT} fill="${t.text}">
<text class="name" x="${x - 6}" y="156" font-size="112" font-weight="700" letter-spacing="-2">rpatch</text>
<text x="${x}" y="226" font-size="46" textLength="${width}" clip-path="url(#typed)">${TAGLINE}</text>
<g class="type"><rect class="caret" x="${x + width + 8}" y="190" width="4" height="46" fill="${t.accent}"/></g>
</g>`);
}

// Icons are drawn in a 96x96 box; every loop rests in the finished state.
const FEATURES = [
  ['Patch windows', 'host by host', '<path d="M10 22h76M10 48h76M10 74h76" class="dim"/><path class="tick" pathLength="100" d="M10 22h22"/><path class="tick t2" pathLength="100" d="M37 48h22"/><path class="tick t3" pathLength="100" d="M64 74h22"/>'],
  ['Smart reboots', 'only if needed', '<g class="spin"><path d="M80 48a32 32 0 1 1-10-23"/><path d="M72 8v18H54"/></g>'],
  ['Containers', 'with rollback', '<path d="M10 52h34v32H10zM52 52h34v32H52z"/><path class="lift" d="M31 12h34v32H31z"/>'],
  ['Signed jobs', 'Ed25519', '<path d="M48 8l34 12v24c0 22-14 36-34 44-20-8-34-22-34-44V20z"/><path class="tick" pathLength="100" d="M32 48l12 12 22-24"/>'],
  ['Live status', 'every host', '<rect x="8" y="14" width="80" height="56" rx="6"/><path d="M34 86h28"/><path class="tick" pathLength="100" d="M18 44h14l8-16 12 28 8-12h18"/>'],
  ['Alerts', 'chat and mail', '<g class="ring"><path d="M20 68c8-8 8-16 8-28a20 20 0 0 1 40 0c0 12 0 20 8 28z"/><path d="M40 78a8 8 0 0 0 16 0"/></g>'],
];
const card = (t, x, y, w, h) => `<rect x="${x}" y="${y}" width="${w}" height="${h}" rx="16" fill="${t.card}" stroke="${t.line}" stroke-width="2"/><rect x="${x}" y="${y}" width="${w}" height="${h}" rx="16" fill="url(#grid)"/>`;

function features(t) {
  const cells = FEATURES.map(([title, sub, icon], i) => {
    const x = 2 + (i % 3) * 404, y = 2 + Math.floor(i / 3) * 304;
    return `${card(t, x, y, 388, 288)}
<g class="icon i${i}" transform="translate(${x + 32} ${y + 32})">${icon}</g>
<text x="${x + 32}" y="${y + 194}" fill="${t.text}" font-weight="700">${title}</text><text x="${x + 32}" y="${y + 244}" fill="${t.muted}">${sub}</text>`;
  });
  return svg(1200, 596, 'What rpatch does', FEATURES.map(([a, b]) => `${a}: ${b}.`).join(' '), `@keyframes spin{0%,55%{transform:rotate(0)}85%,100%{transform:rotate(360deg)}}
@keyframes lift{0%,60%,100%{transform:translateY(0)}78%{transform:translateY(-10px)}}
@keyframes tick{0%{stroke-dashoffset:101}22%,100%{stroke-dashoffset:0}}
@keyframes ring{0%,70%,100%{transform:rotate(0)}76%,88%{transform:rotate(9deg)}82%,94%{transform:rotate(-9deg)}}
.icon{fill:none;stroke:${t.accent};stroke-width:6;stroke-linecap:round;stroke-linejoin:round}
.dim{opacity:.3}
.spin{transform-origin:48px 48px;animation:spin 6s ease-in-out 1s infinite}.lift{animation:lift 5s ease-in-out .5s infinite}
.tick{stroke-dasharray:101;animation:tick 6s ease-out infinite backwards}.t2{animation-delay:.8s}.t3{animation-delay:1.6s}.i3 .tick{animation-delay:2s}.i4 .tick{animation-delay:3s}
.ring{transform-origin:48px 12px;animation:ring 7s ease-in-out 2s infinite}`,
  `<defs>${grid(t)}</defs>
<g ${FONT} font-size="42">
${cells.join('\n')}
</g>`);
}

const STEPS = [
  ['Connect', 'agents dial out', '<rect x="8" y="14" width="80" height="28" rx="5"/><rect x="8" y="54" width="80" height="28" rx="5"/><path d="M24 28h.1M24 68h.1M44 28h28M44 68h28"/>'],
  ['Window opens', 'on your schedule', '<circle cx="48" cy="48" r="38"/><path d="M48 24v24l16 12"/>'],
  ['Patch host', 'reboot, containers', '<path d="M48 8v48M28 38l20 20 20-20M12 70v16h72V70"/>'],
];
function howItWorks(t) {
  const cells = STEPS.map(([title, sub, icon], i) => {
    const x = 2 + i * 423;
    return `${card(t, x, 2, 350, 268)}
<g class="icon" transform="translate(${x + 28} 28) scale(.9)">${icon}</g><text x="${x + 322}" y="72" text-anchor="end" fill="${t.accent}" font-weight="700">${i + 1}</text>
<text x="${x + 28}" y="180" font-weight="700" fill="${t.text}">${title}</text><text x="${x + 28}" y="230" font-size="36" fill="${t.muted}">${sub}</text>`;
  });
  const head = (x, y, r = 0) => `<path class="head" transform="translate(${x} ${y}) rotate(${r})" d="M-12 -11L4 0L-12 11"/>`;
  return svg(1200, 380, 'How rpatch works', '1. Agents connect to the server. 2. A patch window opens on your schedule. 3. One host is patched, rebooted if needed, and its containers are updated; then the next host starts.', `@keyframes flow{from{stroke-dashoffset:96}}
.flow{stroke-dasharray:12 12;animation:flow 4s linear infinite}
.icon,.flow,.head{fill:none;stroke:${t.accent};stroke-width:6;stroke-linecap:round;stroke-linejoin:round}
.flow,.head{stroke-width:5}`,
  `<defs>${grid(t)}</defs>
<g ${FONT} font-size="42">
${cells.join('\n')}
<path class="flow" d="M364 136h48"/>${head(414, 136)}
<path class="flow" d="M787 136h48"/>${head(837, 136)}
<path class="flow" d="M1023 282v24q0 24-24 24H908M716 330H624q-24 0-24-24V292"/>${head(600, 288, -90)}
<text x="812" y="343" text-anchor="middle" font-size="38" fill="${t.text}">next host</text>
</g>`);
}

for (const [name, t] of Object.entries(THEMES)) {
  for (const [file, make] of Object.entries({ banner, features, 'how-it-works': howItWorks })) {
    writeFileSync(new URL(`${file}-${name}.svg`, here), make(t));
  }
}
