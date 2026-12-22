// Entry point of the main page: periodic refresh, tabs, theme and sign-out.
import { S, api } from './api.js';
import { renderNodes, renderTiles, renderWindow, renderRunSchedules, renderRollout, tickCountdown } from './fleet.js';
import { loadJobs } from './jobs.js';
import { loadSchedules, loadDailyCheck, renderOrder } from './schedules.js';
import { renderContainers, loadContainerOptions } from './containers.js';
import { loadNotifications } from './notifications.js';
import { loadAudit } from './audit.js';

const TABS = ['fleet', 'jobs', 'containers', 'settings', 'notifications', 'audit'];
const currentTab = () => {
  const t = (location.hash || '#fleet').slice(1);
  return TABS.includes(t) ? t : 'fleet';
};

const POLL_MS = 5000;
let pollTimer = 0, nextPoll = 0, refreshSeq = 0;

export async function refresh() {
  // Responses can arrive out of order: only the newest request's applies.
  const seq = ++refreshSeq;
  try {
    const res = await api('/api/v1/overview');
    if (!res.ok) throw new Error('API error');
    const o = await res.json();
    if (seq !== refreshSeq) return;
    S.nodes = o.nodes || [];
    S.windowInfo = o.window || {};
    S.stats = o.stats || {};
    S.schedules = o.schedules || [];
    S.rollout = o.rollout || {};
    setOffline(false);
    const tab = currentTab();
    if (tab === 'fleet') {
      renderRunSchedules();
      renderTiles();
      renderRollout();
      renderNodes();
      renderWindow();
    } else if (tab === 'settings') {
      renderOrder();
    } else if (tab === 'containers') {
      renderContainers();
    } else if (tab === 'jobs') {
      loadJobs();
    }
  } catch (e) {
    if (e.message === 'unauthorized' || seq !== refreshSeq) return; // unauthorized: api() is already on its way to /login
    setOffline(true);
    // Replace the initial loading row; keep host rows from an earlier refresh.
    const loading = document.querySelector('#nodes td.empty');
    if (loading && loading.textContent.startsWith('Loading')) loading.textContent = 'Could not load hosts. Retrying…';
  }
}

// setOffline shows one banner while the server cannot be reached, instead
// of a toast on every poll; the next successful refresh removes it.
function setOffline(off) {
  const banner = document.getElementById('offline');
  if (off === !banner.classList.contains('hidden')) return;
  banner.classList.toggle('hidden', !off);
  document.getElementById('offline-msg').textContent = off ? 'Connection lost.' : '';
  tickRetry();
}
function tickRetry() {
  const s = Math.max(0, Math.ceil((nextPoll - Date.now()) / 1000));
  document.getElementById('offline-retry').textContent = `Retrying in ${s} s…`;
}

// poll refreshes now and every POLL_MS while the tab is visible.
function poll() {
  clearTimeout(pollTimer);
  if (document.hidden) return;
  nextPoll = Date.now() + POLL_MS;
  pollTimer = setTimeout(poll, POLL_MS);
  refresh();
}
document.addEventListener('visibilitychange', poll);

function showTab() {
  const tab = currentTab();
  for (const t of TABS) {
    document.getElementById('tab-' + t).classList.toggle('hidden', t !== tab);
    const link = document.querySelector(`nav a[data-tab="${t}"]`);
    if (t === tab) link.setAttribute('aria-current', 'page'); else link.removeAttribute('aria-current');
  }
  if (tab === 'fleet') { renderRunSchedules(); renderTiles(); renderRollout(); renderNodes(); renderWindow(); }
  if (tab === 'jobs') loadJobs();
  if (tab === 'settings') { loadSchedules(); loadDailyCheck(); }
  if (tab === 'containers') { renderContainers(); loadContainerOptions(); }
  if (tab === 'notifications') loadNotifications();
  if (tab === 'audit') loadAudit();
}

// The theme cycles Auto (follows the system) -> Light -> Dark; theme.js applies it.
const THEMES = ['auto', 'light', 'dark'];
const themeButton = document.getElementById('theme');
function renderThemeButton() {
  const t = window.themePref();
  themeButton.textContent = 'Theme: ' + (THEMES.includes(t) ? t[0].toUpperCase() + t.slice(1) : 'Auto');
}
themeButton.addEventListener('click', () => {
  const next = THEMES[(THEMES.indexOf(window.themePref()) + 1) % THEMES.length];
  try { localStorage.setItem('rpatch-theme', next); } catch { return; } // storage disabled: stays auto
  window.applyTheme();
  renderThemeButton();
});
renderThemeButton();
document.getElementById('logout').addEventListener('click', async () => {
  await fetch('/api/v1/admin/logout', { method: 'POST' });
  location.href = '/login';
});

window.addEventListener('hashchange', showTab);

showTab();
poll();
setInterval(() => {
  tickCountdown();
  if (!document.getElementById('offline').classList.contains('hidden')) tickRetry();
}, 1000);
