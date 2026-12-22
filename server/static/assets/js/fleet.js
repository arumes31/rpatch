// Fleet tab: tiles, patch order timeline and the host table.
import { S, selected, STATUS, ACTION, el, pill, toast, ago, fmtTime, api, iconButton, keepFocus, num, nameOf, hostSchedules, windowText, confirmDialog, errorText } from './api.js';
import { refresh } from './main.js';
import { showHostJobs } from './jobs.js';

export async function runAction(node, action, btn) {
  if (btn) btn.disabled = true;
  try {
    const res = await api(`/api/v1/nodes/${encodeURIComponent(node.id)}/action`, { method: 'POST', body: JSON.stringify({ action }) });
    if (res.ok) toast(`${ACTION[action]} started on ${nameOf(node)}`);
    else toast(`${nameOf(node)}: ${await errorText(res)}`);
  } catch (err) {
    if (err.message !== 'unauthorized') toast(`${nameOf(node)}: connection lost`);
  } finally {
    if (btn) btn.disabled = false;
    refresh();
  }
}

function rebootButton(node, busy) {
  const b = iconButton('reboot', `Reboot ${node.hostname}`, async (e) => {
    const btn = e.currentTarget;
    if (await confirmDialog({ title: `Reboot ${nameOf(node)}?`, text: 'The host restarts now; its services are briefly unavailable.', confirm: 'Reboot', danger: true })) runAction(node, 'reboot', btn);
  }, busy || !node.online);
  b.dataset.focus = 'reboot-' + node.id;
  return b;
}

// uninstallButton removes a host: an online agent uninstalls itself first
// (self_destruct, then its result is awaited); an offline host is only
// removed from rpatch and its agent stays installed.
function uninstallButton(node, busy) {
  const b = iconButton('remove', `Uninstall or remove ${nameOf(node)}`, async (e) => {
    const btn = e.currentTarget;
    const ok = node.online
      ? await confirmDialog({ title: `Uninstall the agent on ${nameOf(node)}?`, text: 'The agent confirms that it can uninstall itself and then removes itself; on that confirmation the host is removed from rpatch. If the removal fails after the confirmation, the agent stays installed on the host (uninstall it there by hand). Its job history stays.', confirm: 'Uninstall', danger: true })
      : await confirmDialog({ title: `Remove ${nameOf(node)} from rpatch?`, text: 'The host is offline, so the agent stays installed on it: uninstall it there by hand, or it cannot connect again until it is enrolled anew. Its job history stays.', confirm: 'Remove from rpatch only', danger: true });
    if (!ok) return;
    btn.disabled = true;
    try {
      if (node.online) {
        const res = await api(`/api/v1/nodes/${encodeURIComponent(node.id)}/action`, { method: 'POST', body: JSON.stringify({ action: 'self_destruct' }) });
        if (!res.ok) { toast(`${nameOf(node)}: ${await errorText(res)}`); return; }
        toast(`Uninstalling the agent on ${nameOf(node)}…`);
        const job = await waitForJob((await res.json()).job_id);
        if (!job || job.state !== 'ok') { toast(`Uninstall on ${nameOf(node)} failed: ${job ? job.error || job.state : 'no result within 2 minutes'}. The host was not removed.`); return; }
      }
      const del = await api(`/api/v1/nodes/${encodeURIComponent(node.id)}`, { method: 'DELETE' });
      toast(del.ok ? `Removed ${nameOf(node)}` : `${nameOf(node)}: ${(await del.text()).trim()}`);
    } catch (err) {
      if (err.message !== 'unauthorized') toast(`${nameOf(node)}: connection lost`);
    } finally {
      btn.disabled = false;
      refresh();
    }
  }, busy);
  b.dataset.focus = 'remove-' + node.id;
  return b;
}

