// Jobs tab and the job output drawer.
import { S, JOBSTATE, ACTION, el, pill, toast, fmtTime, duration, api, nameOf } from './api.js';

// jobsHost: the host the Jobs tab is filtered to ({ id, name }), or null for all.
let jobsSeq = 0, jobsHost = null, focusFilter = false;
function renderJobsFilter() {
  document.getElementById('jobs-host').textContent = jobsHost ? 'Host: ' + jobsHost.name : '';
  document.getElementById('jobs-all').classList.toggle('hidden', !jobsHost);
  // The old filter's rows must not stay under the new label: drop them and any answer still on its way.
  jobsSeq++;
  document.getElementById('jobs').replaceChildren(el('tr', {}, el('td', { colspan: '7', class: 'empty' }, 'Loading jobs…')));
}

// showHostJobs opens the Jobs tab with the job history of one host.
export function showHostJobs(node) {
  jobsHost = { id: node.id, name: nameOf(node) };
  renderJobsFilter();
  focusFilter = true; // the history button is on a tab that is hidden now
  if (location.hash === '#jobs') loadJobs(); else location.hash = '#jobs';
}
document.getElementById('jobs-all').addEventListener('click', () => {
  jobsHost = null;
  renderJobsFilter();
  document.getElementById('jobs-title').focus(); // the button hides itself
  loadJobs();
});

export async function loadJobs() {
  // Responses can arrive out of order: only the newest request's applies.
  const seq = ++jobsSeq;
  if (focusFilter) { focusFilter = false; document.getElementById('jobs-all').focus(); }
  let jobs;
  try {
    const res = await api('/api/v1/jobs?limit=100' + (jobsHost ? '&node=' + encodeURIComponent(jobsHost.id) : ''));
    if (!res.ok) throw new Error('HTTP ' + res.status);
    jobs = await res.json();
  } catch (err) {
    if (seq !== jobsSeq || err.message === 'unauthorized') return;
    const loading = document.querySelector('#jobs td.empty');
    if (loading && loading.textContent.startsWith('Loading')) loading.textContent = 'Could not load jobs. Retrying…';
    return;
  }
  if (seq !== jobsSeq) return;
  const tbody = document.getElementById('jobs');
  // The rows are rebuilt on every refresh: keep the keyboard on the same job.
  const focused = tbody.contains(document.activeElement) ? document.activeElement.dataset.job : null;
  const names = new Map(S.nodes.map((n) => [n.id, n.display_name]));
  tbody.replaceChildren();
  for (const j of jobs) {
    const tr = el('tr', { tabindex: '0', style: 'cursor:pointer' },
      el('td', { class: 'muted' }, fmtTime(j.created_at)),
      el('td', {}, names.get(j.node_id) || j.hostname),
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
  if (!jobs.length) tbody.append(el('tr', {}, el('td', { colspan: '7', class: 'empty' }, jobsHost ? `No jobs for ${jobsHost.name} yet. ` : 'No jobs yet. ', el('a', { href: '#fleet' }, 'Check a host for updates'), '.')));
}

// following: the running job the drawer shows; opener: the control that
// opened the drawer (and a selector to find it again after a re-render).
let liveJob = null, drawerSeq = 0, liveOffset = 0, following = null, opener = null, openerSel = null;
async function openJob(id, follow) {
  clearTimeout(liveJob);
  const seq = ++drawerSeq;
  const d = document.getElementById('drawer');
  const from = document.activeElement;
  const offset = follow ? liveOffset : 0;
  let j;
  try {
    // While following, ask only for the output added since the last answer.
    const res = await api(`/api/v1/jobs/${encodeURIComponent(id)}${offset ? '?offset=' + offset : ''}`);
    if (!res.ok) throw new Error('HTTP ' + res.status);
    j = await res.json();
  } catch (err) {
    // While following, retry a temporary failure instead of going silent.
    if (seq !== drawerSeq || err.message === 'unauthorized') return;
    if (follow) {
      if (d.classList.contains('open')) liveJob = setTimeout(() => openJob(id, true), 5000);
      return;
    }
    toast('Could not open the job; try again');
    // The drawer keeps following the job it still shows.
    const shown = following;
    if (shown && d.classList.contains('open')) liveJob = setTimeout(() => openJob(shown, true), 1000);
    return;
  }
  if (seq !== drawerSeq) return; // another job was opened meanwhile
  if (follow && !d.classList.contains('open')) return; // closed meanwhile
  // A running job streams its output: poll until it finishes.
  following = j.state === 'sent' || j.state === 'rebooting' ? id : null;
  if (following) liveJob = setTimeout(() => openJob(id, true), 1000);
  document.getElementById('drawer-title').textContent = `${ACTION[j.action] || j.action} · ${j.hostname}`;
  document.getElementById('drawer-meta').textContent = `${j.state} · ${j.trigger} · ${fmtTime(j.created_at)}${j.finished_at ? ' · ' + duration(j.created_at, j.finished_at) : ''}${j.error ? ' · ' + j.error : ''}`;
  const out = document.getElementById('drawer-output');
  const atEnd = out.scrollTop + out.clientHeight >= out.scrollHeight - 20;
  if (j.output_from > 0) {
    if (j.output) out.append(j.output);
  } else {
    out.textContent = j.output || (j.state === 'sent' ? '(waiting for output…)' : '(no output)');
  }
  liveOffset = j.state === 'sent' ? j.output_offset : 0;
  if (follow && atEnd) out.scrollTop = out.scrollHeight;
  if (follow) return;
  if (from && from !== document.body && !d.contains(from)) {
    opener = from;
    const label = from.getAttribute('aria-label');
    openerSel = label ? `[aria-label="${CSS.escape(label)}"]` : from.dataset.job ? `tr[data-job="${CSS.escape(from.dataset.job)}"]` : null;
  }
  d.classList.add('open'); d.setAttribute('aria-hidden', 'false');
  document.getElementById('drawer-close').focus();
}

document.getElementById('drawer-close').addEventListener('click', () => {
  clearTimeout(liveJob);
  drawerSeq++;
  const d = document.getElementById('drawer');
  if (!d.classList.contains('open')) return;
  // Focus leaves the drawer before it is hidden: back to the opener, its
  // successor after a re-render, or the current tab.
  let back = opener && opener.isConnected ? opener : openerSel && document.querySelector(openerSel);
  if (!back || back.offsetParent === null) back = document.querySelector(`nav a[href="${CSS.escape(location.hash || '#fleet')}"]`) || document.querySelector('nav a');
  back.focus();
  opener = openerSel = null;
  d.classList.remove('open'); d.setAttribute('aria-hidden', 'true');
});
// Escape in an open dialog closes only the dialog.
document.addEventListener('keydown', (e) => { if (e.key === 'Escape' && !document.querySelector('dialog[open]')) document.getElementById('drawer-close').click(); });
