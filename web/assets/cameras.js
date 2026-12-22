// Cameras: live view over WebRTC, stills (grabbed from streams), and picture capture for events.
// ---------- cameras ----------
const streams = {}; // deviceId -> {pc, sessionId, timer, video}

function renderCams() {
  const wrap = $('#cams');
  const cams = devices.filter(d => d.kind === 'camera' || d.kind === 'doorbell')
    .sort((a, b) => (b.kind === 'doorbell') - (a.kind === 'doorbell') || a.label.localeCompare(b.label));
  for (const d of cams) {
    let card = $(`[data-id="${CSS.escape(d.id)}"]`, wrap);
    if (!card) {
      card = h('div', { class: 'card cam', 'data-id': d.id },
        h('div', { class: 'view', onclick: () => streams[d.id] ? null : startLive(d.id) }),
        h('div', { class: 'bar' },
          h('div', { class: 'grow' }, h('div', { class: 'name' }, d.label), h('div', { class: 'dim sub' })),
          h('button', { class: 'icon snap', title: 'New still', 'aria-label': 'New still', onclick: () => snapOnce(d.id) }, icon('camera')),
          h('div', { class: 'ctl' },
            h('button', { class: 'icon mute', title: 'Sound', 'aria-label': 'Sound', onclick: () => toggleMute(d.id) }, icon('muted')),
            h('button', { class: 'icon', title: 'Full screen', 'aria-label': 'Full screen', onclick: () => fullscreen(d.id) }, icon('expand')),
            h('button', { onclick: () => stopLive(d.id) }, 'Stop'))),
        h('div', { class: 'err' }));
      wrap.append(card);
    }
    if (!streams[d.id]) showStill(d.id);
  }
}

function showStill(id) {
  const card = $(`[data-id="${CSS.escape(id)}"]`); if (!card) return;
  const dev = devices.find(d => d.id === id);
  const last = events.find(e => e.deviceId === id);
  $('.sub', card).textContent = last ? `${label(last)} · ${ago(last.time)}` : 'No recent activity';
  const still = stillFor(id);
  const kids = [];
  if (still) {
    kids.push(still.video
      ? h('video', { src: still.src, muted: true, autoplay: true, loop: true, playsinline: true })
      : h('img', { src: still.src, alt: '' }));
    // The caption already says when something last happened. The corner time is only
    // worth showing when the picture itself is older than that.
    const stillOld = !last || new Date(last.time) - new Date(still.time) > 15 * 60 * 1000;
    if (stillOld) kids.push(h('span', { class: 'badge', title: 'When this picture was taken' }, ago(still.time)));
  }
  kids.push(h('div', { class: 'play' }, icon('play', 24)));
  if (!still) kids.push(h('div', { class: 'vhint' }, 'Tap for live view'));
  $('.view', card).replaceChildren(...kids);
  $$('video', card).forEach(v => v.muted = true);
}

async function startLive(id) {
  const card = $(`[data-id="${CSS.escape(id)}"]`), err = $('.err', card), view = $('.view', card);
  err.textContent = '';
  view.append(h('span', { class: 'badge live' }, 'CONNECTING'));
  // Nest wants an offer with audio, video (both receive-only) and a data channel, in that order.
  const pc = new RTCPeerConnection();
  pc.addTransceiver('audio', { direction: 'recvonly' });
  pc.addTransceiver('video', { direction: 'recvonly' });
  pc.createDataChannel('dataSendChannel');
  const video = h('video', { autoplay: true, playsinline: true, muted: true });
  video.muted = true;
  video.addEventListener('playing', () => setTimeout(() => grab(id), 2000), { once: true });
  const ms = new MediaStream();
  pc.ontrack = e => { ms.addTrack(e.track); video.srcObject = ms; };
  pc.onconnectionstatechange = () => {
    if (pc.connectionState !== 'failed') return;
    err.textContent = video.videoWidth ? 'stream dropped' : "couldn't connect to the stream (this browser never reached Google's video server)";
    stopLive(id);
  };
  streams[id] = { pc, video, sessionId: null, timer: null };
  try {
    await pc.setLocalDescription(await pc.createOffer());
    const res = await command(id, 'sdm.devices.commands.CameraLiveStream.GenerateWebRtcStream', { offerSdp: pc.localDescription.sdp });
    if (!streams[id]) { command(id, 'sdm.devices.commands.CameraLiveStream.StopWebRtcStream', { mediaSessionId: res.mediaSessionId }).catch(() => {}); return; }
    await pc.setRemoteDescription({ type: 'answer', sdp: fixAnswer(res.answerSdp) });
    streams[id].sessionId = res.mediaSessionId;
    // Streams expire after 5 minutes unless extended.
    streams[id].timer = setInterval(async () => {
      try { const r = await command(id, 'sdm.devices.commands.CameraLiveStream.ExtendWebRtcStream', { mediaSessionId: streams[id].sessionId }); streams[id].sessionId = r.mediaSessionId || streams[id].sessionId; }
      catch (e) { err.textContent = 'extend failed: ' + e.message; stopLive(id); }
    }, 4 * 60 * 1000);
    view.replaceChildren(video, h('span', { class: 'badge live' }, 'LIVE'));
    card.classList.add('live');
    // Watching a camera refreshes its still: once the picture settles, then every minute.
    streams[id].snapTimer = setInterval(() => grab(id), 60 * 1000);
    $('.mute', card).replaceChildren(icon('muted'));
  } catch (e) {
    pc.close(); delete streams[id]; showStill(id);
    err.textContent = e.message.slice(0, 200);
  }
}