// waitForJob polls a job until it finished, or gives up after two minutes.
async function waitForJob(id) {
  const deadline = Date.now() + 120000;
  for (;;) {
    await new Promise((r) => setTimeout(r, 2000));
    const left = deadline - Date.now();
    if (left <= 0) return null;
    let j;
    try {
      // A hanging request ends at the deadline too.
      const res = await api(`/api/v1/jobs/${encodeURIComponent(id)}`, { signal: AbortSignal.timeout(left) });
      if (!res.ok) continue;
      j = await res.json();
    } catch (e) {
      if (e.message === 'unauthorized') throw e; // api() is on its way to /login
      continue; // a network hiccup or the deadline: the loop decides
    }
    if (j.state === 'ok' || j.state === 'failed') return j;
  }
}

// One host's policy writes run in order, so an earlier, slower write cannot
// land after a later one.
const policyWrites = new Map(); // host ID -> its last write
export function savePolicy(node, body, quiet = false) {
  const p = (policyWrites.get(node.id) || Promise.resolve()).catch(() => {}).then(() => writePolicy(node, body, quiet));
  policyWrites.set(node.id, p);
  p.finally(() => { if (policyWrites.get(node.id) === p) policyWrites.delete(node.id); });
  return p;
}

async function writePolicy(node, body, quiet) {
  try {
    const res = await api(`/api/v1/nodes/${encodeURIComponent(node.id)}/policy`, { method: 'PUT', body: JSON.stringify(body) });
    if (!quiet) {
      const what = body.display_name !== undefined ? 'name' : body.schedule_id !== undefined ? 'schedule' : 'policy';
      toast(res.ok ? `Saved ${what} for ${body.display_name || nameOf(node)}` : `Saving failed: ${(await res.text()).trim()}`);
      refresh();
    }
    return res.ok;
  } catch (err) {
    if (!quiet && err.message !== 'unauthorized') toast('Saving failed: connection lost');
    if (err.message === 'unauthorized') throw err;
    return false;
  }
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
// check it expands to name, versions and a security flag (built lazily when opened).
function updatesCell(n, pending) {
  const list = Array.isArray(n.pending_packages) ? n.pending_packages.filter((p) => p && typeof p.name === 'string') : [];
  if (!list.length) return pending;
  const sec = list.filter((p) => p.security === true).length;
  const summary = el('summary', { 'aria-label': `${list.length} updates for ${nameOf(n)}${sec ? ', ' + sec + ' security' : ''}` }, pending);
  if (sec) summary.append(' ', pill(sec + ' security', 's-bad'));
  const d = el('details', { class: 'pkgs' }, summary);
  const fill = () => {
    if (d.querySelector('ul')) return;
    const ul = el('ul', {}, ...list.map((p) => el('li', { class: p.security === true ? 'sec' : '' },
      el('b', {}, String(p.name)), p.security === true ? el('span', { class: 'sec-tag' }, ' security') : '', ' ', el('span', { class: 'muted' }, `${p.from ? String(p.from) + ' → ' : ''}${String(p.to || '')}`))));
    ul.addEventListener('scroll', () => packageScroll.set(n.id, ul.scrollTop));
    d.append(ul);
    requestAnimationFrame(() => { ul.scrollTop = packageScroll.get(n.id) || 0; });
  };
  d.open = openPackages.has(n.id);
  if (d.open) fill();
  d.addEventListener('toggle', () => {
    if (d.open) { openPackages.add(n.id); fill(); } else { openPackages.delete(n.id); }
  });
  return d;
}

function nameCell(n) {
  const cell = el('td', { class: 'host' });
  const show = () => {
    const tags = el('div', { class: 'tags' });
    if (n.metrics && n.metrics.auto_updates === true) tags.append(pill('unattended-upgrades on', 's-warn'));
    if (S.stats.agent_version && n.agent_version !== S.stats.agent_version) tags.append(pill('agent ' + (n.agent_version || '?').slice(0, 7), 's-warn'));
    // The default clock_skew threshold (5 minutes); the event's own threshold may differ.
    if (typeof n.clock_skew === 'number' && Math.abs(n.clock_skew) > 300) tags.append(pill(`clock off ${Math.round(n.clock_skew / 60)} min`, 's-warn'));
    // The focus key is the host ID: hostnames may repeat, and a rename keeps it.
    const rename = iconButton('rename', `Rename ${n.hostname}`, edit);
    rename.dataset.focus = 'rename-' + n.id;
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
    input.addEventListener('keydown', (e) => {
      if (e.key !== 'Enter' && e.key !== 'Escape') return;
      if (e.key === 'Escape') e.stopPropagation();
      done(e.key === 'Enter');
      cell.querySelector('button').focus(); // the input is gone: keep the keyboard on the row
    });
    input.addEventListener('blur', () => done(true));
    cell.replaceChildren(input);
    input.focus();
  };
  show();
  return cell;
}

// Search text, sort column and page size of the host table survive a reload.
let stored = {};
try { stored = JSON.parse(localStorage.getItem('rpatch-hosts')) || {}; } catch { /* a damaged value falls back to the defaults */ }
const view = { q: String(stored.q ?? ''), sort: ['host', 'status', 'updates', 'kernel', 'seen', 'patch'].includes(stored.sort) ? stored.sort : '', dir: stored.dir === -1 ? -1 : 1, size: [25, 50, 100, 0].includes(stored.size) ? stored.size : 50 };
let page = 0;
const saveView = () => { try { localStorage.setItem('rpatch-hosts', JSON.stringify(view)); } catch { /* storage disabled: not kept */ } };
const SORTS = {
  host: (n) => nameOf(n), status: (n) => n.status, updates: (n) => n.pending_updates, kernel: (n) => n.kernel || '',
  seen: (n) => n.last_heartbeat ? Date.parse(n.last_heartbeat) : 0,
  patch: (n) => n.last_patch_at ? Date.parse(n.last_patch_at) : 0,
};
// filteredNodes applies the search and the sort order to the loaded hosts.
function filteredNodes() {
  const q = view.q.trim().toLowerCase();
  const list = S.nodes.filter((n) => !q || [n.display_name, n.hostname, n.os, n.os_version, n.status].some((v) => v && String(v).toLowerCase().includes(q)));
  const key = SORTS[view.sort];
  if (key) {
    list.sort((a, b) => {
      const x = key(a), y = key(b);
      return view.dir * (typeof x === 'number' ? x - y : String(x).localeCompare(String(y), undefined, { numeric: true, sensitivity: 'base' }));
    });
  }
  return list;
}

// policyBusy/bulkBusy: avoid overlapping bulk batches.
let policyBusy = false, bulkBusy = false;
function updateBulk(shown) {
  const liveIDs = new Set(S.nodes.map((n) => n.id));
  const shownIDs = new Set(shown.map((n) => n.id));
  for (const id of [...selected]) if (!liveIDs.has(id)) selected.delete(id);
  for (const id of [...openPackages]) if (!liveIDs.has(id)) openPackages.delete(id);
  for (const id of [...packageScroll.keys()]) if (!liveIDs.has(id)) packageScroll.delete(id);
  let hidden = 0;
  for (const id of selected) if (!shownIDs.has(id)) hidden++;
  document.getElementById('bulk-count').textContent = selected.size
    ? `${selected.size} host${selected.size === 1 ? '' : 's'} selected${hidden ? ` (${hidden} not matching the search)` : ''}` : 'No hosts selected';
  for (const b of document.querySelectorAll('[data-bulk], [data-policy], #bulk-schedule')) {
    b.disabled = !selected.size || (b.dataset.bulk ? bulkBusy : policyBusy);
  }
  const all = document.getElementById('select-all');
  const picked = shown.filter((n) => selected.has(n.id)).length;
  all.checked = shown.length > 0 && picked === shown.length;
  all.indeterminate = picked > 0 && picked < shown.length;
}

export function renderNodes() {
  const tbody = document.getElementById('nodes');
  const refocus = keepFocus(tbody);
  if (!refocus) return;
  const shown = filteredNodes();
  const pages = view.size ? Math.max(1, Math.ceil(shown.length / view.size)) : 1;
  page = Math.min(page, pages - 1);
  const rows = view.size ? shown.slice(page * view.size, (page + 1) * view.size) : shown;
  document.getElementById('page-info').textContent = `Page ${page + 1} of ${pages} · ${shown.length} host${shown.length === 1 ? '' : 's'}`;
  document.getElementById('page-prev').disabled = page === 0;
  document.getElementById('page-next').disabled = page >= pages - 1;
  for (const th of document.querySelectorAll('th:has(> .sort)')) {
    if (th.firstChild.dataset.sort === view.sort) th.setAttribute('aria-sort', view.dir > 0 ? 'ascending' : 'descending');
    else th.removeAttribute('aria-sort');
  }
  const bulkSched = document.getElementById('bulk-schedule');
  if (document.activeElement !== bulkSched) {
    bulkSched.replaceChildren(el('option', { value: '' }, 'Set schedule…'), ...hostSchedules().map((s) => el('option', { value: String(s.id) }, s.name)));
  }
  tbody.replaceChildren();
  document.getElementById('nodes-empty').classList.toggle('hidden', S.nodes.length > 0);
  if (S.nodes.length && !shown.length) tbody.append(el('tr', {}, el('td', { colspan: '10', class: 'empty' }, 'No hosts match the search.')));
  for (const n of rows) {
    const busy = !!n.job_id;
    const pending = n.pending_updates < 0 ? '–' : String(n.pending_updates);
    const pick = el('input', { type: 'checkbox', 'aria-label': `Select ${nameOf(n)}`, 'data-focus': `pick-${n.id}` });
    pick.checked = selected.has(n.id);
    pick.addEventListener('change', () => { if (pick.checked) selected.add(n.id); else selected.delete(n.id); updateBulk(shown); });
    const auto = el('input', { type: 'checkbox', 'aria-label': `Auto-reboot ${n.hostname}`, 'data-focus': `auto-${n.id}` });
    auto.checked = n.auto_reboot;

    const excl = el('input', { type: 'checkbox', 'aria-label': `Skip ${n.hostname} in patch windows`, 'data-focus': `excl-${n.id}` });
    excl.checked = n.excluded;

    // Send only the changed field, so one save cannot undo another.
    auto.addEventListener('change', () => savePolicy(n, { auto_reboot: auto.checked }));
    excl.addEventListener('change', () => savePolicy(n, { excluded: excl.checked }));
    const sched = el('select', { 'aria-label': `Patch schedule of ${n.hostname}`, 'data-focus': `sched-${n.id}` },
      ...hostSchedules().map((s) => el('option', { value: String(s.id) }, s.name)));
    sched.value = String(n.schedule_id);
    sched.addEventListener('change', () => { sched.dataset.changed = '1'; savePolicy(n, { schedule_id: parseInt(sched.value, 10) }); });

    const checkBtn = iconButton('check', `Check ${n.hostname} for updates`, (e) => runAction(n, 'check_updates', e.currentTarget), busy || !n.online);
    checkBtn.dataset.focus = `check-${n.id}`;
    const patchBtn = iconButton('patch', `Patch ${n.hostname} now`, (e) => runAction(n, 'apply_updates', e.currentTarget), busy || !n.online);
    patchBtn.dataset.focus = `patch-${n.id}`;
    const logs = iconButton('logs', `Job history of ${nameOf(n)}`, () => showHostJobs(n));
    logs.dataset.focus = `logs-${n.id}`;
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
        checkBtn,
        patchBtn,
        rebootButton(n, busy),
        logs,
        uninstallButton(n, busy))),
    ));
  }
  refocus();
  updateBulk(shown);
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
  const queue = Array.isArray(windowInfo.queue) ? windowInfo.queue : [];
  runBtn.disabled = queue.length >= 5;
  renderQueue(queue);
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

