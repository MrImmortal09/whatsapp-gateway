'use strict';
// Admin page for whatsapp-gateway. Everything shown from the server is put in
// with textContent, never as HTML: log entries carry text from callers.

const $ = (sel) => document.querySelector(sel);
const state = { keys: [], allKeys: [], logsBefore: 0, editing: null, deleting: null, challenge: '', timer: 0 };

function el(tag, props, ...children) {
  const e = document.createElement(tag);
  if (props) {
    for (const [k, v] of Object.entries(props)) {
      if (v === undefined || v === null || v === false) continue;
      if (k === 'class') e.className = v;
      else if (k === 'text') e.textContent = v;
      else if (k.startsWith('on')) e.addEventListener(k.slice(2), v);
      else e.setAttribute(k, v === true ? '' : v);
    }
  }
  for (const c of children) {
    if (c === null || c === undefined || c === false) continue;
    e.append(c instanceof Node ? c : String(c));
  }
  return e;
}

async function api(method, path, body) {
  const opts = { method, headers: { 'X-Requested-With': 'wag-admin' }, credentials: 'same-origin', cache: 'no-store' };
  if (body !== undefined) {
    opts.headers['Content-Type'] = 'application/json';
    opts.body = JSON.stringify(body);
  }
  const res = await fetch('api/' + path, opts);
  let data = {};
  try { data = await res.json(); } catch (_) { /* not JSON */ }
  if (res.status === 401 && path !== 'login' && path !== 'verify') showLogin();
  if (!res.ok) throw new Error(data.error || ('HTTP ' + res.status));
  return data;
}

// ---- formatting ----

function fmtTime(ms) {
  if (!ms) return '—';
  return new Date(ms).toLocaleString(undefined, { year: 'numeric', month: 'short', day: 'numeric', hour: '2-digit', minute: '2-digit', second: '2-digit' });
}

function ago(ms) {
  if (!ms) return 'never';
  const s = Math.round((Date.now() - ms) / 1000);
  if (s < 60) return s + ' s ago';
  if (s < 3600) return Math.round(s / 60) + ' min ago';
  if (s < 86400) return Math.round(s / 3600) + ' h ago';
  return Math.round(s / 86400) + ' days ago';
}

function fmtRecipient(jid) {
  if (!jid) return '—';
  const [user, server] = jid.split('@');
  if (server === 's.whatsapp.net' && /^[0-9]+$/.test(user)) return '+' + user;
  if (server === 'g.us') return 'group ' + user;
  return jid;
}

function keyLabel(entry) {
  if (entry.key_id === '_admin') return 'admin sign-in';
  if (entry.key_id === '_site') return 'admin page';
  if (!entry.key_id) return 'no / unknown key';
  return (entry.key_name || entry.key_id) + (entry.key_deleted ? ' (deleted)' : '');
}

function badge(text, kind) { return el('span', { class: 'badge ' + (kind || ''), text }); }

const STATUS = {
  sent: ['Sent', 'ok'], failed: ['Failed', 'bad'], rejected: ['Refused', 'warn'], sending: ['Sending', ''], ok: ['OK', 'ok'],
  calling: ['Calling', ''], answered: ['Answered', 'ok'], unanswered: ['Not answered', 'warn'],
};

function fmtDuration(ms) {
  const s = Math.max(0, Math.floor(ms / 1000));
  return Math.floor(s / 60) + ':' + String(s % 60).padStart(2, '0');
}

// A call's reason ("they hung up") isn't an error; a failure's or refusal's is.
function detailClass(e) { return 'small ' + (e.kind !== 'call' || e.status === 'failed' || e.status === 'rejected' ? 'err' : 'muted'); }

// ---- views ----

function show(id) {
  for (const s of ['loading', 'login', 'app']) $('#' + s).hidden = s !== id;
  $('#logout').hidden = id !== 'app';
  $('#wa-status').hidden = id !== 'app';
}

function showLogin() {
  clearInterval(state.timer);
  show('login');
  $('#login-form').hidden = false;
  $('#code-form').hidden = true;
  $('#login-error').textContent = '';
  $('#password').value = '';
  $('#password').focus();
}

async function showApp() {
  show('app');
  await Promise.all([loadOverview(), loadKeys()]);
  clearInterval(state.timer);
  state.timer = setInterval(() => { if (!document.hidden) loadOverview().catch(() => {}); }, 30000);
}

async function boot() {
  try {
    const s = await api('GET', 'session');
    if (!s.configured) {
      show('login');
      $('#login-form').hidden = true;
      $('#login-error').textContent = 'Admin sign-in isn\'t set up on the server (ADMIN_PASSWORD_HASH).';
      return;
    }
    if (s.authenticated) await showApp(); else showLogin();
  } catch (e) {
    show('login');
    $('#login-error').textContent = e.message;
  }
}

// ---- sign-in ----

$('#login-form').addEventListener('submit', async (ev) => {
  ev.preventDefault();
  $('#login-error').textContent = '';
  try {
    const r = await api('POST', 'login', { password: $('#password').value });
    $('#password').value = '';
    state.challenge = r.challenge;
    $('#code-hint').textContent = r.sent_via === 'whatsapp'
      ? 'We sent a 6-digit code by WhatsApp to ' + r.phone_hint + '. It expires in 5 minutes.'
      : 'WhatsApp couldn\'t deliver the code, so the server wrote it to /var/lib/whatsapp-gateway/admin-code.log (root only). It expires in 5 minutes.';
    $('#login-form').hidden = true;
    $('#code-form').hidden = false;
    $('#code').value = '';
    $('#code').focus();
  } catch (e) {
    $('#login-error').textContent = e.message;
  }
});

