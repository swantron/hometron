// Network page: path health and Wi-Fi mesh charts, then the device list and naming.
// ---------- network health ----------
const HOPS = [['wifi', 'Wi-Fi'], ['router', 'Router'], ['isp', 'ISP'], ['internet', 'Internet']];
function hopClass(x) { return !x ? '' : x.loss >= 100 ? 'down' : (x.loss >= 20 || x.ms > 150) ? 'slow' : 'ok'; }
function pathRow(now, brief) {
  if (!now) return null;
  const parts = [];
  for (const [k, name] of HOPS) {
    const x = now[k]; if (!x) continue;
    if (parts.length) parts.push(h('span', { class: 'arr' }, '→'));
    parts.push(h('span', { class: 'hop ' + hopClass(x), title: `${x.host || ''} · ${x.loss}% loss` + (x.jitter ? ` · ±${x.jitter} ms` : '') },
      name + ' ' + (x.loss >= 100 ? '✕' : Math.round(x.ms) + ' ms')));
  }
  if (now.dns !== undefined) {
    if (parts.length) parts.push(h('span', { class: 'gap' }));
    parts.push(h('span', { class: 'hop ' + (now.dns < 0 ? 'down' : now.dns > 300 ? 'slow' : 'ok'), title: 'Name lookups through the house DNS' }, 'DNS ' + (now.dns < 0 ? '✕' : now.dns + ' ms')));
  }
  const chain = h('div', { class: 'path' }, parts);
  // The home card only needs the path out of the house. The mesh units aren't on that
  // path (each hangs off the main unit), so on Network they get their own row.
  if (brief || !now.points?.length) return chain;
  const mesh = [h('span', { class: 'lbl' }, 'Mesh')];
  for (const p of now.points) mesh.push(h('span', { class: 'hop ' + hopClass(p), title: `${p.host} · ${p.loss}% loss` }, p.name.replace(/ Wifi$/, '') + ' ' + (p.loss >= 100 ? '✕' : Math.round(p.ms) + ' ms')));
  return h('div', { class: 'paths' }, chain, h('div', { class: 'path', style: 'margin-top:2px' }, mesh));
}
const pct = v => v >= 99.995 ? '100%' : v.toFixed(v >= 99.9 ? 2 : 1) + '%';
const speedLine = sp => sp ? `${Math.round(sp.down)}↓` + (sp.up ? ` ${Math.round(sp.up)}↑` : '') + ` Mbps · ${sp.by || 'a browser'} · ${ago(sp.at)}` : null;

function networkCard(n, net) {
  const ok = n ? n.ok && (!net || net.up) : net?.up;
  const pat = ok ? meshPattern(n) : null;
  const words = net && !net.up ? 'Internet down since ' + clock(net.since) : pat ? `Online · ${pat.unit}'s link keeps dropping` : n ? n.words : 'Up';
  const rep = net?.report;
  return h('div', { class: 'card', style: 'flex:3 1 380px' },
    h('div', { class: 'k' }, 'Network',
      h('span', {}, h('button', { onclick: speedTest, title: 'Measure download and upload from this device (about 35 MB)' }, 'Speed test'), ' ', h('a', { href: '#network' }, 'Details →'))),
    h('div', { class: 'v ' + (!ok ? 'bad' : pat ? 'warn' : '') }, words),
    pathRow(n?.now, true),
    h('div', { class: 'dim', style: 'margin-top:6px' }, [
      rep ? `${pct(rep.up30)} up` + (rep.outages30 ? ` · ${rep.outages30} outage${rep.outages30 > 1 ? 's' : ''} (${rep.downMin30}m)` : '') + (new Date(rep.since) > Date.now() - 30 * 864e5 ? ` since ${new Date(rep.since).toLocaleDateString([], { month: 'short', day: 'numeric' })}` : ' in 30 days') : '',
      speedLine(net?.speeds?.[0]) || 'no speed test yet',
    ].filter(Boolean).join(' · ')));
}