// renderQueue lists the manual windows waiting for the running one.
let queueKey = '';
function renderQueue(queue) {
  const list = document.getElementById('window-queue');
  const key = JSON.stringify(queue);
  if (key === queueKey) return; // keep the buttons under the pointer
  queueKey = key;
  list.classList.toggle('hidden', !queue.length);
  list.replaceChildren(...queue.map((q, i) => el('li', {}, el('span', { class: 'mono muted' }, String(i + 1)), el('b', {}, 'Queued: ' + q.name),
    el('span', { class: 'actions' }, el('button', { 'aria-label': 'Cancel queued window ' + q.name, onclick: () => cancelQueued(q) }, 'Cancel')))));
}
async function cancelQueued(q) {
  const res = await api('/api/v1/window/queue/' + encodeURIComponent(q.schedule_id), { method: 'DELETE' });
  toast(res.ok ? `Removed ${q.name} from the queue` : (await res.text()).trim());
  refresh();
}

// zonedTime is the instant of a local date and HH:MM in an IANA timezone
// (the offset at that instant; off by the DST shift within an hour of a change).
function zonedTime(date, hhmm, tz) {
  const guess = Date.parse(`${date}T${hhmm}:00Z`);
  const p = Object.fromEntries(new Intl.DateTimeFormat('en-US', { timeZone: tz, hourCycle: 'h23', year: 'numeric', month: '2-digit', day: '2-digit', hour: '2-digit', minute: '2-digit' })
    .formatToParts(guess).map((x) => [x.type, x.value]));
  return 2 * guess - Date.parse(`${p.year}-${p.month}-${p.day}T${p.hour}:${p.minute}:00Z`);
}

