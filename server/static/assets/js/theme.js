// Classic script in <head>: sets the theme before the first paint.
document.documentElement.dataset.theme = localStorage.getItem('rpatch-theme') || 'dark';
