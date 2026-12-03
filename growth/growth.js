// growth.js — event tracker and <growth-funnel> report element.
// Served by growth.Mount at <group>/growth.js; every URL below is derived from this script's src.
(() => {
  if (window.growth) return;
  const script = document.currentScript;
  const base = new URL('.', script ? script.src : location.href);
  const OPT_OUT = 'growth_optout';
  const MAX_BATCH = 20;
  const store = (() => { try { localStorage.setItem('growth_probe', '1'); localStorage.removeItem('growth_probe'); return localStorage; } catch { return null; } })();
  const uuid = () => crypto.randomUUID ? crypto.randomUUID()
    : '10000000-1000-4000-8000-100000000000'.replace(/[018]/g, c => (c ^ crypto.getRandomValues(new Uint8Array(1))[0] & 15 >> c / 4).toString(16));

  // The server is the only cookie writer; here the cookie is only read.
  const UUID = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i;
  const cookieAnon = (document.cookie.match(/(?:^|;\s*)growth_anon=([^;]*)/) || [])[1];
  let anon = cookieAnon && UUID.test(cookieAnon) ? cookieAnon : store && store.getItem('growth_anon');
  if (!anon) anon = uuid();
  store && store.setItem('growth_anon', anon);

  // Handoff token: keep it for this tab session, strip it from the address bar.
  const session = (() => { try { return sessionStorage; } catch { return null; } })();
  try {
    const u = new URL(location.href);
    const gt = u.searchParams.get('gt');
    if (gt !== null) {
      if (gt && session) session.setItem('growth_gt', gt);
      u.searchParams.delete('gt');
      history.replaceState(history.state, '', u);
    }
  } catch {}

  let queue = [];
  let timer = 0;
  const optedOut = () => !!(store && store.getItem(OPT_OUT));

  function send(beacon) {
    clearTimeout(timer);
    timer = 0;
    if (!queue.length) return;
    const url = new URL('t', base);
    while (queue.length) {
      const gt = session && session.getItem('growth_gt');
      // A string body is sent as text/plain: no CORS preflight, allowed by sendBeacon.
      const body = JSON.stringify({ sent: Date.now(), gt: gt || undefined, events: queue.splice(0, MAX_BATCH) });
      if (gt) session.removeItem('growth_gt');
      if (!(beacon && navigator.sendBeacon && navigator.sendBeacon(url, body))) {
        fetch(url, { method: 'POST', body, keepalive: true, credentials: 'include' }).catch(() => {});
      }
    }
  }

  function externalRef() {
    try { const r = new URL(document.referrer); return r.host === location.host ? '' : document.referrer; } catch { return ''; }
  }

  const growth = {
    headers: {},
    track(name, props) {
      if (optedOut()) return;
      queue.push({
        eid: uuid(), name, anon, at: Date.now(), client: 'web',
        path: location.pathname + location.search, ref: externalRef(), props: props || undefined,
      });
      if (queue.length >= MAX_BATCH) send(false);
      else if (!timer) timer = setTimeout(() => send(false), 1000);
    },
    optOut() { store && store.setItem(OPT_OUT, '1'); queue = []; clearTimeout(timer); timer = 0; },
    optIn() { store && store.removeItem(OPT_OUT); },
  };
  window.growth = growth;
  // visibilitychange→hidden is the most reliable end-of-page signal; pagehide covers bfcache.
  document.addEventListener('visibilitychange', () => { if (document.visibilityState === 'hidden') send(true); });
  addEventListener('pagehide', () => send(true));

  // ---------- <growth-funnel funnel from to scope filter group> ----------
  const css = `
    :host { display: block; font: inherit; color: inherit; }
    :host([hidden]) { display: none; }
    .err { color: #b3261e; }
    .muted { opacity: .65; }
    .step { display: grid; grid-template-columns: minmax(8em, 14em) 1fr; gap: .25em 1em; align-items: center; margin: .35em 0; }
    .bar { height: 1.4em; background: color-mix(in srgb, currentColor 10%, transparent); border-radius: 3px; position: relative; }
    .fill { height: 100%; background: #3b6fd8; border-radius: 3px; min-width: 2px; }
    .stats { grid-column: 2; font-size: .85em; }
    .daily { display: flex; align-items: flex-end; gap: 2px; height: 48px; margin: 1em 0 .25em; }
    .day { flex: 1; background: color-mix(in srgb, #3b6fd8 35%, transparent); position: relative; min-height: 1px; }
    .day > i { position: absolute; bottom: 0; left: 0; right: 0; background: #3b6fd8; }
    table { border-collapse: collapse; margin-top: 1em; font-size: .9em; }
    th, td { padding: .2em .6em; text-align: right; border-bottom: 1px solid color-mix(in srgb, currentColor 15%, transparent); }
    th:first-child, td:first-child { text-align: left; }`;

  const pct = x => (x * 100).toFixed(1) + '%';
  const dur = s => s == null ? '—' : s < 90 ? s + 's' : s < 5400 ? Math.round(s / 60) + 'm' : s < 172800 ? (s / 3600).toFixed(1) + 'h' : (s / 86400).toFixed(1) + 'd';
  const el = (tag, attrs, ...kids) => {
    const e = document.createElement(tag);
    for (const [k, v] of Object.entries(attrs || {})) k === 'style' ? e.style.cssText = v : e.setAttribute(k, v);
    e.append(...kids);
    return e;
  };

  class GrowthFunnel extends HTMLElement {
    static observedAttributes = ['funnel', 'from', 'to', 'scope', 'filter', 'group'];
    #root;
    #out;
    #pending = false;
    #seq = 0;

    constructor() {
      super();
      this.#root = this.attachShadow({ mode: 'open' });
      this.#root.append(el('style', {}, css));
      this.#out = el('div', { 'aria-live': 'polite' });
      this.#root.append(this.#out);
    }

    connectedCallback() { this.#schedule(); }
    attributeChangedCallback(_, oldVal, newVal) { if (oldVal !== newVal) this.#schedule(); }

    // Batch several attribute changes into one request.
    #schedule() {
      if (this.#pending || !this.isConnected) return;
      this.#pending = true;
      queueMicrotask(() => { this.#pending = false; this.#load(); });
    }

    async #load() {
      const key = this.getAttribute('funnel');
      if (!key) return this.#show(el('p', { class: 'err' }, 'growth-funnel: missing funnel attribute'));
      const url = new URL('funnels/' + encodeURIComponent(key), base);
      for (const a of ['from', 'to', 'scope', 'filter', 'group']) {
        const v = this.getAttribute(a);
        if (v) url.searchParams.set(a, v);
      }
      const seq = ++this.#seq;
      this.#out.setAttribute('aria-busy', 'true');
      try {
        const res = await fetch(url, { credentials: 'include', headers: growth.headers });
        const data = await res.json().catch(() => ({}));
        if (seq !== this.#seq) return;
        if (!res.ok) throw new Error(data.error || res.status + ' ' + res.statusText);
        this.#show(this.#render(data));
      } catch (e) {
        if (seq === this.#seq) this.#show(el('p', { class: 'err' }, 'Could not load funnel: ' + e.message));
      } finally {
        if (seq === this.#seq) this.#out.setAttribute('aria-busy', 'false');
      }
    }

    #show(node) { this.#out.replaceChildren(node); }

    #render(r) {
      const first = r.steps[0]?.count || 0;
      const frag = el('div', { part: 'report' });
      for (const [i, s] of r.steps.entries()) {
        const w = first ? s.count / first : 0;
        frag.append(el('div', { class: 'step' },
          el('strong', {}, s.label),
          el('div', { class: 'bar', role: 'img', 'aria-label': `${s.label}: ${s.count}` },
            el('div', { class: 'fill', style: `width:${(w * 100).toFixed(2)}%` })),
          el('span', { class: 'stats muted' },
            `${s.count.toLocaleString()} · ${pct(s.rateFromFirst)} of first` +
            (i ? ` · ${pct(s.rateFromPrev)} of previous · median ${dur(s.medianSecFromPrev)}` : ''))));
      }
      if (r.value) frag.append(el('p', {}, 'Value: ' + r.value.toLocaleString()));

      const peak = Math.max(1, ...r.daily.map(d => d.entered));
      const strip = el('div', { class: 'daily', role: 'img', 'aria-label': 'Entered and completed per day' });
      for (const d of r.daily) {
        const bar = el('div', { class: 'day', title: `${d.date}: ${d.entered} entered, ${d.completed} completed`, style: `height:${d.entered / peak * 100}%` },
          el('i', { style: `height:${d.entered ? d.completed / d.entered * 100 : 0}%` }));
        strip.append(bar);
      }
      if (r.daily.length) frag.append(strip, el('div', { class: 'muted' }, `${r.daily[0].date} – ${r.daily.at(-1).date} (UTC, by entry day)`));

      if (r.groups.length) {
        const head = el('tr', {}, el('th', {}, this.getAttribute('group') || ''), ...r.steps.map(s => el('th', {}, s.label)), el('th', {}, 'Conv.'));
        const rows = r.groups.map(g => el('tr', {}, el('td', {}, g.key), ...g.steps.map(c => el('td', {}, c.toLocaleString())),
          el('td', {}, g.steps[0] ? pct(g.steps.at(-1) / g.steps[0]) : '—')));
        frag.append(el('table', {}, el('thead', {}, head), el('tbody', {}, ...rows)));
      }
      return frag;
    }
  }
  customElements.define('growth-funnel', GrowthFunnel);
})();
