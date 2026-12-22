// Activity: the event feed, grouped by place, with media and the live event stream.
// ---------- activity ----------
let events = []; // newest first
let filter = localStorage.getItem('feedFilter') || 'key';
let grouped = localStorage.getItem('feedGrouped') !== 'each';
const KEY = new Set(['chime', 'person', 'clip', 'opened', 'closed', 'done', 'reminder', 'internet', 'network', 'mesh', 'fridge', 'fleet', 'furnace', 'filter', 'weather']);
const ICON = { chime: 'bell', person: 'person', motion: 'motion', sound: 'sound', clip: 'clip', opened: 'up', closed: 'down', done: 'washer', reminder: 'bell', internet: 'globe', network: 'wifi', mesh: 'wifi', fridge: 'fridge', fleet: 'cloud', signin: 'key', furnace: 'thermometer', filter: 'thermometer', weather: 'alert', presence: 'home' };
const label = ev => ({ chime: 'Doorbell', person: 'Person', motion: 'Motion', sound: 'Sound', clip: 'Clip', opened: 'Opened', closed: 'Closed', done: 'Laundry done', reminder: 'Reminder', internet: 'Internet', network: 'Network', mesh: 'Wi-Fi mesh', fridge: 'Fridge', fleet: 'Fleet', signin: 'Signed in', furnace: 'Furnace', filter: 'Furnace filter', weather: 'Weather alert', presence: 'Home' })[ev.kind] || ev.kind;

// A new phone or gadget on the Wi-Fi is worth a line under All, not the Important view.
const important = e => KEY.has(e.kind) && !(e.kind === 'network' && /^New device joined/.test(e.device));

function upsertEvent(ev) {
  events = [ev, ...events.filter(e => e.id !== ev.id)].sort((a, b) => new Date(b.time) - new Date(a.time));
}

const MEDIA_KINDS = new Set(['person', 'chime', 'motion', 'sound', 'clip']);
const KIND_RANK = { chime: 0, person: 1, clip: 2, motion: 3, sound: 4 };
const placeOf = device => device.replace(/\s+(camera|doorbell|cam)$/i, '').trim() || device;
// Rooms, machines, and the network each get one tile. The ledger is what you see after choosing one.
function eventPlace(e) {
  if (e.kind === 'done') return 'Laundry';
  if (e.kind === 'fridge' || e.kind === 'signin') return 'Fridge';
  if (e.kind === 'mesh' || e.kind === 'network') return 'Wi-Fi';
  if (e.kind === 'internet') return 'Internet';
  if (e.kind === 'reminder') return 'Reminders';
  if (e.kind === 'fleet') return 'Fleet';
  if (MEDIA_KINDS.has(e.kind) || e.kind === 'opened' || e.kind === 'closed') return placeOf(e.device);
  return 'House';
}
let placeFocus = localStorage.getItem('feedPlace');

// A person at the door trips the doorbell and the camera together, often more than once.
// Show that as one row. The stored events stay separate, so alerts are unchanged.
function groupFeed(shown) {
  const groups = [];
  for (const ev of shown) {
    const place = MEDIA_KINDS.has(ev.kind) ? placeOf(ev.device).toLowerCase() : null;
    const prev = groups[groups.length - 1];
    const newest = prev?.events[0];
    const oldest = prev?.events[prev.events.length - 1];
    const close = place && newest && prev.place === place && dayOf(newest.time) === dayOf(ev.time)
      && new Date(newest.time) - new Date(ev.time) <= 10 * 60 * 1000
      && new Date(oldest.time) - new Date(ev.time) <= 3 * 60 * 1000;
    if (close) prev.events.push(ev);
    else groups.push({ place, events: [ev] });
  }
  return groups;
}
function feedDetail(evs, lead) {
  const n = evs.reduce((s, e) => s + (e.count || 1), 0);
  const devices = [...new Set(evs.map(e => e.device))];
  if (lead.kind === 'chime') return 'Doorbell';
  const kind = label(lead);
  if (devices.length > 1) {
    const parts = [...new Set(devices.map(d => /doorbell/i.test(d) ? 'doorbell' : 'camera'))]
      .sort((a, b) => (a === 'doorbell' ? 0 : 1) - (b === 'doorbell' ? 0 : 1));
    return kind + ' · ' + parts.join(' and ');
  }
  return n > 1 ? `${kind} ×${n}` : kind;
}
function feedWhen(t) {
  const age = Date.now() - new Date(t);
  const rel = ago(t), abs = clock(t);
  // data-ago is rewritten every minute; only the recent rows use it, so older rows keep the clock time.
  if (age < 6 * 3600e3) return h('div', { class: 'when', title: abs, 'data-ago': t }, rel);
  return h('div', { class: 'when', title: rel }, abs);
}

