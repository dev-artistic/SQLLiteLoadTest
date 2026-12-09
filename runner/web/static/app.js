'use strict';
// NoSQL Load Test UI. Plain JS, no dependencies (CSP: script-src 'self').

const $ = (s, el = document) => el.querySelector(s);
const $$ = (s, el = document) => [...el.querySelectorAll(s)];
const SVGNS = 'http://www.w3.org/2000/svg';

let ENV = null;
let source = null;
let activeRun = null;

// ------------------------------------------------------------------ helpers

function el(tag, attrs = {}, ...kids) {
  const e = document.createElement(tag);
  for (const [k, v] of Object.entries(attrs)) {
    if (v == null) continue;
    if (k === 'class') e.className = v;
    else if (k === 'text') e.textContent = v;
    else e.setAttribute(k, v);
  }
  for (const k of kids.flat()) if (k != null) e.append(k instanceof Node ? k : document.createTextNode(String(k)));
  return e;
}
function svg(tag, attrs = {}) {
  const e = document.createElementNS(SVGNS, tag);
  for (const [k, v] of Object.entries(attrs)) e.setAttribute(k, v);
  return e;
}
const fmt = (n, d = 0) => (n == null || Number.isNaN(n) ? '–' : Number(n).toLocaleString(undefined, { minimumFractionDigits: d, maximumFractionDigits: d }));
const fmtMs = (n) => (n == null ? '–' : n < 1 ? fmt(n, 3) : n < 100 ? fmt(n, 2) : fmt(n, 0));
const fmtBytes = (b) => {
  if (b == null) return '–';
  const u = ['B', 'KiB', 'MiB', 'GiB'];
  let i = 0; let v = b;
  while (Math.abs(v) >= 1024 && i < u.length - 1) { v /= 1024; i++; }
  return `${fmt(v, i ? 1 : 0)} ${u[i]}`;
};
async function api(path, opts = {}) {
  const r = await fetch(path, { headers: { 'Content-Type': 'application/json' }, ...opts });
  let body = null;
  try { body = await r.json(); } catch { /* empty */ }
  return { ok: r.ok, status: r.status, body };
}

// ------------------------------------------------------------------ environment

async function loadEnv() {
  const { ok, body } = await api('/api/env');
  if (!ok) { $('#env').textContent = 'Could not load environment'; return; }
  ENV = body;
  const a = ENV.allocation;
  const pills = [
    el('span', { class: 'pill' }, `${fmt(a.alloc_cpus, a.alloc_cpus % 1 ? 2 : 0)} CPUs · ${fmtBytes(a.alloc_mem_bytes)}`),
    el('span', { class: 'pill', title: 'Cores: Valkey / load generator / backend' },
      `cores V:${a.valkey_cpus.join(',')} L:${a.runner_cpus.join(',')} B:${a.backend_cpus.join(',')}`),
    el('span', { class: ENV.limits_mode === 'cgroup' ? 'pill' : 'pill warn', title: ENV.limits_note || '' },
      ENV.limits_mode === 'cgroup' ? 'limits: cgroup (kernel-enforced)' : 'limits: affinity + watchdog'),
    el('span', { class: 'pill' }, `Valkey ${ENV.versions.valkey_server || '?'}`),
  ];
  for (const w of a.warnings || []) pills.push(el('span', { class: 'pill warn', title: w }, '⚠ ' + w.split(':')[0]));
  $('#env').replaceChildren(...pills);

  const seg = $('#backend-seg');
  seg.replaceChildren(...ENV.backends.map((b, i) => el('label', { title: b.available ? b.label : `${b.label}: not available` },
    el('input', { type: 'radio', name: 'backend', value: b.name, ...(b.available ? {} : { disabled: '' }), ...(i === 0 && b.available ? { checked: '' } : {}) }),
    el('span', {}, b.name === 'express' ? 'Express' : b.name === 'go' ? 'Go' : 'Rust'))));
  if (!$('input[name=backend]:checked')) { const f = $('input[name=backend]:not([disabled])'); if (f) f.checked = true; }

  const cpu = $('#cpu_limit');
  cpu.max = ENV.max_cpu_limit;
  cpu.step = ENV.fractional_cpu ? '0.1' : '1';
  cpu.min = ENV.fractional_cpu ? '0.1' : '1';
  cpu.value = Math.min(Number(cpu.value) || 1, ENV.max_cpu_limit) || ENV.max_cpu_limit;
  $('#cpu-hint').textContent = `Max ${ENV.max_cpu_limit} (≤ 80% of allocation${ENV.fractional_cpu ? '' : ', whole cores'})`;
  const mem = $('#mem_limit_mib');
  mem.max = ENV.max_mem_mib;
  mem.value = Math.min(Number(mem.value) || 256, ENV.max_mem_mib);
  $('#mem-hint').textContent = `Max ${fmt(ENV.max_mem_mib)} MiB (≤ 80%)`;
  updateModeHint();
}

