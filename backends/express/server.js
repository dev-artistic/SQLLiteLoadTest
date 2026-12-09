'use strict';
// Express backend: Express 5 + iovalkey. Implements contract/openapi.yaml.
// single mode: one process. multi mode: node:cluster with BENCH_THREADS workers.
// Each process holds exactly one Valkey connection (AGENTS.md §7 rule 4).

const cluster = require('node:cluster');
const crypto = require('node:crypto');

const PORT = Number(process.env.PORT || 8080);
const [VALKEY_HOST, VALKEY_PORT] = (process.env.VALKEY_ADDR || '127.0.0.1:6379').split(':');
const MULTI = process.env.BENCH_MODE === 'multi';
const THREADS = MULTI ? Math.max(1, Number.parseInt(process.env.BENCH_THREADS, 10) || 1) : 1;
const COUNT_KEY = 'items:count';
const UUID_RE = /^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$/;

if (MULTI && cluster.isPrimary) {
  for (let i = 0; i < THREADS; i++) cluster.fork();
  cluster.on('exit', (w, code, signal) => {
    console.error(`worker ${w.process.pid} exited (${signal || code}); shutting down`);
    process.exit(1);
  });
  process.on('SIGTERM', () => {
    for (const id in cluster.workers) cluster.workers[id].kill('SIGTERM');
    process.exit(0);
  });
  console.error(`express primary: forking ${THREADS} workers`);
} else {
  startServer();
}

function startServer() {
  const express = require('express');
  const Valkey = require('iovalkey');

  const db = new Valkey({
    host: VALKEY_HOST,
    port: Number(VALKEY_PORT || 6379),
    enableOfflineQueue: false, // fail fast → 503, never hang or mock on error
    maxRetriesPerRequest: 1,
    commandTimeout: 5000,
    lazyConnect: false,
  });
  db.on('error', () => {}); // surfaced per request as 503

  const app = express();
  app.disable('x-powered-by');
  app.set('etag', false); // Go/Rust don't compute ETags; keep work identical
  app.use(express.json({ limit: 64 * 1024 }));

  const err = (res, status, msg) => res.status(status).json({ error: msg });
  const now = () => new Date().toISOString();

  app.get('/health', async (_req, res) => {
    try {
      await db.ping();
      res.status(200).json({ status: 'ok' });
    } catch {
      err(res, 503, 'valkey unavailable');
    }
  });

  app.post('/items', async (req, res) => {
    const body = req.body;
    if (body === null || typeof body !== 'object' || Array.isArray(body)) {
      return err(res, 400, 'invalid JSON');
    }
    if (body.data === undefined || body.data === null) return err(res, 400, 'missing data');
    const id = crypto.randomUUID();
    const doc = JSON.stringify({ id, data: body.data, created_at: now() });
    try {
      const results = await db.multi().set(`item:${id}`, doc).incr(COUNT_KEY).exec();
      if (!results || results.some(([e]) => e)) return err(res, 503, 'valkey transaction failed');
      res.status(201).json({ id, count: Number(results[1][1]) });
    } catch {
      err(res, 503, 'valkey error');
    }
  });

  app.get('/items/count', async (_req, res) => {
    try {
      const v = await db.get(COUNT_KEY);
      res.status(200).json({ count: v === null ? 0 : Number(v) });
    } catch {
      err(res, 503, 'valkey error');
    }
  });

  app.get('/items/:id', async (req, res) => {
    const id = req.params.id;
    if (!UUID_RE.test(id)) return err(res, 400, 'malformed id');
    let raw;
    try {
      raw = await db.get(`item:${id}`);
    } catch {
      return err(res, 503, 'valkey error');
    }
    if (raw === null) {
      // Miss: mock built for this request. Never on error.
      res.set('X-Data-Source', 'mock');
      return res.status(200).json({ id, data: { mock: true }, created_at: now(), source: 'mock' });
    }
    let it;
    try {
      it = JSON.parse(raw);
    } catch {
      return err(res, 503, 'corrupt item');
    }
    res.set('X-Data-Source', 'db');
    res.status(200).json({ id: it.id, data: it.data, created_at: it.created_at, source: 'db' });
  });

  // Body-parser errors → contract status codes with JSON bodies.
  app.use((e, _req, res, _next) => {
    if (e && e.type === 'entity.too.large') return err(res, 413, 'body too large');
    if (e && (e.type === 'entity.parse.failed' || e.status === 400)) return err(res, 400, 'invalid JSON');
    err(res, 500, 'internal error');
  });

  app.listen(PORT, '0.0.0.0', () => {
    console.error(`express backend pid=${process.pid} listening on :${PORT} mode=${MULTI ? 'multi' : 'single'} threads=${THREADS}`);
  });
  process.on('SIGTERM', () => process.exit(0));
}