// Google's answers leave each candidate's first field (its foundation) empty:
// "a=candidate: 1 udp …". Chrome shrugs; Firefox drops the lines and then has nowhere to
// connect. Number them.
function fixAnswer(sdp) {
  let n = 0;
  return sdp.replace(/^a=candidate: /gm, () => 'a=candidate:' + (++n) + ' ');
}

function stopLive(id) {
  const s = streams[id]; if (!s) return;
  if (!s.noFinalGrab) grab(id); // last look before hanging up
  clearInterval(s.timer); clearInterval(s.snapTimer); s.pc.close(); delete streams[id];
  if (s.sessionId) command(id, 'sdm.devices.commands.CameraLiveStream.StopWebRtcStream', { mediaSessionId: s.sessionId }).catch(() => {});
  const card = $(`[data-id="${CSS.escape(id)}"]`); card?.classList.remove('live');
  showStill(id);
}
// ---------- stills ----------
let snaps = {}; // deviceId -> {media, time}, frames grabbed from live view
async function loadSnaps() { try { snaps = await (await fetch('/api/snapshots')).json(); } catch {} }

// stillFor picks the newest picture we have of a camera: a grabbed frame or an event clip/image.
function stillFor(id) {
  const s = snaps[id];
  const ev = events.find(e => e.deviceId === id && e.media);
  const fromSnap = s && { src: '/media/' + s.media + '?t=' + encodeURIComponent(s.time), time: s.time };
  const fromEv = ev && { src: '/media/' + ev.media, time: ev.time, video: ev.media.endsWith('.mp4'), label: label(ev) };
  if (fromSnap && fromEv) return new Date(fromSnap.time) >= new Date(fromEv.time) ? fromSnap : fromEv;
  return fromSnap || fromEv || null;
}

// isBlack: a stream's first frames (and a camera switched off) decode as solid black.
// Night vision is dim but never this flat, so these are safe to throw away.
function isBlack(c) {
  const t = document.createElement('canvas'); t.width = 32; t.height = 18;
  const x = t.getContext('2d'); x.drawImage(c, 0, 0, 32, 18);
  const d = x.getImageData(0, 0, 32, 18).data;
  let max = 0, sum = 0;
  for (let i = 0; i < d.length; i += 4) { const l = (d[i] * 3 + d[i + 1] * 6 + d[i + 2]) / 10; sum += l; if (l > max) max = l; }
  return max < 24 && sum / (d.length / 4) < 8;
}

// grab draws the current live frame to a canvas and uploads it as the camera's still,
// and as the picture for eventId when given.
function grab(id, eventId) {
  const v = streams[id]?.video;
  if (!v || !v.videoWidth) return Promise.resolve(false);
  const c = document.createElement('canvas');
  const scale = Math.min(1, 1280 / v.videoWidth);
  c.width = Math.round(v.videoWidth * scale); c.height = Math.round(v.videoHeight * scale);
  c.getContext('2d').drawImage(v, 0, 0, c.width, c.height);
  if (isBlack(c)) return Promise.resolve(false);
  const q = eventId ? '?event=' + encodeURIComponent(eventId) : '';
  return new Promise(resolve => c.toBlob(async blob => {
    if (!blob) return resolve(false);
    try {
      const r = await fetch(`/api/devices/${encodeURIComponent(id)}/snapshot${q}`, { method: 'POST', headers: { 'Content-Type': 'image/jpeg' }, body: blob });
      if (r.ok) { snaps[id] = await r.json(); refreshStills(id); }
      resolve(r.ok);
    } catch { resolve(false); }
  }, 'image/jpeg', 0.82));
}

function refreshStills(id) {
  if (!streams[id]) showStill(id);
  if (devices.some(d => d.kind === 'garage' && d.noSensor)) renderQuick();
}