$('#code-form').addEventListener('submit', async (ev) => {
  ev.preventDefault();
  $('#login-error').textContent = '';
  try {
    await api('POST', 'verify', { challenge: state.challenge, code: $('#code').value.trim() });
    state.challenge = '';
    await showApp();
  } catch (e) {
    $('#login-error').textContent = e.message;
  }
});

$('#code-back').addEventListener('click', showLogin);

$('#logout').addEventListener('click', async () => {
  try { await api('POST', 'logout'); } catch (_) { /* signed out anyway */ }
  showLogin();
});

// ---- overview ----

async function loadOverview() {
  const o = await api('GET', 'overview');
  const wa = o.whatsapp || {};
  const pill = $('#wa-status');
  pill.textContent = wa.logged_in ? 'WhatsApp connected' + (wa.number ? ' · +' + wa.number : '') : 'WhatsApp not connected';
  pill.className = 'pill ' + (wa.logged_in ? 'ok' : 'bad');
  const problem = $('#wa-problem');
  problem.hidden = wa.logged_in;
  problem.textContent = wa.logged_in ? '' : ('WhatsApp isn\'t connected' + (wa.last_error ? ': ' + wa.last_error : '') + '. Messages fail until it is.');

  const t = o.totals_24h || {};
  const c = o.calls_24h || {};
  const stat = (label, value, sub) => el('div', { class: 'stat' }, el('div', { class: 'stat-value', text: String(value) }), el('div', { class: 'stat-label', text: label }), sub ? el('div', { class: 'stat-sub', text: sub }) : null);
  $('#stats').replaceChildren(
    stat('sent, last 24 h', t.sent || 0),
    stat('failed, last 24 h', t.failed || 0),
    stat('refused, last 24 h', t.rejected || 0),
    stat('calls, last 24 h', (c.answered || 0) + (c.unanswered || 0) + (c.calling || 0), (c.answered || 0) + ' answered'),
    stat('gateway limit / hour', o.limits.global_hourly, o.limits.global_per_recipient_hourly + ' to one recipient'),
    stat('log kept', o.retention_days + ' days', 'version ' + o.version),
  );
  state.origin = o.public_origin;
  state.maxText = o.limits.max_text_length;
  $('#call-limits').textContent = o.limits.global_calls_hourly + ' an hour, ' + o.limits.global_calls_per_recipient_hourly + ' to one number';
  $('#send-from').textContent = wa.number ? ' (+' + wa.number + ')' : '';
  updateCount();
  renderDocs();
}

// ---- keys ----

async function loadKeys() {
  const showDeleted = $('#show-deleted').checked;
  const [r, all] = await Promise.all([api('GET', 'keys' + (showDeleted ? '?deleted=1' : '')), api('GET', 'keys?deleted=1')]);
  state.keys = r.items;
  state.allKeys = all.items;
  renderKeys();
  renderKeyFilter();
}

function renderKeys() {
  const body = $('#keys-table tbody');
  if (!state.keys.length) {
    body.replaceChildren(el('tr', null, el('td', { colspan: '9', class: 'muted', text: 'No keys yet. Make one with "New key".' })));
    return;
  }
  body.replaceChildren(...state.keys.map((k) => {
    const deleted = k.deleted_at > 0;
    const status = deleted ? badge('Deleted', 'muted') : (k.enabled ? badge('Enabled', 'ok') : badge('Disabled', 'warn'));
    const restrict = el('div', { class: 'small' },
      el('div', { text: 'From: ' + (k.allowed_ips.length ? k.allowed_ips.join(', ') : 'any address') }),
      el('div', { text: 'To: ' + (k.allowed_recipients.length ? k.allowed_recipients.map(fmtRecipient).join(', ') : 'anyone') }));
    const actions = el('div', { class: 'row-actions' },
      el('button', { type: 'button', class: 'link', text: 'Logs', onclick: () => openLogsFor(k.id) }),
      deleted ? null : el('button', { type: 'button', class: 'link', text: 'Edit', onclick: () => openKeyDialog(k) }),
      deleted ? null : el('button', { type: 'button', class: 'link', text: k.enabled ? 'Disable' : 'Enable', onclick: () => toggleKey(k) }),
      deleted ? null : el('button', { type: 'button', class: 'link danger', text: 'Delete', onclick: () => openDelete(k) }));
    return el('tr', { class: deleted ? 'dim' : '' },
      el('td', null, el('div', { class: 'strong', text: k.name }), k.note ? el('div', { class: 'small muted', text: k.note }) : null,
        el('div', { class: 'small muted', text: k.id + ' · made ' + fmtTime(k.created_at) + ' by ' + k.created_by })),
      el('td', null, el('code', { text: k.hint })),
      el('td', null, status),
      el('td', { class: 'num' }, String(k.sent_24h), k.calls_24h ? el('div', { class: 'small muted', text: k.calls_24h + ' calls' }) : null),
      el('td', { class: 'num', text: k.failed_24h + ' / ' + k.rejected_24h }),
      el('td', { class: 'small' }, el('div', { text: k.hourly_limit + ' an hour, ' + k.per_recipient_hourly_limit + ' to one recipient' }),
        k.calls_enabled ? el('div', null, badge('Calls on', 'ok'), ' ' + k.calls_hourly_limit + ' an hour') : el('div', { class: 'muted', text: 'Calls off' })),
      el('td', null, restrict),
      el('td', { class: 'small', title: fmtTime(k.last_used), text: ago(k.last_used) }),
      el('td', null, actions));
  }));
}

$('#show-deleted').addEventListener('change', () => loadKeys().catch(alertError));

function lines(s) { return s.split(/[\n,;]+/).map((x) => x.trim()).filter(Boolean); }