function feedThumb(evs) {
  const pictured = evs.find(e => e.media);
  if (!pictured) {
    const lead = evs.reduce((a, b) => (KIND_RANK[a.kind] ?? 9) <= (KIND_RANK[b.kind] ?? 9) ? a : b);
    return h('div', { class: 'thumb icon' }, icon(ICON[lead.kind] || 'dot', 18));
  }
  const isVid = pictured.media.endsWith('.mp4');
  const clips = evs.filter(e => e.media).length;
  return h('div', { class: 'thumb media', title: clips > 1 ? clips + ' pictures' : '', onclick: () => openMedia(pictured) },
    isVid ? h('video', { src: '/media/' + pictured.media + '#t=0.5', muted: true, playsinline: true, preload: 'metadata', class: 'thumb' })
          : h('img', { src: '/media/' + pictured.media, loading: 'lazy', alt: '', class: 'thumb' }),
    isVid ? h('span', { class: 'tag' }, icon('play', 10)) : null,
    clips > 1 ? h('span', { class: 'tag', style: 'left:4px;right:auto' }, String(clips)) : null);
}

// People walking past a camera all afternoon are one row. The last few hours stay
// as themselves, and a doorbell ring always does. The stored events stay separate.
const QUIET_AFTER = 3 * 3600e3;
function routineGroup(g) {
  return !!g.place && g.events.every(e => MEDIA_KINDS.has(e.kind) && e.kind !== 'chime');
}
function presentFeed(groups) {
  if (!grouped) return groups.map(g => ({ t: new Date(g.events[0].time).getTime(), groups: [g] }));
  const cutoff = Date.now() - QUIET_AFTER;
  const laundryAfter = Date.now() - 30 * 60 * 1000;
  const items = [];
  const buckets = new Map();
  for (const g of groups) {
    const t = new Date(g.events[0].time).getTime();
    const laundry = g.events.every(e => e.kind === 'done');
    // A finished load is on the machine card. After half an hour the feed keeps one line per day.
    if ((routineGroup(g) && t < cutoff) || (laundry && t < laundryAfter)) {
      const key = (laundry ? 'laundry' : g.place) + '\n' + dayOf(g.events[0].time);
      const b = buckets.get(key) || { t, groups: [], laundry };
      b.groups.push(g);
      if (t > b.t) b.t = t;
      buckets.set(key, b);
    } else items.push({ t, groups: [g] });
  }
  for (const b of buckets.values()) {
    const n = b.groups.reduce((s, g) => s + g.events.reduce((n, e) => n + (e.count || 1), 0), 0);
    if (n < 2) items.push({ t: b.t, groups: b.groups });
    else items.push({ t: b.t, quiet: b });
  }
  items.sort((a, b) => b.t - a.t);
  return items;
}
function quietDetail(b) {
  const evs = b.groups.flatMap(g => g.events);
  const n = evs.reduce((s, e) => s + (e.count || 1), 0);
  const kind = evs.some(e => e.kind === 'person') ? 'Person' : label(evs[0]);
  const oldest = evs[evs.length - 1];
  return `${kind} ×${n} · ${clock(oldest.time)}–${clock(evs[0].time)}`;
}