function updateModeHint() {
  const mode = $('input[name=mode]:checked').value;
  const cpu = Number($('#cpu_limit').value) || 1;
  const n = mode === 'multi' ? Math.ceil(cpu) : 1;
  const be = ($('input[name=backend]:checked') || {}).value;
  const how = { go: `GOMAXPROCS=${n}`, rust: n > 1 || mode === 'multi' ? `tokio multi_thread, ${n} workers` : 'tokio current_thread', express: mode === 'multi' ? `cluster, ${n} workers` : 'one process' }[be] || '';
  $('#mode-hint').textContent = `${n} thread(s), ${n} Valkey connection(s)${how ? ' · ' + how : ''}`;
}

async function loadDB() {
  const { ok, body } = await api('/api/db');
  const dl = $('#db-stats');
  if (!ok) { dl.replaceChildren(el('dt', {}, 'Status'), el('dd', {}, 'unavailable')); return; }
  dl.replaceChildren(
    el('dt', {}, 'Item keys'), el('dd', {}, fmt(body.item_keys)),
    el('dt', {}, 'items:count'), el('dd', {}, fmt(body.items_count)),
    el('dt', {}, 'Used memory'), el('dd', {}, fmtBytes(body.used_memory)),
  );
}

// ------------------------------------------------------------------ form

function readForm() {
  const f = $('#run-form');
  const v = (n) => f.elements[n].value;
  return {
    backend: ($('input[name=backend]:checked') || {}).value || '',
    mode: $('input[name=mode]:checked').value,
    cpu_limit: Number(v('cpu_limit')),
    mem_limit_mib: Number(v('mem_limit_mib')),
    writes: Number(v('writes')) || 0,
    reads: Number(v('reads')) || 0,
    read_hit_pct: Number(v('read_hit_pct')),
    concurrency: Number(v('concurrency')),
    payload_bytes: Number(v('payload_bytes')),
  };
}

function validate(r) {
  const e = {};
  if (!r.backend) e.backend = 'Choose a backend';
  if (!(r.cpu_limit > 0) || r.cpu_limit > ENV.max_cpu_limit) e.cpu_limit = `CPU must be between ${ENV.fractional_cpu ? 0.1 : 1} and ${ENV.max_cpu_limit} cores (≤ 80% of allocation)`;
  else if (!ENV.fractional_cpu && !Number.isInteger(r.cpu_limit)) e.cpu_limit = 'Whole cores only in affinity mode';
  if (!(r.mem_limit_mib >= 16) || r.mem_limit_mib > ENV.max_mem_mib) e.mem_limit_mib = `Memory must be between 16 and ${ENV.max_mem_mib} MiB (≤ 80% of allocation)`;
  if (r.writes < 0 || r.reads < 0 || !Number.isInteger(r.writes) || !Number.isInteger(r.reads) || r.writes + r.reads === 0) e.ops = 'Enter writes and/or reads (whole numbers, at least one operation)';
  else if (r.writes + r.reads > ENV.input_limits.max_ops) e.ops = `Writes + reads must be at most ${fmt(ENV.input_limits.max_ops)}`;
  if (!(r.concurrency >= 1 && r.concurrency <= ENV.input_limits.max_concurrency)) e.concurrency = `Concurrency must be 1–${ENV.input_limits.max_concurrency}`;
  return e;
}

