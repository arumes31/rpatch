// Settings tab: host patch schedules and the patch order.
import { S, el, toast, api, iconButton, nameOf, hostSchedules, confirmDialog } from './api.js';
import { refresh } from './main.js';
import { renderRunSchedules, renderWindow } from './fleet.js';

let editSchedule = 1; // schedule shown in Settings; 0 = a new one
// Periodic loads leave a form with unsaved edits alone; session changes when
// the user picks another schedule, so an older save cannot switch the form back.
let formDirty = false, session = 0;
function startSession(id) { editSchedule = id; formDirty = false; session++; }

export async function loadSchedules() {
  try {
    const res = await api('/api/v1/schedules');
    if (!res.ok) return;
    S.schedules = await res.json();
    renderRunSchedules();
    if (location.hash === '#settings') { if (formDirty) renderOrder(); else renderScheduleForm(); }
  } catch (err) {
    if (err.message !== 'unauthorized') toast('Could not load schedules');
  }
}

// The host (prefix s) and container (prefix c) schedule forms have the same fields.
const SCHED_FIELDS = { name: 'name', window_start: 'start', window_end: 'end', timezone: 'tz' };
export function fillSchedule(prefix, s) {
  for (const [k, id] of Object.entries(SCHED_FIELDS)) document.getElementById(`${prefix}-${id}`).value = s[k];
  document.getElementById(prefix + '-enabled').checked = s.enabled;
  document.getElementById(prefix + '-blackout').value = (s.blackout_dates || []).join('\n');
}
export function readSchedule(prefix) {
  const body = {
    enabled: document.getElementById(prefix + '-enabled').checked,
    blackout_dates: document.getElementById(prefix + '-blackout').value.split(/[\s,]+/).filter(Boolean),
  };
  for (const [k, id] of Object.entries(SCHED_FIELDS)) body[k] = document.getElementById(`${prefix}-${id}`).value.trim();
  return body;
}
// saveSchedule creates (id 0) or updates a schedule; it returns its id, or 0 on failure.
export async function saveSchedule(id, body) {
  const res = id
    ? await api(`/api/v1/schedules/${id}`, { method: 'PUT', body: JSON.stringify(body) })
    : await api('/api/v1/schedules', { method: 'POST', body: JSON.stringify(body) });
  toast(res.ok ? `Saved ${body.name}` : (await res.text()).trim());
  if (!res.ok) return 0;
  return id || (await res.json()).id;
}

// renderScheduleForm fills Settings with the schedule being edited.
function renderScheduleForm() {
  if (editSchedule && !hostSchedules().some((s) => s.id === editSchedule)) editSchedule = 1;
  const sel = document.getElementById('s-schedule');
  sel.replaceChildren(...hostSchedules().map((s) => el('option', { value: String(s.id) }, `${s.name} (${s.hosts} host${s.hosts === 1 ? '' : 's'})`)));
  if (!editSchedule) sel.append(el('option', { value: '0' }, 'New schedule'));
  sel.value = String(editSchedule);
  const s = S.schedules.find((x) => x.id === editSchedule) ||
    { name: '', enabled: true, window_start: '22:00', window_end: '23:30', timezone: (S.schedules[0] || {}).timezone || 'Europe/Vienna', blackout_dates: [] };
  fillSchedule('s', s);
  const after = document.getElementById('s-after');
  after.replaceChildren(el('option', { value: '' }, 'None'),
    ...hostSchedules().filter((x) => x.id !== editSchedule).map((x) => el('option', { value: String(x.id) }, x.name)));
  after.value = s.after_schedule_id ? String(s.after_schedule_id) : '';
  const del = document.getElementById('s-delete');
  del.disabled = editSchedule <= 1;
  document.getElementById('s-delete-why').textContent = editSchedule === 1 ? 'The default schedule cannot be deleted.' : '';
  renderOrder();
}

