// Classic script in <head>: sets the theme before the first paint.
// rpatch-theme is auto (missing or unknown), light or dark; auto follows the
// system setting, also when it changes while the page is open.
(() => {
  const dark = matchMedia('(prefers-color-scheme: dark)');
  // Storage can be disabled by browser policy (it throws then): use auto.
  window.themePref = () => {
    try { return localStorage.getItem('rpatch-theme') || 'auto'; } catch { return 'auto'; }
  };
  window.applyTheme = () => {
    const t = window.themePref();
    document.documentElement.dataset.theme = t === 'light' || t === 'dark' ? t : dark.matches ? 'dark' : 'light';
  };
  window.applyTheme();
  dark.addEventListener('change', window.applyTheme);
})();