// speedTest runs in this browser against Cloudflare's public test endpoints: the server's
// own Wi-Fi is too weak to measure the internet, but the device you're holding isn't.
async function speedTest(e) {
  const b = e.target; b.disabled = true;
  const base = 'https://speed.cloudflare.com';
  const timed = async (fn) => { const t = performance.now(); await fn(); return (performance.now() - t) / 1000; };
  try {
    b.textContent = 'ping…';
    const pings = [];
    for (let i = 0; i < 5; i++) pings.push(await timed(() => fetch(`${base}/__down?bytes=0`, { cache: 'no-store' }).then(r => r.arrayBuffer())));
    const pingMs = Math.round(Math.min(...pings) * 1000);
    b.textContent = 'download…';
    const downBytes = 25e6;
    await fetch(`${base}/__down?bytes=1000000`, { cache: 'no-store' }).then(r => r.arrayBuffer()); // warm up the connection
    const dt = await timed(() => fetch(`${base}/__down?bytes=${downBytes}`, { cache: 'no-store' }).then(r => r.arrayBuffer()));
    b.textContent = 'upload…';
    const upBytes = 10e6, blob = new Blob([new Uint8Array(upBytes)]);
    const ut = await timed(() => fetch(`${base}/__up`, { method: 'POST', body: blob, cache: 'no-store' }).then(r => r.text()));
    const res = { down: downBytes * 8 / dt / 1e6, up: upBytes * 8 / ut / 1e6, pingMs };
    await postJSON('/api/internet/speed', res);
    toastOK(`${Math.round(res.down)} Mbps down · ${Math.round(res.up)} up · ${pingMs} ms`);
  } catch (err) { toast('Speed test failed: ' + err.message); }
  b.disabled = false; b.textContent = 'Speed test';
  loadHome(); if (location.hash === '#network') loadHealth();
}
function toastOK(msg) { toast(msg); $('#toast').style.borderColor = 'var(--ok)'; $('#toast').style.background = '#173326'; $('#toast').style.color = '#d7ffe6'; setTimeout(() => $('#toast').removeAttribute('style'), 6100); }

async function loadHealth() {
  try {
    const r = await fetch('/api/network/health');
    if (r.ok) renderHealth(await r.json());
  } catch {}
}

