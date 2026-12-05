// Fleet tab: tiles, patch order timeline and the host table.
import { S, selected, ICONS, STATUS, ACTION, el, pill, toast, ago, fmtTime, api, iconButton, keepFocus, num, nameOf, hostSchedules, windowText } from './api.js';
import { refresh } from './main.js';
import { loadSchedules } from './schedules.js';
import { showLatestJob } from './jobs.js';

export async function runAction(node, action, btn) {
  if (btn) btn.disabled = true;
  try {
    const res = await api(`/api/v1/nodes/${encodeURIComponent(node.id)}/action`, { method: 'POST', body: JSON.stringify({ action }) });
    if (res.ok) toast(`${ACTION[action]} started on ${nameOf(node)}`);
    else toast(`${nameOf(node)}: ${(await res.text()).trim()}`);
  } finally {
    refresh();
  }
}

function rebootButton(node, busy) {
  const b = el('button', { class: 'icon', title: 'Reboot', 'aria-label': `Reboot ${node.hostname}` });
  b.innerHTML = ICONS.reboot;
  b.disabled = busy || !node.online;
  b.addEventListener('click', () => {
    if (!b.classList.contains('danger-armed')) {
      b.classList.add('danger-armed');
      b.title = 'Click again to reboot';
      b.setAttribute('aria-label', `Confirm reboot of ${node.hostname}`);
      setTimeout(() => { b.classList.remove('danger-armed'); b.title = 'Reboot'; b.setAttribute('aria-label', `Reboot ${node.hostname}`); }, 4000);
      return;
    }
    runAction(node, 'reboot', b);
  });
  return b;
}

export async function savePolicy(node, body) {
  const res = await api(`/api/v1/nodes/${encodeURIComponent(node.id)}/policy`, { method: 'PUT', body: JSON.stringify(body) });
  const what = body.display_name !== undefined ? 'name' : body.schedule_id !== undefined ? 'schedule' : 'policy';
  toast(res.ok ? `Saved ${what} for ${body.display_name || nameOf(node)}` : `Saving failed: ${(await res.text()).trim()}`);
  if (res.ok && what === 'schedule') loadSchedules();
  refresh();
  return res.ok;
}

function gib(b) { return (b / 2 ** 30).toFixed(b < 10 * 2 ** 30 ? 1 : 0) + ' GiB'; }
function level(v, warn, bad) { return v >= bad ? 'bad' : v >= warn ? 'warn' : ''; }
function bar(pct, cls) {
  const b = el('div', { class: 'bar ' + cls }, el('i'));
  b.firstChild.style.width = Math.min(100, Math.max(0, pct)) + '%';
  return b;
}
// resources renders disk, memory and load from the agent's heartbeat.
function resources(n) {
  const raw = n.metrics;
  if (!raw || typeof raw !== 'object') return el('span', { class: 'muted' }, '–');
  const m = {
    disks: (Array.isArray(raw.disks) ? raw.disks : []).filter((d) => d && num(d.total) > 0)
      .map((d) => ({ path: String(d.path ?? '?'), free: num(d.free), total: num(d.total) })),
    mem_total: num(raw.mem_total), mem_avail: num(raw.mem_avail), swap_total: num(raw.swap_total), swap_free: num(raw.swap_free),
    load1: num(raw.load1), load5: num(raw.load5), cpus: num(raw.cpus), uptime_sec: num(raw.uptime_sec),
  };
  const box = el('div', { class: 'res' });
  const worst = (m.disks || []).reduce((w, d) => (!w || d.free / d.total < w.free / w.total ? d : w), null);
  if (worst) {
    const used = 100 - (worst.free / worst.total) * 100, cls = level(used, 85, 95);
    box.append(el('span', { class: cls, title: (m.disks || []).map((d) => `${d.path}: ${gib(d.free)} free of ${gib(d.total)}`).join('\n') },
      `disk ${worst.path} ${used.toFixed(0)}% · ${gib(worst.free)} free`), bar(used, cls));
  }
  if (m.mem_total) {
    const used = 100 - (m.mem_avail / m.mem_total) * 100, cls = level(used, 85, 95);
    const swap = m.swap_total ? ` · swap ${(100 - (m.swap_free / m.swap_total) * 100).toFixed(0)}%` : '';
    box.append(el('span', { class: cls, title: `${gib(m.mem_avail)} available of ${gib(m.mem_total)}` }, `mem ${used.toFixed(0)}%${swap}`), bar(used, cls));
  }
  const up = m.uptime_sec ? ` · up ${Math.floor(m.uptime_sec / 86400)}d` : '';
  box.append(el('span', { class: level(m.load1 / (m.cpus || 1), 1, 2), title: `load ${m.load1} / ${m.load5} on ${m.cpus} CPUs` }, `load ${m.load1.toFixed(2)} (${m.cpus} CPU)${up}`));
  return box;
}