function todayPlaces() {
  const start = new Date(); start.setHours(0, 0, 0, 0);
  const by = new Map();
  for (const e of events) {
    if (e.kind !== 'person' && e.kind !== 'chime') continue;
    if (new Date(e.time) < start) continue;
    const p = placeOf(e.device);
    by.set(p, (by.get(p) || 0) + (e.count || 1));
  }
  return [...by.entries()].map(([place, n]) => ({ place, n })).sort((a, b) => b.n - a.n);
}
function weekLaundry() {
  const start = new Date(); start.setHours(0, 0, 0, 0); start.setDate(start.getDate() - 6);
  let washer = 0, dryer = 0;
  for (const e of events) {
    if (e.kind !== 'done' || new Date(e.time) < start) continue;
    if (/dry/i.test(e.device)) dryer++;
    else washer++;
  }
  if (!washer && !dryer) return null;
  return { washer, dryer };
}
function renderDigest() {
  const el = $('#digest');
  if (!el) return;
  const places = todayPlaces();
  const laundry = weekLaundry();
  const bits = [];
  if (places.length) bits.push(places.map(p => p.place + ' ' + p.n).join(' · '));
  if (laundry) bits.push(`washer ${laundry.washer} · dryer ${laundry.dryer} this week`);
  el.replaceChildren(bits.length ? h('span', {}, h('b', {}, 'Today '), bits.join(' · ')) : '');
  el.hidden = bits.length === 0;
}
const clipText = (s, n) => !s ? '' : s.length <= n ? s : s.slice(0, n - 1).trimEnd() + '…';
function laundryLive() {
  const machines = devices.filter(d => d.kind === 'laundry');
  if (!machines.length) return null;
  const active = machines.find(d => d.active);
  if (active) {
    const left = active.remainMin != null ? (active.remainMin >= 60 ? `${Math.floor(active.remainMin / 60)}h ${active.remainMin % 60}m left` : `${active.remainMin}m left`) : active.run;
    return { fact: active.label + ' running', sub: left, tone: '' };
  }
  const waiting = machines.find(d => d.waitSince && !d.active);
  if (waiting) return { fact: 'Load waiting', sub: 'done ' + ago(waiting.waitSince), tone: 'warn' };
  const finished = machines.map(d => ({ d, e: lastEvent(d.id, ['done']) })).filter(x => x.e).sort((a, b) => new Date(b.e.time) - new Date(a.e.time))[0];
  const week = weekLaundry();
  const sub = week ? `washer ${week.washer} · dryer ${week.dryer} this week` : 'Off';
  if (finished) {
    const which = finished.d.room === 'dryer' ? 'Dryer' : 'Washer';
    return { fact: which + ' finished ' + ago(finished.e.time), sub, tone: '' };
  }
  return { fact: 'Off', sub, tone: '' };
}
function fridgeLive() {
  const f = devices.find(d => d.kind === 'fridge');
  if (!f) return null;
  if (f.run === 'signin') return { fact: 'Sign-in expired', sub: 'SmartThings', tone: 'warn' };
  if (f.run === 'signing-in') return { fact: 'Signing in', sub: 'on the server', tone: 'warn' };
  if (signInSoon(f)) return { fact: f.signInBy ? 'Sign in by ' + byWhen(f.signInBy) : 'Sign in soon', sub: 'SmartThings', tone: 'warn' };
  if (f.problem) return { fact: 'Needs a look', sub: f.problem, tone: 'bad' };
  const open = (f.parts || []).filter(p => p.open);
  if (open.length) return { fact: 'Door open', sub: open.map(p => p.name).join(', '), tone: 'warn' };
  return { fact: 'Closed', sub: f.label || '', tone: '' };
}
function todayCount(name) {
  const start = new Date(); start.setHours(0, 0, 0, 0);
  let n = 0;
  for (const e of events) {
    if ((e.kind !== 'person' && e.kind !== 'chime') || new Date(e.time) < start) continue;
    if (placeOf(e.device) === name) n += e.count || 1;
  }
  return n;
}
function placeStill(name) {
  const cams = devices.filter(d => (d.kind === 'camera' || d.kind === 'doorbell') && placeOf(d.label || '') === name);
  let best = null;
  for (const c of cams) {
    const s = stillFor(c.id);
    if (s && !s.video && (!best || new Date(s.time) > new Date(best.time))) best = s;
  }
  return best;
}
function decoratePlace(p) {
  const latest = p.events[0];
  p.latest = latest ? latest.time : 0;
  p.icon = 'camera';
  const garage = devices.find(d => d.kind === 'garage' && placeOf(d.label || 'Garage') === p.name);
  if (p.name === 'Laundry') {
    const live = laundryLive();
    if (live) Object.assign(p, live, { icon: 'washer', active: /running|waiting/i.test(live.fact) });
    else { p.fact = latest ? 'Laundry' : 'Off'; p.sub = latest ? ago(latest.time) : ''; p.icon = 'washer'; }
    return;
  }
  if (p.name === 'Fridge') {
    const live = fridgeLive();
    // A tile reports what happened; "Closed" is only worth saying next to a door alert.
    if (live && !live.tone && latest) Object.assign(p, { fact: latest.device, sub: ago(latest.time), icon: 'fridge' });
    else if (live) Object.assign(p, live, { icon: 'fridge' });
    else { p.fact = 'Fridge'; p.sub = latest ? ago(latest.time) : ''; p.icon = 'fridge'; }
    return;
  }
  if (p.name === 'Wi-Fi' || p.name === 'Internet') {
    p.icon = p.name === 'Internet' ? 'globe' : 'wifi';
    p.fact = latest?.device || p.name;
    p.sub = latest ? ago(latest.time) : '';
    p.tone = latest && !/healthy/i.test(latest.device || '') && /struggl|drop|down|can't reach/i.test(latest.device || '') ? 'warn' : '';
    return;
  }
  if (p.name === 'Reminders') { p.icon = 'bell'; p.fact = latest?.device || 'Reminder'; p.sub = latest ? ago(latest.time) : ''; p.tone = latest && Date.now() - new Date(latest.time) < 3600e3 ? 'warn' : ''; return; }
  if (p.name === 'Fleet') { p.icon = 'cloud'; p.fact = latest?.device || 'Fleet'; p.sub = latest ? ago(latest.time) : ''; return; }
  const today = todayCount(p.name);
  if (garage?.noSensor && !today && !latest) { p.icon = 'up'; p.fact = 'Quiet'; p.sub = 'No recent activity'; return; }
  if (garage?.door === 'open') {
    p.icon = 'up'; p.fact = 'Open'; p.sub = garage.label || ''; p.tone = 'warn';
    return;
  }
  if (today) { p.fact = today + ' today'; p.sub = latest ? label(latest) + ' ' + ago(latest.time) : ''; return; }
  if (latest) { p.fact = label(latest); p.sub = ago(latest.time); return; }
  const hidden = events.some(e => eventPlace(e) === p.name);
  p.fact = 'Quiet';
  p.sub = hidden ? 'More under All' : 'No recent activity';
}
function collectPlaces(shown) {
  const by = new Map();
  const ensure = name => {
    if (!name) return null;
    let p = by.get(name);
    if (!p) { p = { name, events: [], icon: 'dot', fact: '', sub: '', tone: '' }; by.set(name, p); }
    return p;
  };
  for (const e of shown) { const p = ensure(eventPlace(e)); if (p) p.events.push(e); }
  for (const d of devices) {
    if (d.kind === 'camera' || d.kind === 'doorbell') ensure(placeOf(d.label || ''));
    if (d.kind === 'laundry') ensure('Laundry');
    if (d.kind === 'fridge') ensure('Fridge');
    if (d.kind === 'garage') ensure(placeOf(d.label || 'Garage'));
  }
  for (const p of by.values()) decoratePlace(p);
  const rank = p => p.tone === 'bad' ? 0 : p.tone === 'warn' ? 1 : p.fact === 'Quiet' ? 3 : 2;
  // Tiles are for what happened: a place with nothing in the last day (or anything that
  // needs you) stays out of the way; its history is still under "All places".
  const live = p => p.tone || p.active || (p.latest && Date.now() - new Date(p.latest) < 24 * 3600e3);
  return [...by.values()].filter(live).sort((a, b) => rank(a) - rank(b) || new Date(b.latest || 0) - new Date(a.latest || 0));
}
function resolveFocus(places) {
  if (placeFocus === '*' || (placeFocus && places.some(p => p.name === placeFocus))) return placeFocus;
  if (!events.length && !devices.length) return '*';
  const pick = [...places].sort((a, b) => new Date(b.latest || 0) - new Date(a.latest || 0))[0];
  placeFocus = pick ? pick.name : '*';
  localStorage.setItem('feedPlace', placeFocus);
  return placeFocus;
}
function selectPlace(name) {
  placeFocus = name;
  localStorage.setItem('feedPlace', name);
  renderFeed();
}
function placeButton(p, on) {
  const still = placeStill(p.name);
  return h('button', { type: 'button', class: 'place' + (on ? ' on' : '') + (p.tone ? ' ' + p.tone : ''), 'aria-pressed': on ? 'true' : 'false', onclick: () => selectPlace(p.name) },
    h('span', { class: 'mark' }, still ? h('img', { src: still.src, alt: '' }) : icon(p.icon, 18)),
    h('span', {}, h('span', { class: 'nm' }, p.name), h('span', { class: 'fact' }, p.fact || p.name), p.sub ? h('span', { class: 'sub' }, p.sub) : null));
}
function renderPlaces(places, focus) {
  const box = $('#places');
  if (!box) return;
  const tiles = places.map(p => placeButton(p, p.name === focus));
  const n = events.filter(e => filter === 'all' || important(e)).length;
  tiles.push(h('button', { type: 'button', class: 'place' + (focus === '*' ? ' on' : ''), 'aria-pressed': focus === '*' ? 'true' : 'false', onclick: () => selectPlace('*') },
    h('span', { class: 'mark' }, icon('home', 18)),
    h('span', {}, h('span', { class: 'nm' }, 'All places'), h('span', { class: 'fact' }, n ? n + ' events' : 'Full list'), h('span', { class: 'sub' }, 'The whole ledger'))));
  box.replaceChildren(...tiles);
}
function renderFeed() {
  const feed = $('#feed');
  const shown = events.filter(e => filter === 'all' || important(e));
  const places = collectPlaces(shown);
  const focus = resolveFocus(places);
  renderPlaces(places, focus);
  if (focus === '*') renderDigest();
  else { const el = $('#digest'); if (el) el.hidden = true; }
  const forList = focus === '*' ? shown : shown.filter(e => eventPlace(e) === focus);
  if (!forList.length) {
    feed.replaceChildren(h('div', { class: 'empty' }, focus === '*'
      ? (filter === 'all' ? 'No events yet.' : 'Nothing important yet. Motion and sound are under All.')
      : 'Nothing recorded for ' + focus + (filter === 'all' ? '.' : '. Motion and sound are under All.')));
    renderNow();
    return;
  }
  const rows = []; let day = null;
  const at = feed.scrollTop;
  for (const item of presentFeed(groupFeed(forList))) {
    const d = dayOf(item.t);
    if (d !== day) { rows.push(h('div', { class: 'day' }, d)); day = d; }
    if (item.quiet) {
      const evs = item.quiet.groups.flatMap(g => g.events);
      if (item.quiet.laundry) {
        const dryer = evs.filter(e => /dry/i.test(e.device)).length;
        const washer = evs.length - dryer;
        const bits = [washer ? 'washer ' + washer : '', dryer ? 'dryer ' + dryer : ''].filter(Boolean).join(' · ');
        rows.push(h('div', { class: 'ev' },
          h('div', { class: 'thumb icon' }, icon('washer', 18)),
          h('div', { class: 'grow' },
            h('div', { class: 'who' }, 'Laundry'),
            h('div', { class: 'kind done' }, bits)),
          feedWhen(evs[0].time)));
        continue;
      }
      const names = [...new Set(evs.map(e => e.device))];
      const who = names.length > 1 ? placeOf(names[0]) : names[0];
      rows.push(h('div', { class: 'ev' },
        feedThumb(evs),
        h('div', { class: 'grow' },
          h('div', { class: 'who' }, who),
          h('div', { class: 'kind person' }, quietDetail(item.quiet))),
        feedWhen(evs[0].time)));
      continue;
    }
    const evs = item.groups.flatMap(g => g.events);
    const lead = evs.reduce((a, b) => (KIND_RANK[a.kind] ?? 9) <= (KIND_RANK[b.kind] ?? 9) ? a : b);
    const devices = [...new Set(evs.map(e => e.device))];
    rows.push(h('div', { class: 'ev' },
      feedThumb(evs),
      h('div', { class: 'grow' },
        h('div', { class: 'who' }, devices.length > 1 ? placeOf(devices[0]) : devices[0]),
        h('div', { class: 'kind ' + lead.kind }, feedDetail(evs, lead))),
      feedWhen(evs[0].time)));
  }
  feed.replaceChildren(...rows);
  feed.scrollTop = at;
  renderNow();
}

