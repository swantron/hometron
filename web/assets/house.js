// House: the garage, thermostat (with the furnace watch), laundry and fridge cards.
// ---------- quick controls: garage + thermostat ----------
function renderQuick() {
  const q = $('#quick');
  const garages = devices.filter(d => d.kind === 'garage');
  const thermo = devices.find(d => d.kind === 'thermostat');
  // Don't rebuild a card while someone is mid-interaction with it.
  for (const g of garages) {
    const old = $(`[data-id="${CSS.escape(g.id)}"]`, q);
    if (old?.dataset.busy) continue;
    const card = garageCard(g);
    old ? old.replaceWith(card) : q.append(card);
  }
  if (thermo && !pending) {
    const old = $('.thermo', q), card = thermoCard(thermo);
    old ? old.replaceWith(card) : q.append(card);
  }
  for (const f of devices.filter(d => d.kind === 'fridge')) {
    const old = $(`[data-id="${CSS.escape(f.id)}"]`, q), card = fridgeCard(f);
    old ? old.replaceWith(card) : q.append(card);
  }
  for (const l of devices.filter(d => d.kind === 'laundry').sort((a, b) => b.room.localeCompare(a.room))) {
    const old = $(`[data-id="${CSS.escape(l.id)}"]`, q), card = laundryCard(l);
    old ? old.replaceWith(card) : q.append(card);
  }
  renderNow();
}

// stSignIn puts Samsung's sign-in in front in Chrome on the server (or back in front, if
// it's already waiting) and switches the card to the step-by-step view.
async function stSignIn(e) {
  e?.preventDefault?.();
  if (e?.target) e.target.disabled = true;
  try { await postJSON('/api/smartthings/signin', {}); toastOK('Samsung’s sign-in is up in Chrome on the server. Connect with Screen Sharing, sign in, then click Continue.'); }
  catch (err) { toast(err.message); }
  loadDevices();
}
// screenShareLink: on a Mac, a link that opens Screen Sharing to the server; elsewhere a hint.
function screenShareLink() {
  return /Mac/.test(navigator.platform) && !/iPhone|iPad/.test(navigator.userAgent)
    ? h('a', { href: 'vnc://' + location.hostname, style: 'color:var(--accent)' }, 'Open Screen Sharing')
    : h('span', {}, 'Use Screen Sharing from a Mac');
}
// signInSoon: the fridge's token runs out within 6 hours (or when, isn't known), so it's
// worth a chip up top. Samsung's sign-in lapses a couple of hours after each sign-in, so
// "needs a sign-in" is true most of the day; it only matters near the end.
const signInSoon = f => f.run === 'needs-signin' && (!f.signInBy || new Date(f.signInBy) - Date.now() < 6 * 3600e3);
const byWhen = t => (new Date(t).toDateString() === new Date().toDateString() ? '' : 'tomorrow ') + clock(t);
let stWatch = null; // refreshes the card while a sign-in is under way, so the step updates
function fridgeCard(f) {
  if (f.run === 'signing-in' && !stWatch) stWatch = setInterval(loadDevices, 5000);
  if (f.run !== 'signing-in' && stWatch) { clearInterval(stWatch); stWatch = null; }
  if (f.run === 'signin' || f.run === 'signing-in') return h('div', { class: 'card laundry wait', 'data-id': f.id },
    h('div', { class: 'glyph' }, icon('fridge', 22)),
    h('div', { class: 'grow' }, h('div', { class: 'state', style: 'color:var(--warn)' }, f.run === 'signin' ? 'Fridge sign-in expired' : 'Signing in on the server'),
      h('div', { class: 'dim' }, f.run === 'signin' ? 'Sign in to Samsung on the server, then click Continue. Good for 24 hours.' : f.problem),
      h('div', { class: 'dim', style: 'margin-top:4px' }, screenShareLink())),
    h('button', { onclick: stSignIn, title: f.run === 'signin' ? '' : 'Bring the sign-in page back to the front on the server' }, f.run === 'signin' ? 'Sign in' : 'Show again'));
  if (f.run === 'connect') return h('div', { class: 'card laundry', 'data-id': f.id },
    h('div', { class: 'glyph' }, icon('fridge', 22)),
    h('div', { class: 'grow' }, h('div', { class: 'state' }, 'Fridge'), h('div', { class: 'dim' }, 'Sign in to SmartThings once to connect it')),
    h('a', { href: '/smartthings/connect' }, h('button', {}, 'Connect')));
  const open = (f.parts || []).filter(p => p.open);
  const temps = (f.parts || []).filter(p => p.tempF != null).map(p => `${p.name} ${Math.round(p.tempF)}°`).join(' · ');
  const drawer = (f.parts || []).find(p => p.mode);
  const extra = [drawer ? `drawer: ${drawer.mode}` : '', f.ice || '', f.filterPc != null ? `water filter ${f.filterPc}% used` : '',
    f.kwhMonth != null ? `${f.kwhMonth} kWh this month` + (f.kwhLast != null ? ` (${f.kwhLast} last)` : '') : '', ...(f.notes || [])].filter(Boolean).join(' · ');
  return h('div', { class: 'card laundry' + (open.length ? ' wait' : '') + (f.problem ? ' bad' : ''), 'data-id': f.id },
    h('div', { class: 'glyph' }, icon('fridge', 22)),
    h('div', { class: 'grow' },
      h('div', {}, h('span', { class: 'state', style: open.length ? 'color:var(--warn)' : '' },
        open.length ? open.map(p => `${p.name} door open${p.openMin ? ' ' + p.openMin + 'm' : ''}`).join(', ') : temps || f.label)),
      h('div', { class: 'dim' }, open.length ? temps : f.label, extra ? ' · ' + extra : '', f.online === false && !f.problem ? ' · not reporting' : ''),
      f.problem ? h('div', { class: 'dim', style: 'color:var(--bad)' }, f.problem) : null,
      f.run === 'needs-signin' ? h('div', { class: 'dim', style: (signInSoon(f) ? 'color:var(--warn);' : '') + 'margin-top:4px' },
        f.signInBy ? `Fridge data stops ${byWhen(f.signInBy).replace(/^(tomorrow )?/, '$1at ')} unless someone signs in to Samsung on the server. `
          : 'Token renewal needs a Samsung sign-in on the server. ',
        h('a', { href: '#', style: 'color:var(--accent)', onclick: stSignIn }, 'Sign in')) : null));
}