function renderHealth({ net: n, internet: net }) {
  const box = $('#nethealth');
  if (!n && !net) { box.replaceChildren(); return; }
  const ok = (n ? n.ok : true) && (!net || net.up);
  const words = net && !net.up ? 'Internet down since ' + clock(net.since) : n?.words || '';
  // "All good" right now can sit next to a unit whose link keeps failing; say both.
  const pat = ok ? meshPattern(n) : null;
  const top = h('div', { class: 'card nh-top' },
    h('div', { class: 'big ' + (!ok ? 'bad' : pat ? 'warn' : 'ok') }, icon(ok && !pat ? 'check' : 'alert', 18),
      !ok ? words : pat ? `Online, but ${pat.unit}'s link keeps dropping` : words),
    pathRow(n?.now),
    h('span', { style: 'margin-left:auto' }, h('button', { onclick: speedTest }, 'Speed test from this device')),
    pat ? h('div', { class: 'why' }, patWords(pat)) : null);

  const cards = [];
  if (n?.samples?.length > 1) cards.push(h('div', { class: 'card nh-chart' }, h('h3', {}, 'Last 24 hours'), netChart(n.samples, net?.outages || []),
    h('div', { class: 'hist' }, h('div', { class: 'legend' },
      h('span', {}, h('i', { style: 'background:#5aa9ff' }), 'internet response'),
      h('span', {}, h('i', { style: 'background:#8b95a3' }), 'Wi-Fi hop'),
      h('span', {}, h('i', { style: 'background:#ff6b6b' }), 'packet loss / outage')))));

  if (net?.report) {
    const r = net.report;
    cards.push(h('div', { class: 'card' }, h('h3', {}, 'Uptime'),
      kv('Last 7 days', pct(r.up7)), kv('Last 30 days', pct(r.up30)),
      kv('Outages, 30 days', r.outages30 ? `${r.outages30} · ${r.downMin30} min` : 'none'),
      kv('Watching since', new Date(r.since).toLocaleDateString([], { month: 'short', day: 'numeric', year: 'numeric' })),
      outageList(net.outages)));
  }
  cards.push(h('div', { class: 'card' }, h('h3', {}, 'Speed tests'),
    ...(net?.speeds?.length ? net.speeds.map(sp => h('div', { class: 'out' },
      h('div', {}, `${Math.round(sp.down)}↓${sp.up ? ' ' + Math.round(sp.up) + '↑' : ''} Mbps`),
      h('div', { class: 'dim' }, [sp.by, ago(sp.at), sp.pingMs ? sp.pingMs + ' ms' : null].filter(Boolean).join(' · '))))
      : [h('div', { class: 'dim' }, 'None yet. Run one from a laptop or phone with good Wi-Fi: the result is that device’s speed, which is the best measure of the internet we have.')])));

  if (n?.tailscale?.length) cards.push(h('div', { class: 'card' }, h('h3', {}, 'Tailscale'),
    ...n.tailscale.map(t => {
      const days = t.keyExpiry ? Math.floor((new Date(t.keyExpiry) - Date.now()) / 864e5) : null;
      const exp = days == null ? 'key never expires' : days < 0 ? 'KEY EXPIRED' : `key expires in ${days} d`;
      return kv(`${t.name}${t.self ? ' (this server)' : ''}`,
        `${t.online ? 'online' : t.lastSeen ? 'seen ' + ago(t.lastSeen) : 'offline'} · ${exp}`,
        days != null && days < 21 ? (days < 7 ? 'badc' : 'warnc') : '');
    })));

  if (n?.link) {
    const l = n.link;
    const weak = !l.wired && (l.signal <= -70 || l.rateMbps < 50);
    cards.push(h('div', { class: 'card' }, h('h3', {}, 'This server’s connection'),
      l.wired ? kv('Link', 'wired') : kv('Wi-Fi', `${l.band || ''} · ${l.signal} dBm · ${l.rateMbps} Mbps link`, weak ? 'warnc' : ''),
      n.via ? kv('Connects through', n.via.point) : null,
      n.via ? kv(`${n.via.point} → ${n.via.main}`, `+${Math.round(n.via.extraMs)} ms · ${n.via.loss < 1 ? 'no' : Math.round(n.via.loss) + '%'} loss, last hour`,
        n.via.loss >= 10 || n.via.extraMs >= 150 ? 'badc' : n.via.loss >= 2 || n.via.extraMs >= 40 ? 'warnc' : '') : null,
      n.via ? h('div', { class: 'dim', style: 'margin-top:6px' }, `The server reaches ${n.via.main} by way of ${n.via.point}, so this is how that unit's own link is doing right now.`) : null,
      weak ? h('div', { class: 'dim', style: 'margin-top:6px' }, 'Weak link: fine for watching the network, which is why speed tests run on your device instead.') : null));
  }
  const recent = events.filter(e => e.kind === 'network' || e.kind === 'internet').slice(0, 8);
  if (recent.length) cards.push(h('div', { class: 'card' }, h('details', { class: 'more', style: 'margin-top:0' },
    h('summary', {}, 'Recent changes · ' + recent.length),
    ...recent.map(e => h('div', { class: 'out' }, h('div', {}, e.device), h('div', { class: 'dim' }, ago(e.time)))))));
  const mesh = n?.routers?.length ? h('div', {},
    h('h2', {}, 'Wi-Fi mesh'),
    h('div', { class: 'meshgrid' }, unitOrder(n.routers).map(r => h('div', { class: 'card' + (unitTrouble(r) ? ' wait' : '') }, unitBlock(r, n.samples || []))))) : null;
  box.replaceChildren(top, h('div', { class: 'nh-grid' }, cards), mesh);
}
// meshPattern: the point whose link to the main unit keeps going bad (3+ times this week),
// or is bad right now. null when the mesh is fine.
function meshPattern(n) {
  const main = n?.now?.main || 'the main unit';
  const pts = (n?.routers || []).filter(r => !r.root && unitTrouble(r)).sort((a, b) => (b.struggles7 || 0) - (a.struggles7 || 0));
  if (!pts.length) return null;
  const r = pts[0], last = (r.struggles || [])[0];
  return { unit: r.name, main, n7: r.struggles7 || 0, last: last ? (last.end ? last.end : 'now') : null };
}
const unitTrouble = r => !r.root && ((r.struggles7 || 0) >= 3 || (r.struggles || []).some(d => !d.end) || r.ping?.loss >= 100);
const patWords = p => `It went bad ${p.n7} time${p.n7 === 1 ? '' : 's'} this week` + (p.last === 'now' ? ', and it’s bad right now.' : p.last ? `, most recently ${ago(p.last)}.` : '.') + ` Devices connected through ${p.unit} lose internet when it does.`;
// unitOrder: units with trouble first (that's what you came for), then the main unit, then the rest.
function unitOrder(rs) {
  const rank = r => unitTrouble(r) ? 0 : r.root ? 1 : 2;
  return [...rs].sort((a, b) => rank(a) - rank(b) || (b.struggles7 || 0) - (a.struggles7 || 0) || a.name.localeCompare(b.name));
}
function outageList(outages) {
  const list = (outages || []).slice(0, 6);
  if (!list.length) return null;
  return h('details', { class: 'more' },
    h('summary', {}, list.length === 1 ? '1 outage' : `${list.length} outages`),
    ...list.map(o => {
      const when = new Date(o.start).toLocaleString([], { weekday: 'short', month: 'short', day: 'numeric', hour: 'numeric', minute: '2-digit' });
      return h('div', { class: 'out ' + (o.local ? 'warnc' : 'badc') },
        h('div', {}, `${when} · ${durMin(o.start, o.end)}` + (o.local ? ' · house Wi-Fi' : '')),
        o.cause ? h('div', { class: 'dim' }, o.cause) : null);
    }));
}
// unitBlock: one Google/Nest Wifi unit. Points get a 24-hour answered/missed strip and
// their drop log, since a flaky point takes everything near it offline.
function unitBlock(r, samples) {
  const restartedAt = Date.now() - r.uptimeSec * 1000;
  // Uptime is 0 until hometron's first status check after its own restart: that's
  // "don't know yet", not "this unit just rebooted".
  const known = r.uptimeSec > 0;
  const recent = known && r.uptimeSec < 2 * 86400;
  const fresh = known && r.uptimeSec < 6 * 3600; // a restart is news for a few hours, not two days
  const kids = [
    h('div', { class: 'kv' },
      h('span', {}, h('b', {}, r.name), r.root ? ' (main)' : ''),
      h('span', { class: 'dim ' + (r.ping && r.ping.loss >= 100 ? 'badc' : r.root && r.online === false ? 'badc' : '') },
        r.ping ? (r.ping.loss >= 100 ? 'not answering' : Math.round(r.ping.ms) + ' ms' + (r.ping.loss ? ` · ${r.ping.loss}% loss` : '')) : r.root ? (r.online === false ? 'no internet' : 'online') : '')),
    kv(recent ? 'Restarted' : 'Up for', !known ? 'checking…' : recent ? new Date(restartedAt).toLocaleString([], { weekday: 'short', hour: 'numeric', minute: '2-digit' }) + ` (${upFor(r.uptimeSec)} ago)` : upFor(r.uptimeSec),
      fresh && !r.root ? 'warnc' : ''),
  ];
  if (r.led && r.led !== 'CONNECTED') kids.push(kv('Light', r.led.toLowerCase().replace(/_/g, ' '), 'warnc'));
  if (!r.root) {
    if (r.uplink) kids.push(kv('Connects to', `${r.uplink} · ${r.uplinkWired ? 'cable' : 'wireless'}`));
    if (r.avail24 != null) kids.push(kv('Reachable', `${pct(r.avail24)} today` + (r.avail7 != null ? ` · ${pct(r.avail7)} week` : '') + ` · ${r.drops7 || 0} drop${r.drops7 === 1 ? '' : 's'}`, r.avail24 < 99 ? 'warnc' : ''));
    const main = samples.length ? samples[samples.length - 1].main || 'the main unit' : 'the main unit';
    const n7 = r.struggles7 || 0;
    const lastBad = (r.struggles || [])[0];
    const badNow = lastBad && !lastBad.end;
    kids.push(kv(`Link to ${main}`, badNow ? 'bad right now' : n7 ? `${n7}× this week` + (lastBad ? ` · last ${ago(lastBad.end)}` : '') : 'no trouble this week',
      badNow ? 'badc' : n7 >= 3 ? 'warnc' : ''));
    const strip = meshStrip(r.ip, samples);
    if (strip) kids.push(strip);
    // A bad-link stretch that was mostly the point being gone is already in the drop log.
    const covered = d => {
      const a = new Date(d.start), b = d.end ? new Date(d.end) : new Date();
      const gone = (r.drops || []).reduce((sum, x) => sum + Math.max(0, Math.min(b, new Date(x.end)) - Math.max(a, new Date(x.start))), 0);
      return gone >= 0.7 * (b - a);
    };
    const log = [...(r.drops || []), ...(r.struggles || []).filter(d => !covered(d))].sort((a, b) => new Date(b.start) - new Date(a.start));
    const extra = [];
    for (const d of log.slice(0, 6)) extra.push(h('div', { class: 'out ' + (d.struggle ? 'warnc' : 'badc') },
      h('div', { class: 'dim' }, new Date(d.start).toLocaleString([], { weekday: 'short', hour: 'numeric', minute: '2-digit' })),
      h('div', {}, d.struggle
        ? `${d.end ? durMin(d.start, d.end) : 'now'} · bad link · ${d.worst >= 100 ? 'cut off at worst' : d.worst ? `up to ${d.worst}% lost` : 'slow'}${d.worstMs >= 300 ? ` · ${d.worstMs >= 1000 ? (d.worstMs / 1000).toFixed(1) + ' s' : d.worstMs + ' ms'} round trips` : ''}`
        : `${durMin(d.start, d.end)}${d.restarted ? ' · restarted' : ' · lost link'}${d.outF != null ? ` · ${Math.round(d.outF)}° out` : ''}`)));
    const hint = linkHint(r, main);
    if (hint) extra.push(h('div', { class: 'dim', style: 'margin-top:6px' }, hint));
    // Only for a unit that could be out in the cold; indoors, freezing weather outside is just December.
    const cold = /garage|shed|barn|porch|patio|outdoor|outside|basement/i.test(r.name) ? (r.drops || []).filter(d => d.outF != null && d.outF < 32).length : 0;
    if (cold >= 2 && cold >= (r.drops || []).length / 2) extra.push(h('div', { class: 'dim', style: 'margin-top:6px' },
      `${cold} of the recent drops happened below freezing outside. Google rates these units for roughly 32–95°F, so if this point is in an unheated garage, the cold is a likely cause.`));
    if (extra.length) {
      const det = h('details', { class: 'more' }, h('summary', {}, 'Recent drops'), ...extra);
      if ((r.struggles || []).some(d => !d.end)) det.open = true;
      kids.push(det);
    }
  }
  if (r.updating) kids.push(kv('Firmware', 'updating now', 'warnc'));
  else kids.push(kv('Firmware', r.firmware));
  return h('div', { style: 'margin-bottom:10px' }, kids);
}

