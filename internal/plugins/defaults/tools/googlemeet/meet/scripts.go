package meet

// Watches the captions of the call and queues each line with its speaker, as alpha's bot did: the region of captions found by alpha's
// selectors, rows of a speaker and a text, the region's last line when no row reads
const captionObserverJS = `
(() => {
  if (window.__icebathMeetInstalled) return true;
  window.__icebathMeetInstalled = true;
  window.__icebathMeetQueue = [];

  const captionSelector = '[role="region"][aria-label*="aption" i], ' +
                          'div[jsname="YSxPC"], ' +
                          'div[jsname="tgaKEf"]';

  function pushEntry(speaker, text) {
    if (!text || !text.trim()) return;
    window.__icebathMeetQueue.push({
      ts: Date.now(),
      speaker: (speaker || '').trim(),
      text: text.trim(),
    });
  }

  function scan(root) {
    const rows = root.querySelectorAll('div[jsname="dsyhDe"], div.CNusmb, div.TBMuR');
    if (rows.length) {
      rows.forEach((row) => {
        const spkEl = row.querySelector('div.KcIKyf, div.zs7s8d, span[jsname="YSxPC"]');
        const txtEl = row.querySelector('div.bh44bd, span[jsname="tgaKEf"], div.iTTPOb');
        pushEntry(spkEl ? spkEl.innerText : '', txtEl ? txtEl.innerText : row.innerText);
      });
      return;
    }
    pushEntry('', (root.innerText || '').split('\n').filter(Boolean).pop());
  }

  function attach() {
    const el = document.querySelector(captionSelector);
    if (!el) return false;
    new MutationObserver(() => scan(el)).observe(el, { childList: true, subtree: true, characterData: true });
    scan(el);
    return true;
  }

  if (!attach()) {
    const iv = setInterval(() => { if (attach()) clearInterval(iv); }, 1500);
  }

  window.__icebathMeetDrain = () => {
    const out = window.__icebathMeetQueue.slice();
    window.__icebathMeetQueue = [];
    return out;
  };
  return true;
})()
`

// Turns captions on with the key Meet gives them, as alpha's bot did
const enableCaptionsJS = "(() => { document.body.dispatchEvent(new KeyboardEvent('keydown', " +
	"{ key: 'c', code: 'KeyC', keyCode: 67, which: 67, bubbles: true })); return true; })()"

// The lines of captions queued since the last drain
const drainJS = "window.__icebathMeetDrain ? window.__icebathMeetDrain() : []"

// Where the bot stands in the meeting, read from the page: expired (nobody answered the knock), refused (Meet refused the knock), denied
// (the host said no, or there is no such meeting), removed, ended, lobby (waiting to be let in), in (let in), empty while the page says
// nothing of it yet. The words of a refusal and an end are checked before those of the lobby, which some of them leave on the page
const standingJS = `
(() => {
  const text = (document.body && document.body.innerText) || '';
  if (/No one responded to your request to join/i.test(text)) return 'expired';
  if (/You can['’]t join this video call/i.test(text)) return 'refused';
  if (/denied your request|Your request to join was denied|You were denied|weren['’]t allowed to join|not allowed to join|Ask to join again|Meeting not found|Invalid meeting|Meeting link expired|Can['’]t join the meeting/i.test(text)) return 'denied';
  if (/You['’]ve been removed from the meeting|You were removed from the meeting|removed you from the (?:meeting|call)/i.test(text)) return 'removed';
  if (/This meeting has ended|Meeting has ended|Meeting ended|Call ended/i.test(text)) return 'ended';
  if (/Asking to be let in|You['’]ll join the call when someone lets you in|Please wait until a meeting host brings you into the call|Waiting for the host to let you in|You['’]re in the waiting room/i.test(text) ||
      document.querySelector('[aria-label*="waiting room" i], [aria-label*="Asking to be let in" i]')) return 'lobby';
  if (document.querySelector('[data-participant-id], [data-self-name], button[aria-label*="Share screen" i], button[aria-label*="Present now" i]')) return 'in';
  if (window.__icebathMeetInstalled && document.querySelector('[role="region"][aria-label*="aption" i], div[jsname="YSxPC"], div[jsname="tgaKEf"]')) return 'in';
  if (document.querySelector('button[aria-label*="eave call" i]') && document.querySelector('[aria-label*="articipants" i]')) return 'in';
  return '';
})()
`

