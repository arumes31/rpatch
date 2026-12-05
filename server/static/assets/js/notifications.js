// Notifications tab.
import { toast, api } from './api.js';

const NOTIFY_FIELDS = { slack_url: 'n-slack', discord_url: 'n-discord', teams_url: 'n-teams', smtp_host: 'n-smtp-host', smtp_port: 'n-smtp-port', smtp_user: 'n-smtp-user', mail_from: 'n-from', mail_to: 'n-to' };
export async function loadNotifications() {
  const fs = document.getElementById('n-fields');
  const res = await api('/api/v1/notifications').catch(() => null);
  if (!res || !res.ok) {
    // Never let an empty form overwrite the stored settings.
    fs.disabled = true;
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
  fs.disabled = false;
}
document.getElementById('n-form').addEventListener('submit', async (e) => {
  e.preventDefault();
  const body = { enabled: document.getElementById('n-enabled').checked, smtp_pass: document.getElementById('n-smtp-pass').value };
  for (const [k, id] of Object.entries(NOTIFY_FIELDS)) body[k] = document.getElementById(id).value.trim();
  const res = await api('/api/v1/notifications', { method: 'PUT', body: JSON.stringify(body) });
  toast(res.ok ? 'Notification settings saved' : (await res.text()).trim());
  if (res.ok) loadNotifications();
});
