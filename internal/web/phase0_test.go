package web

import (
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestEmbeddedSPAAuthModal401Flow(t *testing.T) {
	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Fatalf("node binary missing from PATH: %v", err)
	}
	staticFS := StaticFS()
	tmpDir := t.TempDir()
	scriptPaths := make([]string, 0, len(ScriptLoadOrder))
	for _, scriptRel := range ScriptLoadOrder {
		jsBytes, rerr := fs.ReadFile(staticFS, scriptRel)
		if rerr != nil {
			t.Fatalf("read embedded %s: %v", scriptRel, rerr)
		}
		dst := filepath.Join(tmpDir, filepath.FromSlash(scriptRel))
		if merr := os.MkdirAll(filepath.Dir(dst), 0o700); merr != nil {
			t.Fatalf("mkdir for %s: %v", scriptRel, merr)
		}
		if werr := os.WriteFile(dst, jsBytes, 0o600); werr != nil {
			t.Fatalf("write %s: %v", scriptRel, werr)
		}
		scriptPaths = append(scriptPaths, dst)
	}

	harness := `
const fs = require('fs');
const vm = require('vm');
const assert = require('assert');

const scriptFiles = process.argv.slice(2);

function makeClassList() {
  const s = new Set();
  return {
    add: (...xs) => xs.forEach(x => s.add(x)),
    remove: (...xs) => xs.forEach(x => s.delete(x)),
    toggle: (x, force) => {
      if (force === undefined) { if (s.has(x)) { s.delete(x); return false; } s.add(x); return true; }
      if (force) s.add(x); else s.delete(x); return Boolean(force);
    },
    contains: (x) => s.has(x)
  };
}

function makeEl(id, tag = 'div') {
  return {
    id, tagName: tag.toUpperCase(), value: '', innerHTML: '', textContent: '', hidden: false,
    disabled: false, style: { setProperty() {} }, dataset: {}, scrollTop: 0, scrollHeight: 0,
    classList: makeClassList(), className: '',
    addEventListener() {}, removeEventListener() {}, focus() {}, click() {},
    closest() { return null; }, querySelector() { return null; }, querySelectorAll() { return []; },
    getBoundingClientRect() { return { left: 0, right: 100, top: 0, bottom: 100, width: 100, height: 100 }; },
    scrollIntoView() {}
  };
}

const elements = new Map();
const getEl = (id) => {
  if (!elements.has(id)) elements.set(id, makeEl(id));
  return elements.get(id);
};

let authenticated = false;
const calls = [];
const wsInstances = [];

const ctx = {
  console, URLSearchParams, Map, Set, Date, Math, Number, String, Boolean, Array, Object, RegExp, JSON, Error,
  localStorage: { getItem: () => null, setItem: () => {} },
  navigator: { clipboard: { writeText: async () => {} } },
  WebSocket: class FakeWS {
    constructor(url) {
      calls.push({ kind: 'ws', url });
      this.url = url;
      this.readyState = 1;
      wsInstances.push(this);
    }
    addEventListener() {}
    close() {}
  },
  IntersectionObserver: class FakeIO { observe() {} disconnect() {} },
  setTimeout: () => 1,
  clearTimeout: () => {},
  setInterval: () => 1,
  clearInterval: () => {},
  fetch: async (url, opts) => {
    const method = (opts && opts.method) || 'GET';
    const body = opts && opts.body;
    calls.push({ kind: 'fetch', method, url, body });
    const makeResp = (status, obj) => ({
      ok: status >= 200 && status < 300,
      status,
      headers: { get: (k) => k.toLowerCase() === 'content-type' ? 'application/json' : '' },
      json: async () => obj,
      text: async () => JSON.stringify(obj)
    });
    if (url === '/api/v1/auth/session' && method === 'POST') {
      const parsed = JSON.parse(body || '{}');
      if (parsed.token === 'good-tok') {
        authenticated = true;
        return makeResp(200, { authenticated: true });
      }
      return makeResp(401, { error: { code: 'unauthorized', message: 'invalid authentication token' } });
    }
    if (!authenticated) {
      return makeResp(401, { error: { code: 'unauthorized', message: 'missing or invalid authentication token' } });
    }
    if (url.startsWith('/api/v1/bootstrap')) {
      return makeResp(200, {
        projects: [],
        general_bucket: { id: null, monogram: 'GN', display_name: 'General', accent_token: 'neutral', session_count: 0, needs_attention_count: 0 },
        workers_summary: { warm: 0, max_warm: 2, running: 0 },
        quota: [], offload_leases: [],
        sessions: { needs_attention: [], active_now: [], recent: [] },
        active_flows: [], events_delta: [], latest_seq: 3
      });
    }
    if (url === '/api/v1/ops') {
      return makeResp(200, { incidents: [], reversible_facts: [], scheduled_jobs: [], engine_inspector: {}, knowledge_flags: {} });
    }
    return makeResp(200, {});
  },
  document: {
    readyState: 'complete',
    body: { classList: makeClassList() },
    getElementById: getEl,
    querySelectorAll: () => [],
    addEventListener() {}
  },
  window: {
    innerWidth: 1280, innerHeight: 800,
    location: { protocol: 'http:', host: '127.0.0.1:8790' },
    visualViewport: { height: 800, addEventListener() {} },
    addEventListener() {}
  }
};

vm.createContext(ctx);
for (const sp of scriptFiles) {
  vm.runInContext(fs.readFileSync(sp, 'utf8'), ctx, { filename: sp });
}

async function flush(ticks = 12) {
  for (let i = 0; i < ticks; i++) {
    await new Promise(r => setImmediate(r));
  }
}

(async () => {
  await flush(12);
  assert.strictEqual(ctx.window.AceLab.state.authRequired, true, 'authRequired must be true after 401');
  assert.strictEqual(ctx.window.AceLab.state.modalKind, 'auth', 'auth modal must open on 401');
  assert.strictEqual(wsInstances.length, 0, 'WebSocket must not connect while unauthenticated');

  // Submit valid token via action handler.
  getEl('auth-token-in').value = 'good-tok';
  ctx.window.AceLab.actions['submit-auth-token']();
  await flush(16);

  assert.strictEqual(ctx.window.AceLab.state.authRequired, false, 'authRequired cleared after sign-in');
  assert.strictEqual(ctx.window.AceLab.state.modalKind, null, 'auth modal closed after sign-in');
  assert.strictEqual(wsInstances.length, 1, 'WebSocket connected after sign-in');
  assert(calls.some(c => c.kind === 'fetch' && c.method === 'POST' && c.url === '/api/v1/auth/session'), 'POST /api/v1/auth/session invoked');
})().catch(err => {
  console.error(err);
  process.exit(1);
});
`
	harnessPath := filepath.Join(tmpDir, "auth_harness.js")
	if err := os.WriteFile(harnessPath, []byte(harness), 0o600); err != nil {
		t.Fatalf("write auth_harness.js: %v", err)
	}
	cmd := exec.Command(nodePath, append([]string{harnessPath}, scriptPaths...)...)
	if out, cerr := cmd.CombinedOutput(); cerr != nil {
		t.Fatalf("auth modal smoke failed: %v\n%s", cerr, string(out))
	}
}