function showErrors(errs) {
  for (const s of $$('.err')) s.textContent = errs[s.dataset.for] || '';
  for (const i of $$('#run-form input')) i.classList.toggle('invalid', !!errs[i.name]);
}

async function submit(ev) {
  ev.preventDefault();
  const req = readForm();
  const errs = validate(req);
  showErrors(errs);
  if (Object.keys(errs).length) return;
  $('#execute').disabled = true;
  const { status, body } = await api('/api/runs', { method: 'POST', body: JSON.stringify(req) });
  if (status === 202) { attach(body.run_id); return; }
  $('#execute').disabled = false;
  if (status === 400 && body && body.fields) showErrors(body.fields);
  else showErrors({ _form: (body && body.error) || `Request failed (${status})` });
}

// ------------------------------------------------------------------ live run

function setRunning(running) {
  $('#execute').disabled = running;
  $('#abort').hidden = !running;
  $('#clear').disabled = running;
  $('#progress-card').hidden = !running;
}

const PHASES = {
  queued: 'Queued', sampling_ids: 'Sampling existing ids', starting_backend: 'Starting backend',
  warmup: 'Warm-up (discarded)', cleanup_warmup: 'Removing warm-up items', measuring: 'Measuring', finishing: 'Collecting results', done: 'Done',
};

function attach(runId) {
  activeRun = runId;
  setRunning(true);
  $('#run-id').textContent = runId;
  if (source) source.close();
  source = new EventSource(`/api/runs/${encodeURIComponent(runId)}/events`);
  source.addEventListener('state', (e) => {
    const s = JSON.parse(e.data);
    $('#phase').textContent = PHASES[s.phase] || s.phase;
    const pct = s.total ? Math.min(100, (100 * s.done) / s.total) : 0;
    $('#bar-fill').style.width = `${pct}%`;
    $('#live-done').textContent = `${fmt(s.done)} / ${fmt(s.total)}`;
    $('#live-rate').textContent = fmt(s.ops_per_sec);
    $('#live-cpu').textContent = fmt(s.cpu_pct, 1);
    $('#live-mem').textContent = fmt(s.mem_mib, 1);
    $('#live-elapsed').textContent = fmt(s.elapsed_s, 1);
  });
  source.addEventListener('summary', (e) => {
    source.close(); source = null; activeRun = null;
    setRunning(false);
    renderSummary(JSON.parse(e.data));
    loadHistory(); loadDB();
  });
  source.onerror = () => {
    // Connection lost: poll the summary once the run is finished.
    if (!activeRun) return;
    setTimeout(async () => {
      const { ok, body } = await api(`/api/runs/${encodeURIComponent(runId)}`);
      if (ok && body && body.schema_version) { source && source.close(); source = null; activeRun = null; setRunning(false); renderSummary(body); loadHistory(); loadDB(); }
    }, 1500);
  };
}

async function abortRun() {
  if (!activeRun) return;
  $('#abort').disabled = true;
  await api(`/api/runs/${encodeURIComponent(activeRun)}/abort`, { method: 'POST' });
  $('#abort').disabled = false;
}

async function clearDB() {
  if (!confirm('Empty the database? Every key is unlinked (FLUSHDB ASYNC).')) return;
  const { ok, body } = await api('/api/clear', { method: 'POST' });
  if (!ok) alert((body && body.error) || 'Clear failed');
  loadDB();
}

// ------------------------------------------------------------------ results

