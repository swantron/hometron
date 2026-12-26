// Fleet page: sites, domains, cloud inventory, costs and traffic.
// ---------- fleet: sites, domains, cloud inventory ----------
let fleetData = null;
let showAllSites = false;
async function loadFleet() {
  try { const r = await fetch('/api/fleet'); if (r.ok) fleetData = await r.json(); } catch { return; }
  renderFleet();
}
const usd = v => '$' + (v >= 100 ? Math.round(v) : v.toFixed(v % 1 ? 2 : 0));
const daysTo = d => Math.round((new Date(d + 'T12:00:00') - Date.now()) / 864e5);

function suggLine(list) {
  const n = lvl => list.filter(s => s.level === lvl).length;
  const bits = [];
  const remove = n('fix') + n('kill');
  if (remove) bits.push(remove + ' to remove');
  if (n('trim')) bits.push(n('trim') + ' to shrink');
  if (n('check')) bits.push(n('check') + ' to check');
  return bits.join(' · ');
}
const MONTHS = ['Jan', 'Feb', 'Mar', 'Apr', 'May', 'Jun', 'Jul', 'Aug', 'Sep', 'Oct', 'Nov', 'Dec'];
function burnBlock(inv, fixed, ws) {
  const invoices = [...(inv.doInvoices || [])].sort((a, b) => String(a.period).localeCompare(String(b.period)));
  const bars = invoices.map(i => {
    const m = +String(i.period).split('-')[1];
    return { label: MONTHS[m - 1] || i.period, usd: i.usd, title: i.period + ' · ' + usd(i.usd) };
  });
  if (inv.doMonthToDate != null) bars.push({ label: 'now', usd: inv.doMonthToDate, title: 'This month so far · ' + usd(inv.doMonthToDate) });
  if (!bars.length) return null;
  const max = Math.max(1, ...bars.map(b => b.usd));
  const extra = [fixed ? `subscriptions ${usd(fixed)}` : null, ws ? `Workspace ${usd(ws)}` : null].filter(Boolean);
  return h('div', { class: 'burn' },
    h('div', { class: 'dim' }, 'DigitalOcean' + (extra.length ? ' · plus ' + extra.join(' · ') + ' a month' : '')),
    h('div', { class: 'bars', style: 'height:64px' }, bars.map(b => h('i', { class: 'do', style: `height:${Math.max(8, Math.round(100 * b.usd / max))}%`, title: b.title }))),
    h('div', { class: 'barlabs' }, bars.map(b => h('span', {}, b.label))));
}
// comingUp: dates that will cost money or break something. Certificates renew themselves
// at about 30 days left, so one only shows up here once it's late (under 21 days), which
// means its renewal is failing. People are in "Worth a look", not here.
function comingUp(f) {
  const items = [];
  for (const d of f.domains || []) {
    if (!d.expires) continue;
    const left = daysTo(d.expires);
    const when = new Date(d.expires + 'T12:00:00').toLocaleDateString([], { month: 'short', day: 'numeric' });
    if (left < 120) items.push({ sort: left, text: d.name + ' renews', sub: `${when} · in ${left} days`, warn: left < 30 });
  }
  for (const s of f.sites || []) {
    if (s.certDays != null && s.certDays < 21) items.push({ sort: s.certDays, text: s.name + ' certificate isn’t renewing', sub: `expires in ${s.certDays} days`, warn: true });
  }
  items.sort((a, b) => a.sort - b.sort);
  return items;
}
function renderFleet() {
  const f = fleetData, root = $('#fleetview');
  if (!f) return;
  if (f.setup) { root.replaceChildren(h('div', { class: 'hint' }, 'Fleet isn’t set up: add fleet.json to the state folder (see README).')); return; }
  const inv = f.inventory || {}, sites = f.sites || [];
  const down = sites.filter(s => !s.up);
  const sugg = inv.suggestions || [];
  const fixed = (f.fixed || []).reduce((a, x) => a + x.usd, 0);
  root.replaceChildren(
    fleetSummary(f, inv, sites, down, sugg, fixed),
    ...fleetComingUp(f),
    fleetJumps(inv, sugg, down),
    ...fleetSuggestions(sugg),
    ...fleetSites(sites, down),
    ...fleetTraffic(f, inv),
    ...fleetDomains(f.domains || []),
    ...fleetInventory(f, inv, fixed));
}