// Answers the notice Meet shows every joiner of a call another notetaker records, its own Join now, never its Leave: true when one was
// answered
const noticeJS = `
(() => {
  const dialogs = Array.from(document.querySelectorAll('[role="dialog"], [role="alertdialog"]'));
  for (const d of dialogs) {
    const t = d.innerText || '';
    if (!/will be shared with|taking notes|Gemini/i.test(t)) continue;
    const join = Array.from(d.querySelectorAll('button, [role="button"]')).find((b) => /^\s*Join now\s*$/i.test(b.innerText || ''));
    if (join) { join.click(); return true; }
  }
  return false;
})()
`

// Leaves the call: alpha's button, then the other ways Meet offers to leave, a dialog's own last
const leaveJS = `
(() => {
  const shown = (el) => { const r = el.getBoundingClientRect(); return r.width > 0 && r.height > 0; };
  const byCSS = ['button[aria-label="Leave call"]', 'button[aria-label*="eave call" i]', 'button[aria-label*="Leave" i]',
    '[role="toolbar"] button[aria-label*="Leave"]', 'button[aria-label*="Hang up" i]'];
  for (const css of byCSS) {
    const b = Array.from(document.querySelectorAll(css)).find(shown);
    if (b) { b.click(); return true; }
  }
  const words = /^\s*(Leave call|Leave meeting|Just leave the meeting|Hang up|Leave)\s*$/i;
  const b = Array.from(document.querySelectorAll('button, [role="button"]')).find((el) => shown(el) && words.test(el.innerText || ''));
  if (b) { b.click(); return true; }
  return false;
})()
`

// Opens the chat panel of the call when it is closed, and marks its composer and send button for the bot's own input: what it found
const chatJS = `
(() => {
  const shown = (el) => { const r = el.getBoundingClientRect(); const st = getComputedStyle(el); return r.width > 0 && r.height > 0 && st.visibility !== 'hidden'; };
  const label = (el) => ((el.getAttribute('aria-label') || el.getAttribute('data-tooltip') || el.getAttribute('title') || '') + '').toLowerCase();
  const icon = (el) => { for (const i of el.querySelectorAll('i')) { const t = (i.textContent || '').trim(); if (t) return t; } return ''; };
  for (const m of document.querySelectorAll('[data-icebath-chat], [data-icebath-send]')) {
    m.removeAttribute('data-icebath-chat');
    m.removeAttribute('data-icebath-send');
  }
  const fields = Array.from(document.querySelectorAll('textarea, [contenteditable="true"][role="textbox"], [contenteditable="true"]'))
    .filter((el) => shown(el) && el.getAttribute('name') !== 'g-recaptcha-response');
  const composer = fields.find((el) => /send|message/.test(label(el))) || (fields.length === 1 ? fields[0] : null);
  if (!composer) {
    const buttons = Array.from(document.querySelectorAll('button, [role="button"]'));
    const toggle = document.querySelector('button[data-panel-id="2"], [role="button"][data-panel-id="2"]') ||
      buttons.find((b) => ['chat', 'chat_bubble', 'chat_bubble_outline', 'forum'].includes(icon(b))) ||
      buttons.find((b) => b.hasAttribute('aria-pressed') && label(b).includes('chat'));
    if (toggle && toggle.getAttribute('aria-pressed') !== 'true') toggle.click();
    return { opened: !!toggle, composer: false, send: false };
  }
  composer.setAttribute('data-icebath-chat', '1');
  let send = null;
  for (let cur = composer.parentElement; cur && !send; cur = cur.parentElement) {
    const buttons = Array.from(cur.querySelectorAll('button, [role="button"]'));
    send = buttons.find((b) => icon(b) === 'send') || buttons.find((b) => /send/.test(label(b))) || null;
    if (cur === document.body) break;
  }
  if (send) send.setAttribute('data-icebath-send', '1');
  return { opened: true, composer: true, send: !!send };
})()
`