const STATUS_LABEL = { completed: 'Completed', failed: 'Failed', aborted: 'Aborted', mem_cap_exceeded: 'Memory cap exceeded' };

function renderSummary(s) {
  const card = $('#result-card');
  card.hidden = false;
  const r = s.request;
  $('#result-title').textContent = `${labelOf(r.backend)} · ${r.mode} · ${r.cpu_limit} CPU · ${fmt(r.mem_limit_mib)} MiB · ${s.config.limits_mode}`;
  const st = $('#result-status');
  st.className = `badge ${s.status}`;
  st.textContent = STATUS_LABEL[s.status] || s.status;
  const em = $('#result-error');
  em.hidden = !s.error; em.textContent = s.error || '';
  $('#result-warnings').replaceChildren(...(s.warnings || []).map((w) => el('li', {}, w)));
  $('#result-path').textContent = `results/${s.run_id}/ (summary.json, timeseries.csv, env.json)`;

  const W = s.writes; const R = s.reads;
  const tiles = [
    ['Throughput', `${fmt(s.run.ops_per_sec)} ops/s`, `${fmt(s.run.completed_ops)} ops in ${fmt(s.run.wall_ms / 1000, 2)} s`],
    W && ['Write p99', `${fmtMs(W.latency_ms.p99)} ms`, `p50 ${fmtMs(W.latency_ms.p50)} ms`],
    R && ['Read p99', `${fmtMs(R.latency_ms.p99)} ms`, `p50 ${fmtMs(R.latency_ms.p50)} ms`],
    ['CPU time', `${fmt(s.cpu.total_sec, 2)} s`, `avg ${fmt(s.cpu.avg_pct_of_limit, 1)}% of cap`],
    ['Peak memory', `${fmt(s.memory.peak_mib, 1)} MiB`, `cap ${fmt(s.memory.limit_mib)} MiB`],
    ['Errors', `${fmt(s.run.error_rate * 100, 2)}%`, `${fmt(s.run.errors)} err · ${fmt(s.run.timeouts)} timeout`],
    R && ['Read hits', `${fmt(R.actual_hit_pct, 1)}%`, `${fmt(R.hits)} db · ${fmt(R.mocks)} mock`],
    ['Efficiency', `${fmt(s.efficiency.ops_per_cpu_sec)} ops/CPU·s`, `startup ${fmt(s.startup_ms, 0)} ms`],
  ].filter(Boolean);
  $('#tiles').replaceChildren(...tiles.map(([k, v, sub]) => el('div', { class: 'tile' }, el('span', { class: 'k' }, k), el('span', { class: 'v' }, v), el('span', { class: 'sub2' }, sub))));

  const ts = s.timeseries || [];
  const charts = [];
  if (ts.length) {
    const series = [];
    if (W) series.push({ name: 'writes/s', c: 1, values: ts.map((p) => p.write_ops) });
    if (R) series.push({ name: 'reads/s', c: 2, values: ts.map((p) => p.read_ops) });
    charts.push(lineChart('Throughput (ops/s)', ts, series));
    charts.push(lineChart('p99 latency (ms)', ts, [{ name: 'p99', c: 4, values: ts.map((p) => p.p99_ms) }]));
    charts.push(lineChart('CPU (% of cap)', ts, [{ name: 'cpu', c: 3, values: ts.map((p) => p.cpu_pct) }], 100));
    charts.push(lineChart('Memory (MiB)', ts, [{ name: 'memory', c: 1, values: ts.map((p) => p.mem_mib) }], s.memory.limit_mib));
  }
  const hs = [];
  if (W && W.histogram) hs.push({ name: 'writes', c: 1, h: W.histogram });
  if (R && R.histogram) hs.push({ name: 'reads', c: 2, h: R.histogram });
  if (hs.length) charts.push(histChart('Latency distribution', hs));
  $('#charts').replaceChildren(...charts);

  const lat = (o) => o && [
    ['Requested', fmt(o.requested)], ['Completed', fmt(o.completed)], ['Success', fmt(o.success)],
    ['Errors / timeouts', `${fmt(o.errors)} / ${fmt(o.timeouts)}`], ['Ops/s', fmt(o.ops_per_sec, 1)],
    ...['min', 'mean', 'p50', 'p90', 'p95', 'p99', 'p999', 'max'].map((k) => [`${k === 'p999' ? 'p99.9' : k} (ms)`, fmtMs(o.latency_ms[k])]),
    ...Object.entries(o.status_counts || {}).map(([k, v]) => [`status ${k}`, fmt(v)]),
  ];
  const v = s.valkey;
  const tables = [
    kvTable('Writes', lat(W)),
    kvTable('Reads', R && [...lat(R), ['Requested hit %', fmt(R.requested_hit_pct, 0)], ['Actual hit %', fmt(R.actual_hit_pct, 2)], ['DB hits', fmt(R.hits)], ['Mock responses', fmt(R.mocks)]]),
    kvTable('Backend CPU', [
      ['User / system (s)', `${fmt(s.cpu.user_sec, 3)} / ${fmt(s.cpu.system_sec, 3)}`], ['Total (s)', fmt(s.cpu.total_sec, 3)],
      ['Avg % of cap', fmt(s.cpu.avg_pct_of_limit, 1)], ['Peak % of cap (1 s)', fmt(s.cpu.peak_pct_of_limit, 1)],
      ...(s.cpu.throttled_periods != null ? [['Throttled periods', fmt(s.cpu.throttled_periods)], ['Throttled (ms)', fmt(s.cpu.throttled_ms, 1)]] : [['Throttling', 'n/a (affinity mode)']]),
      ['Cores', s.config.backend_cpus.join(', ')], ['Threads / connections', `${s.config.threads} / ${s.config.valkey_connections}`],
    ]),
    kvTable('Backend memory', [
      ['Peak (MiB)', fmt(s.memory.peak_mib, 1)], ['Average (MiB)', fmt(s.memory.avg_mib, 1)], ['Cap (MiB)', fmt(s.memory.limit_mib)],
      ['Cap kills', fmt(s.memory.cap_kills)], ['Max threads', fmt(s.memory.max_threads)], ['Max processes', fmt(s.memory.max_procs)],
      ['Startup (ms)', fmt(s.startup_ms, 1)], ['Artifact size', fmtBytes(s.artifact_bytes)],
    ]),
    kvTable('Valkey', v && v.after && v.after.version && [
      ['Commands processed Δ', fmt(v.commands_delta)], ['Used memory', `${fmtBytes(v.before.used_memory)} → ${fmtBytes(v.after.used_memory)}`],
      ['Item keys', `${fmt(v.before.item_keys)} → ${fmt(v.after.item_keys)}`], ['items:count', `${fmt(v.before.items_count)} → ${fmt(v.after.items_count)}`],
      ['Counter Δ = successful writes', v.consistent ? '✓ consistent' : '✗ mismatch'], ['Warm-up items removed', fmt(v.warmup_items_removed)],
      ['KiB per 1k items', fmt(s.efficiency.valkey_kib_per_1k_items, 1)],
    ]),
    kvTable('Run context', [
      ['Concurrency', fmt(r.concurrency)], ['Payload', fmtBytes(r.payload_bytes)], ['Warm-up ops', fmt(s.config.warmup_ops)],
      ['Initial id pool', fmt(s.config.initial_id_pool)], ['Seed', String(s.config.seed)],
      ['Load generator CPU', `${fmt(s.loadgen.cpu_pct_of_cores, 1)}% of ${s.loadgen.cores} core(s)`],
      ['Limits mode', s.config.limits_mode], ['Started', new Date(s.started_at).toLocaleString()],
    ]),
  ].filter(Boolean);
  $('#tables').replaceChildren(...tables);
  card.scrollIntoView({ behavior: 'smooth', block: 'start' });
}