function laundryCard(l) {
  const done = l.run === 'Done' || l.run.startsWith('Done');
  const left = l.remainMin != null ? (l.remainMin >= 60 ? `${Math.floor(l.remainMin / 60)}h ${l.remainMin % 60}m left` : `${l.remainMin} min left`) : '';
  const finished = lastEvent(l.id, ['done']);
  const waiting = l.waitSince && !l.active; // washer done, load not moved yet
  const idle = l.run === 'Off' && !waiting; // two cards that both just say "Off" don't say which is which
  return h('div', { class: 'card laundry' + (l.active ? ' active' : '') + (done ? ' done' : '') + (waiting ? ' wait' : '') + (l.problem ? ' bad' : ''), 'data-id': l.id },
    h('div', { class: 'glyph' }, icon(l.room === 'dryer' ? 'dryer' : 'washer', 22)),
    h('div', { class: 'grow' },
      waiting ? h('div', {}, h('span', { class: 'state' }, 'Load waiting'), h('span', { class: 'dim' }, ' · done ' + ago(l.waitSince)))
        : h('div', {}, h('span', { class: 'state' }, idle ? l.label : l.run), left ? h('span', { class: 'dim' }, ' · ' + left) : null),
      h('div', { class: 'dim' }, idle ? 'Off' : l.label,
        !l.active && !waiting && finished ? ` · finished ${ago(finished.time)}` : '',
        waiting ? ' · move it to the dryer' : '',
        l.online ? '' : ' · not reporting'),
      l.problem ? h('div', { class: 'problem dim', style: 'color:var(--bad)' }, l.problem) : null),
    waiting ? h('button', { title: 'The load is out: skip the reminder', onclick: async e => {
      e.target.disabled = true;
      try { await postJSON('/api/laundry/emptied', {}); } catch (err) { toast(err.message); }
      loadDevices();
    } }, 'Moved it') : null);
}

function lastEvent(deviceId, kinds) {
  return events.find(e => e.deviceId === deviceId && (!kinds || kinds.includes(e.kind)));
}

// Without a door sensor the Tailwind can't know where the door is, so the card shows the
// garage camera's latest still and one Press button, then re-snaps so you see what happened.
function garageCam(g) {
  const cams = devices.filter(d => d.kind === 'camera' || d.kind === 'doorbell');
  return cams.find(c => g.camera && c.label === g.camera) || cams.find(c => /garage/i.test(c.label + ' ' + (c.room || '')));
}