// The top card: sites up or down, what it all costs a month, inventory age and problems.
function fleetSummary(f, inv, sites, down, sugg, fixed) {
  const res = inv.resources || [];
  const fresh = inv.at && !inv.at.startsWith("0001");
  const doLast = inv.doInvoices?.[0];
  // What's running there now, priced; the last invoice lags a month behind any cleanup.
  const doNow = res.filter(r => r.provider === 'DigitalOcean').reduce((a, r) => a + (r.usd || 0), 0);
  const doText = !doLast ? null : Math.abs(doNow - doLast.usd) < 1 ? `DigitalOcean ${usd(doLast.usd)}` : `DigitalOcean ${usd(doNow)} now (last bill ${usd(doLast.usd)})`;
  return h('div', { class: 'card fsum' },
    h('div', { class: 'big ' + (down.length ? 'bad' : 'ok') }, sites.length ? icon(down.length ? 'alert' : 'check', 20) : null, !sites.length ? "Checking sites…" : down.length ? `${down.length} down: ${down.map(s => s.name).join(", ")}` : `All ${sites.length} sites up`),
    h('div', { class: 'facts' },
      fact('Monthly', [doText, fixed ? `subscriptions ${usd(fixed)}` : null, inv.workspace?.usd ? `Workspace ${usd(inv.workspace.usd)}` : null, 'Google Cloud: no billing export'].filter(Boolean).join(' · ')),
      inv.doMonthToDate != null ? fact('DO this month', usd(inv.doMonthToDate) + ' so far') : null,
      fact("Inventory", fresh ? `${res.filter(r => !r.infra).length} things · ${ago(inv.at)}` : 'taking inventory…',
        h('button', { title: 'Take inventory again now', onclick: async e => { e.target.disabled = true; await postJSON('/api/fleet/refresh', {}); toastOK('Taking inventory: takes a minute.'); setTimeout(loadFleet, 60000); } }, 'Refresh')),
      sugg.length ? fact('To deal with', suggLine(sugg)) : null),
    burnBlock(inv, fixed, inv.workspace?.usd),
    f.missing?.length ? h('div', { class: 'dim', style: 'color:var(--warn)' }, 'Not connected: ' + f.missing.join(', ')) : null,
    inv.errors?.length ? h('details', { class: 'dim' }, h('summary', {}, `${inv.errors.length} thing(s) couldn’t be read`), h('ul', {}, inv.errors.map(e => h('li', {}, e)))) : null);
}

// Renewals and other dates coming up.
function fleetComingUp(f) {
  const due = comingUp(f);
  if (!due.length) return [];
  return [h('h2', {}, 'Coming up'), h('div', { class: 'card due' }, due.slice(0, 8).map(it =>
    h('div', { class: 'd' }, h('div', { class: it.warn ? 'warnc' : '' }, it.text), h('div', { class: 'dim' }, it.sub))))];
}

// Buttons that jump to each section below.
function fleetJumps(inv, sugg, down) {
  const sections = [];
  if (sugg.length) sections.push(['fleet-look', 'Worth a look']);
  sections.push(['fleet-sites', 'Sites']);
  if ((inv.traffic || []).length) sections.push(['fleet-traffic', 'Traffic']);
  sections.push(['fleet-domains', 'Domains'], ['fleet-inventory', 'Inventory']);
  return h('div', { class: 'jumps' }, sections.map(([id, name]) => h('button', { type: 'button', onclick: () => {
    if (id === 'fleet-sites' && !down.length && !showAllSites) { showAllSites = true; renderFleet(); }
    requestAnimationFrame(() => document.getElementById(id)?.scrollIntoView({ behavior: matchMedia('(prefers-reduced-motion: reduce)').matches ? 'auto' : 'smooth', block: 'start' }));
  } }, name)));
}

// Suggestions: fix, then kill, trim, check.
function fleetSuggestions(sugg) {
  if (!sugg.length) return [];
  const order = { fix: 0, kill: 1, trim: 2, check: 3 };
  return [h('h2', { id: 'fleet-look' }, 'Worth a look'), h('div', { class: 'card sugg' },
    [...sugg].sort((a, b) => order[a.level] - order[b.level]).map(s => h('div', { class: 's' },
      h('span', { class: 'lvl ' + s.level }, s.level), h('div', {}, h('div', {}, s.text), s.why ? h('div', { class: 'dim' }, s.why) : null))))];
}

