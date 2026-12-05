// Containers tab: Docker hosts, container schedules and update options.
import { S, el, pill, toast, ago, fmtTime, api, iconButton, keepFocus, num, nameOf, hasDocker, containerSchedules, confirmDialog } from './api.js';
import { refresh } from './main.js';
import { runAction, savePolicy } from './fleet.js';
import { showLatestJob } from './jobs.js';
import { loadSchedules, fillSchedule, readSchedule, saveSchedule } from './schedules.js';

let editCSched = null; // container schedule shown; 0 = a new one
const CMODES = [['after_host', 'After host patch'], ['schedule', 'Own schedule'], ['check', 'Check only'], ['off', 'Off']];

export function renderContainers() {
  const tbody = document.getElementById('c-hosts');
  const refocus = keepFocus(tbody);
  if (!refocus) return;
  const docker = S.nodes.filter(hasDocker);
  const csched = containerSchedules();
  const pending = docker.reduce((a, n) => a + Math.max(0, n.containers_pending), 0);
  document.getElementById('c-summary').textContent = docker.length
    ? `${docker.length} host${docker.length === 1 ? '' : 's'} with Docker · ${pending} container update${pending === 1 ? '' : 's'} available` : '';
  tbody.replaceChildren();
  for (const n of docker) {
    const d = n.metrics.docker;
    const busy = !!n.job_id;
    const mode = el('select', { 'aria-label': `Container updates of ${nameOf(n)}` }, ...CMODES.map(([v, t]) => el('option', { value: v }, t)));
    mode.value = n.container_mode;
    const sched = el('select', { 'aria-label': `Container schedule of ${nameOf(n)}` }, ...csched.map((s) => el('option', { value: String(s.id) }, s.name)));
    if (n.container_schedule_id) sched.value = String(n.container_schedule_id);
    sched.classList.toggle('hidden', n.container_mode !== 'schedule');
    const save = () => {
      const body = { container_mode: mode.value };
      if (mode.value === 'schedule') {
        const list = containerSchedules(); // may have changed since this row was drawn
        if (!list.length) { toast('Create a container schedule first'); mode.value = n.container_mode; sched.classList.add('hidden'); return; }
        if (!list.some((x) => String(x.id) === sched.value)) {
          sched.replaceChildren(...list.map((x) => el('option', { value: String(x.id) }, x.name)));
        }
        body.container_schedule_id = parseInt(sched.value || list[0].id, 10);
      }
      // One request per row at a time, so the last choice is what is stored.
      mode.disabled = sched.disabled = true;
      savePolicy(n, body).then((ok) => {
        mode.disabled = sched.disabled = false;
        if (ok) return;
        mode.value = n.container_mode; // show what the server still has
        if (n.container_schedule_id) sched.value = String(n.container_schedule_id);
        sched.classList.toggle('hidden', n.container_mode !== 'schedule');
      });
    };
    mode.addEventListener('change', () => { sched.classList.toggle('hidden', mode.value !== 'schedule'); save(); });
    sched.addEventListener('change', save);
    const ups = n.containers_pending < 0 ? '–' : String(n.containers_pending);
    tbody.append(el('tr', {},
      el('td', { class: 'host' }, el('b', { title: n.hostname }, nameOf(n)), el('span', { class: 'muted' }, n.online ? '' : ' offline')),
      el('td', { class: 'mono' }, `${num(d.running)} / ${num(d.containers)}`),
      el('td', { class: 'mono' }, n.containers_pending > 0 ? pill(ups, 's-warn') : ups),
      el('td', { class: 'muted', title: fmtTime(n.containers_checked_at) }, ago(n.containers_checked_at)),
      el('td', { class: 'muted', title: fmtTime(n.containers_updated_at) }, ago(n.containers_updated_at)),
      el('td', {}, el('div', { class: 'policy' }, mode, sched)),
      el('td', {}, el('div', { class: 'actions' },
        iconButton('check', `Check containers on ${nameOf(n)}`, (e) => runAction(n, 'check_containers', e.currentTarget), busy || !n.online),
        iconButton('patch', `Update containers on ${nameOf(n)} now`, (e) => runAction(n, 'update_containers', e.currentTarget), busy || !n.online),
        iconButton('logs', 'Job history', () => showLatestJob(n))))));
  }
  if (!docker.length) tbody.append(el('tr', {}, el('td', { colspan: '7', class: 'empty' }, 'No host reports Docker. Agents report it once they run this rpatch version.')));
  refocus();
  renderCScheduleForm();
}