function renderSegments(tl, members, sched) {
  // "patched" means since the schedule's last window began.
  let since = Date.now() - 20 * 3600 * 1000;
  try {
    if (sched.last_run_date) since = zonedTime(sched.last_run_date, sched.window_start, sched.timezone) || since;
  } catch { /* unknown timezone: keep the estimate */ }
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

export function renderRollout() {
  const r = S.rollout || {};
  const btn = document.getElementById('update-agents');
  btn.disabled = !!r.running || !S.stats.outdated_agents;
  btn.textContent = S.stats.outdated_agents ? `Update agents (${S.stats.outdated_agents})` : 'Agents up to date';
  document.getElementById('rollout-state').textContent = r.running ? `Updating ${r.current || '…'} (${(r.updated || []).length} done)`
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
  const btn = e.currentTarget;
  btn.disabled = true;
  try {
    const res = await api('/api/v1/agents/update', { method: 'POST' });
    toast(res.ok ? 'Agent update started (one host at a time)' : (await res.text()).trim());
  } catch (err) {
    if (err.message !== 'unauthorized') toast('Cannot reach the server');
  } finally {
    btn.disabled = false;
    refresh();
  }
});
// "Select all" selects every host that matches the search, on all pages.
document.getElementById('select-all').addEventListener('change', (e) => {
  for (const n of filteredNodes()) { if (e.target.checked) selected.add(n.id); else selected.delete(n.id); }
  renderNodes();
});
const searchBox = document.getElementById('host-search');
searchBox.value = view.q;
searchBox.addEventListener('input', () => { view.q = searchBox.value; page = 0; saveView(); renderNodes(); });
for (const b of document.querySelectorAll('button.sort')) {
  b.addEventListener('click', () => {
    view.dir = view.sort === b.dataset.sort ? -view.dir : 1;
    view.sort = b.dataset.sort;
    saveView(); renderNodes();
  });
}
const pageSize = document.getElementById('page-size');
pageSize.value = String(view.size);
pageSize.addEventListener('change', () => { view.size = parseInt(pageSize.value, 10); page = 0; saveView(); renderNodes(); });
document.getElementById('page-prev').addEventListener('click', () => { page--; renderNodes(); });
document.getElementById('page-next').addEventListener('click', () => { page++; renderNodes(); });