function openKeyDialog(k) {
  state.editing = k || null;
  $('#key-dialog-title').textContent = k ? 'Edit ' + k.name : 'New API key';
  $('#key-save').textContent = k ? 'Save' : 'Create key';
  $('#k-name').value = k ? k.name : '';
  $('#k-ips').value = k ? k.allowed_ips.join('\n') : '';
  $('#k-recipients').value = k ? k.allowed_recipients.map((r) => r.replace('@s.whatsapp.net', '')).join('\n') : '';
  $('#k-hourly').value = k ? k.hourly_limit : 60;
  $('#k-per').value = k ? k.per_recipient_hourly_limit : 10;
  $('#k-note').value = k ? k.note : '';
  $('#k-calls').checked = k ? k.calls_enabled : false;
  $('#k-calls-hourly').value = k ? k.calls_hourly_limit : 5;
  $('#k-enabled').checked = k ? k.enabled : true;
  $('#k-enabled-row').hidden = !k;
  $('#key-error').textContent = '';
  $('#key-dialog').showModal();
  $('#k-name').focus();
}

function keyBody(enabled) {
  return {
    name: $('#k-name').value,
    allowed_ips: lines($('#k-ips').value),
    allowed_recipients: lines($('#k-recipients').value),
    hourly_limit: Number($('#k-hourly').value),
    per_recipient_hourly_limit: Number($('#k-per').value),
    note: $('#k-note').value,
    enabled,
    calls_enabled: $('#k-calls').checked,
    calls_hourly_limit: Number($('#k-calls-hourly').value),
  };
}

$('#new-key').addEventListener('click', () => openKeyDialog(null));
$('#key-cancel').addEventListener('click', () => $('#key-dialog').close());

$('#key-form').addEventListener('submit', async (ev) => {
  ev.preventDefault();
  $('#key-error').textContent = '';
  try {
    if (state.editing) {
      await api('PUT', 'keys/' + encodeURIComponent(state.editing.id), keyBody($('#k-enabled').checked));
      $('#key-dialog').close();
    } else {
      const r = await api('POST', 'keys', keyBody(true));
      $('#key-dialog').close();
      $('#secret-value').textContent = r.key;
      $('#secret-copy').textContent = 'Copy';
      $('#secret-dialog').showModal();
    }
    await loadKeys();
  } catch (e) {
    $('#key-error').textContent = e.message;
  }
});

$('#secret-copy').addEventListener('click', async () => {
  try {
    await navigator.clipboard.writeText($('#secret-value').textContent);
    $('#secret-copy').textContent = 'Copied';
  } catch (_) {
    const range = document.createRange();
    range.selectNodeContents($('#secret-value'));
    const sel = getSelection();
    sel.removeAllRanges();
    sel.addRange(range);
    $('#secret-copy').textContent = 'Selected: press Ctrl/⌘+C';
  }
});

$('#secret-close').addEventListener('click', () => {
  $('#secret-value').textContent = '';
  $('#secret-dialog').close();
});

async function toggleKey(k) {
  try {
    await api('PUT', 'keys/' + encodeURIComponent(k.id), {
      name: k.name, allowed_ips: k.allowed_ips, allowed_recipients: k.allowed_recipients,
      hourly_limit: k.hourly_limit, per_recipient_hourly_limit: k.per_recipient_hourly_limit, note: k.note, enabled: !k.enabled,
      calls_enabled: k.calls_enabled, calls_hourly_limit: k.calls_hourly_limit,
    });
    await loadKeys();
  } catch (e) { alertError(e); }
}

function openDelete(k) {
  state.deleting = k;
  $('#delete-name').textContent = k.name;
  $('#delete-confirm').value = '';
  $('#delete-error').textContent = '';
  $('#delete-dialog').showModal();
  $('#delete-confirm').focus();
}

$('#delete-cancel').addEventListener('click', () => $('#delete-dialog').close());

$('#delete-form').addEventListener('submit', async (ev) => {
  ev.preventDefault();
  const k = state.deleting;
  if ($('#delete-confirm').value.trim() !== k.name) {
    $('#delete-error').textContent = 'Type the name exactly: ' + k.name;
    return;
  }
  try {
    await api('DELETE', 'keys/' + encodeURIComponent(k.id));
    $('#delete-dialog').close();
    await loadKeys();
  } catch (e) {
    $('#delete-error').textContent = e.message;
  }
});

// ---- logs ----

function renderKeyFilter() {
  const sel = $('#f-key');
  const current = sel.value;
  sel.replaceChildren(
    el('option', { value: '', text: 'All keys' }),
    ...state.allKeys.map((k) => el('option', { value: k.id, text: k.name + (k.deleted_at ? ' (deleted)' : '') })),
    el('option', { value: '_none', text: 'No / unknown key' }),
    el('option', { value: '_admin', text: 'Admin sign-in codes' }),
    el('option', { value: '_site', text: 'Sent from the admin page' }));
  sel.value = current;
}