function sensorlessGarageCard(g) {
  const cam = garageCam(g);
  const still = cam && stillFor(cam.id);
  const btn = h('button', { disabled: !!g.problem }, 'Press');
  const view = h('div', { class: 'gview', onclick: () => cam && openLiveFromCard(cam.id) },
    still ? h('img', { src: still.src, alt: '', title: 'Garage camera: tap for live view' }) : h('div', { class: 'dim' }, cam ? 'Tap to look' : 'No camera'),
    still ? h('span', { class: 'badge' }, ago(still.time)) : null);
  const card = h('div', { class: 'card garage nosensor' + (g.problem ? ' bad' : ''), 'data-id': g.id },
    view,
    h('div', { class: 'gbar' },
      h('div', { class: 'grow' }, h('div', { class: 'name' }, g.label),
        g.problem ? h('div', { class: 'problem' }, g.door === 'unknown' && !g.online ? "Can't reach the Tailwind: " + g.problem : g.problem)
                  : h('div', { class: 'dim' }, 'Tap twice')),
      cam ? h('button', { class: 'icon', title: 'New still', 'aria-label': 'New still', onclick: () => snapOnce(cam.id) }, icon('camera')) : null,
      btn));
  let armTimer;
  btn.addEventListener('click', async () => {
    if (!btn.classList.contains('armed')) {
      btn.classList.add('armed'); btn.textContent = 'Tap to press'; btn.setAttribute('aria-pressed', 'true'); card.dataset.busy = 1;
      armTimer = setTimeout(() => { delete card.dataset.busy; renderQuick(); }, 4000);
      return;
    }
    clearTimeout(armTimer);
    btn.disabled = true; btn.classList.remove('armed'); btn.textContent = 'Pressed…';
    try { await command(g.id, 'garage.press'); }
    catch (e) { toast(e.message); delete card.dataset.busy; renderQuick(); return; }
    // A door takes ~15s to travel; then take a fresh still so the card shows where it ended up.
    if (cam) { await new Promise(r => setTimeout(r, 15000)); await snapOnce(cam.id); }
    delete card.dataset.busy; loadDevices();
  });
  return card;
}

function garageCard(g) {
  if (g.noSensor) return sensorlessGarageCard(g);
  const last = lastEvent(g.id, ['opened', 'closed']);
  const known = g.door === 'open' || g.door === 'closed';
  const verb = g.door === 'open' ? 'close' : 'open';
  const btn = h('button', { disabled: !known || !!g.problem }, verb === 'open' ? 'Open' : 'Close');
  const card = h('div', { class: `card garage ${g.door}` + (g.problem ? ' bad' : ''), 'data-id': g.id },
    h('div', { class: 'glyph' }, g.door === 'open' ? icon('up', 24) : g.door === 'closed' ? icon('down', 24) : '?'),
    h('div', { class: 'grow' },
      h('div', { class: 'state' }, known ? (g.door === 'open' ? 'Open' : 'Closed') : 'Unknown'),
      h('div', { class: 'dim' }, g.label, last ? ' · since ' + clock(last.time) : ''),
      g.problem ? h('div', { class: 'problem' }, g.door === 'unknown' ? "Can't reach the controller: " + g.problem : g.problem) : null),
    btn);
  // A garage door is not a light switch: first tap arms, second tap within 4s sends.
  let armTimer;
  btn.addEventListener('click', async () => {
    if (!btn.classList.contains('armed')) {
      btn.classList.add('armed'); btn.textContent = `Tap to ${verb}`; btn.setAttribute('aria-pressed', 'true'); card.dataset.busy = 1;
      armTimer = setTimeout(() => { delete card.dataset.busy; renderQuick(); }, 4000);
      return;
    }
    clearTimeout(armTimer);
    btn.disabled = true; btn.classList.remove('armed'); btn.textContent = verb === 'open' ? 'Opening…' : 'Closing…';
    try { await command(g.id, 'garage.' + verb); }
    catch (e) { toast(e.message); }
    // The door takes ~15s to travel; poll until it reports the new state (or give up).
    for (let i = 0; i < 10; i++) {
      await new Promise(r => setTimeout(r, 3000));
      await loadDevices();
      const now = devices.find(d => d.id === g.id);
      if (now && now.door !== g.door) break;
    }
    delete card.dataset.busy; renderQuick();
  });
  return card;
}