// Site checks: hidden behind "Show list" while everything is up.
function fleetSites(sites, down) {
  return [h('h2', { id: 'fleet-sites' }, 'Sites ',
    h('span', { class: 'dim', style: 'text-transform:none;letter-spacing:0' }, down.length ? 'checked every minute from home' : `all ${sites.length} up`),
    down.length ? null : h('button', { type: 'button', class: 'tiny', style: 'margin-left:8px', onclick: () => { showAllSites = !showAllSites; renderFleet(); } }, showAllSites ? 'Hide list' : 'Show list')),
    h('div', { class: 'card', hidden: !down.length && !showAllSites }, h('table', { class: 'net fleet' },
      h('thead', {}, h('tr', {}, ['Site', 'Last 24 hours', 'Up 24h / 7d', 'Speed', 'Runs on', 'Cert'].map(t => h('th', {}, t)))),
      h('tbody', {}, sites.map(s => h('tr', { class: s.up ? '' : 'down' },
        h('td', {}, h('a', { href: s.url, target: '_blank', rel: 'noopener' }, s.name),
          h('div', { class: 'dim', style: s.up ? '' : 'color:var(--bad)' }, s.up ? (s.status ? 'HTTP ' + s.status : '') : (s.error || 'HTTP ' + s.status) + ' · since ' + clock(s.since))),
        h('td', {}, h('div', { class: 'strip' }, s.strip.map(v => h('i', { class: v < 0 ? 'none' : v >= 100 ? 'ok' : v >= 90 ? 'slow' : 'down', title: v < 0 ? 'no data' : v + '% up' })))),
        h('td', { class: 'mono' }, s.up24 != null ? pct(s.up24) : '—', ' / ', s.up7 != null ? pct(s.up7) : '—'),
        h('td', { class: 'mono' }, s.p50 ? s.p50 + ' ms' : '—'),
        h('td', {}, s.domain?.host || '', s.domain?.target ? h('div', { class: 'dim' }, s.domain.target) : null),
        h('td', { class: 'mono', style: s.certDays != null && s.certDays < 14 ? 'color:var(--warn)' : '' }, s.certDays != null ? s.certDays + 'd' : '—'))))))];
}

// Traffic: what the platforms already count, per site. Pinned sites first, then the most
// people. Raw request and byte counts (mostly bots) stay hidden unless asked for.
function fleetTraffic(f, inv) {
  const pinned = new Set(f.pinned || []);
  const people = t => (t.series || []).filter(s => s.human).reduce((a, s) => a + (s.total || 0), 0);
  const traffic = [...(inv.traffic || [])].sort((a, b) => pinned.has(b.site) - pinned.has(a.site) || people(b) - people(a) || a.site.localeCompare(b.site));
  if (!traffic.length) return [];
  const rows = [];
  for (const t of traffic) {
    const all = t.series || [], series = trafficRaw ? all : all.filter(s => s.human);
    const search = series.find(s => s.search)?.search, on = pinned.has(t.site);
    const site = h('td', { class: 'site', rowspan: Math.max(series.length, 1) + (search ? 1 : 0) },
      h('div', { class: 'siteline' }, pinButton(f, t.site, on), h('a', { href: 'https://' + t.site + '/', target: '_blank', rel: 'noopener' }, t.site)),
      t.project ? h('div', { class: 'dim' }, t.project) : null);
    if (!series.length) {
      const why = t.note || (all.length ? 'only raw request counts, mostly bots: turn on “raw traffic” to see them' : 'no data');
      rows.push(h('tr', { class: on ? 'pinned' : '' }, site, h('td', { colspan: 4, class: 'dim' }, why)));
      continue;
    }
    series.forEach((s, i) => rows.push(h('tr', { class: on ? 'pinned' : '' }, i === 0 ? site : null,
      h('td', {}, s.name, h('div', { class: 'dim' }, s.source + (s.human ? '' : ' · incl. bots'))),
      h('td', {}, spark(s)),
      h('td', {}, s.text),
      trendCell(s))));
    if (search) rows.push(h('tr', { class: 'searchrow' + (on ? ' pinned' : '') }, h('td', { colspan: 4 }, searchDetails(t.site, search, on))));
  }
  return [h('h2', { id: 'fleet-traffic' }, 'Traffic ',
      h('span', { class: 'dim', style: 'text-transform:none;letter-spacing:0' }, 'last 30 days · pinned sites first, then the most people'),
      h('label', { class: 'dim', style: 'text-transform:none;letter-spacing:0;margin-left:12px' },
        h('input', { type: 'checkbox', checked: trafficRaw, onchange: e => { trafficRaw = e.target.checked; localStorage.setItem('trafficRaw', trafficRaw ? 'on' : 'off'); renderFleet(); } }),
        ' raw traffic (bots and hometron’s own checks included)')),
    h('div', { class: 'card' }, h('table', { class: 'net traffic' },
      h('thead', {}, h('tr', {}, ['Site', 'What', 'Each day', 'Last 30 days', 'This week'].map(t => h('th', {}, t)))),
      h('tbody', {}, rows)),
      inv.trafficNotes?.length ? h('div', { class: 'dim', style: 'padding:8px 12px;border-top:1px solid var(--line)' }, inv.trafficNotes.join(' · ')) : null)];
}
let trafficRaw = localStorage.getItem('trafficRaw') === 'on';

