// Alerts: the bell button and Web Push subscription.
// ---------- push alerts ----------
// Phones only allow push (and home-screen install) on https, which `tailscale serve` provides.
const pushOK = window.isSecureContext && 'serviceWorker' in navigator && 'PushManager' in window;
let swReg = null;

async function initPush() {
  const bell = $('#bell');
  setBell(false);
  if (!pushOK) { bell.title = 'Alerts need the https:// address (tailscale serve)'; bell.classList.add('na'); return; }
  try { swReg = await navigator.serviceWorker.register('/sw.js'); } catch (e) { bell.title = 'Service worker failed: ' + e.message; return; }
  const sub = await swReg.pushManager.getSubscription();
  const on = !!sub && Notification.permission === 'granted';
  setBell(on);
  // Re-register on every load: if the server dropped this subscription (or never got it),
  // the bell would show "on" while nothing arrives. Subscribing again is harmless.
  if (on) postJSON('/api/push/subscribe', { ...sub.toJSON(), kinds: ['chime', 'person', 'mesh', 'furnace', 'filter', 'weather'] }).catch(() => {});
}
function setBell(on) { const b = $('#bell'); b.replaceChildren(icon(on ? 'bell' : 'bellOff')); b.classList.toggle('on', on); }

function keyBytes(b64) {
  const s = atob(b64.replace(/-/g, '+').replace(/_/g, '/') + '='.repeat((4 - b64.length % 4) % 4));
  return Uint8Array.from(s, c => c.charCodeAt(0));
}
async function postJSON(path, body) {
  const r = await fetch(path, { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body) });
  if (!r.ok) throw new Error((await r.text()).trim());
  return r.json();
}

$('#bell').addEventListener('click', async () => {
  if (!pushOK) {
    toast(window.isSecureContext ? "This browser doesn't support push alerts." : 'Alerts need the https:// address. On iPhone, add hometron to the Home Screen first.');
    return;
  }
  try {
    const existing = await swReg.pushManager.getSubscription();
    if (existing) {
      await postJSON('/api/push/unsubscribe', { endpoint: existing.endpoint }).catch(() => {});
      await existing.unsubscribe();
      setBell(false); toast('Alerts off on this device.');
      return;
    }
    if (await Notification.requestPermission() !== 'granted') { toast('Notifications are blocked for this site in the browser settings.'); return; }
    const { publicKey } = await (await fetch('/api/push/key')).json();
    const sub = await swReg.pushManager.subscribe({ userVisibleOnly: true, applicationServerKey: keyBytes(publicKey) });
    await postJSON('/api/push/subscribe', { ...sub.toJSON(), kinds: ['chime', 'person', 'mesh', 'furnace', 'filter', 'weather'] });
    await postJSON('/api/push/test', { endpoint: sub.endpoint });
    setBell(true);
  } catch (e) { toast('Alerts: ' + e.message); }
});