// viaPoint: the Wi-Fi point the server connects through (it answers faster than the main
// unit, whose pings cross its link), or null when the server is on the main unit itself.
// Same rule as viaPoint in netwatch.go.
function viaPoint(s) {
  if (!s.wifi) return null;
  const ok = (s.points || []).filter(p => p.loss < 40);
  if (!ok.length) return null;
  const p = ok.reduce((a, b) => b.ms < a.ms ? b : a);
  return s.wifi.loss >= 40 || p.ms < s.wifi.ms ? p : null;
}
// linkState: how one minute looked for a point's link to the main unit: 'down', 'bad', 'blip' or 'ok'.
function linkState(s, p) {
  const v = viaPoint(s);
  if (v && v.host === p.host) { // the server is on this point: the main unit beyond it shows the link
    if (s.wifi.loss >= 100) return 'down';
    return s.wifi.loss >= 20 || s.wifi.ms - p.ms > 150 ? 'bad' : 'ok';
  }
  if (p.loss >= 100) return 'down';
  const base = s.wifi && s.wifi.loss < 100 ? s.wifi.ms : 0;
  return p.loss >= 20 || p.ms - base > 150 ? 'bad' : p.loss > 0 ? 'blip' : 'ok';
}
// linkHint: when a point's link keeps going bad, say when, and what usually fixes it.
function linkHint(r, main) {
  const ss = (r.struggles || []).filter(d => Date.now() - new Date(d.start) < 7 * 864e5);
  if (ss.length < 2) return null;
  const part = d => { const hr = new Date(d.start).getHours(); return hr >= 5 && hr < 11 ? 'mornings' : hr < 17 && hr >= 11 ? 'afternoons' : hr >= 17 && hr < 23 ? 'evenings' : 'overnight'; };
  const by = {};
  for (const d of ss) by[part(d)] = (by[part(d)] || 0) + 1;
  const [top, n] = Object.entries(by).sort((a, b) => b[1] - a[1])[0];
  const when = n >= 2 && n > ss.length / 2 ? `, mostly ${top}` : '';
  if (r.uplinkWired) return `Its cable to ${main} keeps dropping out${when}: check the cable and the ports at both ends.`;
  return `Its wireless link to ${main} went bad ${ss.length} times this week${when}. ` +
    `That usually means it's too far from ${main}, or there's a floor or a few walls in between. Restarting it only buys time. ` +
    `Moving it closer to ${main}, or higher up (a shelf, not the floor), is what fixes it.`;
}
// meshStrip: one tick per sampled minute over 24 h for a point's link to the main unit:
// grey fine, amber bad (losing pings or slow), red cut off or not answering.
function meshStrip(ip, samples) {
  const pts = samples.filter(s => !s.offHome).map(s => ({ s, t: new Date(s.t).getTime(), p: (s.points || []).find(p => p.host === ip) })).filter(x => x.p);
  if (pts.length < 2) return null;
  const W = 600, H = 14, t1 = Date.now(), t0 = t1 - 24 * 3600e3;
  const ns = 'http://www.w3.org/2000/svg';
  const svg = document.createElementNS(ns, 'svg');
  svg.setAttribute('viewBox', `0 0 ${W} ${H}`); svg.setAttribute('preserveAspectRatio', 'none');
  svg.setAttribute('style', 'width:100%;height:14px;display:block;margin:4px 0;border-radius:3px;background:#202731');
  svg.setAttribute('aria-label', 'Link to the main unit over the last 24 hours');
  for (const { s, t, p } of pts) {
    const r = document.createElementNS(ns, 'rect');
    const x = (Math.max(t0, t) - t0) / (t1 - t0) * W;
    r.setAttribute('x', x); r.setAttribute('y', 0); r.setAttribute('width', Math.max(0.8, W / (24 * 60))); r.setAttribute('height', H);
    const st = linkState(s, p);
    r.setAttribute('fill', st === 'down' ? '#ff6b6b' : st === 'bad' ? '#ffb454' : st === 'blip' ? '#5d6875' : '#3a4654');
    svg.append(r);
  }
  return svg;
}

