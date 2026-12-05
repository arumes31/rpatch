// Entry point of the main page: periodic refresh, tabs, theme and sign-out.
import { S, ICONS, toast, api } from './api.js';
import { renderNodes, renderTiles, renderWindow, renderRunSchedules, refreshRollout, tickCountdown } from './fleet.js';
import { loadJobs } from './jobs.js';
import { loadSchedules, renderOrder } from './schedules.js';
import { renderContainers, loadContainerOptions } from './containers.js';
import { loadNotifications } from './notifications.js';

export async function refresh() {
  try {
    const [nr, sr, wr, cr] = await Promise.all([api('/api/v1/nodes'), api('/api/v1/stats'), api('/api/v1/window'), api('/api/v1/schedules')]);
    if (!nr.ok || !sr.ok || !wr.ok || !cr.ok) throw new Error('API error');
    S.nodes = await nr.json();
    S.windowInfo = await wr.json();
    S.stats = await sr.json();
    S.schedules = await cr.json();
    renderRunSchedules();
    if (location.hash === '#settings') renderOrder();
    if (location.hash === '#containers') renderContainers();
    renderTiles();
    refreshRollout();
    renderNodes();
    renderWindow();
    if (location.hash === '#jobs') loadJobs();
  } catch (e) {
    if (e.message !== 'unauthorized') toast('Cannot reach the server');
    // Replace the initial loading row; keep host rows from an earlier refresh.
    const loading = document.querySelector('#nodes td.empty');
    if (loading && loading.textContent.startsWith('Loading')) loading.textContent = 'Could not load hosts. Retrying…';
  }
}

function showTab() {
  const tab = (location.hash || '#fleet').slice(1);
  for (const t of ['fleet', 'jobs', 'containers', 'settings', 'notifications']) {
    document.getElementById('tab-' + t).classList.toggle('hidden', t !== tab);
    const link = document.querySelector(`nav a[data-tab="${t}"]`);
    if (t === tab) link.setAttribute('aria-current', 'page'); else link.removeAttribute('aria-current');
  }
  if (tab === 'jobs') loadJobs();
  if (tab === 'settings') loadSchedules();
  if (tab === 'containers') { renderContainers(); loadContainerOptions(); }
  if (tab === 'notifications') loadNotifications();
}

function renderThemeButton() {
  const light = document.documentElement.dataset.theme === 'light';
  document.getElementById('theme').innerHTML = light ? ICONS.moon : ICONS.sun;
}
document.getElementById('theme').addEventListener('click', () => {
  const next = document.documentElement.dataset.theme === 'light' ? 'dark' : 'light';
  document.documentElement.dataset.theme = next;
  localStorage.setItem('rpatch-theme', next);
  renderThemeButton();
});
renderThemeButton();
document.getElementById('logout').addEventListener('click', async () => {
  await fetch('/api/v1/admin/logout', { method: 'POST' });
  location.href = '/login';
});

window.addEventListener('hashchange', showTab);

showTab();
refresh();
setInterval(refresh, 5000);
setInterval(tickCountdown, 1000);