function thermoCard(t) {
  const eco = t.eco === 'MANUAL_ECO';
  const action = t.hvac === 'HEATING' ? 'heating' : t.hvac === 'COOLING' ? 'cooling' : 'idle';
  const row = (cls, label, val, key) => val == null || eco ? null : h('div', { class: 'sp ' + cls },
    h('button', { onclick: () => nudge(t, key, -1), 'aria-label': label + ' down' }, '−'),
    h('div', {}, h('div', { class: 'dim', style: 'text-align:center' }, label), h('div', { class: 'val' }, Math.round(val) + '°')),
    h('button', { onclick: () => nudge(t, key, +1), 'aria-label': label + ' up' }, '+'));
  const off = t.mode === 'OFF';
  return h('div', { class: 'card thermo', 'data-id': t.id },
    h('div', { class: 'top' },
      h('div', { class: 'now' }, t.tempF != null ? Math.round(t.tempF) + '°' : '—'),
      h('div', {},
        h('div', { class: 'act ' + action }, eco ? 'Eco' : off ? 'Off' : action[0].toUpperCase() + action.slice(1)),
        h('div', { class: 'dim' }, t.label, t.humidity != null ? ` · ${t.humidity}% RH` : '', t.online ? '' : ' · OFFLINE'))),
    furnaceBanner(),
    (t.mode === 'HEAT' || t.mode === 'HEATCOOL') ? row('heat', 'heat to', t.heatF, 'heat') : null,
    (t.mode === 'COOL' || t.mode === 'HEATCOOL') ? row('cool', 'cool to', t.coolF, 'cool') : null,
    h('div', { class: 'modes' },
      (t.modes || []).map(m => h('button', { class: m === t.mode && !eco ? 'on' : null, onclick: () => setMode(t, m) }, m === 'HEATCOOL' ? 'Heat·Cool' : m[0] + m.slice(1).toLowerCase())),
      h('button', { class: eco ? 'on' : null, onclick: () => setEco(t, !eco) }, 'Eco')),
    thermoHistory(),
    furnaceStats());
}

// The furnace watch: shown only while something's wrong.
function furnaceBanner() {
  const f = homeData?.thermostat?.furnace;
  if (!f?.level) return null;
  return h('div', { class: 'furnalert' },
    h('b', {}, f.level === 'offline' ? 'Thermostat offline' : f.level === 'freeze' ? 'House is getting cold' : 'Furnace not heating'),
    ' · ', f.words, f.since ? h('span', { class: 'dim' }, ' Since ' + sinceText(f.since) + '.') : null);
}
// Heat per degree-day (this week vs last) and filter run-hours.
function furnaceStats() {
  const th = homeData?.thermostat;
  if (!th) return null;
  const tr = th.trend, f = th.furnace, rows = [];
  if (tr) {
    let cmp = '';
    if (tr.lastWeek) {
      const pct = Math.round(100 * (tr.thisWeek - tr.lastWeek) / tr.lastWeek);
      cmp = Math.abs(pct) < 5 ? ', about the same as last week' : `, ${Math.abs(pct)}% ${pct > 0 ? 'more' : 'less'} than last week`;
    }
    rows.push(h('div', { title: `Furnace minutes per heating degree-day (65° base) over the last ${tr.days} full days: ${tr.degreeDays} degree-days. It adjusts for how cold it was; setpoint changes still move it.` },
      `Heat ran ${tr.hoursPerDay} h a day this week · ${tr.thisWeek} min per degree-day${cmp}`));
  }
  if (f) {
    const since = new Date(f.filterSince).toLocaleDateString([], { month: 'short', day: 'numeric' });
    rows.push(h('div', { class: f.filterHours >= f.filterLimit ? 'due' : '' },
      `Filter: ${Math.round(f.filterHours)} of ${f.filterLimit} run hours since ${since}` + (f.filterGuess ? ' (when history began)' : '') + ' ',
      h('button', { type: 'button', class: 'tiny', onclick: filterChanged, title: 'A new filter went in: restart the count' }, 'Changed it')));
  }
  return rows.length ? h('div', { class: 'furn' }, ...rows) : null;
}
async function filterChanged(e) {
  e.target.disabled = true;
  try {
    const f = await postJSON('/api/furnace/filter', {});
    if (homeData?.thermostat) homeData.thermostat.furnace = f;
    toastOK('Filter count restarted');
  } catch (err) { toast(err.message); e.target.disabled = false; return; }
  const t = devices.find(d => d.kind === 'thermostat'), old = $('.thermo');
  if (t && old) old.replaceWith(thermoCard(t));
}
const sinceText = t => new Date(t).toDateString() === new Date().toDateString() ? clock(t)
  : new Date(t).toLocaleString([], { weekday: 'short', hour: 'numeric', minute: '2-digit' });
