// Sign-in page.
document.getElementById('login-form').addEventListener('submit', async (event) => {
  event.preventDefault();
  const errorEl = document.getElementById('login-error');
  errorEl.textContent = '';
  document.getElementById('token').removeAttribute('aria-invalid');
  try {
    const res = await fetch('/api/v1/admin/login', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ token: document.getElementById('token').value }),
    });
    if (res.ok) { location.href = '/'; return; }
    errorEl.textContent = res.status === 429 ? 'Too many attempts. Wait a minute.' : res.status === 401 ? 'Invalid token' : 'Sign-in failed. Please try again.';
    if (res.status === 401) document.getElementById('token').setAttribute('aria-invalid', 'true');
  } catch (err) {
    errorEl.textContent = 'Connection failed. Please try again.';
  }
});