function kvTable(title, rows) {
  if (!rows) return null;
  return el('table', { class: 'kv' }, el('caption', {}, title),
    el('tbody', {}, rows.map(([k, v]) => el('tr', {}, el('th', {}, k), el('td', {}, v)))));
}

function lineChart(title, ts, series, refMax) {
  const Wd = 320; const H = 150; const L = 40; const B = 18; const T = 6; const Rr = 8;
  const n = ts.length;
  let ymax = Math.max(1, ...series.flatMap((s) => s.values));
  if (refMax && refMax > ymax * 0.6 && refMax < ymax * 3) ymax = Math.max(ymax, refMax);
  ymax = niceMax(ymax);
  const x = (i) => L + (n <= 1 ? 0 : (i * (Wd - L - Rr)) / (n - 1));
  const y = (v) => T + (H - T - B) * (1 - v / ymax);
  const s = svg('svg', { viewBox: `0 0 ${Wd} ${H}`, role: 'img', 'aria-label': title });
  for (const f of [0, 0.5, 1]) {
    const yy = y(ymax * f);
    s.append(svg('line', { x1: L, x2: Wd - Rr, y1: yy, y2: yy, class: 'axis' }));
    const t = svg('text', { x: L - 4, y: yy + 3, 'text-anchor': 'end' }); t.textContent = shortNum(ymax * f); s.append(t);
  }
  const tl = svg('text', { x: L, y: H - 4 }); tl.textContent = '1 s'; s.append(tl);
  const tr = svg('text', { x: Wd - Rr, y: H - 4, 'text-anchor': 'end' }); tr.textContent = `${n} s`; s.append(tr);
  if (refMax && refMax <= ymax) s.append(svg('line', { x1: L, x2: Wd - Rr, y1: y(refMax), y2: y(refMax), class: 'axis', 'stroke-dasharray': '4 3' }));
  for (const se of series) {
    const d = se.values.map((v, i) => `${i ? 'L' : 'M'}${x(i).toFixed(1)},${y(v || 0).toFixed(1)}`).join('');
    if (n === 1) s.append(svg('circle', { cx: x(0), cy: y(se.values[0] || 0), r: 3, class: `f${se.c}` }));
    else s.append(svg('path', { d, class: `line c${se.c}` }));
  }
  return el('div', { class: 'chart' }, el('h4', {}, title), s,
    series.length > 1 ? el('div', { class: 'legend' }, series.map((se) => el('span', {}, el('i', { class: `b${se.c}` }), se.name))) : null);
}