const untilText = t => new Date(t).toLocaleString([], { weekday: 'short', hour: 'numeric' });

// 24 hours of indoor temperature, setpoint and outside, with heating/cooling shaded.
function thermoHistory() {
  const th = homeData?.thermostat;
  if (!th || th.samples.length < 2) return th ? h('div', { class: 'hist dim' }, 'History starts building now: check back in an hour.') : null;
  const S = th.samples, W = 300, H = 90, pad = 2;
  const t1 = Date.now(), t0 = Math.max(t1 - 24 * 3600e3, new Date(S[0].t).getTime()); // until there's a day of history, span what we have
  const span = t1 - t0 < 23 * 3600e3 ? 'Since ' + (new Date(t0).toDateString() === new Date().toDateString() ? '' : 'yesterday ') + clock(t0) : 'Last 24 h';
  // Scale to inside and setpoints; in a Montana winter the outside line would flatten them.
  const vals = S.flatMap(s => [s.in, s.mode === 'HEAT' || s.mode === 'HEATCOOL' ? s.heat : null, s.mode === 'COOL' || s.mode === 'HEATCOOL' ? s.cool : null]).filter(v => v != null);
  let lo = Math.floor(Math.min(...vals) - 1), hi = Math.ceil(Math.max(...vals) + 1);
  if (hi - lo < 8) { const m = (hi + lo) / 2; lo = m - 4; hi = m + 4; }
  const outs = S.map(s => s.out).filter(v => v != null);
  const outInRange = outs.length && Math.min(...outs) >= lo - 2 && Math.max(...outs) <= hi + 2;
  const x = t => pad + (W - 2 * pad) * (Math.max(t0, new Date(t)) - t0) / (t1 - t0);
  const y = v => pad + (H - 2 * pad - 9) * (1 - (v - lo) / (hi - lo)); // keep clear of the heating strip
  const ns = 'http://www.w3.org/2000/svg';
  const el = (tag, a) => { const e = document.createElementNS(ns, tag); for (const k in a) e.setAttribute(k, a[k]); return e; };
  const svg = el('svg', { viewBox: `0 0 ${W} ${H}`, preserveAspectRatio: 'none', role: 'img', 'aria-label': 'Temperature over the last 24 hours' });
  // Heating/cooling spans: each sample's status lasts until the next.
  S.forEach((s, i) => {
    if (s.hvac !== 'HEATING' && s.hvac !== 'COOLING') return;
    const a = x(s.t), b = x(i + 1 < S.length ? S[i + 1].t : t1);
    if (b > a) svg.append(el('rect', { x: a, y: H - 6, width: b - a + 0.5, height: 6, fill: s.hvac === 'HEATING' ? 'rgba(255,122,89,.75)' : 'rgba(89,182,255,.75)' })); // a strip along the bottom, not full-height stripes
  });
  const line = (key, color, dash, ok = () => true) => {
    let d = '', prev = null;
    S.forEach((s, i) => {
      const v = ok(s) ? s[key] : null;
      if (v == null) { prev = null; return; }
      const X = x(s.t), Y = y(v);
      d += prev == null ? `M${X},${Y}` : `H${X}V${Y}`; // step: a reading holds until the next
      prev = v;
      if (i === S.length - 1) d += `H${x(t1)}`;
    });
    if (d) svg.append(el('path', { d, fill: 'none', stroke: color, 'stroke-width': key === 'in' ? 2 : 1.3, 'stroke-dasharray': dash || '', 'vector-effect': 'non-scaling-stroke' }));
  };
  if (outInRange) line('out', '#8b95a3', '2 3');
  line('heat', '#ff7a59', '4 3', s => s.mode === 'HEAT' || s.mode === 'HEATCOOL');
  line('cool', '#59b6ff', '4 3', s => s.mode === 'COOL' || s.mode === 'HEATCOOL');
  line('in', '#e6e9ee');
  const run = (m, what) => m ? `${what} ran ${m >= 60 ? Math.floor(m / 60) + 'h ' : ''}${m % 60}m` : '';
  const today = [run(th.heatTodayMin, 'Heat'), run(th.coolTodayMin, 'AC')].filter(Boolean).join(' · ') || 'Heat hasn\'t run';
  const yest = [run(th.heatYesterdayMin, 'heat'), run(th.coolYesterdayMin, 'AC')].filter(Boolean).join(', ');
  const outText = outs.length && !outInRange ? `outside ${Math.round(Math.min(...outs))}°–${Math.round(Math.max(...outs))}°` : null;
  return h('div', { class: 'hist' },
    h('div', { class: 'dim', style: 'display:flex;justify-content:space-between' }, h('span', {}, span), h('span', {}, `${lo}° – ${hi}°`)),
    svg,
    h('div', { class: 'legend' },
      h('span', {}, h('i', { style: 'background:#e6e9ee' }), 'inside'),
      h('span', {}, h('i', { style: 'background:#ff7a59' }), 'set to · heating'),
      outInRange ? h('span', {}, h('i', { style: 'background:#8b95a3' }), 'outside') : outText ? h('span', {}, outText) : null,
      h('span', { style: 'margin-left:auto' }, today + ' today' + (yest ? ` · yesterday ${yest}` : ''))));
}
function monthBars(days) {
  if (!days?.length) return null;
  let rows = days.slice();
  while (rows.length && !rows[0].heatMin && !rows[0].coolMin && rows[0].outLo == null) rows.shift();
  if (!rows.some(d => d.heatMin || d.coolMin || d.outLo != null)) return null;
  const max = Math.max(30, ...rows.map(d => Math.max(d.heatMin || 0, d.coolMin || 0)));
  const label = d => (d.date || '').slice(5);
  return h('div', { class: 'month' },
    h('div', { class: 'dim' }, 'This month, minutes of heat each day'),
    h('div', { class: 'bars' }, rows.map(d => {
      const heat = d.heatMin || 0, cool = d.coolMin || 0, m = Math.max(heat, cool);
      const out = d.outLo != null ? ` · outside ${Math.round(d.outLo)}–${Math.round(d.outHi)}°` : '';
      return h('i', { class: cool > heat ? 'cool' : '', style: `height:${Math.max(m ? 8 : 0, Math.round(100 * m / max))}%`, title: `${label(d)}: heat ${heat}m` + (cool ? `, AC ${cool}m` : '') + out });
    })),
    h('div', { class: 'barlabs' }, rows.filter((_, i) => i % Math.ceil(rows.length / 6) === 0 || i === rows.length - 1).length
      ? rows.map((d, i) => h('span', {}, i % Math.ceil(rows.length / 6) === 0 ? label(d) : ''))
      : null));
}