// renderOrder lists the hosts of the edited schedule with move buttons.
let orderKey = '', dragFrom = -1;
export function renderOrder() {
  const list = document.getElementById('s-order');
  const members = S.nodes.filter((n) => n.schedule_id === editSchedule);
  // Rebuild only on a change, so the periodic refresh never swaps a button
  // out from under the pointer.
  const key = editSchedule + '|' + members.map((n) => n.id + '=' + nameOf(n)).join(',');
  if (key === orderKey) return;
  orderKey = key;
  const focusedId = list.contains(document.activeElement) ? document.activeElement.dataset.focus : null;
  list.replaceChildren();
  members.forEach((n, i) => {
    const up = iconButton('up', `Move ${nameOf(n)} up`, () => moveHost(members, i, -1), i === 0);
    const down = iconButton('down', `Move ${nameOf(n)} down`, () => moveHost(members, i, 1), i === members.length - 1);
    up.dataset.focus = n.id + ':up'; down.dataset.focus = n.id + ':down';
    const li = el('li', { draggable: 'true' }, el('span', { class: 'mono muted' }, String(i + 1)), el('b', {}, nameOf(n)),
      el('span', { class: 'muted' }, n.hostname !== nameOf(n) ? n.hostname : ''), el('span', { class: 'actions' }, up, down));
    // Drag and drop for the pointer; the buttons stay for the keyboard.
    li.addEventListener('dragstart', (e) => { dragFrom = i; e.dataTransfer.effectAllowed = 'move'; e.dataTransfer.setData('text/plain', n.id); li.classList.add('dragging'); });
    li.addEventListener('dragend', () => { dragFrom = -1; li.classList.remove('dragging'); });
    li.addEventListener('dragover', (e) => { if (dragFrom >= 0 && !orderSaving) e.preventDefault(); });
    li.addEventListener('drop', (e) => {
      e.preventDefault();
      if (dragFrom < 0 || dragFrom === i) return;
      const ids = members.map((m) => m.id);
      ids.splice(i, 0, ...ids.splice(dragFrom, 1));
      dragFrom = -1;
      saveOrder(ids);
    });
    list.append(li);
  });
  if (!members.length) list.append(el('li', { class: 'muted' }, editSchedule ? 'No hosts on this schedule.' : 'Save the schedule, then assign hosts on the Fleet page.'));
  if (focusedId) {
    // Keep the keyboard on the moved host; at the top or bottom use its other button.
    const [id, dir] = focusedId.split(/:(?=up$|down$)/);
    const b = [dir, dir === 'up' ? 'down' : 'up'].map((d) => list.querySelector(`[data-focus="${CSS.escape(id + ':' + d)}"]`)).find((x) => x && !x.disabled);
    if (b) b.focus();
  }
}

function moveHost(members, i, dir) {
  const ids = members.map((n) => n.id);
  [ids[i], ids[i + dir]] = [ids[i + dir], ids[i]];
  saveOrder(ids);
}

// saveOrder stores ids as the patch order of the edited schedule. Moves
// while a save runs are ignored: both orders would start from the same list
// and the older one could land last (buttons stay enabled to keep focus).
let orderSaving = false;
async function saveOrder(ids) {
  if (orderSaving) return;
  orderSaving = true;
  const list = document.getElementById('s-order');
  list.setAttribute('aria-busy', 'true');
  const sched = editSchedule; // the user may switch schedules while this saves
  let res;
  try {
    res = await api(`/api/v1/schedules/${sched}/order`, { method: 'PUT', body: JSON.stringify({ nodes: ids }) });
  } catch {
    toast('Saving the order: the result is unknown (connection lost); reloading the order');
    orderKey = ''; // rebuild from the server's order
    refresh();
    return;
  } finally {
    orderSaving = false;
    list.removeAttribute('aria-busy');
  }
  if (!res.ok) { toast(`Saving the order failed: ${(await res.text()).trim()}`); return; }
  // Show the new order at once; the next refresh confirms it.
  const order = new Map(ids.map((id, k) => [id, (k + 1) * 10]));
  for (const n of S.nodes) if (order.has(n.id)) { n.slot = order.get(n.id); n.schedule_id = sched; }
  S.nodes.sort((a, b) => a.slot - b.slot || a.hostname.localeCompare(b.hostname));
  renderOrder();
  renderWindow();
}