function histChart(title, hs) {
  const Wd = 320; const H = 150; const L = 40; const B = 28; const T = 6;
  const buckets = hs[0].h.map((b) => b.le_ms);
  // Trim empty buckets at both ends.
  let lo = buckets.length; let hi = -1;
  for (const s of hs) s.h.forEach((b, i) => { if (b.count) { lo = Math.min(lo, i); hi = Math.max(hi, i); } });
  if (hi < 0) return null;
  const idx = []; for (let i = lo; i <= hi; i++) idx.push(i);
  const ymax = niceMax(Math.max(...hs.flatMap((s) => idx.map((i) => s.h[i].count))));
  const bw = (Wd - L - 4) / idx.length;
  const s = svg('svg', { viewBox: `0 0 ${Wd} ${H}`, role: 'img', 'aria-label': title });
  for (const f of [0, 0.5, 1]) {
    const yy = T + (H - T - B) * (1 - f);
    s.append(svg('line', { x1: L, x2: Wd - 4, y1: yy, y2: yy, class: 'axis' }));
    const t = svg('text', { x: L - 4, y: yy + 3, 'text-anchor': 'end' }); t.textContent = shortNum(ymax * f); s.append(t);
  }
  idx.forEach((bi, k) => {
    const inner = (bw - 2) / hs.length;
    hs.forEach((se, j) => {
      const h = ((H - T - B) * se.h[bi].count) / ymax;
      s.append(svg('rect', { x: L + k * bw + 1 + j * inner, y: H - B - h, width: Math.max(1, inner - 1), height: h, class: `f${se.c}` }));
    });
    if (idx.length <= 12 || k % 2 === 0) {
      const le = buckets[bi];
      const t = svg('text', { x: L + k * bw + bw / 2, y: H - B + 12, 'text-anchor': 'middle' });
      t.textContent = le < 0 ? '>' : le < 1 ? `${le * 1000}µ` : `${le}`;
      s.append(t);
    }
  });
  const xl = svg('text', { x: Wd - 4, y: H - 2, 'text-anchor': 'end' }); xl.textContent = '≤ ms'; s.append(xl);
  return el('div', { class: 'chart' }, el('h4', {}, title), s,
    el('div', { class: 'legend' }, hs.map((se) => el('span', {}, el('i', { class: `b${se.c}` }), se.name))));
}

