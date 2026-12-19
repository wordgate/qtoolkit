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

  // Only what the server keeps leaves the browser: the path plus utm_* (never the rest of the
  // query, which may hold login or invite tokens), and the referrer's origin (never its path).
  function pagePath() {
    const q = new URLSearchParams();
    for (const [k, v] of new URLSearchParams(location.search)) if (k.startsWith('utm_')) q.append(k, v);
    const qs = q.toString();
    return location.pathname + (qs ? '?' + qs : '');
  }
  function externalRef() {
    try { const r = new URL(document.referrer); return r.host === location.host ? '' : r.origin + '/'; } catch { return ''; }
  }

  const growth = {
    headers: {},
    track(name, props) {
      if (optedOut()) return;
      queue.push({
        eid: uuid(), name, anon, at: Date.now(), client: 'web',
        path: pagePath(), ref: externalRef(), props: props || undefined,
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
  // Charts use the vendored Apache ECharts bundle, loaded on first use so tracking-only
  // pages never download it. Without it the element still shows the numbers and tables.
  const ECHARTS = 'echarts-6.1.0-common.min.js';
  let echartsP = null;
  const loadECharts = () => echartsP || (echartsP = new Promise((resolve, reject) => {
    if (window.echarts) return resolve(window.echarts);
    const s = document.createElement('script');
    s.src = new URL(ECHARTS, base);
    s.onload = () => window.echarts ? resolve(window.echarts) : reject(new Error('no echarts'));
    s.onerror = () => { echartsP = null; reject(new Error('chart library failed to load')); };
    document.head.append(s);
  }));

  // Colors are CSS custom properties, settable on the element or any ancestor:
  // --growth-bg, --growth-border, --growth-text, --growth-muted, --growth-grid,
  // --growth-color, --growth-color-2, --growth-track. The defaults below (palette validated
  // with the dataviz checker, light and dark) apply when one is unset; the charts read the
  // resolved values, so CSS is the single source.
  const dark = matchMedia('(prefers-color-scheme: dark)');
  const VARS = ['bg', 'border', 'text', 'muted', 'grid', 'c1', 'c2', 'track'];

  const css = `
    :host { display: block; font: 14px/1.4 system-ui, -apple-system, "Segoe UI", sans-serif; color: var(--_text);
      --_bg: var(--growth-bg, #fff); --_border: var(--growth-border, #e7e7e7); --_text: var(--growth-text, #191919);
      --_muted: var(--growth-muted, #666); --_grid: var(--growth-grid, #e7e7e7); --_c1: var(--growth-color, #257de0);
      --_c2: var(--growth-color-2, #f47230); --_track: var(--growth-track, #e6f0fc); }
    @media (prefers-color-scheme: dark) { :host {
      --_bg: var(--growth-bg, #191919); --_border: var(--growth-border, #303030); --_text: var(--growth-text, #efefef);
      --_muted: var(--growth-muted, #9c9c9c); --_grid: var(--growth-grid, #303030); --_c1: var(--growth-color, #338ced);
      --_c2: var(--growth-color-2, #e76624); --_track: var(--growth-track, #1c2a3d); } }
    :host([hidden]) { display: none; }
    [aria-busy=true] > * { opacity: .5; transition: opacity .2s; }
    .err { color: #dc3c3d; }
    .muted { color: var(--_muted); }
    .kpis { display: grid; grid-template-columns: repeat(auto-fit, minmax(9rem, 1fr)); gap: .75rem; margin-bottom: .75rem; }
    .kpi, figure { background: var(--_bg); border: 1px solid var(--_border); border-radius: 10px; }
    .kpi { padding: .75rem 1rem; }
    .kpi span { display: block; font-size: .8rem; color: var(--_muted); }
    .kpi b { display: block; font-size: 1.75rem; font-weight: 600; margin-top: .15rem; }
    figure { margin: 0 0 .75rem; padding: .75rem 1rem; }
    figcaption { font-weight: 600; margin-bottom: .25rem; }
    figcaption small { font-weight: 400; color: var(--_muted); margin-left: .5rem; }
    .chart { width: 100%; }
    details { margin-top: .25rem; font-size: .85rem; }
    summary { cursor: pointer; color: var(--_muted); }
    table { border-collapse: collapse; margin-top: .5rem; width: 100%; font-variant-numeric: tabular-nums; }
    th, td { padding: .3rem .6rem; text-align: right; border-bottom: 1px solid var(--_border); }
    th { font-weight: 600; color: var(--_muted); }
    th:first-child, td:first-child { text-align: left; }`;

  const pct = x => (x * 100).toFixed(1) + '%';
  const num = n => n.toLocaleString();
  const dur = s => s == null ? '—' : s < 90 ? s + 's' : s < 5400 ? Math.round(s / 60) + 'm' : s < 172800 ? (s / 3600).toFixed(1) + 'h' : (s / 86400).toFixed(1) + 'd';
  // Labels are visitor-controlled (utm_source, props.*): escape before any HTML tooltip.
  const esc = s => String(s).replace(/[&<>"']/g, c => '&#' + c.charCodeAt(0) + ';');
  const el = (tag, attrs, ...kids) => {
    const e = document.createElement(tag);
    for (const [k, v] of Object.entries(attrs || {})) k === 'style' ? e.style.cssText = v : e.setAttribute(k, v);
    e.append(...kids);
    return e;
  };
  const table = (head, rows) => el('table', {}, el('thead', {}, el('tr', {}, ...head.map(h => el('th', {}, h)))),
    el('tbody', {}, ...rows.map(r => el('tr', {}, ...r.map(c => el('td', {}, c))))));
  const figure = (title, note, ...kids) => el('figure', {}, el('figcaption', {}, title, note ? el('small', {}, note) : ''), ...kids);

  class GrowthFunnel extends HTMLElement {
    // No class fields or #private members: Chrome 80 must parse this file (they need ES2022).
    static get observedAttributes() { return ['funnel', 'from', 'to', 'scope', 'filter', 'group', 'show']; }

    constructor() {
      super();
      this._pending = false;
      this._seq = 0;
      this._charts = [];
      this._last = null;
      this._resize = new ResizeObserver(() => this._charts.forEach(c => c.resize()));
      this._redraw = () => this._last && this._draw(this._last);
      const root = this.attachShadow({ mode: 'open' });
      this._out = el('div', { 'aria-live': 'polite' });
      root.append(el('style', {}, css), this._out);
    }

    connectedCallback() {
      this._resize.observe(this);
      dark.addEventListener('change', this._redraw);
      this._schedule();
    }
    disconnectedCallback() {
      this._resize.disconnect();
      dark.removeEventListener('change', this._redraw);
      this._dispose();
    }
    attributeChangedCallback(name, oldVal, newVal) {
      if (oldVal === newVal) return;
      if (name === 'show') this._redraw(); // display only: redraw, no refetch
      else this._schedule();
    }

    // Batch several attribute changes into one request.
    _schedule() {
      if (this._pending || !this.isConnected) return;
      this._pending = true;
      queueMicrotask(() => { this._pending = false; this._load(); });
    }

    async _load() {
      const key = this.getAttribute('funnel');
      if (!key) return this._show(el('p', { class: 'err' }, 'growth-funnel: missing funnel attribute'));
      const url = new URL('funnels/' + encodeURIComponent(key), base);
      for (const a of ['from', 'to', 'scope', 'filter', 'group']) {
        const v = this.getAttribute(a);
        if (v) url.searchParams.set(a, v);
      }
      const seq = ++this._seq;
      this._out.setAttribute('aria-busy', 'true'); // the previous render stays, dimmed
      try {
        const [res, ec] = await Promise.all([
          fetch(url, { credentials: 'include', headers: growth.headers }),
          loadECharts().catch(() => null),
        ]);
        const data = await res.json().catch(() => ({}));
        if (seq !== this._seq) return;
        if (!res.ok) throw new Error(data.error || res.status + ' ' + res.statusText);
        this._last = { r: data, ec };
        this._draw(this._last);
      } catch (e) {
        if (seq === this._seq) this._show(el('p', { class: 'err' }, 'Could not load funnel: ' + e.message));
      } finally {
        if (seq === this._seq) this._out.setAttribute('aria-busy', 'false');
      }
    }

    _dispose() { this._charts.forEach(c => c.dispose()); this._charts = []; }
    _show(node) { this._dispose(); this._out.textContent = ''; this._out.append(node); }

    _draw({ r, ec }) {
      const cs = getComputedStyle(this);
      const t = Object.fromEntries(VARS.map(k => [k, cs.getPropertyValue('--_' + k).trim()]));
      // show="totals funnel daily groups" (any subset, any order of words); absent = all.
      const shown = (this.getAttribute('show') || 'totals funnel daily groups').split(/\s+/);
      const on = part => shown.includes(part);
      const steps = r.steps || [], daily = r.daily || [], groups = r.groups || [];
      const first = steps[0]?.count || 0, last = steps[steps.length - 1];
      const frag = el('div', { part: 'report' });
      const plots = []; // [container, option] pairs, initialised once in the DOM

      const kpi = (label, value) => el('div', { class: 'kpi' }, el('span', {}, label), el('b', {}, value));
      if (on('totals')) frag.append(el('div', { class: 'kpis' },
        kpi('Entered', num(first)),
        kpi('Completed', num(last?.count || 0)),
        kpi('Conversion', first ? pct(last.rateFromFirst) : '—'),
        ...(r.value ? [kpi('Value', num(r.value))] : [])));

      const common = {
        animationDuration: 300,
        textStyle: { fontFamily: 'system-ui, -apple-system, "Segoe UI", sans-serif', color: t.muted },
        tooltip: { backgroundColor: t.bg, borderColor: t.grid, textStyle: { color: t.text }, confine: true },
      };
      const plot = (height, option) => {
        const div = el('div', { class: 'chart', style: `height:${height}px` });
        plots.push([div, { ...common, ...option, tooltip: { ...common.tooltip, ...option.tooltip } }]);
        return div;
      };

      // Steps: one horizontal bar per step on a track of the whole entry count.
      const stepTable = table(['Step', 'People', 'Of first', 'Of previous', 'Median from previous'],
        steps.map((s, i) => [s.label, num(s.count), pct(s.rateFromFirst), i ? pct(s.rateFromPrev) : '—', dur(s.medianSecFromPrev)]));
      if (on('funnel')) frag.append(figure('Steps', 'people who reached each step', ec && steps.length ? plot(steps.length * 48 + 24, {
        grid: { left: 8, right: 120, top: 8, bottom: 8, containLabel: true },
        xAxis: { type: 'value', max: Math.max(first, 1), show: false },
        yAxis: { type: 'category', inverse: true, data: steps.map(s => s.label), axisLine: { show: false }, axisTick: { show: false },
                 axisLabel: { color: t.text, fontSize: 13, width: 160, overflow: 'truncate' } },
        tooltip: { trigger: 'item', formatter: p => {
          const s = steps[p.dataIndex];
          return `<b>${num(s.count)}</b> ${esc(s.label)}<br>${pct(s.rateFromFirst)} of first` +
            (p.dataIndex ? `<br>${pct(s.rateFromPrev)} of previous · median ${dur(s.medianSecFromPrev)}` : '');
        } },
        series: [{ type: 'bar', data: steps.map(s => s.count), barWidth: 24, itemStyle: { color: t.c1, borderRadius: [0, 4, 4, 0] },
                   showBackground: true, backgroundStyle: { color: t.track, borderRadius: 4 },
                   label: { show: true, position: 'right', color: t.text, formatter: p => `${num(p.value)}  ${pct(steps[p.dataIndex].rateFromFirst)}` },
                   emphasis: { itemStyle: { opacity: .85 } } }],
      }) : '', el('details', ec ? {} : { open: '' }, el('summary', {}, 'Table'), stepTable)));

      // Daily: entered vs completed by entry day.
      if (on('daily') && daily.length) {
        const range = `${daily[0].date} – ${daily[daily.length - 1].date}, UTC, by entry day`;
        const dots = daily.length <= 14;
        frag.append(figure('Per day', range, ec ? plot(240, {
          color: [t.c1, t.c2],
          legend: { top: 0, right: 0, icon: 'roundRect', itemWidth: 14, itemHeight: 3, textStyle: { color: t.muted } },
          grid: { left: 8, right: 16, top: 32, bottom: 8, containLabel: true },
          tooltip: { trigger: 'axis', axisPointer: { type: 'line', lineStyle: { color: t.grid } } },
          xAxis: { type: 'category', boundaryGap: false, data: daily.map(d => d.date.slice(5)),
                   axisLine: { lineStyle: { color: t.grid } }, axisTick: { show: false }, axisLabel: { color: t.muted, hideOverlap: true } },
          yAxis: { type: 'value', minInterval: 1, splitLine: { lineStyle: { color: t.grid } }, axisLabel: { color: t.muted } },
          series: [
            { name: 'Entered', type: 'line', data: daily.map(d => d.entered), showSymbol: dots, symbolSize: 8, lineStyle: { width: 2 },
              areaStyle: { opacity: .1 }, itemStyle: { borderColor: t.bg, borderWidth: 2 } },
            { name: 'Completed', type: 'line', data: daily.map(d => d.completed), showSymbol: dots, symbolSize: 8, lineStyle: { width: 2 },
              itemStyle: { borderColor: t.bg, borderWidth: 2 } },
          ],
        }) : '', el('details', ec ? {} : { open: '' }, el('summary', {}, 'Table'),
          table(['Day', 'Entered', 'Completed'], daily.map(d => [d.date, num(d.entered), num(d.completed)])))));
      }

      // Groups: conversion per group, ranked; the table keeps every count.
      if (on('groups') && groups.length) {
        const name = this.getAttribute('group') || 'group';
        const conv = g => g.steps[0] ? g.steps[g.steps.length - 1] / g.steps[0] : 0;
        const ranked = [...groups].sort((a, b) => conv(b) - conv(a) || b.steps[0] - a.steps[0]).slice(0, 15);
        frag.append(figure('Conversion by ' + name, groups.length > 15 ? 'top 15 by conversion' : '', ec ? plot(ranked.length * 34 + 16, {
          grid: { left: 8, right: 110, top: 8, bottom: 8, containLabel: true },
          xAxis: { type: 'value', max: 1, show: false },
          yAxis: { type: 'category', inverse: true, data: ranked.map(g => g.key), axisLine: { show: false }, axisTick: { show: false },
                   axisLabel: { color: t.text, width: 160, overflow: 'truncate' } },
          tooltip: { trigger: 'item', formatter: p => {
            const g = ranked[p.dataIndex];
            return `<b>${pct(conv(g))}</b> ${esc(g.key)}<br>${num(g.steps[g.steps.length - 1])} of ${num(g.steps[0])} completed`;
          } },
          series: [{ type: 'bar', data: ranked.map(conv), barWidth: 18, itemStyle: { color: t.c1, borderRadius: [0, 4, 4, 0] },
                     showBackground: true, backgroundStyle: { color: t.track, borderRadius: 4 },
                     label: { show: true, position: 'right', color: t.text,
                              formatter: p => `${pct(p.value)}  (${num(ranked[p.dataIndex].steps[0])})` } }],
        }) : '', table([name, ...steps.map(s => s.label), 'Conv.'],
          groups.map(g => [g.key, ...g.steps.map(num), g.steps[0] ? pct(conv(g)) : '—']))));
      }

      if (!first) frag.append(el('p', { class: 'muted' }, 'Nobody entered this funnel in the range.'));
      this._show(frag);
      for (const [div, option] of plots) {
        const chart = ec.init(div, null, { renderer: 'canvas' });
        chart.setOption(option);
        this._charts.push(chart);
      }
    }
  }
  customElements.define('growth-funnel', GrowthFunnel);
})();
