// Views (Home / Network / Fleet), the header, and startup. Loaded last: startup calls into every other file.
function showView() {
  const view = location.hash === '#network' ? 'network' : location.hash === '#fleet' ? 'fleet' : 'home';
  $('main').hidden = view !== 'home'; $('#netview').hidden = view !== 'network'; $('#fleetview').hidden = view !== 'fleet';
  $$('nav a').forEach(a => a.classList.toggle('on', a.dataset.view === view));
  window.scrollTo(0, 0);
  if (view !== 'home') Object.keys(streams).forEach(stopLive);
  if (view === 'network') { loadNetwork(false); loadHealth(); }
  if (view === 'fleet') loadFleet();
}
addEventListener('hashchange', showView);
$$('nav a[data-view="home"]').forEach(a => a.addEventListener('click', e => { e.preventDefault(); history.pushState(null, '', location.pathname); showView(); }));

function dressNav() {
  const glyph = { home: 'home', network: 'wifi', fleet: 'cloud' };
  for (const a of $$('nav a')) {
    if (a.querySelector('svg')) continue;
    a.prepend(icon(glyph[a.dataset.view] || 'dot', 18));
  }
}
function syncHeader() {
  const bar = $('header');
  if (bar) document.documentElement.style.setProperty('--header-h', bar.offsetHeight + 'px');
}

(async () => {
  dressNav();
  if (window.ResizeObserver) new ResizeObserver(syncHeader).observe($('header'));
  syncHeader();
  showPane(homePane);
  showView();
  if (!CAPTURE) initPush();
  await reloadEvents();
  await loadDevices();
  loadHome();
  connectStream();
  setInterval(() => { if (!document.hidden) loadDevices(); }, 60 * 1000);
  setInterval(() => { if (!document.hidden) loadHome(); }, 2 * 60 * 1000);
  setInterval(() => { if (!document.hidden && location.hash === '#network') loadHealth(); }, 60 * 1000);  setInterval(() => { if (!document.hidden && location.hash === '#fleet') loadFleet(); }, 60 * 1000);
})();
