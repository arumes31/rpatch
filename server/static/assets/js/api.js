// Shared helpers, constants and state of the main page.
const ICONS = {
  check: '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><circle cx="11" cy="11" r="7"/><path d="m20 20-3.5-3.5"/></svg>',
  patch: '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><path d="M12 3v12m0 0 4-4m-4 4-4-4"/><path d="M4 17v3h16v-3"/></svg>',
  reboot: '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><path d="M20 12a8 8 0 1 1-2.3-5.7"/><path d="M20 4v5h-5"/></svg>',
  logs: '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><path d="M5 4h14v16H5z"/><path d="M8 9h8M8 13h8M8 17h5"/></svg>',
  up: '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><path d="m6 15 6-6 6 6"/></svg>',
  down: '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><path d="m6 9 6 6 6-6"/></svg>',
  remove: '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><path d="M4 7h16M10 11v6M14 11v6"/><path d="M6 7l1 13h10l1-13M9 7V4h6v3"/></svg>',
  rename: '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><path d="M4 20h4L19 9l-4-4L4 16z"/><path d="m13 7 4 4"/></svg>',
};
export const STATUS = {
  'up to date': 's-ok', 'updates': 's-warn', 'reboot required': 's-bad', 'patching': 's-info s-run',
  'checking': 's-info s-run', 'checking containers': 's-info s-run', 'updating containers': 's-info s-run', 'rebooting': 's-info s-run', 'offline': 's-off', 'unknown': 's-off',
};
export const JOBSTATE = { ok: 's-ok', failed: 's-bad', sent: 's-info s-run', rebooting: 's-info s-run' };
export const ACTION = { check_updates: 'Check', apply_updates: 'Patch', reboot: 'Reboot', update_agent: 'Agent update', check_containers: 'Container check', update_containers: 'Container update', self_destruct: 'Uninstall' };

// S holds the data of the last refresh; modules read and replace its fields.
export const S = { nodes: [], windowInfo: {}, schedules: [], stats: {}, rollout: {} };
export const selected = new Set();
export const hostSchedules = () => S.schedules.filter((s) => s.kind !== 'containers');
export const containerSchedules = () => S.schedules.filter((s) => s.kind === 'containers');
export const hasDocker = (n) => !!(n.metrics && typeof n.metrics === 'object' && n.metrics.docker);
export const windowText = (s) => `${s.window_start}–${s.window_end} ${s.timezone}`;
export const nameOf = (n) => n.display_name || n.hostname;

export function el(tag, attrs = {}, ...children) {
  const e = document.createElement(tag);
  for (const [k, v] of Object.entries(attrs)) {
    if (k === 'class') e.className = v;
    else if (k.startsWith('on')) e.addEventListener(k.slice(2), v);
    else e.setAttribute(k, v);
  }
  for (const c of children) e.append(c instanceof Node ? c : document.createTextNode(c ?? ''));
  return e;
}
export function pill(text, cls) { return el('span', { class: 'pill ' + (cls || 's-off') }, text); }
export function toast(msg) {
  const t = document.getElementById('toast');
  t.textContent = msg; t.classList.add('show');
  clearTimeout(toast.timer); toast.timer = setTimeout(() => t.classList.remove('show'), 3500);
}
export function ago(iso) {
  if (!iso) return 'never';
  const s = Math.round((Date.now() - Date.parse(iso)) / 1000);
  if (!Number.isFinite(s)) return 'never';
  if (s < 60) return 'just now';
  if (s < 3600) return Math.floor(s / 60) + 'm ago';
  if (s < 86400) return Math.floor(s / 3600) + 'h ago';
  return Math.floor(s / 86400) + 'd ago';
}
export function fmtTime(iso) { return iso ? new Date(iso).toLocaleString([], { dateStyle: 'short', timeStyle: 'short' }) : ''; }
export function duration(a, b) {
  if (!b) return '';
  const s = Math.max(0, Math.round((Date.parse(b) - Date.parse(a)) / 1000));
  return s < 60 ? s + 's' : Math.floor(s / 60) + 'm ' + (s % 60) + 's';
}
// num returns v if it is a finite number, else 0 (metrics come from agents).
export const num = (v) => (typeof v === 'number' && Number.isFinite(v) ? v : 0);

export async function api(path, opts = {}) {
  const res = await fetch(path, { ...opts, headers: { 'Content-Type': 'application/json', ...(opts.headers || {}) } });
  if (res.status === 401) { location.href = '/login'; throw new Error('unauthorized'); }
  return res;
}

// errorText returns the server's plain-text error message.
export async function errorText(res) {
  return (await res.text()).trim();
}

const iconTemplates = {};
export function iconButton(icon, label, onclick, disabled) {
  const b = el('button', { class: 'icon', title: label, 'aria-label': label, onclick });
  let tpl = iconTemplates[icon];
  if (!tpl) {
    tpl = document.createElement('template');
    tpl.innerHTML = ICONS[icon];
    iconTemplates[icon] = tpl;
  }
  b.append(tpl.content.cloneNode(true));
  b.disabled = !!disabled;
  return b;
}

// keepFocus prepares a re-render of box. It returns null while the user is
// in a control that a re-render would reset (a select that may be open, a
// text field); otherwise a function that puts the focus back. A select whose
// change handler set data-changed was just picked from and does not block.
export function keepFocus(box) {
  const a = box.contains(document.activeElement) ? document.activeElement : null;
  if (!a) return () => {};
  if ((a.tagName === 'SELECT' && !a.dataset.changed) || a.type === 'text') return null;
  // data-focus is a stable key where the label may repeat (duplicate hostnames).
  const attr = a.dataset.focus ? 'data-focus' : 'aria-label';
  const label = a.getAttribute(attr);
  return () => {
    const again = label && [...box.querySelectorAll(`[${attr}]`)].find((e) => e.getAttribute(attr) === label);
    if (!again) return;
    again.focus();
    if (a.dataset.changed) again.dataset.changed = '1'; // the rebuilt select is still the picked one
  };
}
// Opening or moving through a select blocks the re-render again until it changes.
for (const type of ['mousedown', 'keydown']) {
  document.addEventListener(type, (e) => { if (e.target.tagName === 'SELECT') delete e.target.dataset.changed; }, true);
}

// confirmDialog asks in a modal <dialog> (the browser traps focus, Escape
// cancels). It resolves true only when the confirm button is pressed.
let dialogs = 0;
export function confirmDialog({ title, text, confirm = 'OK', danger = false }) {
  const opener = document.activeElement;
  const label = opener && opener.getAttribute && opener.getAttribute('aria-label');
  const id = 'dialog-title-' + ++dialogs;
  const d = el('dialog', { class: 'dialog', 'aria-labelledby': id },
    el('form', { method: 'dialog' }, el('h2', { id }, title), el('p', {}, text),
      el('div', { class: 'row' }, el('button', { value: 'cancel' }, 'Cancel'), el('button', { value: 'ok', class: danger ? 'danger' : 'primary' }, confirm))));
  document.body.append(d);
  d.showModal();
  return new Promise((resolve) => d.addEventListener('close', () => {
    d.remove();
    // A periodic re-render may have replaced the opener; focus its successor.
    if (opener && !opener.isConnected && label) document.querySelector(`[aria-label="${CSS.escape(label)}"]`)?.focus();
    resolve(d.returnValue === 'ok');
  }));
}