async function loadLogs(reset) {
  if (reset) state.logsBefore = 0;
  const p = new URLSearchParams({ key: $('#f-key').value, status: $('#f-status').value, kind: $('#f-kind').value, q: $('#f-q').value, limit: '100' });
  if (state.logsBefore) p.set('before', String(state.logsBefore));
  const r = await api('GET', 'logs?' + p.toString());
  const body = $('#logs-table tbody');
  const rows = r.items.map((e) => {
    const [label, kind] = STATUS[e.status] || [e.status, ''];
    const result = el('div', null, badge(label, kind), e.http_status ? el('span', { class: 'small muted', text: ' ' + e.http_status }) : null,
      e.error ? el('div', { class: detailClass(e), text: e.error }) : null);
    let msg = el('div', { class: 'small muted', text: e.endpoint });
    if (e.kind === 'send') msg = el('div', null, el('div', { class: 'preview', text: e.preview || '' }), el('div', { class: 'small muted', text: e.length + ' characters' + (e.message_id ? ' · id ' + e.message_id : '') }));
    if (e.kind === 'call') msg = el('div', null, el('div', { class: 'preview', text: 'Call: ' + (e.preview || '') }), el('div', { class: 'small muted', text: (e.talk_ms ? 'talked ' + fmtDuration(e.talk_ms) : '') + (e.message_id ? (e.talk_ms ? ' · ' : '') + 'call ' + e.message_id : '') }));
    return el('tr', null,
      el('td', { class: 'small nowrap', text: fmtTime(e.ts) }),
      el('td', null, el('div', { text: keyLabel(e) }), el('div', { class: 'small muted', text: e.endpoint })),
      el('td', { class: 'small', text: e.ip }),
      el('td', { class: 'nowrap', text: fmtRecipient(e.recipient) }),
      el('td', null, result),
      el('td', null, msg),
      el('td', { class: 'num small', text: e.duration_ms + ' ms' }));
  });
  if (reset) body.replaceChildren(...rows); else body.append(...rows);
  if (r.items.length) state.logsBefore = r.items[r.items.length - 1].id;
  $('#logs-more').hidden = r.items.length < 100;
  $('#logs-empty').hidden = body.children.length > 0;
}

function openLogsFor(keyId) {
  $('#f-key').value = keyId;
  switchTab('logs');
}

for (const id of ['#f-key', '#f-status', '#f-kind']) $(id).addEventListener('change', () => loadLogs(true).catch(alertError));
let searchTimer = 0;
$('#f-q').addEventListener('input', () => { clearTimeout(searchTimer); searchTimer = setTimeout(() => loadLogs(true).catch(alertError), 300); });
$('#f-refresh').addEventListener('click', () => loadLogs(true).catch(alertError));
$('#logs-more').addEventListener('click', () => loadLogs(false).catch(alertError));

// ---- send a message ----

function updateCount() {
  const n = [...$('#s-text').value].length;
  $('#s-count').textContent = state.maxText ? n + ' / ' + state.maxText + ' characters' : n + ' characters';
  $('#s-count').classList.toggle('err', Boolean(state.maxText) && n > state.maxText);
}

$('#s-text').addEventListener('input', updateCount);

$('#send-form').addEventListener('submit', async (ev) => {
  ev.preventDefault();
  $('#send-error').textContent = '';
  $('#send-ok').textContent = '';
  const button = $('#s-send');
  button.disabled = true;
  button.textContent = 'Sending…';
  try {
    const r = await api('POST', 'send', { to: $('#s-to').value.trim(), text: $('#s-text').value });
    $('#send-ok').textContent = 'Sent to ' + fmtRecipient(r.to) + '.';
    $('#s-text').value = '';
    updateCount();
  } catch (e) {
    $('#send-error').textContent = e.message;
  } finally {
    button.disabled = false;
    button.textContent = 'Send';
    loadSent().catch(() => {});
    loadOverview().catch(() => {});
  }
});

async function loadSent() {
  const r = await api('GET', 'logs?' + new URLSearchParams({ key: '_site', kind: 'send', limit: '25' }).toString());
  const body = $('#sent-table tbody');
  if (!r.items.length) {
    body.replaceChildren(el('tr', null, el('td', { colspan: '4', class: 'muted', text: 'Nothing sent from this page yet.' })));
    return;
  }
  body.replaceChildren(...r.items.map((e) => {
    const [label, kind] = STATUS[e.status] || [e.status, ''];
    return el('tr', null,
      el('td', { class: 'small nowrap', text: fmtTime(e.ts) }),
      el('td', { class: 'nowrap', text: fmtRecipient(e.recipient) }),
      el('td', null, badge(label, kind), e.error ? el('div', { class: 'small err', text: e.error }) : null),
      el('td', null, el('div', { class: 'preview', text: e.preview || '' })));
  }));
}

$('#send-refresh').addEventListener('click', () => loadSent().catch(alertError));

// ---- calls ----

// The call in progress from this page (one at a time).
const live = { ws: null, ctx: null, stream: null, node: null, muted: false, callId: '', logId: 0, playAt: 0, answeredAt: 0, ended: false, timer: 0, toText: '', lastReason: '' };

function callsTabOpen() { return !$('#app').hidden && !$('#tab-calls').hidden; }

async function loadDevice() {
  clearTimeout(state.devicePoll);
  let d;
  try { d = await api('GET', 'calls/device'); } catch (e) { d = { status: 'down', lastError: e.message }; }
  renderDevice(d);
  if (callsTabOpen()) state.devicePoll = setTimeout(loadDevice, d.status === 'qr' || d.status === 'connecting' ? 2000 : 15000);
}

function renderDevice(d) {
  const labels = { open: ['Linked', 'ok'], qr: ['Waiting for the scan', 'warn'], connecting: ['Connecting', 'warn'], unlinked: ['Not linked', 'bad'], down: ['Not running', 'bad'] };
  const [label, kind] = labels[d.status] || [d.status, ''];
  $('#device-pill').textContent = label;
  $('#device-pill').className = 'pill ' + kind;
  if (d.status === 'open') { state.pairing = false; state.pairCode = ''; }
  let text = '';
  if (d.status === 'open') text = 'Calls go out from ' + fmtRecipient(d.me) + ' through this linked device. Your phone lists it under Linked devices (as Chrome on Mac OS). Unlinking it there stops calls; messages carry on.';
  else if (state.pairing && state.pairCode) text = 'On your phone: Settings → Linked devices → Link a device → Link with phone number instead, and type this code.';
  else if (state.pairing) text = 'Type the number of the WhatsApp account on your phone, to get a code to type there.';
  else if (d.status === 'unlinked') text = 'Calls come from your WhatsApp number through a second linked device, like WhatsApp Desktop. Link it once; messages don\'t depend on it.';
  else if (d.status === 'connecting') text = 'Connecting to WhatsApp…';
  else if (d.status === 'down') text = 'The calls service (whatsapp-calls) isn\'t answering.';
  $('#device-text').textContent = text;
  $('#device-unlink').hidden = d.status !== 'open';
  $('#device-link').hidden = d.status !== 'unlinked' || state.pairing;
  $('#device-qr').hidden = d.status !== 'qr' || !d.qrSvg || state.pairing;
  if (d.qrSvg && !state.pairing) $('#device-qr-img').src = 'data:image/svg+xml;base64,' + btoa(d.qrSvg);
  $('#device-code-form').hidden = !state.pairing || Boolean(state.pairCode) || d.status === 'open';
  $('#device-code').hidden = !state.pairCode;
  $('#device-code').textContent = state.pairCode || '';
  $('#device-error').textContent = d.status !== 'open' && d.lastError ? d.lastError : '';
  state.deviceStatus = d.status;
  $('#c-call').disabled = d.status !== 'open' || Boolean(live.callId);
}