function openMedia(ev) {
  const box = $('#lightbox');
  box.replaceChildren(
    ev.media.endsWith('.mp4') ? h('video', { src: '/media/' + ev.media, controls: true, autoplay: true, playsinline: true }) : h('img', { src: '/media/' + ev.media, alt: '' }),
    h('div', { class: 'cap' }, h('span', {}, `${label(ev)} · ${ev.device}`),
      h('span', {}, new Date(ev.time).toLocaleString([], { weekday: 'short', hour: 'numeric', minute: '2-digit' })),
      h('button', { class: 'icon', 'aria-label': 'Close', onclick: () => box.close() }, icon('x'))));
  box.showModal();
}
$('#lightbox').addEventListener('click', e => { if (e.target.tagName !== 'VIDEO') e.currentTarget.close(); });
$('#lightbox').addEventListener('close', () => $('#lightbox').replaceChildren());

$$('#feedfilter button').forEach(b => {
  b.classList.toggle('on', b.dataset.f === filter);
  b.addEventListener('click', () => {
    filter = b.dataset.f; localStorage.setItem('feedFilter', filter);
    $$('#feedfilter button').forEach(x => x.classList.toggle('on', x.dataset.f === filter));
    renderFeed();
  });
});
$$('#feedgroup button').forEach(b => {
  b.classList.toggle('on', (b.dataset.g === 'grouped') === grouped);
  b.addEventListener('click', () => {
    grouped = b.dataset.g === 'grouped';
    localStorage.setItem('feedGrouped', grouped ? 'grouped' : 'each');
    $$('#feedgroup button').forEach(x => x.classList.toggle('on', (x.dataset.g === 'grouped') === grouped));
    renderFeed();
  });
});
$$('.hometabs button').forEach(b => b.addEventListener('click', () => showPane(b.dataset.pane)));