function kv(k, v, cls) { return h('div', { class: 'kv' }, h('span', {}, k), h('span', { class: 'dim ' + (cls || '') }, v)); }
const upFor = s => s >= 86400 ? Math.floor(s / 86400) + 'd ' + Math.floor(s % 86400 / 3600) + 'h' : s >= 3600 ? Math.floor(s / 3600) + 'h ' + Math.floor(s % 3600 / 60) + 'm' : Math.floor(s / 60) + 'm';

// netChart: internet round-trip over 24 h, the Wi-Fi hop under it, loss as red ticks
// along the bottom and outages as red bands.
function netChart(S, outages) {
  const W = 600, H = 120, t1 = Date.now(), t0 = t1 - 24 * 3600e3;
  const vals = S.flatMap(s => [s.internet?.loss < 100 ? s.internet.ms : null, s.wifi?.loss < 100 ? s.wifi.ms : null]).filter(v => v != null).sort((a, b) => a - b);
  const hi = Math.max(50, vals.length ? vals[Math.floor(vals.length * 0.98)] * 1.2 : 100); // ignore the odd spike
  const x = t => (Math.max(t0, new Date(t)) - t0) / (t1 - t0) * W;
  const y = v => H - 8 - (H - 12) * Math.min(1, v / hi);
  const ns = 'http://www.w3.org/2000/svg';
  const el = (tag, a) => { const e = document.createElementNS(ns, tag); for (const k in a) e.setAttribute(k, a[k]); return e; };
  const svg = el('svg', { viewBox: `0 0 ${W} ${H}`, preserveAspectRatio: 'none', role: 'img', 'aria-label': 'Internet response time over 24 hours' });
  for (const o of outages) if (new Date(o.end) > t0) svg.append(el('rect', { x: x(o.start), y: 0, width: Math.max(2, x(o.end) - x(o.start)), height: H, fill: 'rgba(255,107,107,.25)' }));
  for (const g of [0.25, 0.5, 0.75]) svg.append(el('line', { x1: 0, x2: W, y1: y(hi * g), y2: y(hi * g), stroke: '#2a313b', 'vector-effect': 'non-scaling-stroke' }));
  const line = (key, color, wdt) => {
    let d = '', gap = true, prevT = 0;
    for (const s of S) {
      const v = s[key];
      const t = new Date(s.t).getTime();
      if (!v || v.loss >= 100 || t - prevT > 5 * 60e3) gap = true; // missing minutes break the line
      prevT = t;
      if (!v || v.loss >= 100) continue;
      d += (gap ? 'M' : 'L') + x(s.t).toFixed(1) + ',' + y(v.ms).toFixed(1);
      gap = false;
    }
    if (d) svg.append(el('path', { d, fill: 'none', stroke: color, 'stroke-width': wdt, 'vector-effect': 'non-scaling-stroke' }));
  };
  line('wifi', '#8b95a3', 1);
  line('internet', '#5aa9ff', 1.6);
  for (const s of S) {
    const l = s.internet?.loss || 0;
    if (l > 0) svg.append(el('rect', { x: x(s.t) - 1, y: H - 6, width: 2.5, height: 6, fill: l >= 100 ? '#ff6b6b' : 'rgba(255,107,107,.6)' }));
  }
  const lab = el('text', { x: 4, y: 12, fill: '#8b95a3', 'font-size': 10 }); lab.textContent = Math.round(hi) + ' ms';
  svg.append(lab);
  return svg;
}