// The microphone of the page as a voice the bot feeds, put in before Meet's own scripts run: a stream of WebAudio that carries silence
// until the bot plays speech into it, PCM pieces as they stream or whole clips, stopped at once when a person speaks over it
const voiceJS = `
(() => {
  if (window.__icebathVoice) return;
  const AC = window.AudioContext || window.webkitAudioContext;
  if (!AC) return;
  let ctx = null, dest = null, gain = null, playing = [], until = 0;
  const ensure = () => {
    if (!ctx) {
      ctx = new AC({ sampleRate: 48000 });
      dest = ctx.createMediaStreamDestination();
      gain = ctx.createGain();
      gain.connect(dest);
      if (ctx.createConstantSource) {
        const hush = ctx.createConstantSource();
        const zero = ctx.createGain();
        zero.gain.value = 0;
        hush.connect(zero);
        zero.connect(dest);
        hush.start();
      }
    }
    if (ctx.state === 'suspended') ctx.resume();
    return ctx;
  };
  const play = (buffer) => {
    const c = ensure();
    const src = c.createBufferSource();
    src.buffer = buffer;
    src.connect(gain);
    const start = Math.max(c.currentTime + 0.05, until);
    src.start(start);
    until = start + buffer.duration;
    playing.push(src);
    src.onended = () => { playing = playing.filter((s) => s !== src); };
  };
  const bytes = (b64) => Uint8Array.from(atob(b64), (ch) => ch.charCodeAt(0));
  window.__icebathVoice = {
    pcm(rate, b64) {
      const c = ensure();
      const raw = bytes(b64);
      const n = raw.length >> 1;
      if (!n) return true;
      const buffer = c.createBuffer(1, n, rate);
      const out = buffer.getChannelData(0);
      const view = new DataView(raw.buffer);
      for (let i = 0; i < n; i++) out[i] = view.getInt16(i * 2, true) / 32768;
      play(buffer);
      return true;
    },
    async clip(b64) {
      const c = ensure();
      play(await c.decodeAudioData(bytes(b64).buffer));
      return true;
    },
    stop() {
      for (const s of playing) { try { s.stop(); } catch (e) {} }
      playing = [];
      until = ctx ? ctx.currentTime : 0;
      return true;
    },
    busy() { return !!ctx && (playing.length > 0 || until > ctx.currentTime); },
    stream() { ensure(); return dest.stream; },
  };
  const md = navigator.mediaDevices;
  if (!md || !md.getUserMedia) return;
  const real = md.getUserMedia.bind(md);
  md.getUserMedia = async (constraints) => {
    if (!constraints || !constraints.audio) return real(constraints);
    const out = new MediaStream(window.__icebathVoice.stream().getAudioTracks().map((t) => t.clone()));
    if (constraints.video) {
      try { (await real({ video: constraints.video })).getVideoTracks().forEach((t) => out.addTrack(t)); } catch (e) {}
    }
    return out;
  };
})();
`

