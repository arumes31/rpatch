// Containers tab: Docker hosts, container schedules and update options.
import { S, el, pill, toast, ago, fmtTime, api, iconButton, keepFocus, num, nameOf, hasDocker, containerSchedules, confirmDialog, errorText } from './api.js';
import { refresh } from './main.js';
import { runAction, savePolicy } from './fleet.js';
import { showHostJobs } from './jobs.js';
import { loadSchedules, fillSchedule, readSchedule, saveSchedule } from './schedules.js';

let editCSched = null, cSession = 0; // container schedule shown; 0 = a new one
// openHosts keeps container lists open across the periodic re-render.
const openHosts = new Set();
const CMODES = [['after_host', 'After host patch'], ['schedule', 'Own schedule'], ['check', 'Check only'], ['off', 'Off']];

export function renderContainers() {
  const tbody = document.getElementById('c-hosts');
  const refocus = keepFocus(tbody);
  if (!refocus) return;
  const liveIDs = new Set(S.nodes.map((n) => n.id));
  for (const id of [...openHosts]) if (!liveIDs.has(id)) openHosts.delete(id);
  const docker = S.nodes.filter(hasDocker);
  const csched = containerSchedules();
  const pending = docker.reduce((a, n) => a + Math.max(0, n.containers_pending), 0);
  document.getElementById('c-summary').textContent = docker.length
    ? `${docker.length} host${docker.length === 1 ? '' : 's'} with Docker · ${pending} container update${pending === 1 ? '' : 's'} available` : '';
  tbody.replaceChildren();
  for (const n of docker) {
    const d = n.metrics.docker;
    const busy = !!n.job_id;
    const mode = el('select', { 'aria-label': `Container updates of ${nameOf(n)}`, 'data-focus': `cmode-${n.id}` }, ...CMODES.map(([v, t]) => el('option', { value: v }, t)));
    mode.value = n.container_mode;
    const sched = el('select', { 'aria-label': `Container schedule of ${nameOf(n)}`, 'data-focus': `csched-${n.id}` }, ...csched.map((s) => el('option', { value: String(s.id) }, s.name)));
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
        if (ok) return;
        mode.value = n.container_mode; // show what the server still has
        if (n.container_schedule_id) sched.value = String(n.container_schedule_id);
        sched.classList.toggle('hidden', n.container_mode !== 'schedule');
      }).catch(() => {
        mode.value = n.container_mode;
        if (n.container_schedule_id) sched.value = String(n.container_schedule_id);
        sched.classList.toggle('hidden', n.container_mode !== 'schedule');
      }).finally(() => {
        mode.disabled = sched.disabled = false;
      });
    };
    mode.addEventListener('change', () => { mode.dataset.changed = '1'; sched.classList.toggle('hidden', mode.value !== 'schedule'); save(); });
    sched.addEventListener('change', () => { sched.dataset.changed = '1'; save(); });
    const ups = n.containers_pending < 0 ? '–' : String(n.containers_pending);
    // The list comes from the host's Docker: untrusted text, rendered as text only.
    const list = (Array.isArray(d.list) ? d.list : []).slice(0, 200).filter((c) => c && typeof c.name === 'string');
    const open = openHosts.has(n.id) && list.length > 0;
    const count = `${num(d.running)} / ${num(d.containers)}`;
    const toggle = list.length ? el('button', { class: 'linkish mono', 'data-focus': `clist-${n.id}`, 'aria-expanded': String(open), 'aria-label': `Containers of ${nameOf(n)}: ${count} running`,
      onclick: () => { if (openHosts.has(n.id)) openHosts.delete(n.id); else openHosts.add(n.id); renderContainers(); } }, (open ? '▾ ' : '▸ ') + count) : count;
    const cCheck = iconButton('check', `Check containers on ${nameOf(n)}`, (e) => runAction(n, 'check_containers', e.currentTarget), busy || !n.online);
    cCheck.dataset.focus = `ccheck-${n.id}`;
    const cPatch = iconButton('patch', `Update containers on ${nameOf(n)} now`, (e) => runAction(n, 'update_containers', e.currentTarget), busy || !n.online);
    cPatch.dataset.focus = `cpatch-${n.id}`;
    const cLogs = iconButton('logs', `Job history of ${nameOf(n)}`, () => showHostJobs(n));
    cLogs.dataset.focus = `clogs-${n.id}`;
    tbody.append(el('tr', {},
      el('td', { class: 'host' }, el('b', { title: n.hostname }, nameOf(n)), el('span', { class: 'muted' }, n.online ? '' : ' offline')),
      el('td', { class: 'mono' }, toggle),
      el('td', { class: 'mono' }, n.containers_pending > 0 ? pill(ups, 's-warn') : ups),
      el('td', { class: 'muted', title: fmtTime(n.containers_checked_at) }, ago(n.containers_checked_at)),
      el('td', { class: 'muted', title: fmtTime(n.containers_updated_at) }, ago(n.containers_updated_at)),
      el('td', {}, el('div', { class: 'policy' }, mode, sched)),
      el('td', {}, el('div', { class: 'actions' }, cCheck, cPatch, cLogs))));
    if (open) tbody.append(el('tr', { class: 'c-list' }, el('td', { colspan: '7' }, containerTable(n, list, busy))));
  }
  if (!docker.length) tbody.append(el('tr', {}, el('td', { colspan: '7', class: 'empty' }, 'No host reports Docker. Agents report it once they run this rpatch version.')));
  refocus();
  renderCScheduleForm();
}