let nudgeTimer, pending = null;
function nudge(t, key, delta) {
  // Batch rapid taps into one API call (SDM rate-limits thermostat commands).
  pending = pending || { heat: t.heatF, cool: t.coolF };
  pending[key] = Math.round(pending[key]) + delta;
  if (t.mode === 'HEATCOOL' && pending.cool - pending.heat < 3) { pending[key] -= delta; return; }
  t.heatF = pending.heat; t.coolF = pending.cool;
  $('.thermo').replaceWith(thermoCard(t));
  clearTimeout(nudgeTimer);
  nudgeTimer = setTimeout(async () => {
    const p = pending;
    try {
      if (t.mode === 'HEATCOOL') await command(t.id, 'sdm.devices.commands.ThermostatTemperatureSetpoint.SetRange', { heatCelsius: fToC(p.heat), coolCelsius: fToC(p.cool) });
      else if (t.mode === 'HEAT') await command(t.id, 'sdm.devices.commands.ThermostatTemperatureSetpoint.SetHeat', { heatCelsius: fToC(p.heat) });
      else if (t.mode === 'COOL') await command(t.id, 'sdm.devices.commands.ThermostatTemperatureSetpoint.SetCool', { coolCelsius: fToC(p.cool) });
    } catch (e) { toast(e.message); }
    pending = null;
    setTimeout(loadDevices, 1500);
  }, 1200);
}
async function setMode(t, mode) {
  try {
    if (t.eco === 'MANUAL_ECO') await command(t.id, 'sdm.devices.commands.ThermostatEco.SetMode', { mode: 'OFF' });
    await command(t.id, 'sdm.devices.commands.ThermostatMode.SetMode', { mode });
  } catch (e) { toast(e.message); }
  setTimeout(loadDevices, 1500);
}
async function setEco(t, on) {
  try { await command(t.id, 'sdm.devices.commands.ThermostatEco.SetMode', { mode: on ? 'MANUAL_ECO' : 'OFF' }); } catch (e) { toast(e.message); }
  setTimeout(loadDevices, 1500);
}

