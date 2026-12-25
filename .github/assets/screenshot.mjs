// Takes assets/readme/fleet-{light,dark}.png of the real UI in server/static with
// sample hosts, no server needed. See README.md next to this file.
import { readFile } from 'node:fs/promises';
import { chromium } from 'playwright';

const root = process.env.REPO ?? '/repo';
const now = '2026-12-01T02:24:00Z'; // 03:24 in Vienna: the Default window is running
const GiB = 2 ** 30, version = 'sample';
const schedule = (id, name, start, end, next) => ({ id, name, kind: 'hosts', window_start: start, window_end: end, timezone: 'Europe/Vienna', enabled: true,
  last_run_date: id === 1 ? '2026-12-01' : '2026-11-30', next_run: next, hosts: 1, blackout_dates: [], after_schedule_id: null });
const host = (name, os, schedule_id, patched, status, disk, mem, extra = {}) => ({ id: name, hostname: name, os_version: os, kernel: '6.12.0', agent_version: version,
  online: true, status, schedule_id, slot: 10, auto_reboot: true, excluded: false, pending_updates: 0, last_heartbeat: now, last_patch_at: patched,
  metrics: { disks: [{ path: '/', total: 64 * GiB, free: 64 * GiB * (1 - disk) }], mem_total: 8 * GiB, mem_avail: 8 * GiB * (1 - mem), load1: mem / 2, load5: mem / 2, cpus: 4, uptime_sec: 5 * 86400 }, ...extra });

const nodes = [
  host('web-01', 'Debian GNU/Linux 13', 1, '2026-12-01T02:04:00Z', 'up to date', 0.42, 0.51),
  host('mail-01', 'Ubuntu 26.04 LTS', 1, '2026-12-01T02:15:00Z', 'up to date', 0.61, 0.58),
  host('cache-01', 'Alpine Linux 3.25', 1, '2026-11-30T02:20:00Z', 'patching', 0.23, 0.34, { job_id: 'sample', pending_updates: 4 }),
  host('db-01', 'Ubuntu 26.04 LTS', 2, '2026-11-30T21:06:00Z', 'reboot required', 0.74, 0.66, { auto_reboot: false, reboot_required: true }),
  host('web-02', 'Debian GNU/Linux 13', 2, '2026-11-30T21:19:00Z', 'up to date', 0.45, 0.49),
  host('edge-01', 'Debian GNU/Linux 13', 3, '2026-11-30T05:02:00Z', 'updates', 0.31, 0.28, { pending_updates: 2,
    pending_packages: [{ name: 'openssl', security: true }, { name: 'curl', security: false }] }),
];
const overview = { nodes, rollout: {}, window: { running: true, current: 'cache-01', schedule: 'Default', queue: [] },
  schedules: [schedule(1, 'Default', '03:00', '05:30', '2026-12-02T02:00:00Z'), schedule(2, 'Evening', '22:00', '23:30', '2026-12-01T21:00:00Z'), schedule(3, 'Edge', '06:00', '07:00', '2026-12-01T05:00:00Z')],
  stats: { total: 6, online: 6, with_updates: 2, pending_updates: 6, reboot_required: 1, agent_version: version, outdated_agents: 0 } };

const types = { html: 'text/html', css: 'text/css', js: 'text/javascript', png: 'image/png', woff2: 'font/woff2' };
const browser = await chromium.launch();
for (const colorScheme of ['light', 'dark']) {
  const page = await browser.newPage({ viewport: { width: 1560, height: 940 }, colorScheme, reducedMotion: 'reduce', locale: 'en-GB', timezoneId: 'Europe/Vienna' });
  await page.clock.setFixedTime(new Date(now));
  await page.route('**/*', async (route) => {
    const path = new URL(route.request().url()).pathname;
    if (path === '/api/v1/overview') return route.fulfill({ json: overview });
    const file = path === '/' ? '/index.html' : path;
    return route.fulfill({ contentType: types[file.split('.').pop()], body: await readFile(`${root}/server/static${file}`) });
  });
  await page.goto('http://rpatch.test/');
  await page.getByText('edge-01').last().waitFor();
  await page.evaluate(() => document.fonts.ready);
  await page.screenshot({ path: `${root}/assets/readme/fleet-${colorScheme}.png` });
}
await browser.close();