// openPackages keeps package lists open across the periodic re-render.
const openPackages = new Set();
const packageScroll = new Map();
// updatesCell shows the pending count; with a package list from the last
// check it expands to name, versions and a security flag.
function updatesCell(n, pending) {
  const list = Array.isArray(n.pending_packages) ? n.pending_packages.filter((p) => p && typeof p.name === 'string') : [];
  if (!list.length) return pending;
  const sec = list.filter((p) => p.security === true).length;
  const summary = el('summary', { 'aria-label': `${list.length} updates for ${nameOf(n)}${sec ? ', ' + sec + ' security' : ''}` }, pending);
  if (sec) summary.append(' ', pill(sec + ' security', 's-bad'));
  const d = el('details', { class: 'pkgs' }, summary, el('ul', {}, ...list.map((p) => el('li', { class: p.security === true ? 'sec' : '' },
    el('b', {}, String(p.name)), p.security === true ? el('span', { class: 'sec-tag' }, ' security') : '', ' ', el('span', { class: 'muted' }, `${p.from ? String(p.from) + ' → ' : ''}${String(p.to || '')}`)))));
  d.open = openPackages.has(n.id);
  d.addEventListener('toggle', () => { if (d.open) openPackages.add(n.id); else openPackages.delete(n.id); });
  // Keep the scroll position of an open list across the periodic re-render.
  const ul = d.querySelector('ul');
  requestAnimationFrame(() => { ul.scrollTop = packageScroll.get(n.id) || 0; });
  ul.addEventListener('scroll', () => packageScroll.set(n.id, ul.scrollTop));
  return d;
}

function nameCell(n) {
  const cell = el('td', { class: 'host' });
  const show = () => {
    const tags = el('div', { class: 'tags' });
    if (n.metrics && n.metrics.auto_updates === true) tags.append(pill('unattended-upgrades on', 's-warn'));
    if (S.stats.agent_version && n.agent_version !== S.stats.agent_version) tags.append(pill('agent ' + (n.agent_version || '?').slice(0, 7), 's-warn'));
    const rename = iconButton('rename', `Rename ${nameOf(n)}`, edit);
    cell.replaceChildren(el('div', { class: 'actions', style: 'justify-content:flex-start' }, el('b', { title: n.hostname }, nameOf(n)), rename),
      el('span', { class: 'muted' }, (n.display_name ? n.hostname + ' · ' : '') + (n.os_version || n.os)), tags);
  };
  const edit = () => {
    const input = el('input', { class: 'name-edit', value: n.display_name || '', placeholder: n.hostname, maxlength: '100', 'aria-label': `Display name of ${n.hostname}` });
    let finished = false;
    const done = (saveIt) => {
      if (finished) return; // Escape/Enter remove the input, which also fires blur
      finished = true;
      if (saveIt && input.value.trim() !== (n.display_name || '')) {
        savePolicy(n, { display_name: input.value.trim() }); // name only: keeps the current policy
      }
      show();
    };
    input.addEventListener('keydown', (e) => { if (e.key === 'Enter') done(true); if (e.key === 'Escape') { e.stopPropagation(); done(false); } });
    input.addEventListener('blur', () => done(true));
    cell.replaceChildren(input);
    input.focus();
  };
  show();
  return cell;
}