async function testChime(e) {
  e.target.disabled = true; e.target.textContent = 'ringing…';
  try { await postJSON('/api/chime/test', {}); } catch (err) { toast('Chime failed: ' + err.message); }
  e.target.disabled = false; e.target.textContent = 'Test';
}

// ---------- network ----------
const ROUTERISH = /google|asus|tp-?link|netgear|eero|linksys|ubiquiti|arris|technicolor|sagemcom|cisco|mikrotik/i;
async function loadNetwork(rescan) {
  $('#netsum').textContent = rescan ? 'Scanning… (about 5 seconds)' : 'Loading…';
  $('#rescan').disabled = true;
  try {
    const r = rescan ? await fetch('/api/network/scan', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: '{}' })
                     : await fetch('/api/network');
    if (!r.ok) throw new Error(await r.text());
    renderNetwork(await r.json());
  } catch (e) { $('#netsum').textContent = 'Scan failed: ' + e.message; }
  $('#rescan').disabled = false;
}

function discovered(x) {
  const name = (x.name || '').replace(/\.local$/i, '');
  const who = x.private ? 'Private MAC' : (x.vendor || 'Unknown maker');
  const hex = /^[0-9a-f]{12,}$/i.test(name);
  const serial = name && !hex && name.length > 10 && !/[a-z]/.test(name);
  if (!name || hex) return { title: who, sub: '' };
  if (serial) return { title: who, sub: name };
  return { title: name, sub: who };
}
function hostTitle(x) {
  const raw = discovered(x);
  if (x.label) return { title: x.label, sub: [x.person, raw.title].filter(Boolean).join(' · ') };
  if (x.person) return { title: raw.title, sub: [x.person, raw.sub].filter(Boolean).join(' · ') };
  return raw;
}
function household(scan) {
  if (!scan) return [];
  const people = new Map();
  const look = (list, here) => {
    for (const hst of list || []) {
      if (!hst.home) continue;
      const who = hst.person || hst.label;
      if (!who) continue;
      let p = people.get(who);
      if (!p) { p = { name: who, here: false, devices: [] }; people.set(who, p); }
      if (here) p.here = true;
      const title = hst.label || discovered(hst).title;
      if (!p.devices.includes(title)) p.devices.push(title);
    }
  };
  look(scan.hosts, true);
  look(scan.gone, false);
  return [...people.values()].sort((a, b) => (a.here === b.here ? a.name.localeCompare(b.name) : a.here ? -1 : 1));
}
function presenceCard(scan) {
  const pr = homeData?.presence;
  if (pr?.auto && pr.devices?.length) return h('div', { class: 'card presence' },
    h('div', { class: 'hd' }, "Who's home"),
    h('div', { class: 'd' }, h('b', {}, pr.occupied ? "Someone's home" : 'House is empty'), pr.since ? h('span', { class: 'dim' }, 'since ' + sinceText(pr.since)) : null),
    ...pr.devices.map(d => h('div', { class: 'd' },
      h('div', {}, d.title, d.person ? h('div', { class: 'dim' }, d.person) : null),
      h('span', { class: d.here ? 'here' : 'dim' }, d.here ? 'home' : 'away · ' + ago(d.lastSeen)))),
    h('div', { class: 'd' }, h('div', { class: 'dim' }, 'Counting phones on the Wi-Fi automatically. To pick exactly which devices count, name them on the Network page and tick Home.')));
  const people = household(scan);
  if (!people.length) return null;
  return h('div', { class: 'card presence' },
    h('div', { class: 'hd' }, "Who's home"),
    ...people.map(p => h('div', { class: 'd' },
      h('div', {}, h('b', {}, p.name), p.devices.length ? h('div', { class: 'dim' }, p.devices.join(', ')) : null),
      h('span', { class: p.here ? 'here' : 'dim' }, p.here ? 'home' : 'away'))));
}
function renderPresence() {
  const box = $('#presence');
  if (!box) return;
  const scan = presenceScan || lastScan;
  const card = presenceCard(scan);
  box.replaceChildren(card || h('div', { class: 'card presence' },
    h('div', { class: 'hd' }, "Who's home"),
    h('div', { class: 'd' }, h('div', { class: 'dim' }, 'Name a phone or laptop and mark it Home. Open the device list and tap Name.'))));
}
function hostRow(x, gone) {
  const routerish = !x.gateway && !x.self && ROUTERISH.test(x.vendor || '');
  const { title, sub } = hostTitle(x);
  const seen = gone ? 'last ' + ago(x.lastSeen) : 'since ' + new Date(x.firstSeen).toLocaleDateString([], { month: 'short', day: 'numeric' });
  return h('tr', {},
    h('td', {},
      h('div', { style: 'display:flex;align-items:flex-start;justify-content:space-between;gap:8px' },
        h('div', {}, title,
          x.tailwind ? h('span', { class: 'tag tw' }, 'TAILWIND') : null,
          x.gateway ? h('span', { class: 'tag rt' }, 'gateway') : null,
          routerish ? h('span', { class: 'tag rt' }, 'router?') : null,
          x.self ? h('span', { class: 'tag' }, 'this server') : null,
          x.web && !x.tailwind ? h('span', { class: 'tag' }, 'web') : null),
        h('button', { type: 'button', class: 'tiny', onclick: () => openNamer(x) }, x.label || x.person ? 'Rename' : 'Name')),
      sub ? h('div', { class: 'dim' }, sub) : null),
    h('td', { class: 'mono' }, x.web ? h('a', { href: 'http://' + x.ip + '/', target: '_blank', rel: 'noopener', style: 'color:inherit' }, x.ip) : x.ip),
    h('td', { class: 'mono mac' }, x.mac),
    h('td', { class: 'dim' }, seen));
}

