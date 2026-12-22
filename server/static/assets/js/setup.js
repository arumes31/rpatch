// Add-host page.
const commandEl = document.getElementById('install-command');
const baseURL = commandEl.dataset.baseUrl.replace(/\/+$/, '');
// Each command carries its own one-time install token (one host each).
let tokenRequest = 0; // only the newest request may write the command
// known: the host IDs from before the shown command could be used (null: unknown).
let known = null;
// "Wait for the host" is off while a command (and its baseline) loads or a wait runs.
const verifyBtn = document.getElementById('verify');
const copyBtn = document.getElementById('copy');
let loadingCommand = false, verifying = false, tokenReady = false;
const syncVerify = () => {
  verifyBtn.disabled = loadingCommand || verifying;
  copyBtn.disabled = !tokenReady;
};
async function listNodes() {
  const res = await fetch('/api/v1/nodes');
  if (res.status === 401) { location.href = '/login'; throw new Error('unauthorized'); }
  if (!res.ok) throw new Error(`HTTP ${res.status}`);
  return res.json();
}
async function updateCommand() {
  const id = ++tokenRequest;
  known = null; // the previous command's baseline never applies to this one
  loadingCommand = true;
  tokenReady = false;
  syncVerify();
  try {
    await loadCommand(id);
  } finally {
    if (id === tokenRequest) { loadingCommand = false; syncVerify(); }
  }
}
async function loadCommand(id) {
  const expiryEl = document.getElementById('token-expiry');
  // Never leave an old (possibly used) token on screen while a new one loads.
  commandEl.textContent = 'Creating an install token…';
  expiryEl.textContent = '';
  let token, ttl;
  try {
    const res = await fetch('/api/v1/setup/token', { method: 'POST' });
    if (id !== tokenRequest) return;
    if (res.status === 401) { location.href = '/login'; return; }
    if (!res.ok) throw new Error(`HTTP ${res.status}`);
    ({ token, expires_in: ttl } = await res.json());
  } catch (err) {
    if (id === tokenRequest) commandEl.textContent = 'Could not create an install token. Click New command to retry.';
    return;
  }
  if (id !== tokenRequest) return;
  // Snapshot the hosts before the command is shown, so a host that enrolls
  // before "Wait for the host" is clicked still counts as new.
  let ids = null;
  try { ids = new Set((await listNodes()).map((n) => n.id)); } catch { /* the click takes the snapshot */ }
  if (id !== tokenRequest) return;
  known = ids;
  const url = `${baseURL}/api/v1/setup?os=linux`;
  const curl = baseURL.startsWith('https://') ? "curl --proto '=https' --tlsv1.2 -fsS" : 'curl -fsS';
  commandEl.textContent = `${curl} -H "X-Setup-Token: ${token}" "${url}" | sh`;
  tokenReady = true;
  const until = new Date(Date.now() + ttl * 1000);
  expiryEl.textContent = `One host, valid until ${until.toLocaleTimeString()}.`;
}
document.getElementById('new-token').addEventListener('click', updateCommand);
updateCommand();

document.getElementById('copy').addEventListener('click', async (e) => {
  const btn = e.currentTarget; // currentTarget is null after the await
  try {
    await navigator.clipboard.writeText(commandEl.textContent.trim());
    btn.textContent = 'Copied';
  } catch {
    // No clipboard API (plain HTTP) or no permission: select it for Ctrl+C.
    getSelection().selectAllChildren(commandEl);
    btn.textContent = 'Press Ctrl+C';
  }
  setTimeout(() => { btn.textContent = 'Copy'; }, 2000);
});

// Poll /api/v1/nodes until a host that was not there before comes online.
verifyBtn.addEventListener('click', async () => {
  const req = tokenRequest;
  const text = document.getElementById('verify-text');
  verifying = true;
  syncVerify();
  try {
    const before = known || new Set((await listNodes()).map((n) => n.id));
    for (let i = 0; i < 90; i++) {
      if (tokenRequest !== req) return;
      text.textContent = `Waiting for a new host… (${i * 2}s)`;
      await new Promise((r) => setTimeout(r, 2000));
      if (tokenRequest !== req) return;
      const fresh = (await listNodes()).find((n) => n.online && !before.has(n.id));
      if (tokenRequest !== req) return;
      if (fresh) {
        text.textContent = `${fresh.hostname} is enrolled and online.`;
        updateCommand(); // that token is used up
        return;
      }
    }
    if (tokenRequest === req) text.textContent = 'No new host yet. Check the installer output on the host.';
  } catch (err) {
    if (tokenRequest === req && err.message !== 'unauthorized') text.textContent = 'Could not reach the server. Click Wait for the host to try again.';
  } finally {
    verifying = false;
    syncVerify();
  }
});