// runPool runs fn over items with at most limit promises in flight.
async function runPool(items, limit, fn) {
  const results = new Array(items.length);
  let next = 0;
  const worker = async () => {
    while (next < items.length) {
      const i = next++;
      try {
        results[i] = { status: 'fulfilled', value: await fn(items[i]) };
      } catch (reason) {
        results[i] = { status: 'rejected', reason };
      }
    }
  };
  await Promise.all(Array.from({ length: Math.min(limit, items.length) }, worker));
  return results;
}

// bulkPolicy sends the one changed field to every selected host.
async function bulkPolicy(body, what) {
  if (policyBusy) return;
  policyBusy = true;
  for (const b of document.querySelectorAll('[data-policy], #bulk-schedule')) b.disabled = true;
  try {
    const targets = S.nodes.filter((n) => selected.has(n.id));
    const results = await runPool(targets, 10, (n) => savePolicy(n, body, true));
    const ok = results.filter((r) => r.status === 'fulfilled' && r.value).length;
    toast(`${what}: saved for ${ok} of ${targets.length} host${targets.length === 1 ? '' : 's'}${ok < targets.length ? `, ${targets.length - ok} failed` : ''}`);
  } finally {
    policyBusy = false;
    refresh(); // its re-render enables the controls again
  }
}
for (const b of document.querySelectorAll('[data-policy]')) {
  b.addEventListener('click', () => bulkPolicy({ [b.dataset.policy]: b.dataset.value === 'true' }, b.textContent));
}
// Arrow keys on the closed select fire change too: confirm before saving.
document.getElementById('bulk-schedule').addEventListener('change', async (e) => {
  const sel = e.target;
  if (!sel.value) return;
  const id = parseInt(sel.value, 10), name = sel.selectedOptions[0].textContent;
  const count = S.nodes.filter((n) => selected.has(n.id)).length;
  const ok = await confirmDialog({ title: `Move ${count} host${count === 1 ? '' : 's'} to ${name}?`, text: 'Their patch windows follow this schedule from now on.', confirm: 'Move' });
  sel.value = '';
  if (ok) bulkPolicy({ schedule_id: id }, `Schedule ${name}`);
});
for (const b of document.querySelectorAll('[data-bulk]')) {
  b.addEventListener('click', async () => {
    if (bulkBusy) return;
    const action = b.dataset.bulk;
    const targets = S.nodes.filter((n) => selected.has(n.id));
    const hosts = `${targets.length} host${targets.length === 1 ? '' : 's'}`;
    if (action === 'apply_updates' && !await confirmDialog({ title: `Patch ${hosts}?`, text: 'All selected hosts are patched now, at the same time. Hosts with auto-reboot may restart.', confirm: 'Patch now', danger: true })) return;
    if (action === 'reboot' && !await confirmDialog({ title: `Reboot ${hosts}?`, text: 'All selected hosts restart now, at the same time.', confirm: 'Reboot', danger: true })) return;
    bulkBusy = true;
    for (const elBtn of document.querySelectorAll('[data-bulk]')) elBtn.disabled = true;
    try {
      const results = await runPool(targets, 10, (n) => api(`/api/v1/nodes/${encodeURIComponent(n.id)}/action`, { method: 'POST', body: JSON.stringify({ action }) }));
      const started = results.filter((r) => r.status === 'fulfilled' && r.value.ok).length;
      const unknown = results.filter((r) => r.status === 'rejected').length;
      toast(`${ACTION[action]} started on ${started} of ${targets.length} host${targets.length === 1 ? '' : 's'}${unknown ? ` (${unknown} unreachable, state unknown)` : started < targets.length ? ' (others offline or busy)' : ''}`);
    } finally {
      bulkBusy = false;
      refresh();
    }
  });
}
document.getElementById('run-window').addEventListener('click', async (e) => {
  const btn = e.currentTarget;
  const pick = document.getElementById('run-schedule');
  const id = pick.value;
  if (!await confirmDialog({ title: 'Run the patch window now?', text: `Hosts of ${id ? '"' + pick.selectedOptions[0].textContent + '"' : 'all schedules'} are patched one after the other and may reboot.`, confirm: 'Run window' })) return;
  btn.disabled = true;
  try {
    const res = await api('/api/v1/window/run' + (id ? `?schedule=${encodeURIComponent(id)}` : ''), { method: 'POST' });
    if (res.ok) toast((await res.json()).queued ? 'Patch window queued: it runs after the current one' : 'Patch window started');
    else toast((await res.text()).trim());
  } catch (err) {
    if (err.message !== 'unauthorized') toast('Cannot reach the server');
  } finally {
    btn.disabled = false;
    refresh();
  }
});
