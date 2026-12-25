# README visuals

| File | Made by | Used in |
| :-- | :-- | :-- |
| `banner-{light,dark}.svg`, `features-*.svg`, `how-it-works-*.svg` | [`build.mjs`](build.mjs) | [README](../../README.md) |
| [`assets/readme/fleet-{light,dark}.png`](../../assets/readme) | [`screenshot.mjs`](screenshot.mjs) | README, [operations guide](../../docs/operations-guide.md) |
| `assets/readme/logo-{light,dark}.svg` | Drawn by hand, source of the gear in the banner | `build.mjs` |

Run all commands from the repository root.

## SVGs

Edit `build.mjs`, never the SVGs. It needs only Node:

```bash
node .github/assets/build.mjs
```

Rules for changes:

- The markup is the finished picture. Keyframes describe only where a motion starts, so the image is complete when animations are off.
- Animate only `opacity`, `transform` and `stroke-dashoffset`. Ambient loops take 4 to 12 seconds, and the intro plays once.
- Keep the `prefers-reduced-motion` rule, the system fonts and big type: a phone shows the images at about 30 % of their size.
- `svgo` saves only about 1 KB per file and removes some `pathLength` attributes that the drawing effect needs, so the files stay as generated.

To look at them, open a file in a browser and switch the system between light, dark and reduced motion. Playwright's `reducedMotion` option does not reach an SVG inside `<img>`. Start Chromium with `--force-prefers-reduced-motion` instead.

## Screenshots

`screenshot.mjs` opens the real dashboard files from `server/static` and answers the API with sample hosts, so it needs no server. Update the sample data if the API or the page changes.

```bash
docker run --rm --ipc=host -v "$PWD:/repo" -w /tmp mcr.microsoft.com/playwright:v1.66.0-noble \
  sh -c 'npm i --silent playwright@1.66.0 && cp /repo/.github/assets/screenshot.mjs . && node screenshot.mjs'
```

In Git Bash on Windows, put `MSYS_NO_PATHCONV=1` in front of `docker` and use `$(pwd -W)` for `$PWD`.

## Demo video

There is none yet. To make one, pass `recordVideo: { dir: '/repo/demo' }` to `browser.newPage()` in a copy of `screenshot.mjs`, click through the page, and close the page to save a WebM file. Then convert it with ffmpeg:

```bash
ffmpeg -i demo.webm -vf "fps=12,scale=960:-1:flags=lanczos" -loop 0 -quality 75 demo.webp
ffmpeg -i demo.webm -vf "fps=10,scale=800:-1:flags=lanczos,split[a][b];[a]palettegen[p];[b][p]paletteuse" -loop 0 demo.gif
```

GitHub shows both formats in Markdown. Prefer WebP because it is much smaller, and fall back to GIF where WebP does not animate. Neither follows the reduced-motion setting, so keep a demo short and link it below the static screenshot. Every file must stay below 1 MB: lower the width or frame rate first.
