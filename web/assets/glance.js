// Day: weather, calendar, printer, internet, who's home, and the "now" bar + headline on top.
// ---------- at a glance: weather, calendar, internet, printer, chime ----------
let homeData = null;
let presenceScan = null;
let peopleList = [];
async function loadHome() {
  try {
    const r = await fetch('/api/home');
    if (!r.ok) return;
    homeData = await r.json();
  } catch { return; }
  try {
    const nr = await fetch('/api/network');
    if (nr.ok) presenceScan = await nr.json();
  } catch {}
  try {
    const pr = await fetch('/api/names');
    if (pr.ok) peopleList = (await pr.json()).people || [];
  } catch {}
  renderGlance();
  if (location.hash === '#network') renderPresence();
  if (!pending) { const t = devices.find(d => d.kind === 'thermostat'); const old = $('.thermo'); if (t && old) old.replaceWith(thermoCard(t)); }
}

function renderGlance() {
  const g = $('#glance'), d = homeData;
  if (!d) return;
  const kids = [];
  if (d.weather) kids.push(weatherCard(d.weather));
  if (d.calendar) kids.push(calendarCard(d.calendar));
  const who = presenceCard(presenceScan);
  if (who) { who.classList.add('wide'); kids.unshift(who); }
  const st = statusRow(d); st.classList.add('wide'); kids.push(st);
  const month = monthBars(d.thermostat?.days);
  if (month) kids.push(h('div', { class: 'card heatmonth wide' }, month));
  if (d.setup?.length) kids.push(h('div', { class: 'setup wide' }, 'Not set up yet: ' + d.setup.join(', ') + ' (see README)'));
  g.replaceChildren(...kids);
  renderNow();
}

function weatherCard(w) {
  const now = w.now || {};
  return h('div', { class: 'card wx' },
    h('div', { class: 'top' },
      h('div', { class: 'now' }, now.tempF != null ? Math.round(now.tempF) + '°' : '—'),
      h('div', {},
        h('div', {}, now.text || (w.periods?.[0]?.text ?? '')),
        h('div', { class: 'dim' }, 'Outside', w.city ? ' · ' + w.city : '', now.windMph ? ` · wind ${now.windMph} mph` : '', w.error ? ' · stale' : ''))),
    ...(w.alerts || []).map(a => h('details', { class: 'wxalert' + (a.loud ? ' loud' : '') },
      h('summary', {}, h('b', {}, a.event), a.ends ? h('span', { class: 'dim' }, ' · until ' + untilText(a.ends)) : null),
      a.headline ? h('div', { class: 'dim' }, a.headline) : null,
      a.description ? h('p', {}, a.description) : null,
      a.instruction ? h('p', { class: 'dim' }, a.instruction) : null)),
    w.periods?.length ? h('div', { class: 'periods' }, w.periods.slice(0, 4).map(p =>
      h('div', { class: 'p' + (p.day ? '' : ' night') },
        h('div', { class: 'dim' }, p.name.replace('This ', '').replace('Afternoon', 'Today')),
        h('b', {}, Math.round(p.tempF) + '°'),
        h('div', { class: 'dim', title: p.text }, shortSky(p.text) + (p.precip >= 20 ? ` · ${p.precip}%` : ''))))) : null);
}
const shortSky = t => {
  t = t.split(/ then |,| and /i)[0].trim();
  if (t.length <= 22) return t;
  const cut = t.slice(0, 22); return cut.slice(0, cut.lastIndexOf(' ')) || cut;
};