$('#device-qr-btn').addEventListener('click', async () => {
  $('#device-error').textContent = '';
  state.pairing = false;
  state.pairCode = '';
  $('#device-qr-btn').disabled = true;
  try { renderDevice(await api('POST', 'calls/device/link')); } catch (e) { $('#device-error').textContent = e.message; }
  $('#device-qr-btn').disabled = false;
  loadDevice();
});

$('#device-code-btn').addEventListener('click', () => {
  state.pairing = true;
  state.pairCode = '';
  renderDevice({ status: state.deviceStatus || 'unlinked' });
  $('#device-phone').focus();
});

$('#device-code-form').addEventListener('submit', async (ev) => {
  ev.preventDefault();
  $('#device-error').textContent = '';
  const button = $('#device-code-form button');
  button.disabled = true;
  button.textContent = 'Getting a code…';
  try {
    const r = await api('POST', 'calls/device/link-code', { phone: $('#device-phone').value });
    state.pairCode = r.code;
  } catch (e) {
    $('#device-error').textContent = e.message;
  } finally {
    button.disabled = false;
    button.textContent = 'Get a code';
  }
  loadDevice();
});

$('#device-unlink').addEventListener('click', async () => {
  if (!window.confirm('Unlink the calls device? Calls stop until it is linked again; messages carry on.')) return;
  try { renderDevice(await api('POST', 'calls/device/unlink')); } catch (e) { $('#device-error').textContent = e.message; }
});

function callMode() { return document.querySelector('input[name="c-mode"]:checked').value; }

function updateCallMode() {
  const mode = callMode();
  $('#c-text-row').hidden = mode !== 'say';
  $('#c-text').required = mode === 'say';
  $('#c-live-hint').hidden = mode !== 'live';
}

for (const r of document.querySelectorAll('input[name="c-mode"]')) r.addEventListener('change', updateCallMode);
updateCallMode();

function showLive(toText, status, isLive) {
  live.toText = toText;
  live.lastReason = '';
  $('#live').hidden = false;
  $('#live').classList.remove('ended');
  $('#live-status').textContent = status;
  $('#live-to').textContent = toText;
  $('#live-mute').hidden = !isLive;
  $('#live-mute').textContent = 'Mute';
  $('#live-hangup').hidden = false;
}

function endLive(label, reason, talkMs) {
  live.ended = true;
  clearInterval(live.timer);
  $('#live-status').textContent = label + (talkMs ? ' · ' + fmtDuration(talkMs) : '');
  $('#live-to').textContent = live.toText + (reason ? ' · ' + reason : '');
  $('#live').classList.add('ended');
  $('#live-mute').hidden = true;
  $('#live-hangup').hidden = true;
  setTimeout(() => loadCalls().catch(() => {}), 800);
}

const OUTCOME = { answered: 'Call ended', no_answer: 'No answer', declined: 'Declined', cancelled: 'Cancelled', failed: 'Call failed' };

function onLiveState(s) {
  if (s.reason) live.lastReason = s.reason;
  if (s.status === 'active' && !live.answeredAt) {
    live.answeredAt = Date.now();
    clearInterval(live.timer);
    live.timer = setInterval(tickLive, 1000);
  }
  if (s.status === 'ended') return endLive(OUTCOME[s.outcome] || 'Call ended', s.reason, s.talkMs);
  if (s.status === 'active') return tickLive();
  const text = { offering: 'Calling…', ringing: 'Ringing…', connecting: 'Connecting…' }[s.status];
  if (text) $('#live-status').textContent = text;
}

function tickLive() { $('#live-status').textContent = 'Connected · ' + fmtDuration(Date.now() - live.answeredAt); }

// The other side's voice: 16 kHz PCM, played back to back with a small cushion.
function playPcm(data) {
  const ctx = live.ctx;
  if (!ctx || ctx.state !== 'running' || data.byteLength < 2) return;
  const samples = new Int16Array(data, 0, data.byteLength >> 1);
  const buffer = ctx.createBuffer(1, samples.length, 16000);
  const channel = buffer.getChannelData(0);
  for (let i = 0; i < samples.length; i++) channel[i] = samples[i] / 32768;
  const source = ctx.createBufferSource();
  source.buffer = buffer;
  source.connect(ctx.destination);
  const now = ctx.currentTime;
  if (live.playAt < now + 0.03 || live.playAt > now + 0.5) live.playAt = now + 0.08;
  source.start(live.playAt);
  live.playAt += buffer.duration;
}