function niceMax(v) {
  if (v <= 0) return 1;
  const p = 10 ** Math.floor(Math.log10(v));
  for (const m of [1, 2, 2.5, 5, 10]) if (m * p >= v) return m * p;
  return 10 * p;
}
const shortNum = (v) => (v >= 1e6 ? `${fmt(v / 1e6, 1)}M` : v >= 1e3 ? `${fmt(v / 1e3, v >= 1e4 ? 0 : 1)}k` : fmt(v, v < 10 && v % 1 ? 1 : 0));
const labelOf = (b) => ({ go: 'Go', rust: 'Rust', express: 'Express' }[b] || b);

// ------------------------------------------------------------------ history & compare

async function loadHistory() {
  const { ok, body } = await api('/api/runs');
  if (!ok) return;
  const tb = $('#history-body');
  if (!body.runs.length) { tb.replaceChildren(el('tr', {}, el('td', { colspan: 12, class: 'empty' }, 'No runs yet'))); return; }
  tb.replaceChildren(...body.runs.map((h) => {
    const r = h.request;
    const cb = el('input', { type: 'checkbox', 'aria-label': `select ${h.run_id}`, value: h.run_id });
    cb.addEventListener('click', (e) => { e.stopPropagation(); updateCompareBtn(); });
    const tr = el('tr', { title: h.run_id },
      el('td', {}, cb),
      el('td', {}, new Date(h.started_at).toLocaleString()),
      el('td', {}, labelOf(r.backend)), el('td', {}, r.mode),
      el('td', {}, `${r.cpu_limit} / ${fmt(r.mem_limit_mib)}`),
      el('td', {}, `${fmt(r.writes)} / ${fmt(r.reads)}`), el('td', {}, fmt(r.concurrency)),
      el('td', {}, fmt(h.ops_per_sec)),
      el('td', {}, `${fmtMs(h.write_p99_ms)} / ${fmtMs(h.read_p99_ms)}`),
      el('td', {}, fmt(h.cpu_sec, 2)), el('td', {}, fmt(h.peak_mib, 1)),
      el('td', { class: `st-${h.status}` }, STATUS_LABEL[h.status] || h.status));
    tr.addEventListener('click', async () => {
      const res = await api(`/api/runs/${encodeURIComponent(h.run_id)}`);
      if (res.ok && res.body.schema_version) renderSummary(res.body);
    });
    return tr;
  }));
  updateCompareBtn();
  if (body.active && !activeRun) attach(body.active);
}

function updateCompareBtn() {
  $('#compare').disabled = $$('#history-body input:checked').length < 2;
}