let lastScan = null;
function renderNetwork(s) {
  lastScan = s;
  presenceScan = s;
  renderPresence();
  const sum = $('#netdevices > summary');
  if (sum && !s.error) sum.textContent = `${s.hosts.length} devices on the network`;
  if (s.error) { $('#netsum').textContent = 'Scan failed: ' + s.error; return; }
  const gw = s.hosts.find(x => x.gateway);
  $('#netsum').textContent = [`${s.hosts.length} devices on ${s.address} (${s.interface})`, `gateway ${s.gateway}` + (gw && gw.vendor ? ' · ' + gw.vendor : ''), `scanned ${ago(s.at)} in ${s.took}`].join(' · ');
  const tw = s.hosts.find(x => x.tailwind);
  const known = devices.length > 0;
  const garageOn = devices.some(d => d.kind === 'garage');
  const routers = s.hosts.filter(x => !x.gateway && !x.self && ROUTERISH.test(x.vendor || ''));
  let hint;
  if (!known || garageOn) hint = null;
  else if (tw) hint = h('div', { class: 'hint good' }, 'Found a Tailwind at ' + tw.ip + '. Put that IP and its Local Control Key in tailwind.json on the server.');
  else {
    let msg = 'No Tailwind answering on ' + s.address + '. hometron only sees the network this server is connected to.';
    if (routers.length) msg += ' ' + routers.map(r => r.vendor + ' at ' + r.ip).join(', ') + (routers.length === 1 ? ' looks' : ' look') +
      ' like another router: everything connected through it is hidden from here and shows up as that one device.';
    hint = h('div', { class: 'hint' }, msg);
  }
  $('#nethint').replaceChildren(...(hint ? [hint] : []));
  $('#nethosts').replaceChildren(...s.hosts.map(x => hostRow(x, false)));
  const gone = s.gone || [];
  $('#netgone').replaceChildren(...(gone.length ? gone.map(x => hostRow(x, true)) : [h('tr', {}, h('td', { class: 'dim' }, 'Nothing has dropped off.'))]));
}
$('#rescan').addEventListener('click', () => loadNetwork(true));

