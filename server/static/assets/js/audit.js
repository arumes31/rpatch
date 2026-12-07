// Audit tab: admin actions and sign-ins, newest first, 100 at a time.
import { el, fmtTime, api, toast } from './api.js';

const PAGE = 100;
let oldest = 0, gen = 0; // gen: a reload makes older loads' answers stale

function row(e) {
  return el('tr', {}, el('td', { class: 'muted' }, fmtTime(e.at)), el('td', {}, e.actor), el('td', { class: 'mono muted' }, e.ip),
    el('td', {}, e.action), el('td', { class: 'mono' }, e.target), el('td', { class: 'muted' }, e.detail));
}

// loadAudit shows the newest entries; more=true appends the next page.
export async function loadAudit(more = false) {
  const tbody = document.getElementById('audit');
  const moreBtn = document.getElementById('audit-more');
  const g = more ? gen : ++gen;
  // Two loads from the same oldest entry would append the same page twice.
  moreBtn.disabled = true;
  try {
    const res = await api(`/api/v1/audit?limit=${PAGE}${more && oldest ? '&before=' + oldest : ''}`).catch(() => null);
    if (g !== gen) return;
    if (!res || !res.ok) {
      if (more) toast('Could not load more entries'); // keeps its cursor: retryable
      else {
        oldest = 0;
        moreBtn.classList.add('hidden'); // until a reload succeeds
        tbody.replaceChildren(el('tr', {}, el('td', { colspan: '6', class: 'empty' }, 'Could not load the audit log.')));
      }
      return;
    }
    const list = await res.json();
    if (g !== gen) return;
    if (!more) tbody.replaceChildren();
    tbody.append(...list.map(row));
    if (list.length) oldest = list[list.length - 1].id;
    if (!more && !list.length) tbody.append(el('tr', {}, el('td', { colspan: '6', class: 'empty' }, 'No entries yet.')));
    moreBtn.classList.toggle('hidden', list.length < PAGE);
  } finally {
    if (g === gen) moreBtn.disabled = false; // else the newer load re-enables it
  }
}
document.getElementById('audit-more').addEventListener('click', () => loadAudit(true));