async function compare() {
  const ids = $$('#history-body input:checked').map((c) => c.value);
  const runs = (await Promise.all(ids.map((id) => api(`/api/runs/${encodeURIComponent(id)}`)))).filter((r) => r.ok).map((r) => r.body);
  if (runs.length < 2) return;
  const metrics = [
    ['Backend', (s) => labelOf(s.request.backend)], ['Mode', (s) => s.request.mode],
    ['CPU / Mem cap', (s) => `${s.request.cpu_limit} / ${fmt(s.request.mem_limit_mib)} MiB`],
    ['Writes / Reads', (s) => `${fmt(s.request.writes)} / ${fmt(s.request.reads)}`],
    ['Concurrency', (s) => fmt(s.request.concurrency)], ['Payload', (s) => fmtBytes(s.request.payload_bytes)],
    ['Limits mode', (s) => s.config.limits_mode], ['Status', (s) => STATUS_LABEL[s.status] || s.status],
    ['Throughput (ops/s)', (s) => s.run.ops_per_sec, 'max'],
    ['Write p50 (ms)', (s) => s.writes && s.writes.latency_ms.p50, 'min'],
    ['Write p99 (ms)', (s) => s.writes && s.writes.latency_ms.p99, 'min'],
    ['Read p50 (ms)', (s) => s.reads && s.reads.latency_ms.p50, 'min'],
    ['Read p99 (ms)', (s) => s.reads && s.reads.latency_ms.p99, 'min'],
    ['CPU time (s)', (s) => s.cpu.total_sec, 'min'],
    ['Avg CPU % of cap', (s) => s.cpu.avg_pct_of_limit],
    ['Peak memory (MiB)', (s) => s.memory.peak_mib, 'min'],
    ['Ops per CPU·s', (s) => s.efficiency.ops_per_cpu_sec, 'max'],
    ['Error rate %', (s) => s.run.error_rate * 100, 'min'],
    ['Startup (ms)', (s) => s.startup_ms, 'min'],
  ];
  const notes = [];
  if (new Set(runs.map((s) => s.config.limits_mode)).size > 1) notes.push('Runs used different limits modes and are not directly comparable.');
  const keyOf = (s) => JSON.stringify([s.request.cpu_limit, s.request.mem_limit_mib, s.request.writes, s.request.reads, s.request.read_hit_pct, s.request.concurrency, s.request.payload_bytes]);
  if (new Set(runs.map(keyOf)).size > 1) notes.push('Runs used different workload settings.');
  const rows = metrics.map(([name, f, better]) => {
    const vals = runs.map(f);
    const nums = vals.filter((v) => typeof v === 'number');
    const best = better && nums.length > 1 ? (better === 'max' ? Math.max(...nums) : Math.min(...nums)) : null;
    return el('tr', {}, el('th', {}, name), vals.map((v) => el('td', { class: typeof v === 'number' && v === best ? 'best' : null },
      typeof v === 'number' ? (name.includes('(ms)') ? fmtMs(v) : fmt(v, v % 1 ? 2 : 0)) : (v ?? '–'))));
  });
  $('#compare-out').replaceChildren(
    ...notes.map((n) => el('p', { class: 'warnings' }, '⚠ ' + n)),
    el('div', { class: 'table-wrap' }, el('table', { class: 'kv cmp' },
      el('thead', {}, el('tr', {}, el('th', {}, ''), runs.map((s) => el('th', { title: s.run_id }, new Date(s.started_at).toLocaleTimeString())))),
      el('tbody', {}, rows))));
}

// ------------------------------------------------------------------ init

document.addEventListener('DOMContentLoaded', async () => {
  $('#run-form').addEventListener('submit', submit);
  $('#abort').addEventListener('click', abortRun);
  $('#clear').addEventListener('click', clearDB);
  $('#compare').addEventListener('click', compare);
  const hit = $('input[name=read_hit_pct]');
  hit.addEventListener('input', () => { $('#hit-out').textContent = hit.value; });
  for (const i of $$('input[name=mode], #cpu_limit')) i.addEventListener('input', updateModeHint);
  $('#backend-seg').addEventListener('change', updateModeHint);
  await loadEnv();
  await Promise.all([loadDB(), loadHistory()]);
  setInterval(() => { if (!activeRun) loadDB(); }, 5000);
});
