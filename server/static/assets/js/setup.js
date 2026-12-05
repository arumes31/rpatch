// Add-host page.
const commandEl = document.getElementById('install-command');
const baseURL = commandEl.dataset.baseUrl;
// Each command carries its own one-time install token (one host each).
let tokenRequest = 0; // only the newest request may write the command
async function updateCommand() {
  const expiryEl = document.getElementById('token-expiry');
  const id = ++tokenRequest;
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
  const url = `${baseURL}/api/v1/setup?os=linux`;
  const curl = baseURL.startsWith('https://') ? "curl --proto '=https' --tlsv1.2 -fsS" : 'curl -fsS';
  commandEl.textContent = `${curl} -H "X-Setup-Token: ${token}" "${url}" | sh`;
  const until = new Date(Date.now() + ttl * 1000);
  expiryEl.textContent = `One host, valid until ${until.toLocaleTimeString()}.`;
}
document.getElementById('new-token').addEventListener('click', updateCommand);
updateCommand();

document.getElementById('copy').addEventListener('click', async (e) => {
  const btn = e.currentTarget; // currentTarget is null after the await
  await navigator.clipboard.writeText(commandEl.textContent.trim());
  btn.textContent = 'Copied';
  setTimeout(() => { btn.textContent = 'Copy'; }, 2000);
});

// Poll /api/v1/nodes until a host that was not there before comes online.
document.getElementById('verify').addEventListener('click', async (e) => {
  const text = document.getElementById('verify-text');
  const btn = e.currentTarget;
  btn.disabled = true;
  const list = async () => {
    const res = await fetch('/api/v1/nodes');
    if (res.status === 401) { location.href = '/login'; throw new Error('unauthorized'); }
    return res.ok ? res.json() : [];
  };
  const known = new Set((await list()).map((n) => n.id));
  for (let i = 0; i < 90; i++) {
    text.textContent = `Waiting for a new host… (${i * 2}s)`;
    await new Promise((r) => setTimeout(r, 2000));
    const fresh = (await list()).find((n) => n.online && !known.has(n.id));
    if (fresh) {
      text.textContent = `${fresh.hostname} is enrolled and online.`;
      updateCommand(); // that token is used up
      btn.disabled = false;
      return;
    }
  }
  text.textContent = 'No new host yet. Check the installer output on the host.';
  btn.disabled = false;
});