function updateBulk() {
  for (const id of [...selected]) if (!S.nodes.some((n) => n.id === id)) selected.delete(id);
  document.getElementById('bulk-count').textContent = selected.size ? `${selected.size} host${selected.size === 1 ? '' : 's'} selected` : 'No hosts selected';
  for (const b of document.querySelectorAll('[data-bulk]')) b.disabled = !selected.size;
  const all = document.getElementById('select-all');
  all.checked = S.nodes.length > 0 && selected.size === S.nodes.length;
  all.indeterminate = selected.size > 0 && selected.size < S.nodes.length;
}

export function renderNodes() {
  const tbody = document.getElementById('nodes');
  const refocus = keepFocus(tbody);
  if (!refocus) return;
  tbody.replaceChildren();
  document.getElementById('nodes-empty').classList.toggle('hidden', S.nodes.length > 0);
  for (const n of S.nodes) {
    const busy = !!n.job_id;
    const pending = n.pending_updates < 0 ? '–' : String(n.pending_updates);
    const pick = el('input', { type: 'checkbox', 'aria-label': `Select ${nameOf(n)}` });
    pick.checked = selected.has(n.id);
    pick.addEventListener('change', () => { if (pick.checked) selected.add(n.id); else selected.delete(n.id); updateBulk(); });
    const auto = el('input', { type: 'checkbox', 'aria-label': `Auto-reboot ${n.hostname}` });
    auto.checked = n.auto_reboot;

    const excl = el('input', { type: 'checkbox', 'aria-label': `Skip ${n.hostname} in patch windows` });
    excl.checked = n.excluded;

    // Always send the row's current values, so one save cannot undo another.
    // The patch order (slot) is set under Settings; send it unchanged.
    const save = () => savePolicy(n, { auto_reboot: auto.checked, excluded: excl.checked, slot: n.slot });
    for (const input of [auto, excl]) input.addEventListener('change', save);
    const sched = el('select', { 'aria-label': `Patch schedule of ${n.hostname}` },
      ...hostSchedules().map((s) => el('option', { value: String(s.id) }, s.name)));
    sched.value = String(n.schedule_id);
    sched.addEventListener('change', () => savePolicy(n, { schedule_id: parseInt(sched.value, 10) }));

    const logs = iconButton('logs', 'Job history', () => showLatestJob(n));
    tbody.append(el('tr', {},
      el('td', {}, pick),
      nameCell(n),
      el('td', {}, pill(n.status, STATUS[n.status])),
      el('td', { class: 'mono' }, updatesCell(n, pending)),
      el('td', {}, resources(n)),
      el('td', { class: 'mono muted' }, n.kernel),
      el('td', { class: 'muted', title: fmtTime(n.last_heartbeat) }, ago(n.last_heartbeat)),
      el('td', { class: 'muted', title: fmtTime(n.last_patch_at) }, ago(n.last_patch_at)),
      el('td', {}, el('div', { class: 'policy' },
        sched,
        el('label', { class: 'check' }, auto, 'auto-reboot'),
        el('label', { class: 'check', title: 'Patch windows skip this host; manual Check, Patch and Reboot still work' }, excl, 'skip in windows'))),
      el('td', {}, el('div', { class: 'actions' },
        iconButton('check', `Check ${n.hostname} for updates`, (e) => runAction(n, 'check_updates', e.currentTarget), busy || !n.online),
        iconButton('patch', `Patch ${n.hostname} now`, (e) => runAction(n, 'apply_updates', e.currentTarget), busy || !n.online),
        rebootButton(n, busy),
        logs)),
    ));
  }
  refocus();
  updateBulk();
}

export function renderTiles() {
  const stats = S.stats;
  document.getElementById('t-online').textContent = `${stats.online}/${stats.total}`;
  document.getElementById('t-online-sub').textContent = stats.total - stats.online ? `${stats.total - stats.online} offline` : 'all connected';
  document.getElementById('t-pending').textContent = stats.pending_updates;
  document.getElementById('t-pending-sub').textContent = `on ${stats.with_updates} host${stats.with_updates === 1 ? '' : 's'}`;
  document.getElementById('t-reboot').textContent = stats.reboot_required;
}