function calendarCard(c) {
  const list = c.events.slice(0, 40);
  const keyOf = e => e.title + '\n' + (e.allDay ? 'all' : clock(e.start));
  const buckets = new Map();
  for (const e of list) {
    if (!buckets.has(keyOf(e))) buckets.set(keyOf(e), []);
    buckets.get(keyOf(e)).push(e);
  }
  const consumed = new Set();
  const rows = [];
  for (const [key, same] of buckets) {
    if (same.length < 3 || same[0].chore) continue;
    consumed.add(key);
    const e = same[0], last = same[same.length - 1];
    rows.push(h('div', { class: 'e' },
      h('div', { class: 't' }, e.allDay ? 'daily' : clock(e.start)),
      h('div', {}, e.title, h('div', { class: 'dim' }, `${calDay(e.start)} – ${calDay(last.start)}`))));
  }
  let day = null;
  const now = Date.now();
  for (const e of list) {
    if (consumed.has(keyOf(e))) continue;
    const d = calDay(e.start);
    if (d !== day) { rows.push(h('div', { class: 'd' }, d)); day = d; }
    rows.push(h('div', { class: 'e' + (e.chore ? ' chore' : '') + (!e.allDay && new Date(e.end) < now ? ' past' : '') },
      h('div', { class: 't' }, e.allDay ? (e.chore ? 'chore' : 'all day') : clock(e.start)),
      h('div', {}, e.title, e.location ? h('div', { class: 'dim' }, e.location.split('\n')[0]) : null)));
  }
  if (!rows.length) rows.push(h('div', { class: 'dim' }, 'Nothing on the calendar this week.'));
  if (c.errors?.length) rows.push(h('div', { class: 'dim', style: 'color:var(--bad);margin-top:8px' }, 'Couldn’t refresh: ' + c.errors.join('; ')));
  return h('div', { class: 'card cal' }, ...rows);
}
// calDay labels upcoming days: Today, Tomorrow, then "Thursday, Nov 26". Something that
// started earlier and is still going counts as today.
const calDay = t => {
  const today = new Date(); today.setHours(0, 0, 0, 0);
  const diff = Math.round((new Date(t).setHours(0, 0, 0, 0) - today) / 864e5);
  return diff <= 0 ? 'Today' : diff === 1 ? 'Tomorrow' : new Date(t).toLocaleDateString([], { weekday: 'long', month: 'short', day: 'numeric' });
};

// The strip under the title is the whole house, and each chip opens the panel that holds it.
// Things that need you come first, as colored chips; plain facts follow, quiet and grey.
// Color means "look at this", so nothing that's simply fine gets one. The Home headline is
// built from the same list.
function renderNow() {
  const bar = $('#now');
  if (!bar) return;
  const needs = [], facts = [], story = [];
  // need: something to deal with (shown first, and spoken in the headline); fact: worth a glance.
  const c = {
    need: (glyph, tone, primary, secondary, go, say) => needs.push({ chip: nowChip(glyph, tone, primary, secondary, go), say: say || `${primary}: ${typeof secondary === 'string' ? secondary : secondary?.textContent || ''}`, go, tone }),
    fact: (glyph, tone, primary, secondary, go) => facts.push(nowChip(glyph, (tone ? tone + ' ' : '') + 'fact', primary, secondary, go)),
    story,
  };
  nowAlerts(c);
  nowAppliances(c);
  nowRecent(c);
  nowConditions(c);

  const chips = [...needs.map(n => n.chip), needs.length && facts.length ? h('span', { class: 'sep', 'aria-hidden': 'true' }) : null, ...facts].filter(Boolean);
  bar.replaceChildren(...chips);
  bar.hidden = chips.length === 0;
  renderHeadline(needs, story);
  syncHeader();
}

