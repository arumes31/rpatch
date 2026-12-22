// Notifications tab.
import { el, toast, api } from './api.js';

const NOTIFY_FIELDS = { slack_url: 'n-slack', discord_url: 'n-discord', teams_url: 'n-teams', smtp_host: 'n-smtp-host', smtp_port: 'n-smtp-port', smtp_user: 'n-smtp-user', mail_from: 'n-from', mail_to: 'n-to' };
// Host events in display order: label, threshold unit and its limit.
const EVENTS = [
  ['host_offline', 'Host offline', 'hours', 10000],
  ['disk_full', 'Disk full', '% used', 100],
  ['reboot_pending', 'Reboot pending', 'days', 10000],
  ['security_pending', 'Security updates pending', 'days', 10000],
  ['enrollment_expiring', 'Enrollment expiring', 'days left', 10000],
  ['agent_outdated', 'Agent outdated', 'days', 10000],
  ['clock_skew', 'Clock off', 'minutes', 10000],
];

function renderEvents(events) {
  document.getElementById('n-events').replaceChildren(...EVENTS.map(([key, label, unit, maxv]) => {
    const r = events[key] || {};
    const on = el('input', { type: 'checkbox', id: 'ev-on-' + key, 'aria-label': 'Notify: ' + label });
    on.checked = r.on !== false;
    const th = el('input', { type: 'number', id: 'ev-th-' + key, min: '1', max: String(maxv), required: '', class: 'num', 'aria-label': `${label}: threshold in ${unit}` });
    th.value = String(r.threshold || '');
    return el('tr', {}, el('td', {}, label), el('td', {}, on), el('td', {}, th, ' ', el('span', { class: 'muted' }, unit)));
  }));
}

export async function loadNotifications() {
  const fs = document.getElementById('n-fields');
  const res = await api('/api/v1/notifications').catch(() => null);
  if (!res || !res.ok) {
    // Never let an empty form overwrite the stored settings.
    fs.disabled = true;
    document.getElementById('n-events-fields').disabled = true;
    document.getElementById('n-save').disabled = true;
    document.getElementById('n-error').textContent = 'Could not load the notification settings. Open the tab again to retry.';
    return;
  }
  document.getElementById('n-error').textContent = '';
  const n = await res.json();
  for (const [k, id] of Object.entries(NOTIFY_FIELDS)) document.getElementById(id).value = n[k] || '';
  document.getElementById('n-enabled').checked = n.enabled;
  const pass = document.getElementById('n-smtp-pass');
  pass.value = '';
  pass.placeholder = n.smtp_pass_set ? 'stored; leave empty to keep it' : '';
  document.getElementById('n-state').textContent = n.enabled ? 'On' : 'Off';
  renderEvents(n.events || {});
  fs.disabled = false;
  document.getElementById('n-events-fields').disabled = false;
  document.getElementById('n-save').disabled = false;
}
document.getElementById('n-form').addEventListener('submit', async (e) => {
  e.preventDefault();
  const save = document.getElementById('n-save');
  save.disabled = true;
  try {
    const body = { enabled: document.getElementById('n-enabled').checked, smtp_pass: document.getElementById('n-smtp-pass').value, events: {} };
    for (const [k, id] of Object.entries(NOTIFY_FIELDS)) body[k] = document.getElementById(id).value.trim();
    for (const [key] of EVENTS) {
      body.events[key] = { on: document.getElementById('ev-on-' + key).checked, threshold: parseInt(document.getElementById('ev-th-' + key).value, 10) || 0 };
    }
    const res = await api('/api/v1/notifications', { method: 'PUT', body: JSON.stringify(body) });
    toast(res.ok ? 'Notification settings saved' : (await res.text()).trim());
    if (res.ok) loadNotifications();
  } catch (err) {
    if (err.message !== 'unauthorized') toast('Saving failed: connection lost');
  } finally {
    save.disabled = false;
  }
});
document.getElementById('n-test').addEventListener('click', async (e) => {
  const btn = e.currentTarget;
  const out = document.getElementById('n-test-results');
  btn.disabled = true;
  out.replaceChildren(el('li', { class: 'muted' }, 'Sending…'));
  try {
    const res = await api('/api/v1/notifications/test', { method: 'POST' });
    if (!res.ok) { out.replaceChildren(el('li', {}, (await res.text()).trim())); return; }
    const results = await res.json();
    out.replaceChildren(...(results.length ? results.map((r) => el('li', {}, el('b', {}, r.target + ': '), r.ok ? 'ok' : 'error: ' + r.error))
      : [el('li', { class: 'muted' }, 'No target is configured. Save a webhook URL or mail settings first.')]));
  } catch (err) {
    out.replaceChildren(el('li', {}, err.message === 'unauthorized' ? '' : 'Cannot reach the server'));
  } finally {
    btn.disabled = false;
  }
});