function stopLive() {
  if (live.node) live.node.port.onmessage = null;
  try { if (live.ws && live.ws.readyState <= 1) live.ws.close(); } catch (_) { /* closed */ }
  if (live.stream) for (const t of live.stream.getTracks()) t.stop();
  if (live.ctx) live.ctx.close().catch(() => {});
  Object.assign(live, { ws: null, ctx: null, stream: null, node: null, callId: '' });
  $('#c-call').disabled = state.deviceStatus !== 'open';
}

async function startLive(to) {
  if (!navigator.mediaDevices || !navigator.mediaDevices.getUserMedia) throw new Error('This browser can\'t use the microphone here.');
  $('#c-call').disabled = true;
  Object.assign(live, { muted: false, answeredAt: 0, ended: false, playAt: 0 });
  live.stream = await navigator.mediaDevices.getUserMedia({ audio: { echoCancellation: true, noiseSuppression: true, autoGainControl: true, channelCount: 1 } });
  let source;
  try {
    live.ctx = new AudioContext({ sampleRate: 16000 });
    source = live.ctx.createMediaStreamSource(live.stream);
  } catch (_) {
    // Some browsers can't take the microphone into a 16 kHz context; the worklet resamples instead.
    if (live.ctx) live.ctx.close().catch(() => {});
    live.ctx = new AudioContext();
    source = live.ctx.createMediaStreamSource(live.stream);
  }
  await live.ctx.audioWorklet.addModule('mic-worklet.js');
  live.node = new AudioWorkletNode(live.ctx, 'mic-capture');
  source.connect(live.node);
  live.node.connect(live.ctx.destination); // it outputs silence; connected so it keeps running
  await live.ctx.resume();

  const r = await api('POST', 'calls', { to, mode: 'live' });
  live.callId = r.call_id;
  live.logId = r.id;
  showLive(fmtRecipient(r.to), 'Calling…', true);
  const ws = new WebSocket((location.protocol === 'https:' ? 'wss://' : 'ws://') + location.host + '/admin/api/calls/' + encodeURIComponent(r.call_id) + '/audio');
  ws.binaryType = 'arraybuffer';
  live.ws = ws;
  live.node.port.onmessage = (e) => {
    if (ws.readyState === WebSocket.OPEN && live.answeredAt && !live.muted) ws.send(e.data);
  };
  ws.onmessage = (e) => {
    if (typeof e.data === 'string') {
      try { onLiveState(JSON.parse(e.data)); } catch (_) { /* not JSON */ }
    } else playPcm(e.data);
  };
  ws.onclose = () => {
    if (!live.ended) endLive('Call ended', live.lastReason || 'the connection to the call closed', live.answeredAt ? Date.now() - live.answeredAt : 0);
    stopLive();
  };
}

// A call that only rings or reads out a message: follow it in the log until it ends.
async function watchCall(logId, callId) {
  live.callId = callId;
  $('#c-call').disabled = true;
  for (let i = 0; i < 150 && live.callId === callId; i++) {
    await new Promise((resolve) => setTimeout(resolve, 2000));
    const r = await api('GET', 'logs?' + new URLSearchParams({ key: '_site', kind: 'call', limit: '25' }).toString()).catch(() => null);
    const e = r && r.items.find((x) => x.id === logId);
    if (e && e.status !== 'calling') {
      endLive({ answered: 'Answered', unanswered: 'Not answered', failed: 'Call failed' }[e.status] || e.status, e.error, e.talk_ms);
      break;
    }
  }
  if (live.callId === callId) live.callId = '';
  $('#c-call').disabled = state.deviceStatus !== 'open';
}

$('#call-form').addEventListener('submit', async (ev) => {
  ev.preventDefault();
  $('#call-error').textContent = '';
  const mode = callMode();
  const to = $('#c-to').value.trim();
  if (mode === 'live') {
    try { await startLive(to); } catch (e) {
      $('#call-error').textContent = e.name === 'NotAllowedError' ? 'The browser wasn\'t allowed to use the microphone.' : e.message;
      stopLive();
    }
    return;
  }
  $('#c-call').disabled = true;
  try {
    const r = await api('POST', 'calls', { to, mode, text: $('#c-text').value });
    showLive(fmtRecipient(r.to), mode === 'say' ? 'Ringing; it reads the message out when answered…' : 'Ringing…', false);
    watchCall(r.id, r.call_id);
  } catch (e) {
    $('#call-error').textContent = e.message;
    $('#c-call').disabled = state.deviceStatus !== 'open';
  }
});

$('#live-mute').addEventListener('click', () => {
  live.muted = !live.muted;
  $('#live-mute').textContent = live.muted ? 'Unmute' : 'Mute';
});

$('#live-hangup').addEventListener('click', async () => {
  const id = live.callId;
  if (live.ws && live.ws.readyState === WebSocket.OPEN) live.ws.send(JSON.stringify({ type: 'hangup' }));
  if (id) {
    try { await api('POST', 'calls/' + encodeURIComponent(id) + '/hangup'); } catch (_) { /* ended already */ }
  }
});

async function loadCalls() {
  const r = await api('GET', 'logs?' + new URLSearchParams({ kind: 'call', limit: '25' }).toString());
  const body = $('#calls-table tbody');
  if (!r.items.length) {
    body.replaceChildren(el('tr', null, el('td', { colspan: '5', class: 'muted', text: 'No calls yet.' })));
    return;
  }
  body.replaceChildren(...r.items.map((e) => {
    const [label, kind] = STATUS[e.status] || [e.status, ''];
    return el('tr', null,
      el('td', { class: 'small nowrap', text: fmtTime(e.ts) }),
      el('td', { class: 'small', text: keyLabel(e) }),
      el('td', { class: 'nowrap', text: fmtRecipient(e.recipient) }),
      el('td', null, badge(label, kind), e.talk_ms ? el('span', { class: 'small muted', text: ' ' + fmtDuration(e.talk_ms) }) : null,
        e.error ? el('div', { class: detailClass(e), text: e.error }) : null),
      el('td', null, el('div', { class: 'preview', text: e.preview || '' })));
  }));
}