let cDirty = false; // unsaved edits in the container schedule form
function renderCScheduleForm(force) {
  const form = document.getElementById('c-schedule-form');
  if (!force && (cDirty || form.contains(document.activeElement))) return;
  cDirty = false;
  const list = containerSchedules();
  if (editCSched === null || (editCSched && !list.some((s) => s.id === editCSched))) editCSched = list.length ? list[0].id : 0;
  const sel = document.getElementById('c-schedule');
  sel.replaceChildren(...list.map((s) => el('option', { value: String(s.id) }, `${s.name} (${s.hosts} host${s.hosts === 1 ? '' : 's'})`)));
  if (!editCSched) sel.append(el('option', { value: '0' }, 'New schedule'));
  sel.value = String(editCSched);
  const s = list.find((x) => x.id === editCSched) ||
    { name: '', enabled: true, window_start: '04:00', window_end: '05:00', timezone: (S.schedules[0] || {}).timezone || 'Europe/Vienna', blackout_dates: [] };
  fillSchedule('c', s);
  document.getElementById('c-delete').disabled = !editCSched;
}

export async function loadContainerOptions() {
  const fs = document.getElementById('c-options-fields');
  const res = await api('/api/v1/containers/settings').catch(() => null);
  if (!res || !res.ok) {
    // Never let defaults overwrite the stored options.
    fs.disabled = true;
    document.getElementById('c-options-error').textContent = 'Could not load the options. Open the tab again to retry.';
    return;
  }
  document.getElementById('c-options-error').textContent = '';
  fs.disabled = false;
  const o = await res.json();
  document.getElementById('c-cleanup').checked = o.cleanup;
  document.getElementById('c-include-stopped').checked = o.include_stopped;
  document.getElementById('c-revive').checked = o.revive_stopped;
  document.getElementById('c-label-enable').checked = o.label_enable;
  document.getElementById('c-timeout').value = o.stop_timeout;
}

document.getElementById('c-options').addEventListener('submit', async (e) => {
  e.preventDefault();
  const body = {
    cleanup: document.getElementById('c-cleanup').checked,
    include_stopped: document.getElementById('c-include-stopped').checked,
    revive_stopped: document.getElementById('c-revive').checked,
    label_enable: document.getElementById('c-label-enable').checked,
    stop_timeout: parseInt(document.getElementById('c-timeout').value, 10) || 0,
  };
  const res = await api('/api/v1/containers/settings', { method: 'PUT', body: JSON.stringify(body) });
  toast(res.ok ? 'Container options saved' : (await res.text()).trim());
});
document.getElementById('c-schedule').addEventListener('change', (e) => { editCSched = parseInt(e.target.value, 10); renderCScheduleForm(true); });
document.getElementById('c-new').addEventListener('click', () => { editCSched = 0; renderCScheduleForm(true); document.getElementById('c-name').focus(); });
document.getElementById('c-schedule-form').addEventListener('input', () => { cDirty = true; });
document.getElementById('c-delete').addEventListener('click', async () => {
  const s = containerSchedules().find((x) => x.id === editCSched);
  if (!s || !await confirmDialog({ title: `Delete container schedule "${s.name}"?`, text: `Its ${s.hosts} host(s) go back to updating after their host patch.`, confirm: "Delete", danger: true })) return;
  const res = await api(`/api/v1/schedules/${s.id}`, { method: 'DELETE' });
  toast(res.ok ? `Deleted ${s.name}` : (await res.text()).trim());
  if (res.ok) { editCSched = null; await loadSchedules(); renderCScheduleForm(true); refresh(); }
});
document.getElementById('c-schedule-form').addEventListener('submit', async (e) => {
  e.preventDefault();
  const id = await saveSchedule(editCSched, editCSched ? readSchedule('c') : { ...readSchedule('c'), kind: 'containers' });
  if (!id) return;
  editCSched = id;
  document.activeElement.blur();
  await loadSchedules();
  renderCScheduleForm(true);
  renderContainers();
});