// Whole-house problems: furnace, weather warnings, the internet and Wi-Fi.
function nowAlerts({ need }) {
  const toNet = () => { location.hash = '#network'; };
  const net = homeData?.internet, health = homeData?.net;
  const fz = homeData?.thermostat?.furnace;
  if (fz?.level) need('thermometer', 'bad', fz.level === 'offline' ? 'Thermostat' : 'Furnace',
    fz.level === 'offline' ? 'offline' : fz.level === 'freeze' ? 'house is cold' : 'not heating', () => openPane('house', '.thermo'), fz.words);
  for (const a of (homeData?.weather?.alerts || []).filter(a => a.loud))
    need('alert', 'warn', a.event, a.ends ? 'until ' + untilText(a.ends) : 'now', () => openPane('day', '.wx'), a.event + (a.ends ? ' until ' + untilText(a.ends) : ''));
  if (net && !net.up) need('globe', 'bad', 'Internet', 'down since ' + clock(net.since), toNet, 'The internet is down (since ' + clock(net.since) + ')');
  else if (health && !health.ok) need('wifi', 'warn', 'Network', health.words, toNet, health.words);
  else {
    // A point can limp (slow, lossy) without the network status calling it down; the
    // mesh alert is the signal. Show it until its "healthy again" follow-up arrives.
    const m = events.find(e => e.kind === 'mesh');
    if (m && !/healthy again/.test(m.device) && Date.now() - new Date(m.time) < 6 * 3600e3) {
      const unit = (m.device.match(/^(.+?)(?:'s link| can't reach| dropped off)/) || [])[1] || 'Wi-Fi point';
      const main = (m.device.match(/(?:can't reach|link to) (.+?)(?::| is )/) || [])[1] || 'the main unit';
      const what = /can't reach/.test(m.device) ? "can't reach " + main : /dropped off/.test(m.device) ? 'dropped off' : 'bad link';
      need('wifi', 'warn', unit, what, toNet, `${unit}: ${what}`);
    }
  }
}

// Garage doors, laundry, fridge and printer.
function nowAppliances({ need, fact, story }) {
  for (const g of devices.filter(d => d.kind === 'garage')) {
    const go = () => openPane('house', `[data-id="${CSS.escape(g.id)}"]`);
    if (g.noSensor) continue; // nothing to report without a sensor; the card has the button
    if (g.door === 'open') need('up', 'warn', g.label, 'open', go, `${g.label} door is open`);
    else fact('down', '', g.label, g.door === 'closed' ? 'closed' : 'unknown', go);
  }
  for (const l of devices.filter(d => d.kind === 'laundry')) {
    const go = () => openPane('house', `[data-id="${CSS.escape(l.id)}"]`);
    const glyph = l.room === 'dryer' ? 'dryer' : 'washer';
    if (l.waitSince && !l.active) { need(glyph, 'warn', l.label, 'load waiting', go, `${l.label}: load waiting since ${clock(l.waitSince)}`); continue; }
    if (l.active) {
      const left = l.remainMin != null ? (l.remainMin >= 60 ? `${Math.floor(l.remainMin / 60)}h ${l.remainMin % 60}m left` : `${l.remainMin}m left`) : l.run;
      fact(glyph, 'accent', l.label, left, go);
      story.push(`${l.label.toLowerCase()} ${left}`);
      continue;
    }
    const finished = lastEvent(l.id, ['done']);
    if (!finished || Date.now() - new Date(finished.time) >= 6 * 3600e3) continue;
    fact(glyph, '', l.label, h('span', {}, 'done ', h('span', { 'data-ago': finished.time }, ago(finished.time))), go);
    if (Date.now() - new Date(finished.time) < 3 * 3600e3) story.push(`${l.label.toLowerCase()} finished ${ago(finished.time)}`);
  }
  for (const f of devices.filter(d => d.kind === 'fridge')) {
    const go = () => openPane('house', `[data-id="${CSS.escape(f.id)}"]`);
    if (f.run === 'signin') need('fridge', 'warn', 'Fridge', 'sign in', go, 'Fridge: SmartThings sign-in expired');
    else if (f.run === 'signing-in') need('fridge', 'warn', 'Fridge', 'signing in', go, 'Fridge: finish signing in on the server');
    else if (signInSoon(f)) need('fridge', 'warn', 'Fridge', f.signInBy ? 'sign in by ' + byWhen(f.signInBy) : 'sign in soon', go, 'Fridge: sign in ' + (f.signInBy ? 'by ' + byWhen(f.signInBy) : 'soon'));
    else if (f.problem) need('fridge', 'bad', 'Fridge', 'needs a look', go, 'Fridge: ' + f.problem);
    else {
      const open = (f.parts || []).filter(p => p.open);
      if (open.length) need('fridge', 'warn', 'Fridge', open.map(p => p.name).join(', ') + ' open', go, open.map(p => p.name).join(' and ') + ' door open');
      // A closed fridge isn't news.
    }
  }
  const ink = printerProblem(homeData?.printer);
  if (ink) need('printer', ink === 'offline' ? 'bad' : 'warn', 'Printer', ink, () => openPane('day', '.stat'), 'Printer: ' + ink);
}

// The latest doorbell, reminder, person or site alert worth seeing, and who came by lately.
function nowRecent({ need, fact, story }) {
  const recent = ['chime', 'reminder', 'person', 'fleet'].map(kind => events.find(e => {
    if (e.kind !== kind || !important(e)) return false;
    const age = Date.now() - new Date(e.time);
    return age < (kind === 'person' ? 20 : 45) * 60 * 1000;
  })).find(Boolean);
  if (recent) {
    const go = () => { selectPlace(eventPlace(recent)); openPane('activity', '#places'); };
    const sec = h('span', {}, recent.device + ' · ', h('span', { 'data-ago': recent.time }, ago(recent.time)));
    if (recent.kind === 'chime' || recent.kind === 'reminder') need(ICON[recent.kind] || 'dot', 'warn', label(recent), sec, go, `${label(recent)}: ${clipText(recent.device, 60)}`);
    else fact(ICON[recent.kind] || 'dot', '', label(recent), sec, go);
  }
  const seen = events.find(e => (e.kind === 'person' || e.kind === 'chime') && Date.now() - new Date(e.time) < 2 * 3600e3);
  if (seen) story.push(`${seen.kind === 'chime' ? 'doorbell rang' : 'person at ' + placeOf(seen.device)} ${ago(seen.time)}`);
}

// Inside and outside temperatures, the next calendar item, and who's home.
function nowConditions({ need, fact, story }) {
  const thermo = devices.find(d => d.kind === 'thermostat');
  if (thermo?.tempF != null) {
    const heating = thermo.hvac === 'HEATING', cooling = thermo.hvac === 'COOLING';
    const word = thermo.eco === 'MANUAL_ECO' ? 'eco' : thermo.mode === 'OFF' ? 'off' : heating ? 'heating' : cooling ? 'cooling' : 'inside';
    fact('thermometer', heating ? 'heat' : cooling ? 'cool' : '', Math.round(thermo.tempF) + '°', word, () => openPane('house', '.thermo'));
    story.push(`${Math.round(thermo.tempF)}° inside` + (heating || cooling ? `, ${word}` : ''));
  }
  const out = homeData?.weather?.now;
  if (out?.tempF != null) {
    fact('sun', '', Math.round(out.tempF) + '°', shortSky(out.text || 'outside'), () => openPane('day', '.wx'));
    story.push(`${Math.round(out.tempF)}° out`);
  }
  const cue = nextCue(homeData?.calendar);
  if (cue) {
    if (cue.chore) need('calendar', 'warn', cue.title, cue.when, () => openPane('day', '.cal'), `${cue.title} (${cue.when})`);
    else fact('calendar', '', cue.title, cue.when, () => openPane('day', '.cal'));
  }
  const pr = homeData?.presence;
  if (pr?.known && pr.auto) {
    fact('home', '', pr.occupied ? 'Someone home' : 'House empty', pr.since ? 'since ' + sinceText(pr.since) : '', () => openPane('day', '.presence'));
    if (!pr.occupied) story.push('house empty' + (pr.since ? ' since ' + sinceText(pr.since) : ''));
  } else for (const p of household(presenceScan)) fact('person', '', p.name, p.here ? 'home' : 'away', () => openPane('day', '.presence'));
}
// renderHeadline: one sentence for Home. What needs you, if anything; otherwise "All quiet"
// and the few things worth knowing (laundry, who came by, the temperature).
function renderHeadline(needs, story) {
  const el = $('#headline');
  if (!el) return;
  if (!needs.length) {
    el.className = 'headline';
    el.replaceChildren(h('div', { class: 'hl' }, icon('check', 20), 'All quiet'),
      story.length ? h('div', { class: 'sub' }, cap(story.slice(0, 4).join(' · '))) : null);
    return;
  }
  const bad = needs.some(n => n.tone === 'bad');
  el.className = 'headline ' + (bad ? 'bad' : 'warn');
  const item = n => h('button', { type: 'button', onclick: n.go }, n.say);
  const title = needs.length === 1 ? needs[0].say : `${needs.length} things need you`;
  const rest = needs.length === 1 ? story.slice(0, 3).map(cap) : needs.map(item);
  const sub = [];
  rest.forEach((x, i) => { if (i) sub.push(' · '); sub.push(x); });
  el.replaceChildren(h('div', { class: 'hl' }, icon('alert', 20), needs.length === 1 ? h('span', { style: 'cursor:pointer', onclick: needs[0].go }, title) : title),
    sub.length ? h('div', { class: 'sub' }, ...sub) : null);
}
const cap = s => s ? s[0].toUpperCase() + s.slice(1) : s;
let homePane = localStorage.getItem('homePane') || 'activity';
function showPane(name) {
  if (!document.getElementById('pane-' + name)) name = 'activity';
  homePane = name;
  localStorage.setItem('homePane', name);
  for (const id of ['house', 'activity', 'day']) {
    const pane = document.getElementById('pane-' + id);
    if (pane) pane.hidden = id !== name;
    document.querySelector(`.hometabs [data-pane="${id}"]`)?.classList.toggle('on', id === name);
  }
}
function openPane(name, sel) {
  const leave = location.hash === '#network' || location.hash === '#fleet';
  if (leave) { history.pushState(null, '', location.pathname); showView(); }
  showPane(name);
  if (!sel) { if (!leave) document.querySelector('.hometabs')?.scrollIntoView({ behavior: matchMedia('(prefers-reduced-motion: reduce)').matches ? 'auto' : 'smooth', block: 'start' }); return; }
  requestAnimationFrame(() => {
    const el = $(sel);
    if (!el) return;
    el.scrollIntoView({ behavior: matchMedia('(prefers-reduced-motion: reduce)').matches ? 'auto' : 'smooth', block: 'center' });
    el.classList.add('flash');
    setTimeout(() => el.classList.remove('flash'), 1600);
  });
}
function nowChip(name, tone, primary, secondary, go) {
  return h('button', { type: 'button', class: 'chip' + (tone ? ' ' + tone : ''), onclick: go },
    icon(name, 16), h('span', { class: 'cp' }, primary), secondary == null ? null : h('span', { class: 'cs' }, secondary));
}
function jumpTo(sel) {
  const pane = sel === '#feedsec' ? 'activity' : sel === '.wx' || sel === '.cal' || sel === '.stat' || sel === '.presence' ? 'day' : 'house';
  openPane(pane, sel);
}
function nextCue(cal) {
  if (!cal?.events?.length) return null;
  const now = Date.now();
  const upcoming = cal.events.filter(e => (e.allDay ? new Date(e.start).setHours(23, 59, 59, 999) : new Date(e.end)) > now);
  const chore = upcoming.find(e => {
    if (!e.chore || new Date(e.start) - now > 36 * 3600e3) return false;
    const day = calDay(e.start);
    return day === 'Today' || (day === 'Tomorrow' && new Date().getHours() >= 16);
  });
  const soon = upcoming.find(ev => {
    if (ev.allDay) return false;
    const start = new Date(ev.start) - now;
    return start < 12 * 3600e3 && start > -3600e3;
  });
  const e = chore || soon || upcoming[0];
  if (!e) return null;
  const day = calDay(e.start);
  const when = e.allDay ? day.toLowerCase() : (day === 'Today' ? clock(e.start) : day + ' ' + clock(e.start));
  return { title: e.title, when, chore: !!e.chore };
}
function printerProblem(p) {
  if (!p) return null;
  if (p.state === 'offline') return 'offline';
  if (p.state === 'stopped') return 'needs attention';
  const warn = (p.reasons || []).some(r => /marker-supply-(low|empty)/.test(r));
  const known = (p.markers || []).filter(m => m.level >= 0);
  if (!known.length) return null;
  const floor = Math.min(...known.map(m => m.level));
  const low = known.filter(m => m.level <= 10 || (warn && m.level <= floor + 5));
  return low.length ? low.map(m => inkName(m.name)).join(', ') + ' low' : null;
}

function statusRow(d) {
  const cards = [];
  if (d.net || d.internet) cards.push(networkCard(d.net, d.internet));
  const p = d.printer;
  if (p) {
    // The printer decides when ink is "low"; name the emptiest ones when it says so.
    const warn = (p.reasons || []).some(r => /marker-supply-(low|empty)/.test(r));
    const known = (p.markers || []).filter(m => m.level >= 0);
    const floor = Math.min(...known.map(m => m.level));
    const low = known.filter(m => m.level <= 10 || (warn && m.level <= floor + 5));
    const cls = p.state === 'offline' || p.state === 'stopped' ? 'bad' : low.length ? 'warn' : 'ok';
    const word = p.state === 'offline' ? 'Offline' : p.state === 'stopped' ? 'Needs attention' : p.state === 'printing' ? 'Printing' : low.length ? low.map(m => inkName(m.name)).join(', ') + ' low' : 'Ready';
    cards.push(h('div', { class: 'card', title: [p.name, ...(p.reasons || [])].join('\n') },
      h('div', { class: 'k' }, 'Printer'),
      h('div', { class: 'v ' + cls }, word),
      p.markers?.length ? h('div', { class: 'ink' }, p.markers.map(m => h('div', { class: 'bar', title: `${m.name}: ${m.level >= 0 ? m.level + '%' : 'level unknown'}` },
        h('span', { style: `height:${m.level >= 0 ? Math.max(4, m.level) : 50}%;background:${m.color || '#8b95a3'};${m.level < 0 ? 'opacity:.35' : ''}` })))) : null));
  }
  if (d.chime) {
    cards.push(h('div', { class: 'card', style: 'flex:0 1 170px', title: 'Speakers ring when the doorbell is pressed' },
      h('div', { class: 'k' }, 'Chime', h('button', { onclick: testChime, title: 'Play the chime on the speakers now' }, 'Test')),
      h('div', { class: 'v ok' }, 'On')));
  }
  return h('div', { class: 'stat' }, cards);
}
const inkName = n => n.replace(/ (cartridge|ink|toner)s?$/i, '').toLowerCase();
const durMin = (a, b) => { const m = Math.round((new Date(b) - new Date(a)) / 60000); return m >= 60 ? `${Math.floor(m / 60)}h ${m % 60}m` : `${m}m`; };