$('#calls-refresh').addEventListener('click', () => loadCalls().catch(alertError));

// ---- the voice for read-out calls ----

const voice = { status: null, voices: null, replacing: false, audio: null, url: '' };

// Like api(), for an answer that is audio.
async function apiAudio(method, path, body) {
  const opts = { method, headers: { 'X-Requested-With': 'wag-admin' }, credentials: 'same-origin', cache: 'no-store' };
  if (body !== undefined) {
    opts.headers['Content-Type'] = 'application/json';
    opts.body = JSON.stringify(body);
  }
  const res = await fetch('api/' + path, opts);
  if (res.status === 401) showLogin();
  if (!res.ok) {
    let data = {};
    try { data = await res.json(); } catch (_) { /* not JSON */ }
    throw new Error(data.error || ('HTTP ' + res.status));
  }
  return res.blob();
}

function playAudio(src) {
  if (!voice.audio) voice.audio = new Audio();
  voice.audio.pause();
  if (voice.url) URL.revokeObjectURL(voice.url);
  voice.url = src.startsWith('blob:') ? src : '';
  voice.audio.src = src;
  return voice.audio.play();
}

async function loadVoice() {
  try {
    voice.status = await api('GET', 'calls/voice');
  } catch (e) {
    $('#voice-error').textContent = e.message;
    return;
  }
  renderVoice(true);
  if (!voice.voices) loadVoices();
}

function modelLabel(st, id) {
  const m = (st.models || []).find((x) => x.id === id);
  return m ? m.name : id;
}

// sync: also set the model list to the saved model (not after a mere refresh, which would
// undo a choice not yet saved).
function renderVoice(sync) {
  const st = voice.status;
  if (!st) return;
  const eleven = st.engine === 'elevenlabs';
  $('#voice-pill').textContent = eleven ? 'ElevenLabs' : 'espeak-ng';
  $('#voice-pill').className = 'pill ' + (eleven ? 'ok' : 'warn');
  $('#voice-text').textContent = eleven
    ? 'Calls that read a message out (yours, and apps\') use ElevenLabs\' ' + st.voiceName + ', with ' + modelLabel(st, st.modelId) +
      '. The message is sent to ElevenLabs. If ElevenLabs fails, espeak-ng reads it instead and the call\'s log says why.'
    : 'Calls that read a message out use espeak-ng, a robotic voice. For a natural one, save an ElevenLabs API key (a free account is enough): on elevenlabs.io, Developers → API keys → Create key, with "Text to Speech" access and "Voices" read access (and "User" read, to show the credits left). The messages read out are then sent to ElevenLabs. You can pick a voice and play ElevenLabs\' samples below already.';
  let usage = '';
  if (st.usage && st.usage.limit) {
    usage = 'ElevenLabs credits this month: ' + Number(st.usage.used).toLocaleString() + ' of ' + Number(st.usage.limit).toLocaleString() + ' used' +
      (st.usage.resetsAt ? ', renewed ' + new Date(st.usage.resetsAt).toLocaleDateString(undefined, { month: 'short', day: 'numeric' }) : '') +
      '. Each read-out costs about its length in characters (half with Flash); the same text again within a few calls costs nothing.';
  } else if (st.usage && st.usage.error) {
    usage = 'Credits left: unknown (' + st.usage.error + ').';
  }
  $('#voice-usage').textContent = usage;
  $('#voice-saved').hidden = !st.keySet || voice.replacing;
  $('#voice-key-hint').textContent = st.keyHint || '';
  $('#voice-key-when').textContent = st.keySavedAt ? fmtTime(st.keySavedAt) : '';
  $('#voice-key-form').hidden = st.keySet && !voice.replacing;
  $('#voice-key-cancel').hidden = !voice.replacing;
  $('#voice-nokey').hidden = st.keySet;
  $('#voice-sample-row').hidden = !st.keySet;
  $('#voice-try').hidden = !st.keySet;
  const models = $('#voice-model');
  if (sync || !models.options.length) {
    models.replaceChildren(...(st.models || []).map((m) => el('option', { value: m.id, text: m.name + ': ' + m.note })));
    models.value = st.modelId;
  }
  if (!$('#voice-sample').value) $('#voice-sample').value = st.sampleText || '';
  const failedLast = st.lastError && (!st.lastUsedAt || st.lastErrorAt > st.lastUsedAt);
  $('#voice-error').textContent = failedLast ? 'ElevenLabs failed last time (' + fmtTime(st.lastErrorAt) + '): ' + st.lastError : '';
  $('#c-voice-note').textContent = eleven ? 'Read by ' + st.voiceName + ' (ElevenLabs).'
    : 'Read by espeak-ng\'s robotic voice: save an ElevenLabs key under "Voice for read-out calls" for ' + st.voiceName + '.';
}

async function loadVoices() {
  try {
    const r = await api('GET', 'calls/voice/voices');
    voice.voices = r.voices;
    const sel = $('#voice-id');
    sel.replaceChildren(...r.voices.map((v) => el('option', {
      value: v.id,
      text: v.name + (v.gender || v.accent ? ' (' + [v.gender, v.accent].filter(Boolean).join(', ') + ')' : ''),
    })));
    sel.value = r.voiceId;
    describeVoice();
  } catch (e) {
    $('#voice-error').textContent = e.message;
  }
}

function describeVoice() {
  const v = (voice.voices || []).find((x) => x.id === $('#voice-id').value);
  $('#voice-desc').textContent = v ? [v.description, v.useCase, v.age].filter(Boolean).join(' · ') : '';
  $('#voice-preview').disabled = !v || !v.hasPreview;
  $('#voice-ok').textContent = '';
}