// containerTable lists a host's containers with Update now and Exclude.
function containerTable(n, list, busy) {
  const excluded = new Set(Array.isArray(n.container_exclusions) ? n.container_exclusions : []);
  return el('table', { class: 'inner' },
    el('thead', {}, el('tr', {}, el('th', {}, 'Container'), el('th', {}, 'Image'), el('th', {}, 'State'), el('th', {}, 'Policy'), el('th', {}, el('span', { class: 'sr-only' }, 'Actions')))),
    el('tbody', {}, ...list.map((c) => {
      const name = String(c.name), byRpatch = excluded.has(name), byLabel = c.excluded === 'label';
      const policy = byRpatch ? pill('excluded in rpatch', 's-off') : byLabel ? pill('excluded by label', 's-off') : c.update === true ? pill('update available', 's-warn') : '';
      const valid = /^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,127}$/.test(name);
      const update = el('button', { 'aria-label': `Update ${name} on ${nameOf(n)} now`, onclick: (e) => updateOne(n, name, e.currentTarget) }, 'Update now');
      update.disabled = busy || !n.online || byRpatch || byLabel || !valid;
      const exclude = el('button', { 'aria-label': `${byRpatch ? 'Include' : 'Exclude'} ${name} on ${nameOf(n)}`, onclick: (e) => setExcluded(n, name, !byRpatch, e.currentTarget) }, byRpatch ? 'Include' : 'Exclude');
      exclude.disabled = !valid;
      return el('tr', {},
        el('td', {}, el('b', {}, name)),
        el('td', { class: 'mono muted', title: String(c.image_id || '') }, String(c.image || '')),
        el('td', {}, String(c.state || '')),
        el('td', {}, policy),
        el('td', {}, el('div', { class: 'actions' }, update, exclude)));
    })));
}

async function updateOne(n, name, btn) {
  btn.disabled = true;
  try {
    const res = await api(`/api/v1/nodes/${encodeURIComponent(n.id)}/containers/${encodeURIComponent(name)}/update`, { method: 'POST' });
    toast(res.ok ? `Updating ${name} on ${nameOf(n)}` : `${name}: ${await errorText(res)}`);
  } catch (err) {
    if (err.message !== 'unauthorized') toast(`${name}: connection lost`);
  } finally {
    btn.disabled = false;
    refresh();
  }
}

async function setExcluded(n, name, excluded, btn) {
  btn.disabled = true;
  try {
    const res = await api(`/api/v1/nodes/${encodeURIComponent(n.id)}/containers/${encodeURIComponent(name)}`, { method: 'PUT', body: JSON.stringify({ excluded }) });
    toast(res.ok ? `${name} ${excluded ? 'excluded from' : 'included in'} updates on ${nameOf(n)}` : `${name}: ${(await res.text()).trim()}`);
  } catch (err) {
    if (err.message !== 'unauthorized') toast(`${name}: connection lost`);
  } finally {
    btn.disabled = false;
    refresh();
  }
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
  document.getElementById('c-keep').value = o.keep_images;
  document.getElementById('c-include-stopped').checked = o.include_stopped;
  document.getElementById('c-revive').checked = o.revive_stopped;
  document.getElementById('c-label-enable').checked = o.label_enable;
  document.getElementById('c-timeout').value = o.stop_timeout;
}

document.getElementById('c-options').addEventListener('submit', async (e) => {
  e.preventDefault();
  try {
    const body = {
      keep_images: parseInt(document.getElementById('c-keep').value, 10),
      include_stopped: document.getElementById('c-include-stopped').checked,
      revive_stopped: document.getElementById('c-revive').checked,
      label_enable: document.getElementById('c-label-enable').checked,
      stop_timeout: parseInt(document.getElementById('c-timeout').value, 10) || 0,
    };
    const res = await api('/api/v1/containers/settings', { method: 'PUT', body: JSON.stringify(body) });
    toast(res.ok ? 'Container options saved' : (await res.text()).trim());
  } catch (err) {
    if (err.message !== 'unauthorized') toast('Saving failed: connection lost');
  }
});
document.getElementById('c-schedule').addEventListener('change', (e) => { cSession++; editCSched = parseInt(e.target.value, 10); renderCScheduleForm(true); });
document.getElementById('c-new').addEventListener('click', () => { cSession++; editCSched = 0; renderCScheduleForm(true); document.getElementById('c-name').focus(); });
document.getElementById('c-schedule-form').addEventListener('input', () => { cDirty = true; });
document.getElementById('c-delete').addEventListener('click', async () => {
  const s = containerSchedules().find((x) => x.id === editCSched);
  if (!s || !await confirmDialog({ title: `Delete container schedule "${s.name}"?`, text: `Its ${s.hosts} host(s) go back to updating after their host patch.`, confirm: "Delete", danger: true })) return;
  try {
    const res = await api(`/api/v1/schedules/${s.id}`, { method: 'DELETE' });
    toast(res.ok ? `Deleted ${s.name}` : (await res.text()).trim());
    if (res.ok) { cSession++; editCSched = null; await loadSchedules(); renderCScheduleForm(true); refresh(); }
  } catch (err) {
    if (err.message !== 'unauthorized') toast('Delete failed: connection lost');
  }
});
document.getElementById('c-schedule-form').addEventListener('submit', async (e) => {
  e.preventDefault();
  const mine = cSession;
  let id = 0;
  try {
    id = await saveSchedule(editCSched, editCSched ? readSchedule('c') : { ...readSchedule('c'), kind: 'containers' });
  } catch (err) {
    if (err.message !== 'unauthorized') toast('Saving failed: connection lost');
    return;
  }
  if (!id) return;
  if (mine !== cSession) { loadSchedules(); refresh(); return; }
  editCSched = id;
  document.activeElement?.blur();
  await loadSchedules();
  renderCScheduleForm(true);
  renderContainers();
});