let homeTouched = false;
function openNamer(x) {
  const dlg = $('#namer');
  $('#namer-found').textContent = [x.vendor, x.ip, x.mac].filter(Boolean).join(' · ');
  $('#namer-name').value = x.label || '';
  $('#namer-person').value = x.person || '';
  $('#namer-home').checked = !!x.home;
  homeTouched = !!(x.person || x.home);
  $('#namer-people').replaceChildren(...peopleList.map(p => h('option', { value: p })));
  dlg.dataset.mac = x.mac;
  dlg.showModal();
  $('#namer-name').focus();
}
$('#namer-home').addEventListener('change', () => { homeTouched = true; });
$('#namer-person').addEventListener('input', () => {
  if (!homeTouched && $('#namer-person').value.trim()) $('#namer-home').checked = true;
});
$('#namer-cancel').addEventListener('click', () => $('#namer').close());
$('#namer').addEventListener('click', e => { if (e.target === $('#namer')) $('#namer').close(); });
async function saveName(body) {
  const book = await postJSON('/api/names', body);
  peopleList = book.people || [];
  await loadNetwork(false);
  renderGlance();
}
$('#nameform').addEventListener('submit', async e => {
  e.preventDefault();
  const dlg = $('#namer');
  try {
    await saveName({ mac: dlg.dataset.mac, name: $('#namer-name').value, person: $('#namer-person').value, home: $('#namer-home').checked });
    dlg.close();
  } catch (err) { toast(err.message); }
});
$('#namer-clear').addEventListener('click', async () => {
  try {
    await saveName({ mac: $('#namer').dataset.mac, name: '', person: '', home: false });
    $('#namer').close();
  } catch (err) { toast(err.message); }
});