// snapOnce opens a stream just long enough to get a frame, then hangs up.
// With eventId the frame also becomes that event's picture, and failures stay quiet.
const snapping = new Set();
async function snapOnce(id, eventId) {
  if (streams[id]) return grabUntil(id, eventId, 4);
  if (snapping.has(id)) return false;
  snapping.add(id);
  const card = $(`[data-id="${CSS.escape(id)}"].cam`);
  card?.classList.add('busy');
  let ok = false;
  try {
    await startLive(id);
    for (let i = 0; i < 30 && streams[id] && !streams[id].video.videoWidth; i++) await new Promise(r => setTimeout(r, 500));
    await new Promise(r => setTimeout(r, 1500)); // let exposure settle after the first frame
    ok = await grabUntil(id, eventId, 6);
    if (!ok && !eventId) {
      const why = card && $('.err', card).textContent;
      toast(why ? 'No picture from that camera: ' + why + '.' : 'No picture from that camera: the frame was black (is the camera switched off?).');
    }
    if (streams[id]) streams[id].noFinalGrab = true;
  } finally {
    stopLive(id);
    card?.classList.remove('busy');
    snapping.delete(id);
  }
  return ok;
}

// grabUntil retries while the stream is still showing black, a second apart.
async function grabUntil(id, eventId, tries) {
  for (let i = 0; i < tries && streams[id]; i++) {
    if (await grab(id, eventId)) return true;
    await new Promise(r => setTimeout(r, 1000));
  }
  return false;
}

// A person (or the doorbell) on a camera Google won't give pictures for: grab one from the
// live stream while they're probably still in frame. The server runs a headless copy of
// this page (?capture) that does this around the clock; an open tab only steps in if that
// copy hasn't managed it within a few seconds.
const CAPTURE = new URLSearchParams(location.search).has('capture');
const pictured = new Set();
async function pictureFor(ev) {
  if (ev.media || pictured.has(ev.id) || (document.hidden && !CAPTURE)) return; // the server's copy is never "visible"; a tab in someone's pocket is
  const dev = devices.find(d => d.id === ev.deviceId);
  if (!dev || dev.kind !== 'camera') return; // the doorbell sends its own clip
  if (Date.now() - new Date(ev.time) > 60 * 1000) return;
  const wanted = ['person', 'chime'].includes(ev.kind) ||
    (CAPTURE && ev.kind === 'motion' && stillAge(ev.deviceId) > 10 * 60 * 1000); // motion: just keep the still current
  if (!wanted) return;
  pictured.add(ev.id);
  if (!CAPTURE) {
    await new Promise(r => setTimeout(r, 12000));
    if (events.find(e => e.id === ev.id)?.media) return;
  }
  ev.kind === 'motion' ? snapOnce(ev.deviceId) : snapOnce(ev.deviceId, ev.id);
}
const stillAge = id => { const s = stillFor(id); return s ? Date.now() - new Date(s.time) : Infinity; };

// Capture mode keeps every camera's still under an hour old, one camera at a time
// (Google rate-limits stream starts).
if (CAPTURE) setInterval(() => {
  const cams = devices.filter(d => d.kind === 'camera' && d.live && !streams[d.id] && !snapping.has(d.id));
  const oldest = cams.sort((a, b) => stillAge(b.id) - stillAge(a.id))[0];
  if (oldest && stillAge(oldest.id) > 60 * 60 * 1000) snapOnce(oldest.id);
}, 3 * 60 * 1000);

function openLiveFromCard(id) {
  const card = $(`[data-id="${CSS.escape(id)}"].cam`);
  card?.scrollIntoView({ behavior: 'smooth', block: 'center' });
  if (!streams[id]) startLive(id);
}

function toggleMute(id) {
  const s = streams[id]; if (!s) return;
  s.video.muted = !s.video.muted;
  $(`[data-id="${CSS.escape(id)}"] .mute`).replaceChildren(icon(s.video.muted ? 'muted' : 'sound'));
}
function fullscreen(id) {
  const v = streams[id]?.video; if (!v) return;
  (v.requestFullscreen || v.webkitEnterFullscreen || (() => {})).call(v);
}
// Phones park the tab when you switch apps; don't leave Google streaming into the void.
addEventListener('pagehide', () => Object.keys(streams).forEach(stopLive));
document.addEventListener('visibilitychange', () => {
  if (document.hidden) Object.keys(streams).forEach(stopLive);
  else { loadDevices(); reloadEvents(); loadHome(); }
});

// One camera at a time: each needs its own stream, and Google rate-limits stream starts.
$('#snapall').addEventListener('click', async e => {
  const b = e.currentTarget; b.disabled = true;
  const cams = $$('.cam').map(c => c.dataset.id).filter(id => !streams[id]);
  for (let i = 0; i < cams.length; i++) { b.textContent = 'Refreshing ' + (i + 1) + '/' + cams.length; await snapOnce(cams[i]); }
  b.textContent = 'Refresh stills'; b.disabled = false;
});