// Finds the first element a locator names, by CSS or by its role and accessible name as alpha's resolver did, and runs one step on it:
// count, visible, point (where to click once it can be clicked) or fill (focused and selected for the text to go in)
const locatorJS = `(spec, op) => {
  const norm = (s) => (s || '').replace(/\s+/g, ' ').trim();
  const styleHidden = (el) => { const st = getComputedStyle(el); return st.visibility === 'hidden' || st.visibility === 'collapse'; };
  const boxed = (el) => { const r = el.getBoundingClientRect(); return r.width > 0 && r.height > 0; };
  const visible = (el) => boxed(el) && !styleHidden(el);
  const ariaHidden = (el) => { for (let e = el; e; e = e.parentElement) { if (e.getAttribute && e.getAttribute('aria-hidden') === 'true') return true; const st = getComputedStyle(e); if (st.display === 'none') return true; } return styleHidden(el); };
  const implicitRole = (el) => {
    const tag = el.tagName.toLowerCase();
    if (tag === 'button') return 'button';
    if (tag === 'input') { const t = (el.getAttribute('type') || 'text').toLowerCase(); if (['button', 'submit', 'reset', 'image'].includes(t)) return 'button'; if (t === 'checkbox') return 'checkbox'; if (t === 'radio') return 'radio'; return 'textbox'; }
    if (tag === 'a' && el.hasAttribute('href')) return 'link';
    if (tag === 'textarea') return 'textbox';
    if (tag === 'summary') return 'button';
    return '';
  };
  const roleOf = (el) => { const r = (el.getAttribute('role') || '').trim().split(/\s+/)[0]; return r || implicitRole(el); };
  const nameOf = (el) => {
    const by = el.getAttribute('aria-labelledby');
    if (by) { const t = by.split(/\s+/).map((id) => { const r = document.getElementById(id); return r ? r.textContent : ''; }).join(' '); if (norm(t)) return norm(t); }
    const label = el.getAttribute('aria-label');
    if (norm(label)) return norm(label);
    if (el.tagName === 'INPUT') { const t = (el.getAttribute('type') || '').toLowerCase(); if (['button', 'submit', 'reset'].includes(t)) return norm(el.value || (t === 'submit' ? 'Submit' : t === 'reset' ? 'Reset' : '')); if (t === 'image') return norm(el.getAttribute('alt') || ''); }
    const text = norm(el.innerText !== undefined ? el.innerText : el.textContent);
    if (text) return text;
    return norm(el.getAttribute('title') || '');
  };
  let els;
  if (spec.kind === 'css') els = Array.from(document.querySelectorAll(spec.css));
  else {
    const want = norm(spec.name);
    els = Array.from(document.querySelectorAll('*')).filter((el) => roleOf(el) === spec.role && !ariaHidden(el) && (() => {
      if (!spec.name) return true;
      const n = nameOf(el);
      return spec.exact ? n === want : n.toLowerCase().includes(want.toLowerCase());
    })());
  }
  const el = els[0];
  if (op === 'count') return els.length;
  if (!el) return op === 'visible' ? false : {ok: false, reason: 'no element'};
  if (op === 'visible') return visible(el);
  if (op === 'point') {
    if (!el.isConnected) return {ok: false, reason: 'detached'};
    el.scrollIntoView({block: 'center', inline: 'center', behavior: 'instant'});
    if (!visible(el)) return {ok: false, reason: 'not visible'};
    if (el.disabled || el.getAttribute('aria-disabled') === 'true') return {ok: false, reason: 'not enabled'};
    const r = el.getBoundingClientRect();
    const x = r.left + r.width / 2, y = r.top + r.height / 2;
    const hit = document.elementFromPoint(x, y);
    if (!hit || !(hit === el || el.contains(hit))) return {ok: false, reason: 'intercepted'};
    return {ok: true, x, y};
  }
  if (op === 'fill') {
    if (!visible(el)) return {ok: false, reason: 'not visible'};
    const tag = el.tagName;
    const editable = el.isContentEditable || ((tag === 'INPUT' || tag === 'TEXTAREA') && !el.disabled && !el.readOnly);
    if (!editable) return {ok: false, reason: 'not editable'};
    el.focus();
    if (tag === 'INPUT' || tag === 'TEXTAREA') el.select();
    else { const range = document.createRange(); range.selectNodeContents(el); const sel = window.getSelection(); sel.removeAllRanges(); sel.addRange(range); }
    return {ok: true};
  }
  return {ok: false, reason: 'unknown op ' + op};
}`

// The browser the bot drives says it is an ordinary Chrome, as alpha's did
const userAgent = "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/124.0.0.0 Safari/537.36"
