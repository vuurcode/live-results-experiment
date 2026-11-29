'use strict';

// the key of the API, from the link the program shows; without it the page can do nothing
const key = new URLSearchParams(location.search).get('key') ?? '';
const noAccess = 'This page has no access. Open the link that the program shows in its window; it changes at each start.';
const el = id => document.getElementById(id);
const phases = {
  disconnected: 'Disconnected', connecting: 'Connecting', connected: 'Connected', disconnecting: 'Disconnecting',
};

let filled = false;
let busy = false; // a connect or disconnect is on its way

async function request(path, options = {}) {
  const response = await fetch(path, { ...options, headers: { 'X-Key': key, 'Content-Type': 'application/json' } });
  if (response.status === 403) {
    throw new Error(noAccess);
  }
  const body = await response.json();
  if (!response.ok) {
    throw new Error(body.error);
  }
  return body;
}

// text sets the text of an element when it changes, so that a screen reader only announces changes.
function text(id, value) {
  if (el(id).textContent !== value) {
    el(id).textContent = value;
  }
}

function size(bytes) {
  if (bytes < 1024) {
    return `${bytes} B`;
  }
  return bytes < 1024 * 1024 ? `${(bytes / 1024).toFixed(1)} kB` : `${(bytes / 1024 / 1024).toFixed(1)} MB`;
}

let problem = ''; // why the latest connect failed

function show({ settings, status }) {
  if (!filled) {
    el('sourceHost').value = settings.sourceHost;
    el('sourcePort').value = settings.sourcePort;
    el('server').value = settings.server;
    filled = true;
  }
  text('keyHint', settings.hasApiKey ? 'A key is stored. Leave empty to use it.' : '');
  const idle = status.phase === 'disconnected';
  el('fields').disabled = !idle || busy;
  el('serverFields').disabled = !idle || busy;
  el('connect').disabled = !idle || busy;
  el('disconnect').disabled = idle || status.phase === 'disconnecting';
  text('phase', phases[status.phase]);
  el('phase').dataset.phase = status.phase;
  text('problem', status.error || problem);
  text('source', status.source);
  text('web', status.server);
  text('received', `${status.messagesReceived} messages, ${size(status.bytesReceived)}`);
  text('sent', `${status.messagesSent} messages, ${size(status.bytesSent)}`);
  text('waiting', `${status.waiting} messages`);
  text('lost', `${status.messagesLost} messages`);
  text('lastSent', status.lastSent ? new Date(status.lastSent).toLocaleTimeString() : '-');
  text('competition', status.competitionId || '-');
}

async function refresh() {
  try {
    show(await request('api/state'));
  } catch (error) {
    text('phase', error.message === noAccess ? noAccess : 'The program does not answer. Is its window still open?');
    el('connect').disabled = true;
    el('disconnect').disabled = true;
  }
}

async function act(path, body) {
  try {
    show(await request(path, { method: 'POST', body }));
  } catch (error) {
    problem = error.message;
  }
}

el('form').addEventListener('submit', async event => {
  event.preventDefault();
  busy = true;
  problem = '';
  el('connect').disabled = true;
  el('disconnect').disabled = false; // connecting can be cancelled
  await act('api/connect', JSON.stringify({
    sourceHost: el('sourceHost').value,
    sourcePort: Number(el('sourcePort').value),
    server: el('server').value,
    apiKey: el('apiKey').value,
  }));
  busy = false;
  if (!problem) {
    el('apiKey').value = '';
    filled = false; // show the server as it was understood
  }
  await refresh();
  // the button that was used was disabled meanwhile, which drops the focus
  el(el('connect').disabled ? 'disconnect' : 'connect').focus();
});

el('disconnect').addEventListener('click', async () => {
  el('disconnect').disabled = true;
  problem = '';
  await act('api/disconnect');
  await refresh();
  el('connect').focus();
});

(async function poll() {
  await refresh();
  setTimeout(poll, 1000);
})();