// A star that keeps a site at the top of Traffic, on every device (saved on the server).
function pinButton(f, site, on) {
  return h('button', { type: 'button', class: 'pin' + (on ? ' on' : ''), 'aria-pressed': on ? 'true' : 'false', 'aria-label': (on ? 'Unpin ' : 'Pin ') + site,
    title: on ? 'Unpin' : 'Keep at the top', onclick: async () => {
      try {
        await postJSON('/api/fleet/pin', { site, pinned: !on });
        f.pinned = on ? (f.pinned || []).filter(s => s !== site) : [...(f.pinned || []), site];
        renderFleet();
      } catch (e) { toast('Couldn’t save the pin: ' + e.message); }
    } }, on ? '★' : '☆');
}

// What people searched when the site showed up in Google, and which pages showed.
// Open by default for pinned sites.
function searchDetails(site, sd, open) {
  const n = (v) => fmtCount(v || 0);
  const list = (title, rows, link) => rows?.length ? h('div', {},
    h('table', { class: 'net sc' },
      h('thead', {}, h('tr', {}, [title, 'Clicks', 'Shown', 'Rank'].map(t => h('th', {}, t)))),
      h('tbody', {}, rows.map(r => h('tr', {},
        h('td', { class: 'k' }, link ? h('a', { href: link(r.key), target: '_blank', rel: 'noopener' }, r.key) : r.key),
        h('td', { class: 'mono' + (r.clicks ? '' : ' dim') }, n(r.clicks)),
        h('td', { class: 'mono' }, n(r.impressions)),
        h('td', { class: 'mono dim' }, r.position ? r.position.toFixed(1) : '—')))))) : null;
  const clicks = (sd.queries || []).reduce((a, r) => a + (r.clicks || 0), 0);
  return h('details', { class: 'search', open },
    h('summary', {}, 'How Google search finds it', h('span', { class: 'dim' }, ` · top ${sd.queries?.length || 0} searches${clicks ? ', ' + n(clicks) + ' ' + (clicks === 1 ? 'click' : 'clicks') : ''}`)),
    h('div', { class: 'scgrid' },
      list('Search', sd.queries),
      list('Page', sd.pages, k => k.startsWith('/') ? 'https://' + site + k : 'https://' + k)),
    h('div', { class: 'dim scnote' }, 'Shown: how often it appeared in results. Rank: its average position, 1 is the top. Google leaves out rare searches, so these won’t add up to the total.'));
}

// Domains: where each points, its DNS and mail, and when it renews.
function fleetDomains(domains) {
  return [h('h2', { id: 'fleet-domains' }, 'Domains'), h('div', { class: 'card' }, h('table', { class: 'net' },
    h('thead', {}, h('tr', {}, ['Domain', 'Website', 'DNS', 'Email', 'Renews'].map(t => h('th', {}, t)))),
    h('tbody', {}, domains.map(d => {
      const left = d.expires ? daysTo(d.expires) : null;
      return h('tr', {},
        h('td', {}, d.name),
        h('td', {}, d.host || h('span', { class: 'dim' }, 'none'), d.target ? h('div', { class: 'dim' }, d.target) : null),
        h('td', { class: 'dim' }, d.dns || ''),
        h('td', {}, d.mail ? '✓' : ''),
        h('td', { class: 'mono', style: left != null && left < 30 ? 'color:var(--warn)' : '' }, d.expires || '?', h('div', { class: 'dim' }, (d.registrar || '') + (d.rdapSource === 'registry' ? ' · registry' : ''))));
    }))))];
}

