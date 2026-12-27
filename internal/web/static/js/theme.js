// Runs before first paint so that a chosen theme does not flash.
try {
  const t = localStorage.getItem('stowaway-theme');
  if (t === 'light' || t === 'dark') document.documentElement.dataset.theme = t;
} catch { /* storage may be unavailable */ }
