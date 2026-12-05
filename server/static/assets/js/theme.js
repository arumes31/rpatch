// Classic script in <head>: sets the theme before the first paint.
// rpatch-theme is auto (missing or unknown), light or dark; auto follows the
// system setting, also when it changes while the page is open.
(() => {
  const dark = matchMedia('(prefers-color-scheme: dark)');
  window.applyTheme = () => {
    const t = localStorage.getItem('rpatch-theme');
    document.documentElement.dataset.theme = t === 'light' || t === 'dark' ? t : dark.matches ? 'dark' : 'light';
  };
  window.applyTheme();
  dark.addEventListener('change', window.applyTheme);
})();