export function renderWindow() {
  const windowInfo = S.windowInfo;
  const v = document.getElementById('t-window'), sub = document.getElementById('t-window-sub');
  const state = document.getElementById('window-state');
  const runBtn = document.getElementById('run-window');
  runBtn.disabled = !!windowInfo.running;
  const pauseBtn = document.getElementById('pause-window');
  pauseBtn.textContent = windowInfo.paused ? 'Resume window' : 'Pause window';
  pauseBtn.classList.toggle('primary', !!windowInfo.paused);
  if (windowInfo.paused) {
    v.textContent = 'paused';
    sub.textContent = windowInfo.running ? `stopped before the next host${windowInfo.current ? ' (after ' + windowInfo.current + ')' : ''}` : 'no host is patched until resumed';
    state.textContent = 'Paused';
  } else if (windowInfo.running) {
    v.textContent = 'running';
    sub.textContent = windowInfo.current ? `now: ${windowInfo.current}` : 'starting';
    const where = windowInfo.schedule ? ` (${windowInfo.schedule})` : '';
    state.textContent = (windowInfo.current ? `Patching ${windowInfo.current}…` : 'Window starting…') + where;
  } else if (windowInfo.next_run) {
    tickCountdown();
    sub.textContent = `next: ${windowInfo.next_schedule} · ${fmtTime(windowInfo.next_run)}`;
    state.textContent = '';
  } else {
    v.textContent = 'off'; sub.textContent = 'no enabled schedule with hosts'; state.textContent = '';
  }
  const tl = document.getElementById('timeline');
  tl.replaceChildren();
  // One row per schedule that has hosts, in patch order.
  for (const s of hostSchedules()) {
    const members = S.nodes.filter((n) => n.schedule_id === s.id);
    if (!members.length) continue;
    const next = s.enabled ? (s.next_run ? 'next ' + fmtTime(s.next_run) : '') : 'disabled';
    tl.append(el('div', { class: 'tl-head' }, el('b', {}, s.name), el('span', { class: 'muted' }, `${windowText(s)}${next ? ' · ' + next : ''}`)));
    const row = el('div', { class: 'tl-row' });
    tl.append(row);
    renderSegments(row, members, s);
  }
}

function renderSegments(tl, members, sched) {
  // "patched" means since the schedule's last window began; its date is in
  // the schedule's timezone, so allow for the largest offset (14 h).
  const since = sched.last_run_date ? Date.parse(sched.last_run_date) - 14 * 3600 * 1000 : Date.now() - 20 * 3600 * 1000;
  for (const n of members) {
    let color = 'var(--off)', note = 'waiting';
    if (n.excluded) { note = 'excluded'; }
    else if (!n.online && n.status !== 'rebooting') { note = 'offline'; color = 'var(--bad)'; }
    else if (n.status === 'patching' || n.status === 'rebooting') { note = n.status; color = 'var(--info)'; }
    else if (n.last_patch_at && Date.parse(n.last_patch_at) >= since) {
      note = n.reboot_required ? 'reboot pending' : 'patched'; color = n.reboot_required ? 'var(--warn)' : 'var(--ok)';
    }
    const seg = el('div', { class: 'seg', title: `${nameOf(n)}: ${note} (slot ${n.slot})` }, el('b', {}, nameOf(n)), el('span', {}, note));
    seg.style.borderTopColor = color;
    tl.append(seg);
  }
}

// tickCountdown shows the time to the next window, to the second.
export function tickCountdown() {
  const windowInfo = S.windowInfo;
  if (windowInfo.running || windowInfo.paused || !windowInfo.next_run) return;
  const s = Math.max(0, Math.round((Date.parse(windowInfo.next_run) - Date.now()) / 1000));
  const p = (x) => String(x).padStart(2, '0');
  document.getElementById('t-window').textContent = `${Math.floor(s / 3600)}:${p(Math.floor(s / 60) % 60)}:${p(s % 60)}`;
}

