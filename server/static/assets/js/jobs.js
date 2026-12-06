// Jobs tab and the job output drawer.
import { S, JOBSTATE, ACTION, el, pill, toast, fmtTime, duration, api, nameOf } from './api.js';

export async function loadJobs() {
  const res = await api('/api/v1/jobs?limit=100');
  if (!res.ok) {
    const loading = document.querySelector('#jobs td.empty');
    if (loading && loading.textContent.startsWith('Loading')) loading.textContent = 'Could not load jobs. Retrying…';
    return;
  }
  const jobs = await res.json();
  const tbody = document.getElementById('jobs');
  // The rows are rebuilt on every refresh: keep the keyboard on the same job.
  const focused = tbody.contains(document.activeElement) ? document.activeElement.dataset.job : null;
  tbody.replaceChildren();
  for (const j of jobs) {
    const tr = el('tr', { tabindex: '0', style: 'cursor:pointer' },
      el('td', { class: 'muted' }, fmtTime(j.created_at)),
      el('td', {}, (S.nodes.find((n) => n.id === j.node_id) || {}).display_name || j.hostname),
      el('td', {}, ACTION[j.action] || j.action),
      el('td', { class: 'muted' }, j.trigger),
      el('td', {}, pill(j.state, JOBSTATE[j.state])),
      el('td', { class: 'mono muted' }, duration(j.created_at, j.finished_at)),
      el('td', { class: 'muted' }, j.error || ''));
    tr.addEventListener('click', () => openJob(j.id));
    tr.addEventListener('keydown', (e) => { if (e.key === 'Enter') openJob(j.id); });
    tr.dataset.job = j.id;
    tbody.append(tr);
    if (j.id === focused) tr.focus({ preventScroll: true });
  }
  if (!jobs.length) tbody.append(el('tr', {}, el('td', { colspan: '7', class: 'empty' }, 'No jobs yet. ', el('a', { href: '#fleet' }, 'Check a host for updates'), '.')));
}

let liveJob = null, drawerSeq = 0, liveOffset = 0;
async function openJob(id, follow) {
  clearTimeout(liveJob);
  const seq = ++drawerSeq;
  const d = document.getElementById('drawer');
  if (!follow) liveOffset = 0;
  let j;
  try {
    // While following, ask only for the output added since the last answer.
    const res = await api(`/api/v1/jobs/${encodeURIComponent(id)}${liveOffset ? '?offset=' + liveOffset : ''}`);
    if (!res.ok) throw new Error('HTTP ' + res.status);
    j = await res.json();
  } catch (err) {
    // While following, retry a temporary failure instead of going silent.
    if (follow && seq === drawerSeq && d.classList.contains('open') && err.message !== 'unauthorized') {
      liveJob = setTimeout(() => openJob(id, true), 5000);
    }
    return;
  }
  if (seq !== drawerSeq) return; // another job was opened meanwhile
  if (follow && !d.classList.contains('open')) return; // closed meanwhile
  // A running job streams its output: poll until it finishes.
  if (j.state === 'sent' || j.state === 'rebooting') liveJob = setTimeout(() => openJob(id, true), 1000);
  document.getElementById('drawer-title').textContent = `${ACTION[j.action] || j.action} · ${j.hostname}`;
  document.getElementById('drawer-meta').textContent = `${j.state} · ${j.trigger} · ${fmtTime(j.created_at)}${j.finished_at ? ' · ' + duration(j.created_at, j.finished_at) : ''}${j.error ? ' · ' + j.error : ''}`;
  const out = document.getElementById('drawer-output');
  const atEnd = out.scrollTop + out.clientHeight >= out.scrollHeight - 20;
  if (j.output_from > 0) out.append(j.output);
  else out.textContent = j.output || (j.state === 'sent' ? '(waiting for output…)' : '(no output)');
  liveOffset = j.state === 'sent' ? j.output_offset : 0;
  if (follow && atEnd) out.scrollTop = out.scrollHeight;
  if (follow) return;
  d.classList.add('open'); d.setAttribute('aria-hidden', 'false');
  document.getElementById('drawer-close').focus();
}

export async function showLatestJob(node) {
  const res = await api(`/api/v1/jobs?node=${encodeURIComponent(node.id)}&limit=1`);
  const jobs = res.ok ? await res.json() : [];
  if (jobs.length) openJob(jobs[0].id); else toast(`No jobs for ${nameOf(node)} yet`);
}

document.getElementById('drawer-close').addEventListener('click', () => {
  clearTimeout(liveJob);
  drawerSeq++;
  const d = document.getElementById('drawer'); d.classList.remove('open'); d.setAttribute('aria-hidden', 'true');
});
// Escape in an open dialog closes only the dialog.
document.addEventListener('keydown', (e) => { if (e.key === 'Escape' && !document.querySelector('dialog[open]')) document.getElementById('drawer-close').click(); });