// Inventory: a card per provider and project, then Workspace and subscriptions.
function fleetInventory(f, inv, fixed) {
  const res = inv.resources || [];
  const groups = {};
  for (const r of res) (groups[r.provider + (r.project ? ' · ' + r.project : '')] ||= []).push(r);
  const projects = Object.fromEntries((inv.projects || []).map(p => [p.id, p]));
  const heading = h('h2', { id: 'fleet-inventory' }, 'Inventory ', h('label', { class: 'dim', style: 'text-transform:none;letter-spacing:0;margin-left:8px' },
    h('input', { type: 'checkbox', checked: showInfra, onchange: e => { showInfra = e.target.checked; renderFleet(); } }), ' show platform leftovers'));
  const cards = [];
  for (const [name, rs] of Object.entries(groups)) cards.push(inventoryCard(name, rs, projects[name.split(' · ')[1]]));
  for (const p of inv.projects || []) if (!groups['Google Cloud · ' + p.id]) cards.push(h('div', { class: 'card inv' },
    h('div', { class: 'k' }, h('b', {}, 'Google Cloud · ' + p.id), h("span", { class: "dim" }, billWord(p))),
    h('div', { class: 'dim', style: 'padding:8px 12px' }, p.notable?.length ? `Nothing running, but uses: ${p.notable.join(", ")}` : `Empty: ${p.apis} API(s) turned on, nothing running.`)));
  if (inv.workspace) cards.push(workspaceCard(inv.workspace));
  if (f.fixed?.length) cards.push(h('div', { class: 'card inv' }, h('div', { class: 'k' }, h('b', {}, 'Subscriptions'), h('span', { class: 'dim' }, usd(fixed) + '/mo')),
    h('table', { class: 'net' }, h('tbody', {}, f.fixed.map(x => h('tr', {}, h('td', {}, x.name, x.note ? h('div', { class: 'dim' }, x.note) : null), h('td', { class: 'mono', style: 'text-align:right' }, usd(x.usd) + '/mo')))))));
  return [heading, h('div', { class: 'invgrid' }, cards)];
}

// One provider/project's resources, priced.
function inventoryCard(name, rs, p) {
  const shown = rs.filter(r => showInfra || !r.infra);
  const total = rs.reduce((a, r) => a + (r.usd || 0), 0);
  return h('div', { class: 'card inv' },
    h('div', { class: 'k' }, h('b', {}, name), h('span', { class: 'dim' },
      p ? [billWord(p), p.created ? ' · since ' + p.created.slice(0, 7) : ''].join('') : '', total ? ` · ${usd(total)}/mo` : '')),
    shown.length ? h('table', { class: 'net' }, h('tbody', {}, shown.map(r => h('tr', { class: r.infra ? 'infra' : '' },
      h('td', { class: 'dim', style: 'width:110px' }, r.kind),
      h('td', {}, r.url ? h('a', { href: r.url, target: '_blank', rel: 'noopener' }, r.name) : r.name, r.detail ? h('div', { class: 'dim' }, r.detail) : null),
      h('td', { class: 'dim' }, [r.state, r.usage].filter(Boolean).join(' · ')),
      h('td', { class: 'mono', style: 'text-align:right' }, r.usd ? usd(r.usd) + '/mo' : ''))))) : h('div', { class: 'dim', style: 'padding:8px 12px' }, (p?.notable?.length ? 'Nothing running, but uses: ' + p.notable.join(', ') : 'Nothing you made: only what Google creates by default.')));
}