export async function refreshRollout() {
  const res = await api('/api/v1/agents/update');
  if (!res.ok) return;
  const r = await res.json();
  const btn = document.getElementById('update-agents');
  btn.disabled = r.running || !S.stats.outdated_agents;
  btn.textContent = S.stats.outdated_agents ? `Update agents (${S.stats.outdated_agents})` : 'Agents up to date';
  document.getElementById('rollout-state').textContent = r.running ? `Updating ${r.current || '…'} (${r.updated.length} done)`
    : r.failed ? `Agent update stopped: ${r.failed}` : '';
}

export function renderRunSchedules() {
  const sel = document.getElementById('run-schedule');
  if (document.activeElement === sel) return;
  const keep = sel.value;
  sel.replaceChildren(el('option', { value: '' }, 'All hosts'),
    ...S.schedules.filter((s) => s.hosts > 0).map((s) => el('option', { value: String(s.id) }, (s.kind === 'containers' ? 'Containers: ' : '') + s.name)));
  sel.value = [...sel.options].some((o) => o.value === keep) ? keep : '';
}

document.getElementById('pause-window').addEventListener('click', async (e) => {
  const btn = e.currentTarget;
  btn.disabled = true;
  const paused = !S.windowInfo.paused;
  try {
    const res = await api('/api/v1/window/pause', { method: 'POST', body: JSON.stringify({ paused }) });
    toast(res.ok ? (paused ? 'Patch window paused' : 'Patch window resumed') : (await res.text()).trim());
    if (res.ok) S.windowInfo.paused = paused;
  } catch (err) {
    if (err.message !== 'unauthorized') toast('Cannot reach the server');
  } finally {
    btn.disabled = false;
    refresh(); // the server state decides the button label
  }
});
document.getElementById('update-agents').addEventListener('click', async (e) => {
  e.currentTarget.disabled = true;
  const res = await api('/api/v1/agents/update', { method: 'POST' });
  toast(res.ok ? 'Agent update started (one host at a time)' : (await res.text()).trim());
  refresh();
});
document.getElementById('select-all').addEventListener('change', (e) => {
  for (const n of S.nodes) { if (e.target.checked) selected.add(n.id); else selected.delete(n.id); }
  renderNodes();
});
for (const b of document.querySelectorAll('[data-bulk]')) {
  b.addEventListener('click', async () => {
    const action = b.dataset.bulk;
    const targets = S.nodes.filter((n) => selected.has(n.id));
    if (action === 'apply_updates' && !confirm(`Patch ${targets.length} host${targets.length === 1 ? '' : 's'} now, all at the same time? Hosts with auto-reboot may restart.`)) return;
    const results = await Promise.allSettled(targets.map((n) => api(`/api/v1/nodes/${encodeURIComponent(n.id)}/action`, { method: 'POST', body: JSON.stringify({ action }) })));
    const started = results.filter((r) => r.status === 'fulfilled' && r.value.ok).length;
    const unknown = results.filter((r) => r.status === 'rejected').length;
    toast(`${ACTION[action]} started on ${started} of ${targets.length} host${targets.length === 1 ? '' : 's'}${unknown ? ` (${unknown} unreachable, state unknown)` : started < targets.length ? ' (others offline or busy)' : ''}`);
    refresh();
  });
}
document.getElementById('run-window').addEventListener('click', async (e) => {
  const pick = document.getElementById('run-schedule');
  const id = pick.value;
  if (!confirm(`Start the patch window for ${id ? '"' + pick.selectedOptions[0].textContent + '"' : 'all hosts'} now? Hosts are patched one after the other and may reboot.`)) return;
  e.currentTarget.disabled = true;
  const res = await api('/api/v1/window/run' + (id ? `?schedule=${encodeURIComponent(id)}` : ''), { method: 'POST' });
  toast(res.ok ? 'Patch window started' : (await res.text()).trim());
  refresh();
});