$('#voice-id').addEventListener('change', describeVoice);
$('#voice-model').addEventListener('change', () => { $('#voice-ok').textContent = ''; });

$('#voice-key-form').addEventListener('submit', async (ev) => {
  ev.preventDefault();
  $('#voice-error').textContent = '';
  $('#voice-ok').textContent = '';
  const button = $('#voice-key-form button[type="submit"]');
  button.disabled = true;
  button.textContent = 'Checking it with ElevenLabs…';
  try {
    voice.status = await api('PUT', 'calls/voice/key', { key: $('#voice-key').value.trim() });
    $('#voice-key').value = '';
    voice.replacing = false;
    voice.voices = null;
    renderVoice(true);
    await loadVoices();
    $('#voice-ok').textContent = 'Key saved. Calls now read messages with ' + voice.status.voiceName + '.';
  } catch (e) {
    $('#voice-error').textContent = e.message;
  } finally {
    button.disabled = false;
    button.textContent = 'Save the key';
  }
});

$('#voice-key-replace').addEventListener('click', () => {
  voice.replacing = true;
  renderVoice();
  $('#voice-key').focus();
});

$('#voice-key-cancel').addEventListener('click', () => {
  voice.replacing = false;
  $('#voice-key').value = '';
  renderVoice();
});

$('#voice-key-remove').addEventListener('click', async () => {
  if (!window.confirm('Remove the ElevenLabs key? Calls then read messages with espeak-ng.')) return;
  try {
    voice.status = await api('DELETE', 'calls/voice/key');
    voice.voices = null;
    renderVoice(true);
    loadVoices();
  } catch (e) {
    $('#voice-error').textContent = e.message;
  }
});

$('#voice-form').addEventListener('submit', async (ev) => {
  ev.preventDefault();
  $('#voice-error').textContent = '';
  try {
    voice.status = await api('PUT', 'calls/voice', { voiceId: $('#voice-id').value, modelId: $('#voice-model').value });
    renderVoice(true);
    $('#voice-ok').textContent = voice.status.keySet
      ? 'Saved: calls now read messages with ' + voice.status.voiceName + ' (' + modelLabel(voice.status, voice.status.modelId) + ').'
      : 'Chosen: ' + voice.status.voiceName + '. Save your ElevenLabs API key above for calls to use it.';
  } catch (e) {
    $('#voice-error').textContent = e.message;
  }
});

$('#voice-preview').addEventListener('click', () => {
  $('#voice-error').textContent = '';
  playAudio('api/calls/voice/voices/' + encodeURIComponent($('#voice-id').value) + '/preview')
    .catch(() => { $('#voice-error').textContent = 'Couldn\'t play ElevenLabs\' sample.'; });
});

$('#voice-try').addEventListener('click', async () => {
  $('#voice-error').textContent = '';
  const button = $('#voice-try');
  button.disabled = true;
  button.textContent = 'Reading…';
  try {
    const blob = await apiAudio('POST', 'calls/voice/try', { voiceId: $('#voice-id').value, modelId: $('#voice-model').value, text: $('#voice-sample').value });
    await playAudio(URL.createObjectURL(blob));
    api('GET', 'calls/voice').then((st) => { voice.status = st; renderVoice(); }).catch(() => {});
  } catch (e) {
    $('#voice-error').textContent = e.message;
  } finally {
    button.disabled = false;
    button.textContent = 'Read my text (uses credits)';
  }
});

// ---- admin activity ----

async function loadEvents() {
  const r = await api('GET', 'events');
  $('#events-table tbody').replaceChildren(...r.items.map((e) => el('tr', null,
    el('td', { class: 'small nowrap', text: fmtTime(e.ts) }),
    el('td', { text: e.event }),
    el('td', { class: 'small', text: e.detail }),
    el('td', { class: 'small', text: e.ip }))));
}

// ---- docs ----

function renderDocs() {
  const base = state.origin || location.origin;
  $('#doc-send').textContent = 'curl -X POST ' + base + '/v1/messages \\\n  -H "Authorization: Bearer wag_…" \\\n  -H "Content-Type: application/json" \\\n  -d \'{"to": "919876543210", "text": "Your code is 123456"}\'';
  $('#doc-status').textContent = 'curl ' + base + '/v1/status -H "Authorization: Bearer wag_…"\n# {"ok": true, "connected": true}';
  $('#doc-call').textContent = 'curl -X POST ' + base + '/v1/calls \\\n  -H "Authorization: Bearer wag_…" \\\n  -H "Content-Type: application/json" \\\n  -d \'{"to": "919876543210", "text": "The server is down"}\'\n# 202 {"ok": true, "id": 42, "call_id": "…", "status": "calling"}\n\ncurl ' + base + '/v1/calls/42 -H "Authorization: Bearer wag_…"\n# {"ok": true, "status": "answered", "detail": "they hung up", "talk_seconds": 9, …}';
}

// ---- tabs ----

function switchTab(name) {
  for (const b of document.querySelectorAll('.tabs button')) b.classList.toggle('active', b.dataset.tab === name);
  for (const t of document.querySelectorAll('.tab')) t.hidden = t.id !== 'tab-' + name;
  if (name === 'logs') loadLogs(true).catch(alertError);
  if (name === 'send') { loadSent().catch(alertError); $('#s-to').focus(); }
  clearTimeout(state.devicePoll);
  if (name === 'calls') { loadDevice(); loadVoice(); loadCalls().catch(alertError); }
  if (name === 'events') loadEvents().catch(alertError);
  if (name === 'keys') loadKeys().catch(alertError);
}

for (const b of document.querySelectorAll('.tabs button')) b.addEventListener('click', () => switchTab(b.dataset.tab));

function alertError(e) { if (!$('#app').hidden) window.alert(e.message); }

boot();