// Google Workspace seats: sign-ins, recent app use, and 2-Step Verification per user.
function workspaceCard(ws) {
  return h('div', { class: 'card inv' },
    h('div', { class: 'k' }, h('b', {}, 'Google Workspace' + (ws.plan ? ' · ' + ws.plan : '')),
      h('span', { class: 'dim' }, `${ws.seats} seat${ws.seats === 1 ? '' : 's'}`, ws.usd ? ` · ${usd(ws.usd)}/mo` : ' · set workspace.usdPerUser in fleet.json for cost')),
    h('table', { class: 'net' }, h('tbody', {}, ws.users.map(u => {
      const apps = Object.entries(u.lastActive || {}).sort((a, b) => b[1].localeCompare(a[1])).slice(0, 3).map(([a, d]) => `${a} ${d}`).join(' · ');
      return h('tr', {},
        h('td', {}, u.name || u.email, h('div', { class: 'dim' }, u.email, u.admin ? ' · admin' : '', u.suspended ? ' · suspended' : '')),
        h('td', { class: 'dim' }, u.lastLogin ? 'signed in ' + u.lastLogin : 'never signed in', apps ? h('div', {}, 'last used: ' + apps) : null),
        h('td', { style: u.twoStep ? 'color:var(--ok)' : 'color:var(--bad)' }, u.twoStep ? '2SV ✓' : 'no 2SV'));
    }))),
    ws.asOf ? h('div', { class: 'dim', style: 'padding:6px 12px' }, `Activity from Google's usage report for ${ws.asOf} (it trails by a few days).`) : null);
}
const fmtBytes = n => n >= 1e9 ? (n / 1e9).toFixed(1) + ' GB' : n >= 1e6 ? Math.round(n / 1e6) + ' MB' : n >= 1e3 ? Math.round(n / 1e3) + ' KB' : Math.round(n) + ' B';
const fmtCount = n => n >= 1e6 ? (n / 1e6).toFixed(1) + 'M' : n >= 1e4 ? Math.round(n / 1e3) + 'k' : n >= 1e3 ? (n / 1e3).toFixed(1) + 'k' : String(Math.round(n));
// One bar per day, oldest first; the last bar is the latest day. The busiest day is
// labelled underneath, so a tall bar of 2 doesn't read like a tall bar of 2,000.
function spark(s) {
  const d = s.daily || [], top = Math.max(...d, 0) || 1, n = d.length, fmt = s.bytes ? fmtBytes : fmtCount;
  const dayOf = i => new Date(Date.now() - (n - 1 - i) * 864e5).toLocaleDateString([], { month: 'short', day: 'numeric' });
  const peak = d.indexOf(Math.max(...d));
  return h('div', {}, h('div', { class: 'spark' + (s.human ? ' human' : '') }, d.map((v, i) =>
      h('i', { class: v ? '' : 'zero', style: `height:${v ? Math.max(6, v / top * 100) : 4}%`, title: `${dayOf(i)}: ${fmt(v)}` }))),
    d[peak] > 0 ? h('div', { class: 'sparkmax dim' }, `peak ${fmt(d[peak])} · ${dayOf(peak)}`) : null);
}
// Last 7 days against the 7 before: as counts while they're small (+600% on 8 requests
// says nothing), as a percentage once they aren't.
function trendCell(s) {
  const d = s.daily || [], n = d.length, cur = d.slice(n - 7).reduce((a, x) => a + x, 0), prev = d.slice(n - 14, n - 7).reduce((a, x) => a + x, 0);
  const title = 'last 7 days against the 7 before';
  if (!cur && !prev) return h('td', { class: 'trend mono' }, '—');
  if (!s.bytes && (cur < 20 || prev < 20)) return h('td', { class: 'trend mono' + (cur > prev ? ' up' : ''), title }, `${fmtCount(cur)} vs ${fmtCount(prev)}`);
  if (!prev) return h('td', { class: 'trend mono up', title }, 'new');
  const ch = Math.round((cur - prev) / prev * 100);
  return h('td', { class: 'trend mono' + (ch >= 10 ? ' up' : ch <= -10 ? ' down' : ''), title }, (ch > 0 ? '+' : ch < 0 ? '−' : '') + Math.abs(ch) + '%');
}
const billWord = p => !p.billingKnown ? "" : p.billed ? (p.billing || "billed") : "no billing";
let showInfra = false;
const fact = (k, v, extra) => h('div', {}, h('div', { class: 'dim' }, k), h('div', {}, v, extra ? ' ' : '', extra || ''));