document.getElementById('s-schedule').addEventListener('change', (e) => {
  startSession(parseInt(e.target.value, 10));
  renderScheduleForm();
});
document.getElementById('s-new').addEventListener('click', () => {
  startSession(0);
  renderScheduleForm();
  document.getElementById('s-name').focus();
});
document.getElementById('s-delete').addEventListener('click', async () => {
  const s = S.schedules.find((x) => x.id === editSchedule);
  if (!s || s.id === 1) return;
  if (!await confirmDialog({ title: `Delete schedule "${s.name}"?`, text: `Its ${s.hosts} host(s) move to the default schedule.`, confirm: "Delete", danger: true })) return;
  try {
    const res = await api(`/api/v1/schedules/${s.id}`, { method: 'DELETE' });
    toast(res.ok ? `Deleted ${s.name}` : (await res.text()).trim());
    if (res.ok) { startSession(1); await loadSchedules(); refresh(); }
  } catch (err) {
    if (err.message !== 'unauthorized') toast('Delete failed: connection lost');
  }
});
document.getElementById('settings-form').addEventListener('input', () => { formDirty = true; });
document.getElementById('settings-form').addEventListener('submit', async (e) => {
  e.preventDefault();
  const body = readSchedule('s');
  const after = document.getElementById('s-after').value;
  body.after_schedule_id = after ? parseInt(after, 10) : null;
  const mine = session;
  formDirty = false; // the form as it is now is being saved; edits from now on keep it dirty
  const id = await saveSchedule(editSchedule, body).catch(() => { toast('Saving failed: connection lost'); return 0; });
  if (mine !== session) { if (id) { loadSchedules(); refresh(); } return; } // the user moved on to another schedule
  if (!id) { formDirty = true; return; }
  editSchedule = id;
  await loadSchedules();
  refresh();
});

// The daily update check (Settings): loaded when the tab opens and after a save,
// so a schedule save does not throw away unsaved edits here.
export async function loadDailyCheck() {
  const fs = document.getElementById('d-fields');
  const res = await api('/api/v1/daily-check').catch(() => null);
  if (!res || !res.ok) { fs.disabled = true; return; }
  const d = await res.json();
  document.getElementById('d-enabled').checked = d.enabled;
  document.getElementById('d-time').value = d.time;
  fs.disabled = false;
}
document.getElementById('d-form').addEventListener('submit', async (e) => {
  e.preventDefault();
  try {
    const body = { enabled: document.getElementById('d-enabled').checked, time: document.getElementById('d-time').value };
    const res = await api('/api/v1/daily-check', { method: 'PUT', body: JSON.stringify(body) });
    toast(res.ok ? 'Daily update check saved' : (await res.text()).trim());
    if (res.ok) loadDailyCheck();
  } catch (err) {
    if (err.message !== 'unauthorized') toast('Saving failed: connection lost');
  }
});

// Configuration export / import (Settings).
document.getElementById('cfg-export').addEventListener('click', async (e) => {
  const btn = e.currentTarget;
  btn.disabled = true;
  try {
    const res = await api('/api/v1/config/export');
    if (!res.ok) { toast(`Export failed: ${(await res.text()).trim()}`); return; }
    const blob = await res.blob();
    const url = URL.createObjectURL(blob);
    const a = el('a', { href: url, download: 'rpatch-config.json' });
    document.body.append(a);
    a.click();
    a.remove();
    URL.revokeObjectURL(url);
  } catch (err) {
    if (err.message !== 'unauthorized') toast('Export failed: connection lost');
  } finally {
    btn.disabled = false;
  }
});
document.getElementById('cfg-form').addEventListener('submit', async (e) => {
  e.preventDefault();
  const file = document.getElementById('cfg-file').files[0];
  if (!file) return;
  if (!await confirmDialog({ title: `Import "${file.name}"?`, text: 'Schedules, host policies and settings of the file replace the current ones; nothing is deleted.', confirm: 'Import' })) return;
  try {
    const res = await api('/api/v1/config/import', { method: 'POST', body: await file.text() });
    if (!res.ok) { toast(`Import failed: ${(await res.text()).trim()}`); return; }
    const r = await res.json();
    toast(`Imported ${r.schedules} schedule(s) and the policies of ${r.hosts} host(s)`);
    document.getElementById('cfg-file').value = '';
    await loadSchedules();
    loadDailyCheck(); // the file may carry the daily check too
    refresh();
  } catch (err) {
    if (err.message !== 'unauthorized') toast('Import failed: connection lost');
  }
});
