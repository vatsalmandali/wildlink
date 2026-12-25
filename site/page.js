// The download page works without this file: both sets of steps are then on the page.
// With it, the page shows the steps for the computer it is opened on, and the button copies the line.
(() => {
  const tabs = [...document.querySelectorAll('[role="tab"]')];
  const show = (id) => {
    for (const t of tabs) {
      const on = t.getAttribute('aria-controls') === id;
      t.setAttribute('aria-selected', on);
      t.tabIndex = on ? 0 : -1;
      document.getElementById(t.getAttribute('aria-controls')).hidden = !on;
    }
  };
  for (const t of tabs) t.addEventListener('click', () => show(t.getAttribute('aria-controls')));
  const list = document.querySelector('[role="tablist"]');
  list.addEventListener('keydown', (e) => {
    if (e.key !== 'ArrowLeft' && e.key !== 'ArrowRight') return;
    const next = tabs[(tabs.findIndex((t) => t.getAttribute('aria-selected') === 'true') + 1) % tabs.length];
    show(next.getAttribute('aria-controls'));
    next.focus();
  });
  document.documentElement.classList.add('js');
  list.hidden = false;
  show(/Mac|iPhone|iPad/i.test(navigator.platform || navigator.userAgent) ? 'mac' : 'win');

  for (const b of document.querySelectorAll('[data-copy]')) {
    const label = b.querySelector('span');
    const idle = label.textContent;
    let timer;
    b.addEventListener('click', async () => {
      const code = document.getElementById(b.dataset.copy);
      let ok = false;
      try {
        await navigator.clipboard.writeText(code.textContent);
        ok = true;
      } catch {
        // No clipboard access: select the line so Ctrl+C / Cmd+C takes it.
        const r = document.createRange();
        r.selectNodeContents(code);
        const s = getSelection();
        s.removeAllRanges();
        s.addRange(r);
        try { ok = document.execCommand('copy'); } catch { /* it stays selected */ }
      }
      label.textContent = ok ? 'Copied. Now paste it in Terminal' : 'Selected. Press Ctrl+C or \u2318C to copy';
      b.classList.toggle('done', ok);
      clearTimeout(timer);
      timer = setTimeout(() => { label.textContent = idle; b.classList.remove('done'); }, 4000);
    });
  }
})();