async function reloadEvents() {
  try { [events] = await Promise.all([fetch('/api/events').then(r => r.json()), loadSnaps()]); } catch { return; }
  renderFeed(); renderCams(); renderQuick();
}

function connectStream() {
  const es = new EventSource('/api/events/stream');
  let dropped = false;
  es.onopen = () => { $('#dot').className = 'dot on'; if (dropped) reloadEvents(); dropped = false; };
  es.onerror = () => { $('#dot').className = 'dot off'; dropped = true; };
  es.onmessage = m => {
    const ev = JSON.parse(m.data);
    upsertEvent(ev); renderFeed();
    if (!streams[ev.deviceId]) showStill(ev.deviceId);
    if (ev.kind === 'opened' || ev.kind === 'closed' || ev.kind === 'done' || ev.kind === 'fridge' || ev.kind === 'signin') loadDevices();
    if (ev.kind === 'internet' || ev.kind === 'reminder' || ev.kind === 'network') { loadHome(); if (location.hash === '#network') loadHealth(); }
    pictureFor(ev);
  };
}

// Keep "3m ago" honest without re-rendering media.
setInterval(() => {
  $$('[data-ago]').forEach(el => el.textContent = ago(el.dataset.ago));
  for (const card of $$('.cam')) {
    const last = events.find(e => e.deviceId === card.dataset.id);
    if (last) $('.sub', card).textContent = `${label(last)} · ${ago(last.time)}`;
  }
}, 60 * 1000);

