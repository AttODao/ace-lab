'use strict';

(() => {
  const AceLab = (window.AceLab = window.AceLab || {});
  const {
    state, el, esc, safeTone, monogramHTML, showToast, apiFetch,
    projectByID, formatTime, isPhoneViewport, findFlowNode
  } = AceLab;

  if (typeof state.pendingConsolidationRefresh !== 'boolean') {
    state.pendingConsolidationRefresh = false;
  }

  const NODE_W = 228;
  const NODE_H = 96;
  const NODE_W_COMPACT = 172;
  const NODE_H_COMPACT = 94;
  const COL_GAP = 64;
  const ROW_GAP = 22;
  const COL_GAP_COMPACT = 16;
  const ROW_GAP_COMPACT = 38;
  const TRACK_GAP = 40;
  const TRACK_GAP_COMPACT = 36;
  const TRACK_HEADER_H = 26;
  const TRACK_HEADER_GAP = 10;
  const TRACK_HEADER_H_COMPACT = 44;
  const TRACK_HEADER_GAP_COMPACT = 10;
  const NOW_CLEARANCE_DESKTOP = 48;
  const NOW_CLEARANCE_COMPACT = 34;
  const BOARD_PAD_X = 28;
  const BOARD_PAD_Y = 38;
  const BOARD_PAD_X_COMPACT = 14;
  const BOARD_PAD_Y_COMPACT = 16;

  let expectedFlowScroll = null;
  let activeSmoothFlowScroll = null;
  let lastBoardSize = { w: 600, h: 240 };
  let lastFlowLayout = null;
  let lastInspectedNodeKey = null;
  let flowQuickSubmitting = false;
  let opsReflectRunning = false;
  let opsConsolidateRunning = false;
  let opsConsolidatePostInFlight = false;
  let tasksGCRunning = false;
  let reflectProjectId = '';
  let learningLoadSeq = 0;
  let profileDraftOwnerId = null;
  let settingsLoadSeq = 0;
  let pendingSettingsScroll = null;
  const pendingProposalOps = new Set();
  const pendingIncidentOps = new Set();
  const pendingTaskOps = new Set();
  const pendingKnowledgeOps = new Set();
  const pendingLearningItemOps = new Set();
  const pendingMacroOps = new Set();
  const pendingProfileOps = new Set();

  const FEATURE_SLOT_ORDER = ['chat', 'flow_agent', 'architect'];
  const SETTINGS_SECTIONS = [
    { id: 'models', icon: 'cpu', labelKey: 'settings.section.models' },
    { id: 'appearance', icon: 'palette', labelKey: 'settings.section.appearance' },
    { id: 'behavior', icon: 'sliders', labelKey: 'settings.section.behavior' },
    { id: 'system', icon: 'settings', labelKey: 'settings.section.system' }
  ];
  const THEME_SWATCHES = [
    { id: 'everforest-dark', colors: ['#232a2e', '#2d363b', '#f0e6ce', '#92d6a4', '#b8d68d'] },
    { id: 'everforest-light', colors: ['#fffbef', '#f2ebd9', '#232a2e', '#186b4b', '#3b6918'] },
    { id: 'catppuccin-mocha', colors: ['#1e1e2e', '#2a2b3d', '#cdd6f4', '#94e2d5', '#d2b0f8'] },
    { id: 'tokyo-night', colors: ['#1a1b26', '#24283b', '#dce4ff', '#73daca', '#7dcfff'] },
    { id: 'gruvbox-dark', colors: ['#1d2021', '#282828', '#fbf1c7', '#9bc88b', '#fabd2f'] },
    { id: 'system', colors: ['#232a2e', '#fffbef', '#92d6a4', '#186b4b', '#f0d592'] }
  ];

  function tr(key, enFallback, jaFallback, vars) {
    const loc = typeof AceLab.resolveEffectiveLocale === 'function'
      ? AceLab.resolveEffectiveLocale(state.settings && state.settings.ui_language)
      : 'en';
    const dict = AceLab.I18N && (AceLab.I18N[loc] || AceLab.I18N.en);
    if (dict && Object.prototype.hasOwnProperty.call(dict, key) && typeof AceLab.t === 'function') {
      return AceLab.t(key, vars);
    }
    if (typeof AceLab.t === 'function') {
      const translated = AceLab.t(key, vars);
      if (translated && translated !== key) return translated;
    }
    const base = (loc === 'ja' && jaFallback) ? jaFallback : (enFallback || (typeof AceLab.t === 'function' ? AceLab.t(key, vars) : key));
    if (vars && typeof vars === 'object') {
      return String(base).replace(/\{([a-zA-Z0-9_.-]+)\}/g, (match, name) =>
        (Object.prototype.hasOwnProperty.call(vars, name) && vars[name] !== undefined && vars[name] !== null)
          ? String(vars[name])
          : match
      );
    }
    return String(base);
  }

  function prefersReducedMotion() {
    if (typeof window === 'undefined' || !window || typeof window.matchMedia !== 'function') {
      return false;
    }
    const mql = window.matchMedia('(prefers-reduced-motion: reduce)');
    return Boolean(mql && mql.matches);
  }

  function ico(name, size) {
    return typeof AceLab.icon === 'function' ? AceLab.icon(name, size) : '';
  }

  function isFlowNodeFailed(n) {
    return Boolean(n && (n.status === 'failed' || n.status === 'infra_error'));
  }

  function isFlowNodeZone0Initial(n, isBlocked) {
    if (!n) return false;
    const st = String(n.status || '').toLowerCase();
    if (
      st === 'done' ||
      st === 'canceled' ||
      st === 'cancelled' ||
      st === 'skipped' ||
      st === 'failed' ||
      st === 'infra_error'
    ) {
      return true;
    }
    if ((st === 'queued' || st === 'pending') && Boolean(isBlocked)) {
      return true;
    }
    return false;
  }

  function isFlowNodeBlockedSource(n) {
    if (!n) return false;
    const st = String(n.status || '').toLowerCase();
    return st === 'failed' || st === 'infra_error' || st === 'canceled' || st === 'cancelled';
  }

  function isFlowRunCancelled(run) {
    if (!run) return false;
    const st = String(run.status || '').toLowerCase();
    return st === 'cancelled' || st === 'canceled';
  }

  function formatHumanDuration(totalSec) {
    const s = Math.max(0, Math.round(Number(totalSec) || 0));
    if (s < 60) return `${s}s`;
    const m = Math.floor(s / 60);
    const remS = s % 60;
    if (m < 60) return remS > 0 ? `${m}m ${remS}s` : `${m}m`;
    const h = Math.floor(m / 60);
    const remM = m % 60;
    return remM > 0 ? `${h}h ${remM}m` : `${h}h`;
  }

  function formatNodeDuration(n) {
    if (!n) return '';
    const started = Number(n.started_at || 0);
    const finished = Number(n.finished_at || 0);
    if (started > 0 && finished > 0 && finished >= started) {
      return formatHumanDuration(finished - started);
    }
    if (n.status === 'running') {
      return 'running…';
    }
    return '';
  }

  function safeNodeKind(kind) {
    const k = String(kind || 'agent').toLowerCase();
    if (k === 'exec' || k === 'select' || k === 'agent') return k;
    return k.replace(/[^a-z0-9_-]+/g, '') || 'agent';
  }

  function flowNodeClass(n, isBlocked) {
    const blocked = Boolean(isBlocked || (n && (n.isBlocked || n._blocked)));
    if (n.status === 'done') return 'done';
    if (isFlowNodeFailed(n)) return n.resolution_state === 'unresolved' ? 'failed' : 'resolved';
    if (n.status === 'canceled' || n.status === 'cancelled') return 'resolved';
    if (n.status === 'running') return n.kind === 'exec' ? 'exec' : 'review';
    if (blocked && (n.status === 'queued' || n.status === 'pending')) return 'blocked';
    return 'queued';
  }

  function flowNodeStatusLabel(n, isBlocked) {
    const blocked = Boolean(isBlocked || (n && (n.isBlocked || n._blocked)));
    if (n.status === 'done') return { text: 'DONE', cls: 'node-st-done' };
    if (isFlowNodeFailed(n)) {
      const fallback = n.status === 'infra_error' ? 'INFRA ERROR' : 'FAILED';
      const text = n.resolution_state && n.resolution_state !== 'unresolved'
        ? n.resolution_state.toUpperCase()
        : fallback;
      return { text, cls: n.resolution_state === 'unresolved' ? 'node-st-failed' : '' };
    }
    if (n.status === 'running') return n.kind === 'exec'
      ? { text: 'EXEC', cls: 'node-st-exec' }
      : { text: 'RUNNING', cls: 'node-st-review' };
    if (n.status === 'skipped') return { text: 'SKIPPED', cls: '' };
    if (n.status === 'canceled' || n.status === 'cancelled') return { text: 'CANCELED', cls: '' };
    if (blocked && (n.status === 'queued' || n.status === 'pending')) {
      return { text: 'BLOCKED', cls: 'node-st-blocked' };
    }
    return { text: 'QUEUED', cls: '' };
  }

  function analyzeRunGraph(run) {
    const rawNodes = run && Array.isArray(run.nodes) ? run.nodes.filter((n) => n && n.id) : [];
    const rawEdges = run && Array.isArray(run.edges) ? run.edges.filter(Boolean) : [];
    const nodeById = new Map();
    const parentsById = new Map();
    const childrenById = new Map();
    const undirectedById = new Map();
    const validEdges = [];

    for (const n of rawNodes) {
      if (nodeById.has(n.id)) continue;
      nodeById.set(n.id, n);
      parentsById.set(n.id, []);
      childrenById.set(n.id, []);
      undirectedById.set(n.id, []);
    }

    const edgeSeen = new Set();
    for (const e of rawEdges) {
      const from = e.from || e.from_node_id || '';
      const to = e.to || e.to_node_id || '';
      if (!from || !to || from === to) continue;
      if (!nodeById.has(from) || !nodeById.has(to)) continue;
      const ek = `${from}\0${to}`;
      if (edgeSeen.has(ek)) continue;
      edgeSeen.add(ek);
      validEdges.push({ from, to });
      parentsById.get(to).push(from);
      childrenById.get(from).push(to);
      undirectedById.get(from).push(to);
      undirectedById.get(to).push(from);
    }

    // Blocked state detection with select-node branch viability (computed before zone classification)
    const deadMemo = new Map();
    const deadState = new Map();
    const isBranchDead = (id) => {
      if (deadMemo.has(id)) return deadMemo.get(id);
      if (deadState.get(id) === 1) return false;
      deadState.set(id, 1);
      const n = nodeById.get(id);
      let dead = false;
      if (n) {
        const st = String(n.status || '').toLowerCase();
        if (isFlowNodeBlockedSource(n)) {
          dead = true;
        } else if (st === 'done' || st === 'skipped') {
          dead = false;
        } else {
          const parents = parentsById.get(id) || [];
          if (parents.length > 0) {
            dead = n.kind === 'select'
              ? parents.every((pid) => isBranchDead(pid))
              : parents.some((pid) => isBranchDead(pid));
          }
        }
      }
      deadState.set(id, 2);
      deadMemo.set(id, dead);
      return dead;
    };

    const blockedById = new Map();
    for (const [id, n] of nodeById.entries()) {
      const st = String(n.status || '').toLowerCase();
      if (st === 'queued' || st === 'pending') {
        const parents = parentsById.get(id) || [];
        let blocked = false;
        if (parents.length > 0) {
          blocked = n.kind === 'select'
            ? parents.every((pid) => isBranchDead(pid))
            : parents.some((pid) => isBranchDead(pid));
        }
        blockedById.set(id, blocked);
      } else {
        blockedById.set(id, false);
      }
    }

    // Exact 2-zone classification + forward topological closure
    const zoneById = new Map();
    const z1Queue = [];
    for (const [id, n] of nodeById.entries()) {
      const z = isFlowNodeZone0Initial(n, Boolean(blockedById.get(id))) ? 0 : 1;
      zoneById.set(id, z);
      if (z === 1) z1Queue.push(id);
    }
    for (let qi = 0; qi < z1Queue.length; qi++) {
      const u = z1Queue[qi];
      const kids = childrenById.get(u) || [];
      for (let i = 0; i < kids.length; i++) {
        const v = kids[i];
        if (zoneById.get(v) !== 1) {
          zoneById.set(v, 1);
          z1Queue.push(v);
        }
      }
    }

    return {
      nodes: Array.from(nodeById.values()),
      edges: validEdges,
      nodeById,
      parentsById,
      childrenById,
      undirectedById,
      zoneById,
      blockedById
    };
  }

  function roundCoord(v) {
    return Math.round(v * 10) / 10;
  }

  function segmentIntersectsBox(ax, ay, bx, by, box, pad) {
    const p = pad || 0;
    const minX = box.x - p;
    const maxX = box.right + p;
    const minY = box.y - p;
    const maxY = box.bottom + p;
    let t0 = 0;
    let t1 = 1;
    const dx = bx - ax;
    const dy = by - ay;
    const checks = [
      [-dx, ax - minX],
      [dx, maxX - ax],
      [-dy, ay - minY],
      [dy, maxY - ay]
    ];
    for (let i = 0; i < checks.length; i++) {
      const pVal = checks[i][0];
      const qVal = checks[i][1];
      if (pVal === 0) {
        if (qVal < 0) return false;
      } else {
        const r = qVal / pVal;
        if (pVal < 0) {
          if (r > t1) return false;
          if (r > t0) t0 = r;
        } else {
          if (r < t0) return false;
          if (r < t1) t1 = r;
        }
      }
    }
    return t0 <= t1;
  }

  function polylineHitsObstacles(points, obstacles, pad) {
    for (let i = 0; i < points.length - 1; i++) {
      const a = points[i];
      const b = points[i + 1];
      if (a.x === b.x && a.y === b.y) continue;
      for (let j = 0; j < obstacles.length; j++) {
        if (segmentIntersectsBox(a.x, a.y, b.x, b.y, obstacles[j], pad)) {
          return true;
        }
      }
    }
    return false;
  }

  function simplifyPoints(rawPts) {
    const out = [];
    for (let i = 0; i < rawPts.length; i++) {
      const pt = { x: roundCoord(rawPts[i].x), y: roundCoord(rawPts[i].y) };
      if (out.length > 0 && out[out.length - 1].x === pt.x && out[out.length - 1].y === pt.y) {
        continue;
      }
      if (out.length >= 2) {
        const a = out[out.length - 2];
        const b = out[out.length - 1];
        if ((a.x === b.x && b.x === pt.x) || (a.y === b.y && b.y === pt.y)) {
          out[out.length - 1] = pt;
          continue;
        }
      }
      out.push(pt);
    }
    return out;
  }

  function roundedOrthogonalPath(rawPts, radius) {
    const pts = simplifyPoints(rawPts);
    if (pts.length === 0) return '';
    if (pts.length === 1) return `M ${pts[0].x} ${pts[0].y}`;
    if (pts.length === 2) return `M ${pts[0].x} ${pts[0].y} L ${pts[1].x} ${pts[1].y}`;
    const rMax = radius || 10;
    let d = `M ${pts[0].x} ${pts[0].y}`;
    for (let i = 1; i < pts.length - 1; i++) {
      const prev = pts[i - 1];
      const curr = pts[i];
      const next = pts[i + 1];
      const v1x = curr.x - prev.x;
      const v1y = curr.y - prev.y;
      const v2x = next.x - curr.x;
      const v2y = next.y - curr.y;
      const len1 = Math.hypot(v1x, v1y);
      const len2 = Math.hypot(v2x, v2y);
      const r = Math.min(rMax, len1 / 2, len2 / 2);
      if (r <= 0.5) {
        d += ` L ${curr.x} ${curr.y}`;
        continue;
      }
      const p1x = roundCoord(curr.x - (v1x / len1) * r);
      const p1y = roundCoord(curr.y - (v1y / len1) * r);
      const p2x = roundCoord(curr.x + (v2x / len2) * r);
      const p2y = roundCoord(curr.y + (v2y / len2) * r);
      d += ` L ${p1x} ${p1y} Q ${curr.x} ${curr.y} ${p2x} ${p2y}`;
    }
    const last = pts[pts.length - 1];
    d += ` L ${last.x} ${last.y}`;
    return d;
  }

  function sampleCubicBezier(p0, p1, p2, p3, steps) {
    const n = Math.max(2, steps || 16);
    const pts = [];
    for (let i = 0; i <= n; i++) {
      const t = i / n;
      const mt = 1 - t;
      const mt2 = mt * mt;
      const t2 = t * t;
      const x = mt2 * mt * p0.x + 3 * mt2 * t * p1.x + 3 * mt * t2 * p2.x + t2 * t * p3.x;
      const y = mt2 * mt * p0.y + 3 * mt2 * t * p1.y + 3 * mt * t2 * p2.y + t2 * t * p3.y;
      pts.push({ x: roundCoord(x), y: roundCoord(y) });
    }
    return pts;
  }

  function bezierHitsObstacles(p0, p1, p2, p3, obstacles, pad) {
    return polylineHitsObstacles(sampleCubicBezier(p0, p1, p2, p3, 16), obstacles, pad);
  }

  function findOpenCorridors(nodes, axis, boundMin, boundMax, minGap) {
    const intervals = [];
    for (let i = 0; i < nodes.length; i++) {
      const n = nodes[i];
      const lo = (axis === 'y' ? n.y : n.x) - 4;
      const hi = (axis === 'y' ? n.bottom : n.right) + 4;
      intervals.push([lo, hi]);
    }
    intervals.sort((a, b) => a[0] - b[0]);
    const merged = [];
    for (let i = 0; i < intervals.length; i++) {
      const cur = intervals[i];
      if (merged.length === 0 || cur[0] > merged[merged.length - 1][1]) {
        merged.push([cur[0], cur[1]]);
      } else if (cur[1] > merged[merged.length - 1][1]) {
        merged[merged.length - 1][1] = cur[1];
      }
    }
    const gaps = [];
    if (merged.length === 0) {
      if (boundMax - boundMin >= minGap) {
        gaps.push({ lo: boundMin, hi: boundMax, center: (boundMin + boundMax) / 2 });
      }
      return gaps;
    }
    if (merged[0][0] - boundMin >= minGap) {
      gaps.push({ lo: boundMin, hi: merged[0][0], center: (boundMin + merged[0][0]) / 2 });
    }
    for (let i = 0; i < merged.length - 1; i++) {
      const lo = merged[i][1];
      const hi = merged[i + 1][0];
      if (hi - lo >= minGap) {
        gaps.push({ lo, hi, center: (lo + hi) / 2 });
      }
    }
    const lastHi = merged[merged.length - 1][1];
    if (boundMax - lastHi >= minGap) {
      gaps.push({ lo: lastHi, hi: boundMax, center: (lastHi + boundMax) / 2 });
    }
    return gaps;
  }

  function routeIntraFlowEdge(src, dst, trackBox, obstacles, edgeIdx, compact, opts) {
    const colGap = trackBox.colGap;
    const rowGap = trackBox.rowGap;
    const options = opts || {};
    const targetOffset = Number(options.targetOffset) || 0;
    const laneState = options.laneState || { topOuter: 0, botOuter: 0, leftOuter: 0, rightOuter: 0, corridors: new Map() };
    const colDelta = dst.col - src.col;

    if (!compact) {
      // Desktop: strictly Left -> Right
      const sx = src.right;
      const sy = src.cy;
      const ex = dst.x;
      const ey = roundCoord(dst.cy + targetOffset);

      if (colDelta === 1) {
        const dx = Math.max(18, (ex - sx) * 0.45);
        const d = `M ${roundCoord(sx)} ${roundCoord(sy)} C ${roundCoord(sx + dx)} ${roundCoord(sy)}, ${roundCoord(ex - dx)} ${roundCoord(ey)}, ${roundCoord(ex)} ${roundCoord(ey)}`;
        return { kind: 'bezier-h', d, points: [{ x: sx, y: sy }, { x: ex, y: ey }] };
      }

      if (colDelta === 0) {
        const goDown = dst.y >= src.y;
        const vsx = src.cx;
        const vsy = goDown ? src.bottom : src.y;
        const vex = dst.cx;
        const vey = goDown ? dst.y : dst.bottom;
        const dy = (vey - vsy) * 0.45;
        const d = `M ${roundCoord(vsx)} ${roundCoord(vsy)} C ${roundCoord(vsx)} ${roundCoord(vsy + dy)}, ${roundCoord(vex)} ${roundCoord(vey - dy)}, ${roundCoord(vex)} ${roundCoord(vey)}`;
        return { kind: 'bezier-v', d, points: [{ x: vsx, y: vsy }, { x: vex, y: vey }] };
      }

      // 1. Direct smooth cubic Bezier test across 16 steps
      const skipDx = Math.min((ex - sx) * 0.45, Math.max(24, (ex - sx) * 0.42));
      const p0 = { x: sx, y: sy };
      const p1 = { x: roundCoord(sx + skipDx), y: sy };
      const p2 = { x: roundCoord(ex - skipDx), y: ey };
      const p3 = { x: ex, y: ey };
      if (sx < ex && !bezierHitsObstacles(p0, p1, p2, p3, obstacles, 6)) {
        const d = `M ${roundCoord(p0.x)} ${roundCoord(p0.y)} C ${p1.x} ${roundCoord(p1.y)}, ${p2.x} ${roundCoord(p2.y)}, ${roundCoord(p3.x)} ${roundCoord(p3.y)}`;
        return { kind: 'bezier-skip', d, points: sampleCubicBezier(p0, p1, p2, p3, 8) };
      }

      // 2. Open internal horizontal corridors between intermediate-layer nodes
      const interNodes = (trackBox.nodes || []).filter((n) => n.col > src.col && n.col < dst.col);
      const corridors = findOpenCorridors(interNodes, 'y', trackBox.contentTop, trackBox.contentBottom, 14);
      const midTargetY = (sy + ey) / 2;
      corridors.sort((a, b) => Math.abs(a.center - midTargetY) - Math.abs(b.center - midTargetY));
      for (let i = 0; i < corridors.length; i++) {
        const g = corridors[i];
        const corKey = `h:${Math.round(g.center / 8)}`;
        const used = laneState.corridors.get(corKey) || 0;
        const mag = Math.ceil(used / 2) * 7;
        const delta = used === 0 ? 0 : (used % 2 === 1 ? mag : -mag);
        const gy = roundCoord(Math.max(g.lo + 5, Math.min(g.hi - 5, g.center + delta)));
        const leadOff = Math.min(colGap * 0.42, 16 + (used % 3) * 6);
        const leadX = roundCoord(sx + leadOff);
        const approachX = roundCoord(ex - leadOff);
        if (leadX <= approachX) {
          const pts = [
            { x: sx, y: sy },
            { x: leadX, y: sy },
            { x: leadX, y: gy },
            { x: approachX, y: gy },
            { x: approachX, y: ey },
            { x: ex, y: ey }
          ];
          if (!polylineHitsObstacles(pts, obstacles, 5)) {
            laneState.corridors.set(corKey, used + 1);
            return { kind: 'ortho-corridor', d: roundedOrthogonalPath(pts, 10), points: simplifyPoints(pts) };
          }
        }
      }

      // 3. Dedicated non-overlapping outer gutter lanes
      const trackMidY = (trackBox.contentTop + trackBox.contentBottom) / 2;
      const sides = midTargetY < trackMidY ? ['top', 'bot'] : ['bot', 'top'];
      for (let sIdx = 0; sIdx < sides.length; sIdx++) {
        const side = sides[sIdx];
        const baseLane = side === 'top' ? laneState.topOuter : laneState.botOuter;
        for (let bump = 0; bump < 4; bump++) {
          const lane = baseLane + bump;
          const gy = side === 'top'
            ? roundCoord(trackBox.y - 12 - lane * 10)
            : roundCoord(trackBox.contentBottom + 14 + lane * 10);
          if (side === 'top' && gy < 8) break;
          const leadOff = Math.min(colGap * 0.44, 16 + (lane % 4) * 6);
          const leadX = roundCoord(sx + leadOff);
          const approachX = roundCoord(ex - leadOff);
          const pts = [
            { x: sx, y: sy },
            { x: leadX, y: sy },
            { x: leadX, y: gy },
            { x: approachX, y: gy },
            { x: approachX, y: ey },
            { x: ex, y: ey }
          ];
          if (!polylineHitsObstacles(pts, obstacles, 4)) {
            if (side === 'top') laneState.topOuter = lane + 1;
            else laneState.botOuter = lane + 1;
            return { kind: 'ortho-gutter', d: roundedOrthogonalPath(pts, 10), points: simplifyPoints(pts) };
          }
        }
      }

      const fallbackLane = laneState.botOuter++;
      const fbLead = Math.min(colGap * 0.44, 16 + (fallbackLane % 4) * 6);
      const fbY = roundCoord(trackBox.contentBottom + 14 + fallbackLane * 10);
      const fbPts = [
        { x: sx, y: sy },
        { x: roundCoord(sx + fbLead), y: sy },
        { x: roundCoord(sx + fbLead), y: fbY },
        { x: roundCoord(ex - fbLead), y: fbY },
        { x: roundCoord(ex - fbLead), y: ey },
        { x: ex, y: ey }
      ];
      return { kind: 'ortho-gutter', d: roundedOrthogonalPath(fbPts, 10), points: simplifyPoints(fbPts) };
    }

    // Mobile (compact): strictly Bottom -> Top
    const sx = src.cx;
    const sy = src.y;
    const ex = roundCoord(dst.cx + targetOffset);
    const ey = dst.bottom;

    if (colDelta === 1) {
      const dy = Math.max(14, (sy - ey) * 0.45);
      const d = `M ${roundCoord(sx)} ${roundCoord(sy)} C ${roundCoord(sx)} ${roundCoord(sy - dy)}, ${roundCoord(ex)} ${roundCoord(ey + dy)}, ${roundCoord(ex)} ${roundCoord(ey)}`;
      return { kind: 'bezier-v', d, points: [{ x: sx, y: sy }, { x: ex, y: ey }] };
    }

    if (colDelta === 0) {
      const goRight = dst.x >= src.x;
      const hsx = goRight ? src.right : src.x;
      const hsy = src.cy;
      const hex = goRight ? dst.x : dst.right;
      const hey = dst.cy;
      const dx = (hex - hsx) * 0.45;
      const d = `M ${roundCoord(hsx)} ${roundCoord(hsy)} C ${roundCoord(hsx + dx)} ${roundCoord(hsy)}, ${roundCoord(hex - dx)} ${roundCoord(hey)}, ${roundCoord(hex)} ${roundCoord(hey)}`;
      return { kind: 'bezier-h', d, points: [{ x: hsx, y: hsy }, { x: hex, y: hey }] };
    }

    // 1. Direct smooth upward cubic Bezier test across 16 steps
    const skipDy = Math.min((sy - ey) * 0.45, Math.max(18, (sy - ey) * 0.42));
    const p0 = { x: sx, y: sy };
    const p1 = { x: sx, y: roundCoord(sy - skipDy) };
    const p2 = { x: ex, y: roundCoord(ey + skipDy) };
    const p3 = { x: ex, y: ey };
    if (sy > ey && !bezierHitsObstacles(p0, p1, p2, p3, obstacles, 6)) {
      const d = `M ${roundCoord(p0.x)} ${roundCoord(p0.y)} C ${roundCoord(p1.x)} ${p1.y}, ${roundCoord(p2.x)} ${p2.y}, ${roundCoord(p3.x)} ${roundCoord(p3.y)}`;
      return { kind: 'bezier-skip-v', d, points: sampleCubicBezier(p0, p1, p2, p3, 8) };
    }

    // 2. Open internal vertical corridors between intermediate-layer nodes
    const interNodes = (trackBox.nodes || []).filter((n) => n.col > src.col && n.col < dst.col);
    const corridors = findOpenCorridors(interNodes, 'x', trackBox.contentLeft, trackBox.contentRight, 12);
    const midTargetX = (sx + ex) / 2;
    corridors.sort((a, b) => Math.abs(a.center - midTargetX) - Math.abs(b.center - midTargetX));
    for (let i = 0; i < corridors.length; i++) {
      const g = corridors[i];
      const corKey = `v:${Math.round(g.center / 8)}`;
      const used = laneState.corridors.get(corKey) || 0;
      const mag = Math.ceil(used / 2) * 6;
      const delta = used === 0 ? 0 : (used % 2 === 1 ? mag : -mag);
      const gx = roundCoord(Math.max(g.lo + 4, Math.min(g.hi - 4, g.center + delta)));
      const leadOff = Math.min(rowGap * 0.42, 12 + (used % 3) * 4);
      const leadY = roundCoord(sy - leadOff);
      const approachY = roundCoord(ey + leadOff);
      if (leadY >= approachY) {
        const pts = [
          { x: sx, y: sy },
          { x: sx, y: leadY },
          { x: gx, y: leadY },
          { x: gx, y: approachY },
          { x: ex, y: approachY },
          { x: ex, y: ey }
        ];
        if (!polylineHitsObstacles(pts, obstacles, 5)) {
          laneState.corridors.set(corKey, used + 1);
          return { kind: 'ortho-corridor-v', d: roundedOrthogonalPath(pts, 9), points: simplifyPoints(pts) };
        }
      }
    }

    // 3. Dedicated non-overlapping outer vertical gutter lanes (Bottom -> Top)
    const trackMidX = (trackBox.contentLeft + trackBox.contentRight) / 2;
    const sides = midTargetX >= trackMidX ? ['right', 'left'] : ['left', 'right'];
    for (let sIdx = 0; sIdx < sides.length; sIdx++) {
      const side = sides[sIdx];
      const baseLane = side === 'right' ? laneState.rightOuter : laneState.leftOuter;
      for (let bump = 0; bump < 4; bump++) {
        const lane = baseLane + bump;
        const gx = side === 'right'
          ? roundCoord(trackBox.contentRight + 12 + lane * 10)
          : roundCoord(trackBox.contentLeft - 12 - lane * 10);
        if (side === 'left' && gx < 6) break;
        const leadOff = Math.min(rowGap * 0.44, 12 + (lane % 4) * 4);
        const leadY = roundCoord(sy - leadOff);
        const approachY = roundCoord(ey + leadOff);
        const pts = [
          { x: sx, y: sy },
          { x: sx, y: leadY },
          { x: gx, y: leadY },
          { x: gx, y: approachY },
          { x: ex, y: approachY },
          { x: ex, y: ey }
        ];
        if (!polylineHitsObstacles(pts, obstacles, 4)) {
          if (side === 'right') laneState.rightOuter = lane + 1;
          else laneState.leftOuter = lane + 1;
          return { kind: 'ortho-gutter-v', d: roundedOrthogonalPath(pts, 9), points: simplifyPoints(pts) };
        }
      }
    }

    const fallbackLane = laneState.rightOuter++;
    const fbLead = Math.min(rowGap * 0.44, 12 + (fallbackLane % 4) * 4);
    const fbX = roundCoord(trackBox.contentRight + 12 + fallbackLane * 10);
    const fbPts = [
      { x: sx, y: sy },
      { x: sx, y: roundCoord(sy - fbLead) },
      { x: fbX, y: roundCoord(sy - fbLead) },
      { x: fbX, y: roundCoord(ey + fbLead) },
      { x: ex, y: roundCoord(ey + fbLead) },
      { x: ex, y: ey }
    ];
    return { kind: 'ortho-gutter-v', d: roundedOrthogonalPath(fbPts, 9), points: simplifyPoints(fbPts) };
  }

  function routeBundledBus(srcNodes, dstNodes, trackBox, obstacles, compact, targetOffsetByKey) {
    if (!Array.isArray(srcNodes) || srcNodes.length <= 1 || !Array.isArray(dstNodes) || dstNodes.length <= 1) {
      return null;
    }

    if (!compact) {
      let maxSrcRight = Number.NEGATIVE_INFINITY;
      let minDstLeft = Number.POSITIVE_INFINITY;
      let sumY = 0;
      for (const s of srcNodes) {
        if (s.right > maxSrcRight) maxSrcRight = s.right;
        sumY += s.cy;
      }
      for (const t of dstNodes) {
        if (t.x < minDstLeft) minDstLeft = t.x;
        sumY += t.cy;
      }
      const gap = minDstLeft - maxSrcRight;
      if (gap < 24) return null;

      const hubX = roundCoord((maxSrcRight + minDstLeft) / 2);
      const halfTrunk = Math.min(8, Math.max(3, gap * 0.12));
      const hubX1 = roundCoord(hubX - halfTrunk);
      const hubX2 = roundCoord(hubX + halfTrunk);
      const meanY = sumY / (srcNodes.length + dstNodes.length);
      const minY = trackBox.contentTop + 12;
      const maxY = Math.max(minY, trackBox.contentBottom - 12);
      const yOffsets = [0, -18, 18, -36, 36];

      for (let oi = 0; oi < yOffsets.length; oi++) {
        const hubY = roundCoord(Math.max(minY, Math.min(maxY, meanY + yOffsets[oi])));
        const trunkPts = [{ x: hubX1, y: hubY }, { x: hubX2, y: hubY }];
        if (polylineHitsObstacles(trunkPts, obstacles, 5)) continue;

        let ok = true;
        const collectors = [];
        for (const s of srcNodes) {
          if (s.right >= hubX1) { ok = false; break; }
          const dx = Math.max(10, (hubX1 - s.right) * 0.5);
          const p0 = { x: s.right, y: s.cy };
          const p1 = { x: roundCoord(s.right + dx), y: s.cy };
          const p2 = { x: roundCoord(hubX1 - dx), y: hubY };
          const p3 = { x: hubX1, y: hubY };
          if (bezierHitsObstacles(p0, p1, p2, p3, obstacles, 5)) { ok = false; break; }
          collectors.push({
            src: s,
            d: `M ${roundCoord(p0.x)} ${roundCoord(p0.y)} C ${p1.x} ${roundCoord(p1.y)}, ${p2.x} ${p2.y}, ${p3.x} ${p3.y}`,
            points: [p0, p3]
          });
        }
        if (!ok) continue;

        const distributors = [];
        for (const t of dstNodes) {
          if (hubX2 >= t.x) { ok = false; break; }
          const off = targetOffsetByKey ? (targetOffsetByKey.get(t.key) || 0) : 0;
          const ey = roundCoord(t.cy + off);
          const dx = Math.max(10, (t.x - hubX2) * 0.5);
          const q0 = { x: hubX2, y: hubY };
          const q1 = { x: roundCoord(hubX2 + dx), y: hubY };
          const q2 = { x: roundCoord(t.x - dx), y: ey };
          const q3 = { x: t.x, y: ey };
          if (bezierHitsObstacles(q0, q1, q2, q3, obstacles, 5)) { ok = false; break; }
          distributors.push({
            dst: t,
            d: `M ${q0.x} ${q0.y} C ${q1.x} ${q1.y}, ${q2.x} ${q2.y}, ${roundCoord(q3.x)} ${q3.y}`,
            tailC: `C ${q1.x} ${q1.y}, ${q2.x} ${q2.y}, ${roundCoord(q3.x)} ${q3.y}`,
            points: [q0, q3]
          });
        }
        if (!ok) continue;

        return {
          collectors,
          trunk: { d: `M ${hubX1} ${hubY} L ${hubX2} ${hubY}`, tailL: `L ${hubX2} ${hubY}`, points: trunkPts },
          distributors
        };
      }
      return null;
    }

    // Mobile (compact): strictly Bottom -> Top
    let minSrcTop = Number.POSITIVE_INFINITY;
    let maxDstBottom = Number.NEGATIVE_INFINITY;
    let sumX = 0;
    for (const s of srcNodes) {
      if (s.y < minSrcTop) minSrcTop = s.y;
      sumX += s.cx;
    }
    for (const t of dstNodes) {
      if (t.bottom > maxDstBottom) maxDstBottom = t.bottom;
      sumX += t.cx;
    }
    const gap = minSrcTop - maxDstBottom;
    if (gap < 20) return null;

    const hubY = roundCoord((minSrcTop + maxDstBottom) / 2);
    const halfTrunk = Math.min(6, Math.max(2, gap * 0.12));
    const hubY1 = roundCoord(hubY + halfTrunk);
    const hubY2 = roundCoord(hubY - halfTrunk);
    const meanX = sumX / (srcNodes.length + dstNodes.length);
    const minX = trackBox.contentLeft + 16;
    const maxX = Math.max(minX, trackBox.contentRight - 16);
    const xOffsets = [0, 18, -18, 36, -36];

    for (let oi = 0; oi < xOffsets.length; oi++) {
      const hubX = roundCoord(Math.max(minX, Math.min(maxX, meanX + xOffsets[oi])));
      const trunkPts = [{ x: hubX, y: hubY1 }, { x: hubX, y: hubY2 }];
      if (polylineHitsObstacles(trunkPts, obstacles, 5)) continue;

      let ok = true;
      const collectors = [];
      for (const s of srcNodes) {
        if (s.y <= hubY1) { ok = false; break; }
        const dy = Math.max(8, (s.y - hubY1) * 0.5);
        const p0 = { x: s.cx, y: s.y };
        const p1 = { x: s.cx, y: roundCoord(s.y - dy) };
        const p2 = { x: hubX, y: roundCoord(hubY1 + dy) };
        const p3 = { x: hubX, y: hubY1 };
        if (bezierHitsObstacles(p0, p1, p2, p3, obstacles, 5)) { ok = false; break; }
        collectors.push({
          src: s,
          d: `M ${roundCoord(p0.x)} ${roundCoord(p0.y)} C ${roundCoord(p1.x)} ${p1.y}, ${p2.x} ${p2.y}, ${p3.x} ${p3.y}`,
          points: [p0, p3]
        });
      }
      if (!ok) continue;

      const distributors = [];
      for (const t of dstNodes) {
        if (hubY2 <= t.bottom) { ok = false; break; }
        const off = targetOffsetByKey ? (targetOffsetByKey.get(t.key) || 0) : 0;
        const ex = roundCoord(t.cx + off);
        const dy = Math.max(8, (hubY2 - t.bottom) * 0.5);
        const q0 = { x: hubX, y: hubY2 };
        const q1 = { x: hubX, y: roundCoord(hubY2 - dy) };
        const q2 = { x: ex, y: roundCoord(t.bottom + dy) };
        const q3 = { x: ex, y: t.bottom };
        if (bezierHitsObstacles(q0, q1, q2, q3, obstacles, 5)) { ok = false; break; }
        distributors.push({
          dst: t,
          d: `M ${q0.x} ${q0.y} C ${q1.x} ${q1.y}, ${q2.x} ${q2.y}, ${q3.x} ${roundCoord(q3.y)}`,
          tailC: `C ${q1.x} ${q1.y}, ${q2.x} ${q2.y}, ${q3.x} ${roundCoord(q3.y)}`,
          points: [q0, q3]
        });
      }
      if (!ok) continue;

      return {
        collectors,
        trunk: { d: `M ${hubX} ${hubY1} L ${hubX} ${hubY2}`, tailL: `L ${hubX} ${hubY2}`, points: trunkPts },
        distributors
      };
    }
    return null;
  }

  function intraEdgeVisualClass(srcNode, dstNode, chainState, edgeKind) {
    let base = 'queued';
    let marker = 'arrow-intra';
    if (isFlowNodeFailed(srcNode) || isFlowNodeFailed(dstNode)) {
      base = 'failed';
      marker = 'arrow-failed';
    } else if (dstNode.status === 'running' || srcNode.status === 'running') {
      base = 'active';
      marker = 'arrow-active';
    } else if (srcNode.status === 'done' && dstNode.status === 'done') {
      base = 'done';
      marker = 'arrow-done';
    }
    const inferredCls = edgeKind === 'inferred' ? ' inferred' : '';
    if (chainState === 'active') {
      return { cls: `${base}${inferredCls} chain-active`, marker: 'arrow-selected' };
    }
    if (chainState === 'dim') {
      return { cls: `${base}${inferredCls} chain-dim`, marker };
    }
    return { cls: `${base}${inferredCls}`, marker };
  }

  function findSessionTitleByID(sessionId) {
    const sid = String(sessionId || '').trim();
    if (!sid) return '';
    if (Array.isArray(state.sessions)) {
      const hit = state.sessions.find((s) => s && s.id === sid && String(s.title || '').trim() !== '');
      if (hit) return String(hit.title).trim();
    }
    if (typeof AceLab.allSessionsFlat === 'function') {
      const hit = AceLab.allSessionsFlat().find((s) => s && s.id === sid && String(s.title || '').trim() !== '');
      if (hit) return String(hit.title).trim();
    }
    const buckets = state.sessionsBuckets;
    if (buckets && typeof buckets === 'object') {
      const lists = [buckets.needs_attention, buckets.active_now, buckets.recent];
      for (let i = 0; i < lists.length; i++) {
        const arr = lists[i];
        if (!Array.isArray(arr)) continue;
        const hit = arr.find((s) => s && s.id === sid && String(s.title || '').trim() !== '');
        if (hit) return String(hit.title).trim();
      }
    }
    return '';
  }

  function resolveWorkflowTitle(runs, originSessionId) {
    for (let i = 0; i < runs.length; i++) {
      const ost = String(runs[i].origin_session_title || '').trim();
      if (ost) return ost;
    }
    if (originSessionId) {
      const sessTitle = findSessionTitleByID(originSessionId);
      if (sessTitle) return sessTitle;
    }
    for (let i = 0; i < runs.length; i++) {
      const rt = String(runs[i].title || '').trim();
      if (rt) return rt;
    }
    return tr('flow.default_workflow_title', 'Workflow', 'ワークフロー');
  }

  function inferWorkflowComponentTransitions(
    components, entryByKey, edgeSeen, allParentsByKey, allChildrenByKey, inferredEdges, transitionGroups
  ) {
    const m = components.length;
    if (m <= 1) return;

    const tieBreakBefore = (a, b) => {
      if (a.runIdx !== b.runIdx) return a.runIdx < b.runIdx;
      if (a.startTs !== b.startTs) return a.startTs < b.startTs;
      return a.compIdx < b.compIdx;
    };

    const rawPrecedes = (a, b) => {
      if (a.compIdx === b.compIdx) return false;
      // Mandatory Zone Safety: NEVER create a Zone 1 -> Zone 0 inversion across NOW
      if (a.maxZone > b.minZone) return false;
      if (a.runIdx < b.runIdx) {
        if (a.endTs < Number.POSITIVE_INFINITY && a.endTs > 0 && b.startTs > 0) {
          return a.endTs <= b.startTs + 2;
        }
        if (a.allTerminal) return true;
        if (a.startTs > 0 && b.startTs > 0) return false;
        return true;
      }
      if (a.runIdx === b.runIdx) {
        const tempBefore =
          a.allTerminal &&
          a.endTs > 0 &&
          a.endTs < Number.POSITIVE_INFINITY &&
          b.startTs > 0 &&
          a.endTs <= b.startTs;
        const waveBefore = a.maxWave < b.minWave;
        return tempBefore || waveBefore;
      }
      return false;
    };

    // Build asymmetry-enforced candidate adjacency
    const rawAdj = Array.from({ length: m }, () => Array(m).fill(false));
    for (let i = 0; i < m; i++) {
      for (let j = 0; j < m; j++) {
        if (i !== j && rawPrecedes(components[i], components[j])) {
          rawAdj[i][j] = true;
        }
      }
    }
    const candEdges = [];
    for (let i = 0; i < m; i++) {
      for (let j = i + 1; j < m; j++) {
        if (rawAdj[i][j] && rawAdj[j][i]) {
          if (tieBreakBefore(components[i], components[j])) candEdges.push([i, j]);
          else candEdges.push([j, i]);
        } else if (rawAdj[i][j]) {
          candEdges.push([i, j]);
        } else if (rawAdj[j][i]) {
          candEdges.push([j, i]);
        }
      }
    }
    candEdges.sort((e1, e2) => {
      const a1 = components[e1[0]];
      const a2 = components[e2[0]];
      if (a1.runIdx !== a2.runIdx) return a1.runIdx - a2.runIdx;
      if (a1.startTs !== a2.startTs) return a1.startTs - a2.startTs;
      if (a1.compIdx !== a2.compIdx) return a1.compIdx - a2.compIdx;
      const b1 = components[e1[1]];
      const b2 = components[e2[1]];
      if (b1.runIdx !== b2.runIdx) return b1.runIdx - b2.runIdx;
      if (b1.startTs !== b2.startTs) return b1.startTs - b2.startTs;
      return b1.compIdx - b2.compIdx;
    });

    // Accept edges in canonical order while guaranteeing strict acyclicity
    const adj = Array.from({ length: m }, () => Array(m).fill(false));
    const canReach = (start, goal) => {
      const seen = Array(m).fill(false);
      const q = [start];
      seen[start] = true;
      for (let qi = 0; qi < q.length; qi++) {
        const u = q[qi];
        if (u === goal) return true;
        for (let v = 0; v < m; v++) {
          if (adj[u][v] && !seen[v]) {
            seen[v] = true;
            q.push(v);
          }
        }
      }
      return false;
    };
    for (let i = 0; i < candEdges.length; i++) {
      const [u, v] = candEdges[i];
      if (!canReach(v, u)) {
        adj[u][v] = true;
      }
    }

    // Transitive closure + Transitive Reduction (Hasse diagram)
    const reach = adj.map((row) => row.slice());
    for (let k = 0; k < m; k++) {
      for (let i = 0; i < m; i++) {
        if (!reach[i][k]) continue;
        for (let j = 0; j < m; j++) {
          if (reach[k][j]) reach[i][j] = true;
        }
      }
    }
    const hasseTargetsByComp = Array.from({ length: m }, () => []);
    for (let i = 0; i < m; i++) {
      for (let j = 0; j < m; j++) {
        if (!adj[i][j]) continue;
        let transitive = false;
        for (let k = 0; k < m; k++) {
          if (k !== i && k !== j && reach[i][k] && reach[k][j]) {
            transitive = true;
            break;
          }
        }
        if (!transitive) {
          hasseTargetsByComp[i].push(j);
        }
      }
    }

    // Coalesce complete bipartite Hasse groups sharing identical target sets
    const groupedByTargets = new Map();
    const targetKeyOrder = [];
    for (let i = 0; i < m; i++) {
      const tgts = hasseTargetsByComp[i];
      if (tgts.length === 0) continue;
      const tk = tgts.join(',');
      if (!groupedByTargets.has(tk)) {
        groupedByTargets.set(tk, { fromComps: [], toComps: tgts });
        targetKeyOrder.push(tk);
      }
      groupedByTargets.get(tk).fromComps.push(i);
    }

    for (let gi = 0; gi < targetKeyOrder.length; gi++) {
      const g = groupedByTargets.get(targetKeyOrder[gi]);
      const srcKeys = [];
      const srcSeen = new Set();
      for (const ci of g.fromComps) {
        for (const sk of components[ci].sinks) {
          if (!srcSeen.has(sk)) {
            srcSeen.add(sk);
            srcKeys.push(sk);
          }
        }
      }
      const dstKeys = [];
      const dstSeen = new Set();
      for (const cj of g.toComps) {
        for (const dk of components[cj].roots) {
          if (!dstSeen.has(dk)) {
            dstSeen.add(dk);
            dstKeys.push(dk);
          }
        }
      }
      if (srcKeys.length === 0 || dstKeys.length === 0) continue;

      transitionGroups.push({ sources: srcKeys, targets: dstKeys, edgeKind: 'inferred' });
      for (const sk of srcKeys) {
        const sEntry = entryByKey.get(sk);
        for (const dk of dstKeys) {
          if (sk === dk) continue;
          const ek = `${sk}\0${dk}`;
          if (edgeSeen.has(ek)) continue;
          edgeSeen.add(ek);
          const dEntry = entryByKey.get(dk);
          inferredEdges.push({
            fromKey: sk,
            toKey: dk,
            fromRunId: sEntry.runId,
            toRunId: dEntry.runId,
            from: sEntry.id,
            to: dEntry.id,
            edgeKind: 'inferred'
          });
          allParentsByKey.get(dk).push(sk);
          allChildrenByKey.get(sk).push(dk);
        }
      }
    }
  }

  function analyzeWorkflowBlockedAndZones(entries, entryByKey, explicitParentsByKey, explicitChildrenByKey) {
    const deadMemo = new Map();
    const deadState = new Map();
    const isBranchDead = (nk) => {
      if (deadMemo.has(nk)) return deadMemo.get(nk);
      if (deadState.get(nk) === 1) return false;
      deadState.set(nk, 1);
      const entry = entryByKey.get(nk);
      let dead = false;
      if (entry && entry.node) {
        const st = String(entry.node.status || '').toLowerCase();
        if (isFlowNodeBlockedSource(entry.node)) {
          dead = true;
        } else if (st === 'done' || st === 'skipped') {
          dead = false;
        } else {
          const parents = explicitParentsByKey.get(nk) || [];
          if (parents.length > 0) {
            dead = entry.node.kind === 'select'
              ? parents.every((pk) => isBranchDead(pk))
              : parents.some((pk) => isBranchDead(pk));
          }
        }
      }
      deadState.set(nk, 2);
      deadMemo.set(nk, dead);
      return dead;
    };

    const blockedByKey = new Map();
    for (let i = 0; i < entries.length; i++) {
      const entry = entries[i];
      const st = String(entry.node.status || '').toLowerCase();
      if (st === 'queued' || st === 'pending') {
        const parents = explicitParentsByKey.get(entry.key) || [];
        let blocked = false;
        if (parents.length > 0) {
          blocked = entry.node.kind === 'select'
            ? parents.every((pk) => isBranchDead(pk))
            : parents.some((pk) => isBranchDead(pk));
        }
        blockedByKey.set(entry.key, blocked);
      } else {
        blockedByKey.set(entry.key, false);
      }
    }

    const zoneByKey = new Map();
    const z1Queue = [];
    for (let i = 0; i < entries.length; i++) {
      const entry = entries[i];
      const z = isFlowNodeZone0Initial(entry.node, Boolean(blockedByKey.get(entry.key))) ? 0 : 1;
      zoneByKey.set(entry.key, z);
      if (z === 1) z1Queue.push(entry.key);
    }
    for (let qi = 0; qi < z1Queue.length; qi++) {
      const u = z1Queue[qi];
      const kids = explicitChildrenByKey.get(u) || [];
      for (let i = 0; i < kids.length; i++) {
        const v = kids[i];
        if (zoneByKey.get(v) !== 1) {
          zoneByKey.set(v, 1);
          z1Queue.push(v);
        }
      }
    }
    return { blockedByKey, zoneByKey };
  }

  function buildWorkflowTracks(flows) {
    const list = Array.isArray(flows) ? flows.filter((f) => f && f.id) : [];
    const groups = new Map();
    const groupOrder = [];
    for (let i = 0; i < list.length; i++) {
      const run = list[i];
      const originSessionId = String(run.origin_session_id || '').trim();
      const groupId = originSessionId ? `session:${originSessionId}` : `run:${run.id}`;
      if (!groups.has(groupId)) {
        groups.set(groupId, { id: groupId, originSessionId, runs: [] });
        groupOrder.push(groupId);
      }
      groups.get(groupId).runs.push(run);
    }

    const tracks = [];
    for (let gi = 0; gi < groupOrder.length; gi++) {
      const grp = groups.get(groupOrder[gi]);
      const runs = grp.runs.slice().sort((a, b) =>
        (Number(a.created_at || 0) - Number(b.created_at || 0)) || String(a.id).localeCompare(String(b.id))
      );
      const entries = [];
      const entryByKey = new Map();
      const explicitParentsByKey = new Map();
      const explicitChildrenByKey = new Map();
      const explicitUndirectedByKey = new Map();
      const explicitEdges = [];
      const edgeSeen = new Set();

      for (let runIdx = 0; runIdx < runs.length; runIdx++) {
        const run = runs[runIdx];
        const rawNodes = Array.isArray(run.nodes) ? run.nodes.filter((n) => n && n.id) : [];
        for (let ni = 0; ni < rawNodes.length; ni++) {
          const n = rawNodes[ni];
          const nk = `${run.id}:${n.id}`;
          if (entryByKey.has(nk)) continue;
          const entry = { key: nk, runId: run.id, runIdx, run, id: n.id, node: n };
          entries.push(entry);
          entryByKey.set(nk, entry);
          explicitParentsByKey.set(nk, []);
          explicitChildrenByKey.set(nk, []);
          explicitUndirectedByKey.set(nk, []);
        }
        const rawEdges = Array.isArray(run.edges) ? run.edges.filter(Boolean) : [];
        for (let ei = 0; ei < rawEdges.length; ei++) {
          const e = rawEdges[ei];
          const from = e.from || e.from_node_id || '';
          const to = e.to || e.to_node_id || '';
          if (!from || !to || from === to) continue;
          const fromKey = `${run.id}:${from}`;
          const toKey = `${run.id}:${to}`;
          if (!entryByKey.has(fromKey) || !entryByKey.has(toKey)) continue;
          const ek = `${fromKey}\0${toKey}`;
          if (edgeSeen.has(ek)) continue;
          edgeSeen.add(ek);
          explicitEdges.push({ fromKey, toKey, fromRunId: run.id, toRunId: run.id, from, to, edgeKind: 'explicit' });
          explicitParentsByKey.get(toKey).push(fromKey);
          explicitChildrenByKey.get(fromKey).push(toKey);
          explicitUndirectedByKey.get(fromKey).push(toKey);
          explicitUndirectedByKey.get(toKey).push(fromKey);
        }
      }
      if (entries.length === 0) continue;

      const { blockedByKey, zoneByKey } = analyzeWorkflowBlockedAndZones(
        entries, entryByKey, explicitParentsByKey, explicitChildrenByKey
      );

      const sortedSeeds = entries.slice().sort((a, b) =>
        (a.runIdx - b.runIdx) || String(a.id).localeCompare(String(b.id))
      );
      const visited = new Set();
      const components = [];
      for (let i = 0; i < sortedSeeds.length; i++) {
        const seed = sortedSeeds[i];
        if (visited.has(seed.key)) continue;
        visited.add(seed.key);
        const q = [seed.key];
        const keys = [];
        for (let qi = 0; qi < q.length; qi++) {
          const cur = q[qi];
          keys.push(cur);
          const nbrs = explicitUndirectedByKey.get(cur) || [];
          for (let j = 0; j < nbrs.length; j++) {
            if (!visited.has(nbrs[j])) {
              visited.add(nbrs[j]);
              q.push(nbrs[j]);
            }
          }
        }
        const roots = keys.filter((k) => (explicitParentsByKey.get(k) || []).length === 0);
        const sinks = keys.filter((k) => (explicitChildrenByKey.get(k) || []).length === 0);
        let minZone = 1;
        let maxZone = 0;
        let minStart = Number.POSITIVE_INFINITY;
        let maxFin = 0;
        let maxUpd = 0;
        let minWave = Number.POSITIVE_INFINITY;
        let maxWave = Number.NEGATIVE_INFINITY;
        for (let j = 0; j < keys.length; j++) {
          const e = entryByKey.get(keys[j]);
          const z = zoneByKey.get(keys[j]);
          if (z < minZone) minZone = z;
          if (z > maxZone) maxZone = z;
          const stTs = Number(e.node.started_at || 0);
          if (stTs > 0 && stTs < minStart) minStart = stTs;
          const fnTs = Number(e.node.finished_at || 0);
          if (fnTs > maxFin) maxFin = fnTs;
          const upTs = Number(e.node.updated_at || 0);
          if (upTs > maxUpd) maxUpd = upTs;
          const wv = Number(e.node.wave_index || 1);
          if (wv < minWave) minWave = wv;
          if (wv > maxWave) maxWave = wv;
        }
        const rep = entryByKey.get(keys[0]);
        const runCreated = Number(rep.run.created_at || 0);
        const runFinished = Number(rep.run.finished_at || 0);
        const allTerminal = maxZone === 0;
        components.push({
          compIdx: components.length,
          runIdx: rep.runIdx,
          keys,
          roots: roots.length > 0 ? roots : [keys[0]],
          sinks: sinks.length > 0 ? sinks : [keys[keys.length - 1]],
          minZone,
          maxZone,
          allTerminal,
          startTs: Number.isFinite(minStart) ? minStart : (runCreated > 0 ? runCreated : 0),
          endTs: allTerminal
            ? (maxFin > 0 ? maxFin : (runFinished > 0 ? runFinished : maxUpd))
            : Number.POSITIVE_INFINITY,
          minWave: Number.isFinite(minWave) ? minWave : 1,
          maxWave: Number.isFinite(maxWave) ? maxWave : 1
        });
      }

      const allParentsByKey = new Map();
      const allChildrenByKey = new Map();
      for (let i = 0; i < entries.length; i++) {
        const nk = entries[i].key;
        allParentsByKey.set(nk, (explicitParentsByKey.get(nk) || []).slice());
        allChildrenByKey.set(nk, (explicitChildrenByKey.get(nk) || []).slice());
      }
      const inferredEdges = [];
      const transitionGroups = [];
      inferWorkflowComponentTransitions(
        components, entryByKey, edgeSeen, allParentsByKey, allChildrenByKey, inferredEdges, transitionGroups
      );

      let hasZone0 = false;
      let hasZone1 = false;
      let hasFailed = runs.length === 1 && runs[0].status === 'failed';
      let maxNodeUpd = 0;
      let doneCount = 0;
      let projectId = '';
      for (let i = 0; i < entries.length; i++) {
        const e = entries[i];
        if (zoneByKey.get(e.key) === 0) hasZone0 = true;
        else hasZone1 = true;
        if (isFlowNodeFailed(e.node)) hasFailed = true;
        if (e.node.status === 'done') doneCount++;
        const upd = Number(e.node.updated_at || 0);
        if (upd > maxNodeUpd) maxNodeUpd = upd;
        if (!projectId && e.node.project_id) projectId = e.node.project_id;
      }
      if (!projectId) {
        const projRun = runs.find((r) => r && r.project_id);
        if (projRun) projectId = projRun.project_id;
      }
      const maxRunCreated = runs.reduce((acc, r) => Math.max(acc, Number(r.created_at || 0)), 0);
      tracks.push({
        id: grp.id,
        originSessionId: grp.originSessionId,
        title: resolveWorkflowTitle(runs, grp.originSessionId),
        projectId,
        runs,
        runId: runs[0].id,
        run: runs[0],
        entries,
        entryByKey,
        explicitEdges,
        inferredEdges,
        edges: explicitEdges.concat(inferredEdges),
        transitionGroups,
        allParentsByKey,
        allChildrenByKey,
        zoneByKey,
        blockedByKey,
        hasZone0,
        hasZone1,
        hasActive: hasZone1,
        hasFailed,
        sortTs: maxNodeUpd > 0 ? maxNodeUpd : maxRunCreated,
        doneCount,
        totalCount: entries.length
      });
    }
    return tracks;
  }

  function solveColumnPositions(targets, itemSize, itemGap, trackSpan) {
    const k = targets.length;
    if (k === 0) return [];
    const step = itemSize + itemGap;
    const maxShift = Math.max(0, trackSpan - itemSize - (k - 1) * step);
    const blocks = [];
    for (let i = 0; i < k; i++) {
      blocks.push({ start: i, count: 1, sum: targets[i] - i * step });
      while (blocks.length >= 2) {
        const prev = blocks[blocks.length - 2];
        const curr = blocks[blocks.length - 1];
        if (prev.sum / prev.count > curr.sum / curr.count) {
          prev.count += curr.count;
          prev.sum += curr.sum;
          blocks.pop();
        } else {
          break;
        }
      }
    }
    const out = new Array(k);
    for (let b = 0; b < blocks.length; b++) {
      const blk = blocks[b];
      const w = Math.max(0, Math.min(maxShift, blk.sum / blk.count));
      for (let j = blk.start; j < blk.start + blk.count; j++) {
        out[j] = roundCoord(w + j * step);
      }
    }
    return out;
  }

  function assignTrackColumnsAndRows(track, compact) {
    const { entries, allParentsByKey, allChildrenByKey, zoneByKey } = track;
    const trackKeySet = new Set(entries.map((e) => e.key));
    const colByKey = new Map();

    const z0Visit = new Map();
    const computeZ0Col = (nk) => {
      if (colByKey.has(nk)) return colByKey.get(nk);
      if (z0Visit.get(nk) === 1) return -1;
      z0Visit.set(nk, 1);
      const kids = (allChildrenByKey.get(nk) || []).filter((v) => trackKeySet.has(v) && zoneByKey.get(v) === 0);
      let c = -1;
      for (let i = 0; i < kids.length; i++) {
        const cand = computeZ0Col(kids[i]) - 1;
        if (cand < c) c = cand;
      }
      z0Visit.set(nk, 2);
      colByKey.set(nk, c);
      return c;
    };

    const z1Visit = new Map();
    const computeZ1Col = (nk) => {
      if (colByKey.has(nk)) return colByKey.get(nk);
      if (z1Visit.get(nk) === 1) return 0;
      z1Visit.set(nk, 1);
      const parents = (allParentsByKey.get(nk) || []).filter((u) => trackKeySet.has(u) && zoneByKey.get(u) === 1);
      let c = 0;
      for (let i = 0; i < parents.length; i++) {
        const cand = computeZ1Col(parents[i]) + 1;
        if (cand > c) c = cand;
      }
      z1Visit.set(nk, 2);
      colByKey.set(nk, c);
      return c;
    };

    for (let i = 0; i < entries.length; i++) {
      const e = entries[i];
      if (zoneByKey.get(e.key) === 0) computeZ0Col(e.key);
      else computeZ1Col(e.key);
    }

    const colsOrdered = new Map();
    for (let i = 0; i < entries.length; i++) {
      const e = entries[i];
      const c = colByKey.get(e.key);
      if (!colsOrdered.has(c)) colsOrdered.set(c, []);
      colsOrdered.get(c).push(e);
    }
    const sortedCols = Array.from(colsOrdered.keys()).sort((a, b) => a - b);

    const tieCompare = (a, b) => {
      const ca = a.node.completed_order > 0 ? Number(a.node.completed_order) : Number.MAX_SAFE_INTEGER;
      const cb = b.node.completed_order > 0 ? Number(b.node.completed_order) : Number.MAX_SAFE_INTEGER;
      if (ca !== cb) return ca - cb;
      if (a.runIdx !== b.runIdx) return a.runIdx - b.runIdx;
      return String(a.id).localeCompare(String(b.id));
    };

    // Initial deterministic order and centered rank positions
    const rankPosByKey = new Map();
    const updateColRanks = (colNodes) => {
      const mid = (colNodes.length - 1) / 2;
      for (let i = 0; i < colNodes.length; i++) {
        rankPosByKey.set(colNodes[i].key, i - mid);
      }
    };
    for (let ci = 0; ci < sortedCols.length; ci++) {
      const c = sortedCols[ci];
      const colNodes = colsOrdered.get(c).slice().sort(tieCompare);
      colsOrdered.set(c, colNodes);
      updateColRanks(colNodes);
    }

    // 2-pass barycenter crossing minimization: forward (parents), then backward (children)
    const runBaryPass = (colSeq, useParents) => {
      for (let ci = 0; ci < colSeq.length; ci++) {
        const c = colSeq[ci];
        const colNodes = colsOrdered.get(c).slice();
        if (colNodes.length > 1) {
          const baryMap = new Map();
          for (let i = 0; i < colNodes.length; i++) {
            const e = colNodes[i];
            const rels = useParents ? (allParentsByKey.get(e.key) || []) : (allChildrenByKey.get(e.key) || []);
            let sum = 0;
            let cnt = 0;
            for (let j = 0; j < rels.length; j++) {
              const rk = rels[j];
              if (!rankPosByKey.has(rk)) continue;
              const rCol = colByKey.get(rk);
              if (useParents ? rCol < c : rCol > c) {
                sum += rankPosByKey.get(rk);
                cnt++;
              }
            }
            baryMap.set(e.key, cnt > 0 ? sum / cnt : Number.POSITIVE_INFINITY);
          }
          colNodes.sort((a, b) => {
            const ba = baryMap.get(a.key);
            const bb = baryMap.get(b.key);
            if (ba !== bb) {
              if (!Number.isFinite(ba)) return 1;
              if (!Number.isFinite(bb)) return -1;
              return ba - bb;
            }
            return tieCompare(a, b);
          });
          colsOrdered.set(c, colNodes);
        }
        updateColRanks(colNodes);
      }
    };
    runBaryPass(sortedCols, true);
    runBaryPass(sortedCols.slice().reverse(), false);

    let maxRows = 1;
    let anchorIdx = 0;
    for (let ci = 0; ci < sortedCols.length; ci++) {
      const len = colsOrdered.get(sortedCols[ci]).length;
      if (len > maxRows) {
        maxRows = len;
        anchorIdx = ci;
      }
    }

    // Neighbor-aligned secondary-axis placement
    const itemSize = compact ? NODE_W_COMPACT : NODE_H;
    const itemGap = compact ? COL_GAP_COMPACT : ROW_GAP;
    const step = itemSize + itemGap;
    const trackSpan = maxRows * itemSize + Math.max(0, maxRows - 1) * itemGap;
    const localOffsetByKey = new Map();

    const placeCol = (c, mode) => {
      const colNodes = colsOrdered.get(c);
      const colSpan = colNodes.length * itemSize + Math.max(0, colNodes.length - 1) * itemGap;
      const defaultStart = (trackSpan - colSpan) / 2;
      const targets = colNodes.map((e, idx) => {
        if (mode === 'uniform') return idx * step;
        let sum = 0;
        let cnt = 0;
        if (mode === 'parents' || mode === 'both') {
          const ps = allParentsByKey.get(e.key) || [];
          for (let j = 0; j < ps.length; j++) {
            if (localOffsetByKey.has(ps[j])) { sum += localOffsetByKey.get(ps[j]); cnt++; }
          }
        }
        if (mode === 'children' || mode === 'both') {
          const cs = allChildrenByKey.get(e.key) || [];
          for (let j = 0; j < cs.length; j++) {
            if (localOffsetByKey.has(cs[j])) { sum += localOffsetByKey.get(cs[j]); cnt++; }
          }
        }
        return cnt > 0 ? (sum / cnt) : (defaultStart + idx * step);
      });
      const solved = solveColumnPositions(targets, itemSize, itemGap, trackSpan);
      for (let i = 0; i < colNodes.length; i++) {
        localOffsetByKey.set(colNodes[i].key, solved[i]);
      }
    };

    if (sortedCols.length > 0) {
      placeCol(sortedCols[anchorIdx], 'uniform');
      for (let ci = anchorIdx + 1; ci < sortedCols.length; ci++) {
        placeCol(sortedCols[ci], 'parents');
      }
      for (let ci = anchorIdx - 1; ci >= 0; ci--) {
        placeCol(sortedCols[ci], 'children');
      }
      for (let ci = 0; ci < sortedCols.length; ci++) {
        if (colsOrdered.get(sortedCols[ci]).length < maxRows) {
          placeCol(sortedCols[ci], 'both');
        }
      }
    }

    return { colByKey, sortedCols, colsOrdered, maxRows, trackSpan, localOffsetByKey };
  }

  function computeConnectedChain(tracks, selectedRunId, selectedNodeId) {
    if (!selectedRunId || !selectedNodeId) return null;
    const selKey = `${selectedRunId}:${selectedNodeId}`;
    const trk = Array.isArray(tracks)
      ? tracks.find((t) => t && t.entryByKey && t.entryByKey.has(selKey))
      : null;
    if (!trk) return null;
    const chain = new Set([selKey]);
    const upQ = [selKey];
    for (let i = 0; i < upQ.length; i++) {
      const ps = trk.allParentsByKey.get(upQ[i]) || [];
      for (let j = 0; j < ps.length; j++) {
        if (!chain.has(ps[j])) {
          chain.add(ps[j]);
          upQ.push(ps[j]);
        }
      }
    }
    const downQ = [selKey];
    for (let i = 0; i < downQ.length; i++) {
      const cs = trk.allChildrenByKey.get(downQ[i]) || [];
      for (let j = 0; j < cs.length; j++) {
        if (!chain.has(cs[j])) {
          chain.add(cs[j]);
          downQ.push(cs[j]);
        }
      }
    }
    return { trackId: trk.id, keys: chain };
  }

  function busGroupVisualClass(srcNodes, dstNodes, chainState) {
    let base = 'queued';
    let marker = 'arrow-intra';
    const anyFailed = srcNodes.some((s) => isFlowNodeFailed(s.node)) || dstNodes.some((t) => isFlowNodeFailed(t.node));
    const anyRunning = srcNodes.some((s) => s.node.status === 'running') || dstNodes.some((t) => t.node.status === 'running');
    const allDone = srcNodes.every((s) => s.node.status === 'done') && dstNodes.every((t) => t.node.status === 'done');
    if (anyFailed) {
      base = 'failed';
      marker = 'arrow-failed';
    } else if (anyRunning) {
      base = 'active';
      marker = 'arrow-active';
    } else if (allDone) {
      base = 'done';
      marker = 'arrow-done';
    }
    if (chainState === 'active') {
      return { cls: `${base} inferred chain-active`, marker: 'arrow-selected' };
    }
    if (chainState === 'dim') {
      return { cls: `${base} inferred chain-dim`, marker };
    }
    return { cls: `${base} inferred`, marker };
  }

  function routeTrackEdges(tObj, globalObstacles, nowTagObstacle, compact, chain, intraEdges, busEdges) {
    const laneState = { topOuter: 0, botOuter: 0, leftOuter: 0, rightOuter: 0, corridors: new Map() };
    const trackNodeKeySet = new Set(tObj.nodes.map((n) => n.key));
    const baseObstacles = globalObstacles.slice();
    if (nowTagObstacle) baseObstacles.push(nowTagObstacle);

    // 1. Identify which many-to-many inferred transition groups qualify for a clean bundled bus
    const bundledPairKeys = new Set();
    const plannedBuses = [];
    const groups = Array.isArray(tObj.transitionGroups) ? tObj.transitionGroups : [];
    for (let gi = 0; gi < groups.length; gi++) {
      const tg = groups[gi];
      if (!tg || tg.sources.length <= 1 || tg.targets.length <= 1) continue;
      const srcNodes = tg.sources.map((k) => tObj.nodesByKey[k]).filter(Boolean);
      const dstNodes = tg.targets.map((k) => tObj.nodesByKey[k]).filter(Boolean);
      if (srcNodes.length <= 1 || dstNodes.length <= 1) continue;
      const endpointSet = new Set(srcNodes.map((n) => n.key).concat(dstNodes.map((n) => n.key)));
      const busObstacles = baseObstacles.filter((obs) => !obs.key || !endpointSet.has(obs.key));
      const probe = routeBundledBus(srcNodes, dstNodes, tObj, busObstacles, compact, null);
      if (!probe) continue;
      plannedBuses.push({ tg, srcNodes, dstNodes, busObstacles });
      for (const s of srcNodes) {
        for (const t of dstNodes) {
          bundledPairKeys.add(`${s.key}\0${t.key}`);
        }
      }
    }

    // 2. Compute fan-in port offsets per destination across all visual arrivals (buses + non-bundled edges)
    const arrivalsByDst = new Map();
    const addArrival = (dstKey, arrivalId, sortCoord, sortCol) => {
      if (!arrivalsByDst.has(dstKey)) arrivalsByDst.set(dstKey, []);
      arrivalsByDst.get(dstKey).push({ arrivalId, sortCoord, sortCol });
    };
    plannedBuses.forEach((pb, bIdx) => {
      const meanCoord = pb.srcNodes.reduce((acc, s) => acc + (compact ? s.cx : s.cy), 0) / pb.srcNodes.length;
      const maxCol = pb.srcNodes.reduce((acc, s) => Math.max(acc, s.col), Number.NEGATIVE_INFINITY);
      for (const t of pb.dstNodes) {
        addArrival(t.key, `bus:${bIdx}:${t.key}`, meanCoord, maxCol);
      }
    });
    const nonBundledEdges = [];
    tObj.edges.forEach((edge, edgeIdx) => {
      const src = tObj.nodesByKey[edge.fromKey];
      const dst = tObj.nodesByKey[edge.toKey];
      if (!src || !dst || src.key === dst.key) return;
      if (bundledPairKeys.has(`${src.key}\0${dst.key}`)) return;
      nonBundledEdges.push({ edge, edgeIdx, src, dst });
      addArrival(dst.key, `edge:${edge.fromKey}:${edge.toKey}`, compact ? src.cx : src.cy, src.col);
    });

    const offsetByArrivalId = new Map();
    for (const [, list] of arrivalsByDst.entries()) {
      const k = list.length;
      if (k <= 1) {
        if (k === 1) offsetByArrivalId.set(list[0].arrivalId, 0);
        continue;
      }
      list.sort((a, b) => (a.sortCoord - b.sortCoord) || (a.sortCol - b.sortCol) || a.arrivalId.localeCompare(b.arrivalId));
      const maxSpread = compact ? Math.min(34, (k - 1) * 9) : Math.min(24, (k - 1) * 7);
      for (let i = 0; i < k; i++) {
        const off = roundCoord(-maxSpread + (2 * maxSpread * i) / (k - 1));
        offsetByArrivalId.set(list[i].arrivalId, off);
      }
    }

    let maxEdgeBottom = 0;
    let maxEdgeRight = 0;
    const trackPointsExtent = (pts) => {
      if (!Array.isArray(pts)) return;
      for (let i = 0; i < pts.length; i++) {
        if (pts[i].y > maxEdgeBottom) maxEdgeBottom = pts[i].y;
        if (pts[i].x > maxEdgeRight) maxEdgeRight = pts[i].x;
      }
    };

    // 3. Emit bundled buses + their logical intraEdge records
    plannedBuses.forEach((pb, bIdx) => {
      const dstOffsets = new Map();
      for (const t of pb.dstNodes) {
        dstOffsets.set(t.key, offsetByArrivalId.get(`bus:${bIdx}:${t.key}`) || 0);
      }
      const routedBus = routeBundledBus(pb.srcNodes, pb.dstNodes, tObj, pb.busObstacles, compact, dstOffsets);
      if (!routedBus) {
        // Fallback if port offsets caused collision: route individually
        for (const s of pb.srcNodes) {
          for (const t of pb.dstNodes) {
            nonBundledEdges.push({
              edge: { fromKey: s.key, toKey: t.key, from: s.id, to: t.id, edgeKind: 'inferred' },
              edgeIdx: nonBundledEdges.length,
              src: s,
              dst: t
            });
          }
        }
        return;
      }

      const anySrcActive = chain ? pb.srcNodes.some((s) => chain.keys.has(s.key)) : false;
      const anyDstActive = chain ? pb.dstNodes.some((t) => chain.keys.has(t.key)) : false;
      const trunkChainState = chain ? (anySrcActive && anyDstActive ? 'active' : 'dim') : '';
      const trunkVis = busGroupVisualClass(pb.srcNodes, pb.dstNodes, trunkChainState);

      for (const col of routedBus.collectors) {
        const cState = chain ? (chain.keys.has(col.src.key) && anyDstActive ? 'active' : 'dim') : '';
        const vis = busGroupVisualClass([col.src], pb.dstNodes, cState);
        busEdges.push({
          trackId: tObj.id,
          role: 'collector',
          d: col.d,
          points: col.points,
          cls: vis.cls,
          marker: ''
        });
        trackPointsExtent(col.points);
      }
      busEdges.push({
        trackId: tObj.id,
        role: 'trunk',
        d: routedBus.trunk.d,
        points: routedBus.trunk.points,
        cls: trunkVis.cls,
        marker: ''
      });
      trackPointsExtent(routedBus.trunk.points);
      for (const dist of routedBus.distributors) {
        const dState = chain ? (chain.keys.has(dist.dst.key) && anySrcActive ? 'active' : 'dim') : '';
        const vis = busGroupVisualClass(pb.srcNodes, [dist.dst], dState);
        busEdges.push({
          trackId: tObj.id,
          role: 'distributor',
          d: dist.d,
          points: dist.points,
          cls: vis.cls,
          marker: vis.marker
        });
        trackPointsExtent(dist.points);
      }

      // Emit clean logical intraEdge records for every (src, dst) pair
      for (const col of routedBus.collectors) {
        for (const dist of routedBus.distributors) {
          const eChain = chain ? (chain.keys.has(col.src.key) && chain.keys.has(dist.dst.key) ? 'active' : 'dim') : '';
          const vis = intraEdgeVisualClass(col.src.node, dist.dst.node, eChain, 'inferred');
          const pairPts = [
            col.points[0],
            routedBus.trunk.points[0],
            routedBus.trunk.points[1],
            dist.points[dist.points.length - 1]
          ];
          intraEdges.push({
            runId: col.src.runId,
            fromRunId: col.src.runId,
            toRunId: dist.dst.runId,
            trackId: tObj.id,
            from: col.src.id,
            to: dist.dst.id,
            fromKey: col.src.key,
            toKey: dist.dst.key,
            edgeKind: 'inferred',
            bundled: true,
            kind: 'bus',
            d: `${col.d} ${routedBus.trunk.tailL} ${dist.tailC}`,
            points: pairPts,
            cls: vis.cls,
            marker: vis.marker
          });
        }
      }
    });

    // 4. Route all individual (explicit + non-bundled inferred) edges
    for (let i = 0; i < nonBundledEdges.length; i++) {
      const { edge, edgeIdx, src, dst } = nonBundledEdges[i];
      if (!trackNodeKeySet.has(src.key) || !trackNodeKeySet.has(dst.key)) continue;
      const obstacles = baseObstacles.filter((obs) => !obs.key || (obs.key !== src.key && obs.key !== dst.key));
      const targetOffset = offsetByArrivalId.get(`edge:${edge.fromKey}:${edge.toKey}`) || 0;
      const routed = routeIntraFlowEdge(src, dst, tObj, obstacles, edgeIdx, compact, { targetOffset, laneState });
      const edgeChainState = chain
        ? (chain.keys.has(src.key) && chain.keys.has(dst.key) ? 'active' : 'dim')
        : '';
      const vis = intraEdgeVisualClass(src.node, dst.node, edgeChainState, edge.edgeKind);
      trackPointsExtent(routed.points);
      intraEdges.push({
        runId: src.runId,
        fromRunId: src.runId,
        toRunId: dst.runId,
        trackId: tObj.id,
        from: src.id,
        to: dst.id,
        fromKey: src.key,
        toKey: dst.key,
        edgeKind: edge.edgeKind || 'explicit',
        bundled: false,
        kind: routed.kind,
        d: routed.d,
        points: routed.points,
        cls: vis.cls,
        marker: vis.marker
      });
    }

    return { maxEdgeBottom, maxEdgeRight };
  }

  function computeUnifiedFlowLayout(flows, opts) {
    const options = opts || {};
    const compact = Boolean(options.compact);
    const viewportWidth = Number(options.viewportWidth) || 0;
    const viewportHeight = Number(options.viewportHeight) || 0;
    const statusFilter = String(options.statusFilter || state.flowStatusFilter || 'all').toLowerCase();
    const selectedRunId = options.selectedRunId || null;
    const selectedNodeId = options.selectedNodeId || null;

    const allTracks = buildWorkflowTracks(flows);
    allTracks.sort((a, b) => {
      if (a.hasZone1 !== b.hasZone1) return a.hasZone1 ? -1 : 1;
      if (a.sortTs !== b.sortTs) return b.sortTs - a.sortTs;
      return String(a.id).localeCompare(String(b.id));
    });

    const totalTrackCount = allTracks.length;
    const visibleRawTracks = allTracks.filter((trk) => {
      if (statusFilter === 'active') return trk.hasZone1;
      if (statusFilter === 'failed') return trk.hasFailed;
      return true;
    });
    const visibleTrackCount = visibleRawTracks.length;

    if (visibleTrackCount === 0) {
      return {
        boardW: Math.max(compact ? 320 : 600, Math.round(viewportWidth || 0)),
        boardH: Math.max(240, Math.round(viewportHeight || 0)),
        tracks: [],
        clusters: [],
        nodes: [],
        nodesByKey: {},
        intraEdges: [],
        busEdges: [],
        interEdges: [],
        nowAnchor: null,
        totalTrackCount,
        visibleTrackCount: 0
      };
    }

    const nodeW = compact ? NODE_W_COMPACT : NODE_W;
    const nodeH = compact ? NODE_H_COMPACT : NODE_H;
    const colGap = compact ? COL_GAP_COMPACT : COL_GAP;
    const rowGap = compact ? ROW_GAP_COMPACT : ROW_GAP;
    const trackGap = compact ? TRACK_GAP_COMPACT : TRACK_GAP;
    const headerH = compact ? TRACK_HEADER_H_COMPACT : TRACK_HEADER_H;
    const headerGap = compact ? TRACK_HEADER_GAP_COMPACT : TRACK_HEADER_GAP;
    const nowClearance = compact ? NOW_CLEARANCE_COMPACT : NOW_CLEARANCE_DESKTOP;
    const boardPadX = compact ? BOARD_PAD_X_COMPACT : BOARD_PAD_X;
    const boardPadY = compact ? BOARD_PAD_Y_COMPACT : BOARD_PAD_Y;

    const trackLayouts = visibleRawTracks.map((trk) => ({
      track: trk,
      grid: assignTrackColumnsAndRows(trk, compact)
    }));

    let hasAnyZ0 = false;
    let hasAnyZ1 = false;
    let minZ0Col = -1;
    let maxZ1Col = 0;
    for (const tl of trackLayouts) {
      for (const c of tl.grid.sortedCols) {
        if (c < 0) {
          if (!hasAnyZ0 || c < minZ0Col) minZ0Col = c;
          hasAnyZ0 = true;
        } else {
          if (!hasAnyZ1 || c > maxZ1Col) maxZ1Col = c;
          hasAnyZ1 = true;
        }
      }
    }

    const tracks = [];
    const allPlacedNodes = [];
    const nodesByKey = Object.create(null);
    let boardW;
    let boardH;
    let nowAnchor = null;

    if (!compact) {
      const colStep = nodeW + colGap;
      let nowX;
      const z0BaseX = boardPadX;
      let z1BaseX = boardPadX;
      let contentRight;

      if (hasAnyZ0 && hasAnyZ1) {
        const z0Right = z0BaseX + (-1 - minZ0Col) * colStep + nodeW;
        nowX = roundCoord(z0Right + nowClearance);
        z1BaseX = roundCoord(nowX + nowClearance);
        contentRight = roundCoord(z1BaseX + maxZ1Col * colStep + nodeW);
      } else if (hasAnyZ0) {
        const maxNodeRight = z0BaseX + (-1 - minZ0Col) * colStep + nodeW;
        nowX = roundCoord(maxNodeRight + nowClearance);
        contentRight = roundCoord(nowX + nowClearance);
      } else {
        nowX = roundCoord(boardPadX + nowClearance);
        z1BaseX = roundCoord(nowX + nowClearance);
        contentRight = roundCoord(z1BaseX + maxZ1Col * colStep + nodeW);
      }
      const colToX = (c) => (c < 0
        ? roundCoord(z0BaseX + (c - minZ0Col) * colStep)
        : roundCoord(z1BaseX + c * colStep));

      let accY = boardPadY;
      for (const tl of trackLayouts) {
        const trk = tl.track;
        const grid = tl.grid;
        const headerY = accY;
        const nodesTop = roundCoord(headerY + headerH + headerGap);
        const nodesSpanH = grid.trackSpan;
        const nodesBottom = roundCoord(nodesTop + nodesSpanH);
        const trackPlaced = [];
        const trackNodesByKey = Object.create(null);
        const trackNodesById = Object.create(null);
        let minX = Number.POSITIVE_INFINITY;
        let maxR = Number.NEGATIVE_INFINITY;

        for (const c of grid.sortedCols) {
          const colEntries = grid.colsOrdered.get(c) || [];
          const x = colToX(c);
          colEntries.forEach((entry, rIdx) => {
            const localY = grid.localOffsetByKey.get(entry.key) || 0;
            const y = roundCoord(nodesTop + localY);
            const right = roundCoord(x + nodeW);
            const bottom = roundCoord(y + nodeH);
            if (x < minX) minX = x;
            if (right > maxR) maxR = right;
            const placed = {
              key: entry.key,
              runId: entry.runId,
              trackId: trk.id,
              id: entry.id,
              node: entry.node,
              zone: trk.zoneByKey.get(entry.key),
              col: c,
              isBlocked: Boolean(trk.blockedByKey.get(entry.key)),
              chainState: '',
              x,
              y,
              w: nodeW,
              h: nodeH,
              right,
              bottom,
              cx: roundCoord(x + nodeW / 2),
              cy: roundCoord(y + nodeH / 2),
              gridCol: c,
              gridRow: rIdx,
              rowIdx: rIdx,
              colInRow: 0
            };
            nodesByKey[entry.key] = placed;
            trackPlaced.push(placed);
            trackNodesByKey[entry.key] = placed;
            if (!trackNodesById[entry.id]) trackNodesById[entry.id] = placed;
            allPlacedNodes.push(placed);
          });
        }

        if (!Number.isFinite(minX)) minX = boardPadX;
        if (!Number.isFinite(maxR)) maxR = minX + nodeW;
        const spanW = roundCoord(maxR - minX);
        const headerMaxW = Math.max(spanW, 280);
        const headerBox = {
          x: minX,
          y: headerY,
          right: roundCoord(minX + headerMaxW),
          bottom: roundCoord(headerY + headerH)
        };
        const bandX = roundCoord(Math.max(4, minX - 14));
        const bandY = roundCoord(Math.max(4, headerY - 8));
        const bandW = roundCoord(spanW + 28);
        const bandH = roundCoord((nodesBottom - headerY) + 18);

        tracks.push({
          id: trk.id,
          originSessionId: trk.originSessionId,
          title: trk.title,
          projectId: trk.projectId,
          runs: trk.runs,
          runId: trk.runId,
          run: trk.run,
          doneCount: trk.doneCount,
          totalCount: trk.totalCount,
          nodes: trackPlaced,
          nodesByKey: trackNodesByKey,
          nodesById: trackNodesById,
          edges: trk.edges,
          transitionGroups: trk.transitionGroups,
          hasZone0: trk.hasZone0,
          hasZone1: trk.hasZone1,
          hasActive: trk.hasActive,
          hasFailed: trk.hasFailed,
          sortTs: trk.sortTs,
          x: minX,
          y: headerY,
          w: spanW,
          h: roundCoord(nodesBottom - headerY),
          right: maxR,
          bottom: nodesBottom,
          cx: roundCoord((minX + maxR) / 2),
          cy: roundCoord((nodesTop + nodesBottom) / 2),
          contentLeft: minX,
          contentRight: maxR,
          contentTop: nodesTop,
          contentBottom: nodesBottom,
          headerX: minX,
          headerY,
          headerH,
          headerMaxW,
          headerBox,
          bandX,
          bandY,
          bandW,
          bandH,
          colGap,
          rowGap
        });
        accY = roundCoord(nodesBottom + trackGap);
      }

      const contentW = Math.max(nodeW, contentRight - boardPadX);
      const contentH = tracks.length > 0 ? Math.max(nodeH, tracks[tracks.length - 1].bottom - boardPadY) : 0;
      boardW = Math.max(Math.round(contentW + boardPadX * 2), Math.round(viewportWidth || 600));
      if (hasAnyZ0 && !hasAnyZ1) {
        boardW = Math.max(boardW, Math.round(nowX + nowClearance + boardPadX));
      }
      boardH = Math.max(Math.round(contentH + boardPadY * 2), Math.round(viewportHeight || 240));

      if (boardH > contentH + boardPadY * 2) {
        const opticalShift = Math.max(0, Math.round((boardH - contentH) * 0.42) - boardPadY);
        if (opticalShift > 0) {
          for (const pn of allPlacedNodes) {
            pn.y = roundCoord(pn.y + opticalShift);
            pn.bottom = roundCoord(pn.bottom + opticalShift);
            pn.cy = roundCoord(pn.cy + opticalShift);
          }
          for (const tObj of tracks) {
            tObj.y = roundCoord(tObj.y + opticalShift);
            tObj.bottom = roundCoord(tObj.bottom + opticalShift);
            tObj.cy = roundCoord(tObj.cy + opticalShift);
            tObj.contentTop = roundCoord(tObj.contentTop + opticalShift);
            tObj.contentBottom = roundCoord(tObj.contentBottom + opticalShift);
            tObj.headerY = roundCoord(tObj.headerY + opticalShift);
            tObj.headerBox.y = roundCoord(tObj.headerBox.y + opticalShift);
            tObj.headerBox.bottom = roundCoord(tObj.headerBox.bottom + opticalShift);
            tObj.bandY = roundCoord(tObj.bandY + opticalShift);
          }
        }
      }

      const focusTracks = tracks.filter((t) => t.hasZone1);
      const fList = focusTracks.length > 0 ? focusTracks : tracks;
      const focusY = fList.length > 0
        ? roundCoord((fList[0].y + fList[fList.length - 1].bottom) / 2)
        : roundCoord(boardH / 2);

      nowAnchor = allPlacedNodes.length > 0 ? {
        orientation: 'vertical',
        x: nowX,
        y: 0,
        w: 2,
        h: boardH,
        focusX: nowX,
        focusY
      } : null;
    } else {
      // Mobile (compact): vertical Bottom -> Top, horizontal NOW line, tracks laid out along X
      const topBaseY = roundCoord(boardPadY + headerH + headerGap);
      const rowStep = nodeH + rowGap;
      let z1TopY = topBaseY;
      let z0TopY = topBaseY;
      let nowY;
      let contentBottom;

      if (hasAnyZ0 && hasAnyZ1) {
        z1TopY = topBaseY;
        const z1Bottom = z1TopY + maxZ1Col * rowStep + nodeH;
        nowY = roundCoord(z1Bottom + nowClearance);
        z0TopY = roundCoord(nowY + nowClearance);
        contentBottom = roundCoord(z0TopY + (-1 - minZ0Col) * rowStep + nodeH);
      } else if (hasAnyZ0) {
        nowY = roundCoord(topBaseY + nowClearance);
        z0TopY = roundCoord(nowY + nowClearance);
        contentBottom = roundCoord(z0TopY + (-1 - minZ0Col) * rowStep + nodeH);
      } else {
        z1TopY = topBaseY;
        const z1Bottom = z1TopY + maxZ1Col * rowStep + nodeH;
        nowY = roundCoord(z1Bottom + nowClearance);
        contentBottom = roundCoord(nowY + nowClearance);
      }
      const colToY = (c) => (c >= 0
        ? roundCoord(z1TopY + (maxZ1Col - c) * rowStep)
        : roundCoord(z0TopY + (-1 - c) * rowStep));

      let accX = boardPadX;
      for (const tl of trackLayouts) {
        const trk = tl.track;
        const grid = tl.grid;
        const trackW = grid.trackSpan;
        const trackPlaced = [];
        const trackNodesByKey = Object.create(null);
        const trackNodesById = Object.create(null);
        let minY = Number.POSITIVE_INFINITY;
        let maxB = Number.NEGATIVE_INFINITY;

        for (const c of grid.sortedCols) {
          const rowEntries = grid.colsOrdered.get(c) || [];
          const y = colToY(c);
          rowEntries.forEach((entry, cIdx) => {
            const localX = grid.localOffsetByKey.get(entry.key) || 0;
            const x = roundCoord(accX + localX);
            const right = roundCoord(x + nodeW);
            const bottom = roundCoord(y + nodeH);
            if (y < minY) minY = y;
            if (bottom > maxB) maxB = bottom;
            const placed = {
              key: entry.key,
              runId: entry.runId,
              trackId: trk.id,
              id: entry.id,
              node: entry.node,
              zone: trk.zoneByKey.get(entry.key),
              col: c,
              isBlocked: Boolean(trk.blockedByKey.get(entry.key)),
              chainState: '',
              x,
              y,
              w: nodeW,
              h: nodeH,
              right,
              bottom,
              cx: roundCoord(x + nodeW / 2),
              cy: roundCoord(y + nodeH / 2),
              gridCol: cIdx,
              gridRow: c,
              rowIdx: c,
              colInRow: cIdx
            };
            nodesByKey[entry.key] = placed;
            trackPlaced.push(placed);
            trackNodesByKey[entry.key] = placed;
            if (!trackNodesById[entry.id]) trackNodesById[entry.id] = placed;
            allPlacedNodes.push(placed);
          });
        }

        if (!Number.isFinite(minY)) minY = topBaseY;
        if (!Number.isFinite(maxB)) maxB = minY + nodeH;
        const headerX = accX;
        const headerY = boardPadY;
        const headerBox = {
          x: headerX,
          y: headerY,
          right: roundCoord(headerX + trackW),
          bottom: roundCoord(headerY + headerH)
        };
        const bandX = roundCoord(Math.max(4, accX - 8));
        const bandY = roundCoord(Math.max(4, headerY - 6));
        const bandW = roundCoord(trackW + 16);
        const bandH = roundCoord(Math.max(maxB, topBaseY + nodeH) - bandY + 10);

        tracks.push({
          id: trk.id,
          originSessionId: trk.originSessionId,
          title: trk.title,
          projectId: trk.projectId,
          runs: trk.runs,
          runId: trk.runId,
          run: trk.run,
          doneCount: trk.doneCount,
          totalCount: trk.totalCount,
          nodes: trackPlaced,
          nodesByKey: trackNodesByKey,
          nodesById: trackNodesById,
          edges: trk.edges,
          transitionGroups: trk.transitionGroups,
          hasZone0: trk.hasZone0,
          hasZone1: trk.hasZone1,
          hasActive: trk.hasActive,
          hasFailed: trk.hasFailed,
          sortTs: trk.sortTs,
          x: accX,
          y: minY,
          w: trackW,
          h: roundCoord(maxB - minY),
          right: roundCoord(accX + trackW),
          bottom: maxB,
          cx: roundCoord(accX + trackW / 2),
          cy: roundCoord((minY + maxB) / 2),
          contentLeft: accX,
          contentRight: roundCoord(accX + trackW),
          contentTop: minY,
          contentBottom: maxB,
          headerX,
          headerY,
          headerH,
          headerMaxW: trackW,
          headerBox,
          bandX,
          bandY,
          bandW,
          bandH,
          colGap,
          rowGap
        });
        accX = roundCoord(accX + trackW + trackGap);
      }

      const contentW = tracks.length > 0 ? Math.max(nodeW, tracks[tracks.length - 1].right - boardPadX) : 0;
      const contentH = Math.max(nodeH, contentBottom - boardPadY);
      boardW = Math.max(Math.round(contentW + boardPadX * 2), Math.round(viewportWidth || 320));
      boardH = Math.max(Math.round(contentH + boardPadY * 2), Math.round(viewportHeight || 240));
      if (!hasAnyZ0 && hasAnyZ1) {
        boardH = Math.max(boardH, Math.round(nowY + nowClearance + boardPadY));
      }

      const focusTracks = tracks.filter((t) => t.hasZone1);
      const fList = focusTracks.length > 0 ? focusTracks : tracks;
      const focusX = fList.length > 0
        ? roundCoord((fList[0].x + fList[fList.length - 1].right) / 2)
        : roundCoord(boardW / 2);

      nowAnchor = allPlacedNodes.length > 0 ? {
        orientation: 'horizontal',
        x: 0,
        y: nowY,
        w: boardW,
        h: 2,
        focusX,
        focusY: nowY
      } : null;
    }

    // Connected-chain highlight across the full workflow (explicit + inferred edges)
    let effectiveSelRunId = selectedRunId;
    if (!effectiveSelRunId && selectedNodeId) {
      const hit = allPlacedNodes.find((pn) => pn.id === selectedNodeId);
      if (hit) effectiveSelRunId = hit.runId;
    }
    const hasVisibleSelection = Boolean(
      effectiveSelRunId &&
      selectedNodeId &&
      nodesByKey[`${effectiveSelRunId}:${selectedNodeId}`]
    );
    const chain = hasVisibleSelection
      ? computeConnectedChain(visibleRawTracks, effectiveSelRunId, selectedNodeId)
      : null;

    if (chain) {
      for (const pn of allPlacedNodes) {
        pn.chainState = chain.keys.has(pn.key) ? 'active' : 'dim';
      }
    }

    const nowTagObstacle = nowAnchor
      ? (nowAnchor.orientation === 'horizontal'
        ? { x: 2, y: roundCoord(nowAnchor.y - 15), right: 60, bottom: roundCoord(nowAnchor.y + 15) }
        : { x: roundCoord(nowAnchor.x - 28), y: 2, right: roundCoord(nowAnchor.x + 28), bottom: 34 })
      : null;

    const globalObstacles = allPlacedNodes.concat(tracks.map((t) => t.headerBox).filter(Boolean));
    const intraEdges = [];
    const busEdges = [];
    let maxEdgeBottom = 0;
    let maxEdgeRight = 0;
    for (const tObj of tracks) {
      const ext = routeTrackEdges(tObj, globalObstacles, nowTagObstacle, compact, chain, intraEdges, busEdges);
      if (ext.maxEdgeBottom > maxEdgeBottom) maxEdgeBottom = ext.maxEdgeBottom;
      if (ext.maxEdgeRight > maxEdgeRight) maxEdgeRight = ext.maxEdgeRight;
    }
    if (maxEdgeBottom + 16 > boardH) {
      boardH = Math.ceil(maxEdgeBottom + 16);
      if (nowAnchor && nowAnchor.orientation === 'vertical') nowAnchor.h = boardH;
    }
    if (maxEdgeRight + 16 > boardW) {
      boardW = Math.ceil(maxEdgeRight + 16);
      if (nowAnchor && nowAnchor.orientation === 'horizontal') nowAnchor.w = boardW;
    }

    return {
      boardW,
      boardH,
      tracks,
      clusters: [],
      nodes: allPlacedNodes,
      nodesByKey,
      intraEdges,
      busEdges,
      interEdges: [],
      nowAnchor,
      totalTrackCount,
      visibleTrackCount
    };
  }

  function formatFlowNodeTelemetrySub(n, isBlocked) {
    const parts = [];
    if (n.exit_code !== undefined && n.exit_code !== null && Number(n.exit_code) !== 0) {
      parts.push(`exit ${n.exit_code}`);
    }
    const dur = formatNodeDuration(n);
    if (dur) {
      parts.push(dur);
    }
    if (n.kind === 'exec') {
      parts.push(parts.length > 0 ? `0 ACP · ${n.lock_class || 'light'}` : `0 ACP · lock:${n.lock_class || 'light'}`);
    } else if (n.kind === 'select') {
      parts.push(`wave ${n.wave_index || 1}`);
    } else {
      parts.push(isBlocked ? `blocked · wave ${n.wave_index || 1}` : `wave ${n.wave_index || 1}`);
    }
    return parts.join(' · ');
  }

  function buildFlowNodeHTML(n, runId, pos, compact) {
    const proj = n.project_id ? projectByID(n.project_id) : null;
    const mono = proj ? proj.monogram : 'GN';
    const tone = proj ? safeTone(proj.accent_token) : 'neutral';
    const isBlocked = Boolean((pos && pos.isBlocked) || (n && (n.isBlocked || n._blocked)));
    const st = flowNodeStatusLabel(n, isBlocked);
    const kind = safeNodeKind(n.kind);
    const sel = (n.id === state.selectedNodeId && (!state.selectedRunId || state.selectedRunId === runId))
      ? ' selected'
      : '';
    const focusedCls = (state.focusedRunId && runId && state.focusedRunId === runId) ? ' focused-run' : '';
    const chainCls = pos && pos.chainState === 'active'
      ? ' chain-active'
      : (pos && pos.chainState === 'dim' ? ' chain-dim' : '');
    const compactCls = compact ? ' compact' : '';
    const sub = formatFlowNodeTelemetrySub(n, isBlocked);
    const rawModel = String(n.model || n.model_id || '').trim();
    const rawEngine = String(n.engine || n.engine_id || '').trim();
    const rawEffort = String(n.effort || '').trim();
    const primaryModel = rawModel || rawEngine;
    const modelBadgeText = primaryModel ? (rawEffort ? `${primaryModel} · ${rawEffort}` : primaryModel) : '';
    const modelTooltip = rawEngine && rawModel
      ? `${rawEngine} / ${modelBadgeText}`
      : modelBadgeText;
    const modelBadgeHTML = modelBadgeText
      ? `<span class="node-model-badge mono" title="${esc(modelTooltip)}">${esc(modelBadgeText)}</span>`
      : '';
    const orderBadge = n.status === 'done' && n.completed_order
      ? `<span class="node-order-badge">#${esc(n.completed_order)}</span>`
      : '';
    const posStyle = pos
      ? ` style="left:${pos.x}px;top:${pos.y}px;width:${pos.w}px;height:${pos.h}px;"`
      : '';
    return `<button type="button" class="dag-node ${flowNodeClass(n, isBlocked)}${compactCls}${focusedCls}${chainCls}${sel}"${posStyle} data-action="inspect-node" data-run-id="${esc(runId || '')}" data-node-id="${esc(n.id)}" data-ctx="flow-node">
      <div class="node-top"><span class="node-top-left">${monogramHTML(mono, tone)}<span class="node-kind-tag kind-${esc(kind)}">${esc(kind)}</span></span><span class="node-top-right">${orderBadge}<span class="${st.cls}">${esc(st.text)}</span></span></div>
      <div class="node-title" title="${esc(n.title || n.id)}">${esc(n.title || n.id)}</div>
      <div class="node-sub">${modelBadgeHTML}${modelBadgeHTML && sub ? ' · ' : ''}${esc(sub)}</div>
    </button>`;
  }

  function hydrateSelectedFlowNode(opts) {
    const runId = state.selectedRunId;
    const nodeId = state.selectedNodeId;
    if (!runId || !nodeId) {
      state.flowInspectorDetail = null;
      state.flowInspectorLoading = false;
      return Promise.resolve(null);
    }
    const seq = ++state.flowInspectorReqSeq;
    const silent = Boolean(opts && opts.silent);
    state.flowInspectorLoading = !silent || (state.flowInspectorLoading && !state.flowInspectorDetail);
    if (!silent) {
      renderNodeInspector();
    }
    const url = `/api/v1/flows/${encodeURIComponent(runId)}/nodes/${encodeURIComponent(nodeId)}`;
    return apiFetch(url).then((detail) => {
      if (
        seq !== state.flowInspectorReqSeq ||
        state.selectedRunId !== runId ||
        state.selectedNodeId !== nodeId
      ) {
        return null;
      }
      state.flowInspectorDetail = (detail && typeof detail === 'object') ? detail : null;
      state.flowInspectorLoading = false;
      renderNodeInspector();
      return state.flowInspectorDetail;
    }).catch(() => {
      if (seq === state.flowInspectorReqSeq) {
        state.flowInspectorLoading = false;
        if (state.selectedRunId === runId && state.selectedNodeId === nodeId) {
          renderNodeInspector();
        }
      }
      return null;
    });
  }

  function formatInspectorPromptText(n, detail, detailMatches) {
    const lines = [];
    if (n.prompt_spec && String(n.prompt_spec).trim() !== '') {
      lines.push(String(n.prompt_spec));
    }
    if (Array.isArray(n.argv) && n.argv.length > 0) {
      lines.push(`argv: ${JSON.stringify(n.argv)}`);
    }
    const pickEnvObj = (cand) => (cand && typeof cand === 'object' && !Array.isArray(cand) && Object.keys(cand).length > 0) ? cand : null;
    const rawEnv = pickEnvObj(n.env) ||
      pickEnvObj(detailMatches && detail ? detail.env_redacted : null) ||
      pickEnvObj(n.env_redacted);
    if (rawEnv) {
      const keys = Object.keys(rawEnv).sort();
      const envLines = keys.map((k) => {
        const val = /secret|token|key|pass|auth|cred/i.test(k) ? '[REDACTED]' : String(rawEnv[k] ?? '');
        return `${k}=${val}`;
      });
      lines.push(`env:\n${envLines.join('\n')}`);
    }
    return lines.length > 0 ? lines.join('\n\n') : '(empty)';
  }

  function renderInspectorDepChipsSection(heading, runId, graphIds, hydratedList, nodeById, blockedById) {
    const mergedMap = new Map();
    const order = [];
    const addEntry = (id, obj) => {
      const key = String(id || '').trim();
      if (!key) return;
      if (!mergedMap.has(key)) {
        order.push(key);
        mergedMap.set(key, obj || { id: key });
      } else if (obj) {
        mergedMap.set(key, Object.assign({}, mergedMap.get(key), obj));
      }
    };
    for (const id of (graphIds || [])) {
      addEntry(id, nodeById.get(id) || { id });
    }
    if (Array.isArray(hydratedList)) {
      for (const item of hydratedList) {
        if (item && typeof item === 'object' && item.id) {
          addEntry(item.id, item);
        } else if (typeof item === 'string' && item) {
          addEntry(item, nodeById.get(item) || { id: item });
        }
      }
    }
    if (order.length === 0) return '';
    const chipsHTML = order.map((id) => {
      const dep = mergedMap.get(id) || { id };
      const depBlocked = Boolean(blockedById && blockedById.get(id));
      let chipCls = '';
      if (dep.status === 'done') chipCls = 'done';
      else if (dep.status === 'running') chipCls = 'running';
      else if (isFlowNodeFailed(dep)) chipCls = 'failed';
      else if (depBlocked) chipCls = 'blocked';
      return `<button type="button" class="insp-dep-chip${chipCls ? ' ' + chipCls : ''}" data-action="inspect-node" data-run-id="${esc(runId)}" data-node-id="${esc(id)}" data-pan="1"><span>${esc(dep.title || id)}</span></button>`;
    }).join('');
    return `<div class="insp-sec">
      <div class="insp-sec-head"><span>${esc(heading)}</span><span class="tabular">${order.length}</span></div>
      <div class="insp-dep-chips">${chipsHTML}</div>
    </div>`;
  }

  function renderInspectorVerdictSection(rawVerdict) {
    const raw = String(rawVerdict || '').trim();
    if (!raw) return '';
    let toneCls = '';
    let bodyHTML = '';
    try {
      const parsed = JSON.parse(raw);
      if (parsed && typeof parsed === 'object' && !Array.isArray(parsed)) {
        const verdictStr = String(parsed.verdict || parsed.decision || parsed.status || '').toLowerCase();
        if (verdictStr === 'pass' || verdictStr === 'passed' || verdictStr === 'approved' || verdictStr === 'ok') {
          toneCls = ' pass';
        } else if (verdictStr === 'fail' || verdictStr === 'failed' || verdictStr === 'rejected') {
          toneCls = ' fail';
        } else if (verdictStr === 'warn' || verdictStr === 'needs_revision') {
          toneCls = ' warn';
        }
        const rows = [];
        const chosen = parsed.chosen_id || parsed.winner || parsed.selected_id;
        if (chosen) rows.push(`<div><strong>Winner:</strong> ${esc(chosen)}</div>`);
        if (parsed.verdict || parsed.decision) rows.push(`<div><strong>Verdict:</strong> ${esc(parsed.verdict || parsed.decision)}</div>`);
        if (typeof parsed.zero_token === 'boolean') rows.push(`<div><strong>Zero-token:</strong> ${parsed.zero_token ? 'yes' : 'no'}</div>`);
        const reason = parsed.why || parsed.reason || parsed.summary || parsed.rationale;
        if (reason) rows.push(`<div>${esc(reason)}</div>`);
        bodyHTML = rows.length > 0 ? rows.join('') : `<pre class="insp-code-box">${esc(JSON.stringify(parsed, null, 2))}</pre>`;
      } else {
        bodyHTML = `<div>${esc(raw)}</div>`;
      }
    } catch (err) {
      bodyHTML = `<div>${esc(raw)}</div>`;
    }
    return `<div class="insp-sec">
      <div class="insp-sec-head"><span>${esc(tr('flow.review_verdict', 'Review Verdict', 'レビュー判定'))}</span></div>
      <div class="insp-verdict-box${toneCls}">${bodyHTML}</div>
    </div>`;
  }

  function renderInspectorFilesSection(files) {
    if (!Array.isArray(files) || files.length === 0) return '';
    const rowsArr = files.map((item) => {
      if (typeof item === 'string') {
        const pathStr = item.trim();
        if (!pathStr) return '';
        return `<div class="fv-entry" title="${esc(pathStr)}"><span class="fv-entry-left"><span class="fv-entry-name">${esc(pathStr)}</span></span></div>`;
      }
      if (!item || typeof item !== 'object') return '';
      const pathStr = String(item.path || item.file || item.name || '');
      if (!pathStr) return '';
      const meta = item.status
        ? String(item.status)
        : ((typeof item.added === 'number' || typeof item.removed === 'number')
          ? `+${item.added || 0} -${item.removed || 0}`
          : '');
      return `<div class="fv-entry" title="${esc(pathStr)}"><span class="fv-entry-left"><span class="fv-entry-name">${esc(pathStr)}</span></span>${meta ? `<span class="fv-entry-size">${esc(meta)}</span>` : ''}</div>`;
    }).filter(Boolean);
    if (rowsArr.length === 0) return '';
    return `<div class="insp-sec">
      <div class="insp-sec-head"><span>${esc(tr('flow.changed_files', 'Changed Files', '変更ファイル'))}</span><span class="tabular">${rowsArr.length}</span></div>
      <div class="insp-files">${rowsArr.join('')}</div>
    </div>`;
  }

  function renderInspectorEventsSection(events) {
    if (!Array.isArray(events) || events.length === 0) return '';
    const rows = events.map((ev) => {
      if (!ev || typeof ev !== 'object') return '';
      const kind = String(ev.kind || ev.type || 'event');
      const ts = ev.created_at ? formatTime(ev.created_at) : '';
      const summary = String(ev.summary || ev.summary_text || ev.message || '');
      return `<div class="insp-event-row">
        <div class="insp-event-meta"><span>${esc(kind)}</span>${ts ? `<span class="tabular">${esc(ts)}</span>` : ''}</div>
        ${summary ? `<div>${esc(summary)}</div>` : ''}
      </div>`;
    }).filter(Boolean).join('');
    if (!rows) return '';
    return `<div class="insp-sec">
      <div class="insp-sec-head"><span>${esc(tr('flow.recent_events', 'Recent Events', '最近のイベント'))}</span><span class="tabular">${events.length}</span></div>
      <div class="insp-events">${rows}</div>
    </div>`;
  }

  function renderNodeInspector() {
    const panel = el('node-inspector');
    const resizer = el('inspector-resizer');
    if (!panel) return;

    const savedScrollTop = Number(panel.scrollTop) || 0;
    const prevSteerEl = el('node-steer-in');
    let steerSnap = null;
    if (prevSteerEl) {
      const isFocused = Boolean(typeof document !== 'undefined' && document && document.activeElement === prevSteerEl);
      steerSnap = {
        value: String(prevSteerEl.value || ''),
        selStart: typeof prevSteerEl.selectionStart === 'number' ? prevSteerEl.selectionStart : null,
        selEnd: typeof prevSteerEl.selectionEnd === 'number' ? prevSteerEl.selectionEnd : null,
        focused: isFocused
      };
    }

    const found = findFlowNode(state.selectedRunId, state.selectedNodeId);
    if (!found) {
      lastInspectedNodeKey = null;
      panel.hidden = true;
      panel.innerHTML = '';
      if (resizer) resizer.hidden = true;
      return;
    }

    const { run, node: baseNode } = found;
    const curNodeKey = `${run.id}:${baseNode.id}`;
    const sameNode = lastInspectedNodeKey === curNodeKey;
    lastInspectedNodeKey = curNodeKey;

    panel.hidden = false;
    if (resizer) resizer.hidden = false;
    if (typeof AceLab.syncInspectorDockLayout === 'function') {
      AceLab.syncInspectorDockLayout();
    }

    const detail = state.flowInspectorDetail;
    const detailMatches = Boolean(
      detail &&
      detail.node &&
      detail.node.id === baseNode.id &&
      detail.node.run_id === run.id
    );
    const n = detailMatches ? Object.assign({}, baseNode, detail.node) : baseNode;
    const runGraph = analyzeRunGraph(run);
    const isBlocked = Boolean(runGraph.blockedById.get(n.id));

    const isBottomDock = state.flowInspectorDock === 'bottom';
    const dockIconName = isBottomDock ? 'dock-right' : 'dock-bottom';
    const dockTitle = isBottomDock
      ? tr('flow.dock_right', 'Dock inspector right', '右側にドック')
      : tr('flow.dock_bottom', 'Dock inspector bottom', '下部にドック');
    const stText = isBlocked ? 'BLOCKED' : String(n.status || '').toUpperCase();

    const seqIdx = (state.allFlows || []).findIndex((f) => f && f.id === run.id);
    const runTitleText = seqIdx >= 0 ? `FLOW #${seqIdx + 1} · ${run.title}` : `FLOW · ${run.title}`;
    const runStatus = String(run.status || 'queued').toLowerCase();
    const runCancelled = isFlowRunCancelled(run);
    const runActive = runStatus === 'queued' || runStatus === 'running';
    const originBtn = run.origin_session_id
      ? `<button type="button" class="btn ghost sm" data-action="flow-open-session" data-sid="${esc(run.origin_session_id)}">${ico('chat', 12)}<span>${esc(tr('flow.origin_chat', 'Origin Chat', '元のチャット'))}</span></button>`
      : '';
    const cancelRunBtn = runActive
      ? `<button type="button" class="btn soft-red sm" data-action="flow-inline-cancel" data-run-id="${esc(run.id)}">${ico('stop', 11)}<span>${esc(tr('flow.cancel_run', 'Cancel Run', '実行をキャンセル'))}</span></button>`
      : '';
    const runBarActions = (originBtn || cancelRunBtn) ? `<div class="btn-row">${originBtn}${cancelRunBtn}</div>` : '';

    const proj = n.project_id ? projectByID(n.project_id) : null;
    const projBadge = proj
      ? `<span class="ops-badge ops-badge-neutral">${monogramHTML(proj.monogram, proj.accent_token)}<span>${esc(proj.display_name)}</span></span>`
      : `<span class="ops-badge ops-badge-neutral">${monogramHTML('GN', 'neutral')}<span>${esc(tr('sidebar.general', 'General', '全般'))}</span></span>`;
    const kind = safeNodeKind(n.kind);
    const lockParts = [`lock:${n.lock_class || 'light'}`];
    if (n.backend && n.backend !== 'default') lockParts.push(n.backend);
    const resBadge = (n.resolution_state && (isFlowNodeFailed(n) || n.status === 'skipped'))
      ? `<span class="ops-badge ops-badge-${n.resolution_state === 'unresolved' ? 'red' : 'green'}">${esc(n.resolution_state)}</span>`
      : '';
    const inspRawModel = String(n.model || n.model_id || '').trim();
    const inspRawEngine = String(n.engine || n.engine_id || '').trim();
    const inspRawEffort = String(n.effort || '').trim();
    const inspPrimaryModel = inspRawModel || inspRawEngine;
    const inspModelText = inspPrimaryModel ? (inspRawEffort ? `${inspPrimaryModel} · ${inspRawEffort}` : inspPrimaryModel) : '';
    const inspModelBadge = inspModelText
      ? `<span class="ops-badge ops-badge-blue mono" title="${esc(inspRawEngine && inspRawModel ? `${inspRawEngine} / ${inspModelText}` : inspModelText)}">${esc(inspModelText)}</span>`
      : '';

    const startedVal = Number(n.started_at || 0) > 0 ? formatTime(n.started_at) : '—';
    const durVal = formatNodeDuration(n) || '—';
    const kvCards = [
      `<div class="insp-card"><span class="insp-kv-label">${ico('clock', 12)}<span>${esc(tr('flow.started', 'Started', '開始時刻'))}</span></span><span class="insp-kv-val tabular">${esc(startedVal)}</span></div>`,
      `<div class="insp-card"><span class="insp-kv-label">${ico('clock', 12)}<span>${esc(tr('flow.duration', 'Duration', '所要時間'))}</span></span><span class="insp-kv-val tabular">${esc(durVal)}</span></div>`
    ];
    if (n.exit_code !== undefined && n.exit_code !== null) {
      kvCards.push(`<div class="insp-card"><span class="insp-kv-label"><span>${esc(tr('flow.exit_code', 'Exit', '終了コード'))}</span></span><span class="insp-kv-val tabular">${esc(String(n.exit_code))}</span></div>`);
    }
    kvCards.push(`<div class="insp-card"><span class="insp-kv-label"><span>${esc(tr('flow.strikes', 'Strikes', 'ストライク'))}</span></span><span class="insp-kv-val tabular">${esc(String(Number(n.consecutive_gate_failures || 0)))}</span></div>`);
    if (n.completed_order !== undefined && n.completed_order !== null && Number(n.completed_order) > 0) {
      kvCards.push(`<div class="insp-card"><span class="insp-kv-label"><span>${esc(tr('flow.order', 'Order', '完了順'))}</span></span><span class="insp-kv-val tabular">#${esc(String(n.completed_order))}</span></div>`);
    }

    const gitBranch = n.git_branch || (detailMatches && detail.git_branch) || '';
    const worktreePath = n.worktree_path || (detailMatches && detail.worker_session && detail.worker_session.worktree_path) || '';
    const pathRows = [];
    if (gitBranch) {
      const copyBranchLabel = tr('flow.copy_branch', 'Copy git branch', 'ブランチ名をコピー');
      pathRows.push(`<div class="insp-path-row">
        <span class="insp-kv-label">${ico('git-branch', 12)}<span>${esc(tr('flow.branch', 'Branch', 'ブランチ'))}</span></span>
        <span class="insp-path-text" title="${esc(gitBranch)}">${esc(gitBranch)}</span>
        <button type="button" class="icon-btn sm" data-action="copy-inspector-text" data-copy="${esc(gitBranch)}" aria-label="${esc(copyBranchLabel)}" title="${esc(copyBranchLabel)}">${ico('copy', 13)}</button>
      </div>`);
    }
    if (worktreePath) {
      const copyWorktreeLabel = tr('flow.copy_worktree', 'Copy worktree path', 'ワークツリーパスをコピー');
      pathRows.push(`<div class="insp-path-row">
        <span class="insp-kv-label">${ico('folder', 12)}<span>${esc(tr('flow.worktree', 'Worktree', 'ワークツリー'))}</span></span>
        <span class="insp-path-text" title="${esc(worktreePath)}">${esc(worktreePath)}</span>
        <button type="button" class="icon-btn sm" data-action="copy-inspector-text" data-copy="${esc(worktreePath)}" aria-label="${esc(copyWorktreeLabel)}" title="${esc(copyWorktreeLabel)}">${ico('copy', 13)}</button>
      </div>`);
    }

    const upstreamHTML = renderInspectorDepChipsSection(
      tr('flow.upstream', 'Upstream', '上流ノード'), run.id, runGraph.parentsById.get(n.id) || [],
      detailMatches ? detail.upstream_nodes : null, runGraph.nodeById, runGraph.blockedById
    );
    const downstreamHTML = renderInspectorDepChipsSection(
      tr('flow.downstream', 'Downstream', '下流ノード'), run.id, runGraph.childrenById.get(n.id) || [],
      detailMatches ? detail.downstream_nodes : null, runGraph.nodeById, runGraph.blockedById
    );

    const promptHeading = kind === 'exec'
      ? tr('flow.command', 'Command', 'コマンド')
      : (kind === 'select'
        ? tr('flow.selection_rubric', 'Selection Rubric', '選択基準')
        : tr('flow.prompt_command', 'Prompt / Command', 'プロンプト / コマンド'));
    const promptBody = formatInspectorPromptText(n, detail, detailMatches);
    const copyLabel = tr('flow.copy', 'Copy', 'コピー');
    const promptHTML = `<div class="insp-sec">
      <div class="insp-sec-head">
        <span>${esc(promptHeading)}</span>
        <button type="button" class="icon-btn sm" data-action="copy-inspector-text" data-copy="${esc(promptBody)}" aria-label="${esc(copyLabel)}" title="${esc(copyLabel)}">${ico('copy', 13)}</button>
      </div>
      <pre class="insp-code-box">${esc(promptBody)}</pre>
    </div>`;

    const errorHTML = n.error_summary
      ? `<div class="insp-sec"><div class="insp-sec-head"><span>${esc(tr('flow.error', 'Error', 'エラー'))}</span></div><div class="insp-err-box">${esc(n.error_summary)}</div></div>`
      : '';

    const outputHeading = tr('flow.output_excerpt', 'Output Excerpt', '出力抜粋');
    let outputHTML = '';
    if (n.output_excerpt) {
      outputHTML = `<div class="insp-sec">
        <div class="insp-sec-head">
          <span>${esc(outputHeading)}</span>
          <button type="button" class="icon-btn sm" data-action="copy-inspector-text" data-copy="${esc(n.output_excerpt)}" aria-label="${esc(copyLabel)}" title="${esc(copyLabel)}">${ico('copy', 13)}</button>
        </div>
        <pre class="insp-code-box">${esc(n.output_excerpt)}</pre>
      </div>`;
    } else if (state.flowInspectorLoading) {
      outputHTML = `<div class="insp-sec"><div class="insp-sec-head"><span>${esc(outputHeading)}</span></div><div class="row-sub">${esc(tr('flow.loading_details', 'Loading node details…', 'ノード詳細を読み込み中…'))}</div></div>`;
    }

    const verdictHTML = renderInspectorVerdictSection(
      n.review_verdict_json || (detailMatches && detail.review_verdict_json) || ''
    );
    const filesHTML = renderInspectorFilesSection(detailMatches ? detail.changed_files : null);
    const eventsHTML = renderInspectorEventsSection(detailMatches ? detail.recent_events : null);

    let controls = '';
    const hasChat = n.kind === 'agent' && Boolean(n.worker_session_id);
    const chatBtn = hasChat
      ? `<button type="button" class="btn primary sm" data-action="flow-open-session" data-sid="${esc(n.worker_session_id)}">${ico('chat', 13)}<span>${esc(tr('flow.open_chat', 'Open Chat', 'チャットを開く'))}</span></button>`
      : '';
    const followupBtn = !runCancelled
      ? `<button type="button" class="btn soft-aqua sm" data-action="open-flow-add-node" data-run-id="${esc(run.id)}" data-parent-node-id="${esc(n.id)}">${ico('plus', 13)}<span>${esc(tr('flow.follow_up_node', 'Follow-up Node', '後続ノードを追加'))}</span></button>`
      : '';

    if (n.status === 'done') {
      controls = (chatBtn || followupBtn) ? `<div class="btn-row">${chatBtn}${followupBtn}</div>` : '';
    } else if (n.status === 'running' && n.kind === 'exec') {
      controls = `<div class="btn-row"><button type="button" class="btn soft-red sm" data-action="flow-node-op" data-op="cancel" data-run-id="${esc(run.id)}" data-node-id="${esc(n.id)}">${ico('stop', 12)}<span>${esc(tr('flow.cancel', 'Cancel', 'キャンセル'))}</span></button>${followupBtn}</div>`;
    } else if (n.status === 'running') {
      const steerPlaceholder = tr('flow.steer_placeholder', 'Steer running node…', '実行中ノードへ指示…');
      controls = `<input type="text" class="modal-input" id="node-steer-in" placeholder="${esc(steerPlaceholder)}" aria-label="${esc(steerPlaceholder)}" />
        <div class="btn-row">
          <button type="button" class="btn soft-aqua sm" data-action="flow-node-op" data-op="steer" data-run-id="${esc(run.id)}" data-node-id="${esc(n.id)}">${ico('zap', 13)}<span>${esc(tr('flow.steer', 'Steer', '指示'))}</span></button>
          ${chatBtn}
          ${followupBtn}
        </div>`;
    } else if (isFlowNodeFailed(n)) {
      const ackBtn = n.resolution_state === 'unresolved'
        ? `<button type="button" class="btn soft-ok sm" data-action="flow-node-ack" data-run-id="${esc(run.id)}" data-node-id="${esc(n.id)}">${ico('check', 13)}<span>${esc(tr('flow.ack', 'Ack', '確認済み'))}</span></button>`
        : '';
      controls = `<div class="btn-row">
        <button type="button" class="btn soft-warn sm" data-action="flow-node-op" data-op="retry" data-run-id="${esc(run.id)}" data-node-id="${esc(n.id)}">${ico('retry', 13)}<span>${esc(tr('flow.retry', 'Retry', '再試行'))}</span></button>
        ${ackBtn}
        <button type="button" class="btn ghost sm" data-action="flow-node-op" data-op="skip" data-run-id="${esc(run.id)}" data-node-id="${esc(n.id)}">${esc(tr('flow.skip', 'Skip', 'スキップ'))}</button>
      </div>${(chatBtn || followupBtn) ? `<div class="btn-row">${chatBtn}${followupBtn}</div>` : ''}`;
    } else if (n.status === 'skipped' || n.status === 'canceled' || n.status === 'cancelled') {
      const ackBtn = n.status === 'skipped' && n.resolution_state === 'unresolved'
        ? `<button type="button" class="btn soft-ok sm" data-action="flow-node-ack" data-run-id="${esc(run.id)}" data-node-id="${esc(n.id)}">${ico('check', 13)}<span>${esc(tr('flow.ack', 'Ack', '確認済み'))}</span></button>`
        : '';
      controls = (ackBtn || chatBtn || followupBtn) ? `<div class="btn-row">${ackBtn}${chatBtn}${followupBtn}</div>` : '';
    } else {
      controls = `<div class="btn-row">
        <button type="button" class="btn ghost sm" data-action="flow-node-op" data-op="skip" data-run-id="${esc(run.id)}" data-node-id="${esc(n.id)}">${esc(tr('flow.skip_cancel', 'Skip / Cancel', 'スキップ / キャンセル'))}</button>
        ${followupBtn}
      </div>`;
    }

    panel.innerHTML = `<div class="drawer-head">
        <div class="drawer-head-left"><span>${esc(tr('flow.inspector_title', 'NODE INSPECTOR', 'ノードインスペクタ'))}</span><span class="inspector-st">${esc(stText)}</span></div>
        <div class="drawer-head-actions">
          <button type="button" class="icon-btn" data-action="toggle-inspector-dock" aria-label="${esc(dockTitle)}" title="${esc(dockTitle)}">${ico(dockIconName, 16)}</button>
          <button type="button" class="close-btn" data-action="close-inspector" aria-label="${esc(tr('flow.close_inspector', 'Close node inspector', 'ノードインスペクタを閉じる'))}">${ico('close', 18)}</button>
        </div>
      </div>
      <div class="insp-run-bar">
        <span><span class="inspector-flow-sub">${esc(runTitleText)}</span> · <span class="tabular">W${esc(run.current_wave || 1)}/${esc(run.total_waves || 1)} · ${esc(run.status || 'queued')}</span></span>
        ${runBarActions}
      </div>
      <div class="inspector-title">${esc(n.title || n.id)}</div>
      <div class="insp-badges">
        ${projBadge}
        <span class="node-kind-tag kind-${esc(kind)}">${esc(kind)}</span>
        <span class="ops-badge ops-badge-neutral">wave ${esc(n.wave_index || 1)}</span>
        <span class="ops-badge ops-badge-neutral">${esc(lockParts.join(' · '))}</span>
        ${inspModelBadge}
        ${resBadge}
      </div>
      <div class="insp-grid">${kvCards.join('')}</div>
      ${pathRows.join('')}
      ${upstreamHTML}
      ${downstreamHTML}
      ${promptHTML}
      ${errorHTML}
      ${outputHTML}
      ${verdictHTML}
      ${filesHTML}
      ${eventsHTML}
      ${controls}`;

    if (sameNode) {
      panel.scrollTop = savedScrollTop;
      if (steerSnap) {
        const nextSteerEl = el('node-steer-in');
        if (nextSteerEl) {
          nextSteerEl.value = steerSnap.value;
          if (steerSnap.focused && typeof nextSteerEl.focus === 'function') {
            nextSteerEl.focus();
          }
          if (
            steerSnap.selStart !== null &&
            steerSnap.selEnd !== null &&
            typeof nextSteerEl.setSelectionRange === 'function'
          ) {
            try {
              nextSteerEl.setSelectionRange(steerSnap.selStart, steerSnap.selEnd);
            } catch (err) {
              // Ignore selection range errors on unsupported inputs.
            }
          }
        }
      }
    } else {
      panel.scrollTop = 0;
    }
  }

  function startSmoothFlowScroll(startLeft, startTop, targetLeft, targetTop) {
    const sL = Math.round(Number(startLeft) || 0);
    const sT = Math.round(Number(startTop) || 0);
    const tL = Math.round(Number(targetLeft) || 0);
    const tT = Math.round(Number(targetTop) || 0);
    activeSmoothFlowScroll = {
      left: tL,
      top: tT,
      startLeft: sL,
      startTop: sT,
      lastLeft: sL,
      lastTop: sT,
      expiresAt: Date.now() + 650
    };
  }

  function isAxisMonotonic(cur, start, last, target) {
    const minVal = Math.min(start, target) - 2;
    const maxVal = Math.max(start, target) + 2;
    if (cur < minVal || cur > maxVal) return false;
    if (target > start) return cur >= last - 2;
    if (target < start) return cur <= last + 2;
    return Math.abs(cur - target) <= 2;
  }

  function recordExpectedFlowScroll(left, top) {
    expectedFlowScroll = {
      left: Math.round(Number(left) || 0),
      top: Math.round(Number(top) || 0),
      untilMs: Date.now() + 250
    };
  }

  function isExpectedFlowScroll() {
    const canvas = el('dag-canvas');
    if (!canvas) return false;
    const curL = Math.round(Number(canvas.scrollLeft) || 0);
    const curT = Math.round(Number(canvas.scrollTop) || 0);
    const now = Date.now();

    if (activeSmoothFlowScroll) {
      if (now > activeSmoothFlowScroll.expiresAt) {
        activeSmoothFlowScroll = null;
      } else {
        const atTarget =
          Math.abs(curL - activeSmoothFlowScroll.left) <= 2 &&
          Math.abs(curT - activeSmoothFlowScroll.top) <= 2;
        if (atTarget) {
          const tL = activeSmoothFlowScroll.left;
          const tT = activeSmoothFlowScroll.top;
          activeSmoothFlowScroll = null;
          recordExpectedFlowScroll(tL, tT);
          return true;
        }
        const monoL = isAxisMonotonic(
          curL,
          activeSmoothFlowScroll.startLeft,
          activeSmoothFlowScroll.lastLeft,
          activeSmoothFlowScroll.left
        );
        const monoT = isAxisMonotonic(
          curT,
          activeSmoothFlowScroll.startTop,
          activeSmoothFlowScroll.lastTop,
          activeSmoothFlowScroll.top
        );
        if (monoL && monoT) {
          activeSmoothFlowScroll.lastLeft = curL;
          activeSmoothFlowScroll.lastTop = curT;
          activeSmoothFlowScroll.expiresAt = now + 250;
          return true;
        }
        activeSmoothFlowScroll = null;
      }
    }

    if (!expectedFlowScroll) return false;
    if (now > expectedFlowScroll.untilMs) {
      expectedFlowScroll = null;
      return false;
    }
    return Math.abs(curL - expectedFlowScroll.left) <= 2 && Math.abs(curT - expectedFlowScroll.top) <= 2;
  }

  function getFlowCanvasMetrics(canvas) {
    let cw = Number(canvas.clientWidth) || 0;
    let ch = Number(canvas.clientHeight) || 0;
    if ((cw <= 0 || ch <= 0) && typeof canvas.getBoundingClientRect === 'function') {
      const rect = canvas.getBoundingClientRect();
      if (cw <= 0 && rect && rect.width > 0) cw = rect.width;
      if (ch <= 0 && rect && rect.height > 0) ch = rect.height;
    }
    const sw = Math.max(Number(canvas.scrollWidth) || 0, Number(lastBoardSize.w) || 0, cw);
    const sh = Math.max(Number(canvas.scrollHeight) || 0, Number(lastBoardSize.h) || 0, ch);
    return { cw, ch, sw, sh };
  }

  function updateNowButtonState() {
    const btn = el('nowBtn');
    const labelEl = el('nowBtnLabel');
    const canvas = el('dag-canvas');
    const anchor = state.flowNowAnchor;
    if (!btn) return;
    if (state.view !== 'flow' || !anchor || !canvas) {
      btn.classList.remove('show');
      return;
    }

    const { cw, ch, sw, sh } = getFlowCanvasMetrics(canvas);
    const scrollLeft = Number(canvas.scrollLeft) || 0;
    const scrollTop = Number(canvas.scrollTop) || 0;

    if (anchor.orientation === 'horizontal') {
      if (ch <= 0) {
        const divider = el('now-divider');
        if (divider && !divider.hidden && typeof canvas.getBoundingClientRect === 'function' && typeof divider.getBoundingClientRect === 'function') {
          const cr = canvas.getBoundingClientRect();
          const dr = divider.getBoundingClientRect();
          const out = dr.bottom < cr.top || dr.top > cr.bottom;
          const dy = ((dr.top + dr.bottom) / 2) - ((cr.top + cr.bottom) / 2);
          if (labelEl) labelEl.textContent = dy < 0 ? '↑ NOW' : '↓ NOW';
          btn.classList.toggle('show', out && cr.height > 0);
          return;
        }
        btn.classList.remove('show');
        return;
      }
      const viewTop = scrollTop;
      const viewBottom = viewTop + ch;
      const viewCenterY = viewTop + ch / 2;
      const dy = anchor.focusY - viewCenterY;
      const offscreen = anchor.y < viewTop || anchor.y > viewBottom;
      const maxTop = Math.max(0, sh - ch);
      const targetTop = Math.max(0, Math.min(maxTop, Math.round(anchor.focusY - ch / 2)));
      const atClampedTarget = !offscreen && Math.abs(viewTop - targetTop) <= 4;
      const show = !atClampedTarget && (offscreen || Math.abs(dy) > Math.max(84, ch * 0.18));
      if (labelEl) labelEl.textContent = dy < 0 ? '↑ NOW' : '↓ NOW';
      btn.classList.toggle('show', show);
      return;
    }

    // Desktop vertical NOW divider
    if (cw <= 0) {
      const divider = el('now-divider');
      if (divider && !divider.hidden && typeof canvas.getBoundingClientRect === 'function' && typeof divider.getBoundingClientRect === 'function') {
        const cr = canvas.getBoundingClientRect();
        const dr = divider.getBoundingClientRect();
        const out = dr.right < cr.left || dr.left > cr.right;
        const dx = ((dr.left + dr.right) / 2) - ((cr.left + cr.right) / 2);
        if (labelEl) labelEl.textContent = dx < 0 ? '← NOW' : 'NOW →';
        btn.classList.toggle('show', out && cr.width > 0);
        return;
      }
      btn.classList.remove('show');
      return;
    }
    const viewLeft = scrollLeft;
    const viewRight = viewLeft + cw;
    const viewCenterX = viewLeft + cw / 2;
    const dx = anchor.focusX - viewCenterX;
    const offscreen = anchor.x < viewLeft || anchor.x > viewRight;
    const maxLeft = Math.max(0, sw - cw);
    const targetLeft = Math.max(0, Math.min(maxLeft, Math.round(anchor.focusX - cw / 2)));
    const atClampedTarget = !offscreen && Math.abs(viewLeft - targetLeft) <= 4;
    const show = !atClampedTarget && (offscreen || Math.abs(dx) > Math.max(96, cw * 0.18));
    if (labelEl) labelEl.textContent = dx < 0 ? '← NOW' : 'NOW →';
    btn.classList.toggle('show', show);
  }

  function panCanvasToPoint(cx, cy, smooth) {
    const canvas = el('dag-canvas');
    if (!canvas) return false;
    const { cw, ch, sw, sh } = getFlowCanvasMetrics(canvas);
    const maxLeft = Math.max(0, sw - cw);
    const maxTop = Math.max(0, sh - ch);
    const startLeft = Math.round(Number(canvas.scrollLeft) || 0);
    const startTop = Math.round(Number(canvas.scrollTop) || 0);
    const targetLeft = Math.max(0, Math.min(maxLeft, Math.round(cx - cw / 2)));
    const targetTop = Math.max(0, Math.min(maxTop, Math.round(cy - ch / 2)));

    const useSmooth = Boolean(smooth) && !prefersReducedMotion() && typeof canvas.scrollTo === 'function';
    if (useSmooth && (Math.abs(startLeft - targetLeft) > 2 || Math.abs(startTop - targetTop) > 2)) {
      startSmoothFlowScroll(startLeft, startTop, targetLeft, targetTop);
    } else {
      activeSmoothFlowScroll = null;
    }
    state.flowProgrammaticScroll = true;
    try {
      if (typeof canvas.scrollTo === 'function') {
        canvas.scrollTo({ left: targetLeft, top: targetTop, behavior: useSmooth ? 'smooth' : 'auto' });
      }
      if (!useSmooth) {
        canvas.scrollLeft = targetLeft;
        canvas.scrollTop = targetTop;
      }
    } finally {
      state.flowProgrammaticScroll = false;
    }
    recordExpectedFlowScroll(targetLeft, targetTop);
    updateNowButtonState();
    return true;
  }

  function panToFlowRun(runId) {
    const rid = String(runId || '').trim();
    if (!rid || !lastFlowLayout || !Array.isArray(lastFlowLayout.nodes)) return false;
    const matched = lastFlowLayout.nodes.filter((pn) => pn && pn.runId === rid);
    if (matched.length === 0) return false;
    let minX = Number.POSITIVE_INFINITY;
    let maxR = Number.NEGATIVE_INFINITY;
    let minY = Number.POSITIVE_INFINITY;
    let maxB = Number.NEGATIVE_INFINITY;
    for (const pn of matched) {
      if (pn.x < minX) minX = pn.x;
      if (pn.right > maxR) maxR = pn.right;
      if (pn.y < minY) minY = pn.y;
      if (pn.bottom > maxB) maxB = pn.bottom;
    }
    return panCanvasToPoint((minX + maxR) / 2, (minY + maxB) / 2, true);
  }

  function panToNode(runId, nodeId) {
    const nid = String(nodeId || '').trim();
    if (!nid || !lastFlowLayout) return false;
    const rid = String(runId || '').trim();
    let pn = (rid && lastFlowLayout.nodesByKey) ? lastFlowLayout.nodesByKey[`${rid}:${nid}`] : null;
    if (!pn && Array.isArray(lastFlowLayout.nodes)) {
      pn = lastFlowLayout.nodes.find((item) => item && item.id === nid && (!rid || item.runId === rid)) || null;
    }
    if (!pn) return false;
    return panCanvasToPoint(pn.cx, pn.cy, true);
  }

  function scrollToNow(smooth) {
    const canvas = el('dag-canvas');
    const anchor = state.flowNowAnchor;
    if (!canvas || !anchor) {
      activeSmoothFlowScroll = null;
      updateNowButtonState();
      return;
    }
    const { cw, ch, sw, sh } = getFlowCanvasMetrics(canvas);
    const maxLeft = Math.max(0, sw - cw);
    const maxTop = Math.max(0, sh - ch);
    const startLeft = Math.round(Number(canvas.scrollLeft) || 0);
    const startTop = Math.round(Number(canvas.scrollTop) || 0);
    let targetLeft;
    let targetTop;

    if (anchor.orientation === 'horizontal') {
      targetLeft = Math.max(0, Math.min(maxLeft, startLeft));
      targetTop = Math.max(0, Math.min(maxTop, Math.round(anchor.focusY - ch / 2)));
    } else {
      targetLeft = Math.max(0, Math.min(maxLeft, Math.round(anchor.focusX - cw / 2)));
      targetTop = Math.max(0, Math.min(maxTop, startTop));
    }

    const useSmooth = Boolean(smooth) && !prefersReducedMotion() && typeof canvas.scrollTo === 'function';
    if (useSmooth && (Math.abs(startLeft - targetLeft) > 2 || Math.abs(startTop - targetTop) > 2)) {
      startSmoothFlowScroll(startLeft, startTop, targetLeft, targetTop);
    } else {
      activeSmoothFlowScroll = null;
    }
    state.flowProgrammaticScroll = true;
    try {
      if (typeof canvas.scrollTo === 'function') {
        canvas.scrollTo({ left: targetLeft, top: targetTop, behavior: useSmooth ? 'smooth' : 'auto' });
      }
      if (!useSmooth) {
        canvas.scrollLeft = targetLeft;
        canvas.scrollTop = targetTop;
      }
    } finally {
      state.flowProgrammaticScroll = false;
    }
    recordExpectedFlowScroll(targetLeft, targetTop);
    updateNowButtonState();
  }

  function handleFlowViewportResize() {
    if (state.view !== 'flow') return;
    const compact = isPhoneViewport();
    if (state.flowCompactMode !== null && state.flowCompactMode !== compact) {
      renderFlowView({ recenterNow: true });
    } else {
      updateNowButtonState();
    }
  }

  function syncFlowFilterButtons() {
    const group = el('flow-filter-group');
    if (!group || typeof group.querySelectorAll !== 'function') return;
    const cur = (state.flowStatusFilter === 'active' || state.flowStatusFilter === 'failed')
      ? state.flowStatusFilter
      : 'all';
    const btns = group.querySelectorAll('[data-action="flow-set-filter"]');
    for (let i = 0; i < btns.length; i++) {
      const btn = btns[i];
      if (!btn || !btn.dataset) continue;
      const active = btn.dataset.filter === cur;
      if (btn.classList) btn.classList.toggle('active', active);
      if (typeof btn.setAttribute === 'function') {
        btn.setAttribute('aria-checked', active ? 'true' : 'false');
      }
    }
  }

  function renderFlowToolbarRunActions(flows) {
    const host = el('flow-toolbar-run-actions');
    if (!host) return;
    const targetRunId = state.focusedRunId || state.selectedRunId || null;
    const targetRun = targetRunId
      ? ((Array.isArray(flows) && flows.find((f) => f && f.id === targetRunId)) ||
         (state.flowsByID && state.flowsByID[targetRunId]) || null)
      : null;
    if (!targetRun) {
      host.innerHTML = '';
      return;
    }
    const runStatus = String(targetRun.status || '').toLowerCase();
    const isCancelled = isFlowRunCancelled(targetRun);
    const isActiveRun = runStatus === 'queued' || runStatus === 'running';
    const btns = [];
    if (!isCancelled) {
      btns.push(`<button type="button" class="btn ghost sm" data-action="open-flow-add-node" data-run-id="${esc(targetRun.id)}">${ico('plus', 13)}<span>${esc(tr('flow.add_node', 'Add Node', 'ノード追加'))}</span></button>`);
    }
    if (isActiveRun) {
      btns.push(`<button type="button" class="btn soft-red sm" data-action="flow-inline-cancel" data-run-id="${esc(targetRun.id)}">${ico('stop', 11)}<span>${esc(tr('flow.cancel_run', 'Cancel Run', '実行をキャンセル'))}</span></button>`);
    }
    host.innerHTML = btns.join('');
  }

  function syncFlowQuickBar() {
    const pid = String(state.flowQuickProject || '').trim();
    const proj = pid ? projectByID(pid) : null;
    if (pid && !proj) {
      state.flowQuickProject = '';
    }
    const projLabel = el('flow-quick-proj-label');
    if (projLabel) {
      if (proj) {
        projLabel.innerHTML = `${monogramHTML(proj.monogram, proj.accent_token)}<span>${esc(proj.display_name)}</span>`;
      } else {
        projLabel.innerHTML = `${monogramHTML('GN', 'neutral')}<span>${esc(tr('sidebar.general', 'General', '全般'))}</span>`;
      }
    }

    const kind = state.flowQuickKind === 'exec' ? 'exec' : 'agent';
    const agentBtn = el('flow-quick-kind-agent');
    const execBtn = el('flow-quick-kind-exec');
    if (agentBtn) {
      if (agentBtn.classList) agentBtn.classList.toggle('active', kind === 'agent');
      if (typeof agentBtn.setAttribute === 'function') agentBtn.setAttribute('aria-checked', kind === 'agent' ? 'true' : 'false');
    }
    if (execBtn) {
      if (execBtn.classList) execBtn.classList.toggle('active', kind === 'exec');
      if (typeof execBtn.setAttribute === 'function') execBtn.setAttribute('aria-checked', kind === 'exec' ? 'true' : 'false');
    }

    const inp = el('flow-quick-input');
    if (inp) {
      const phKey = kind === 'exec' ? 'flow.quick_placeholder_exec' : 'flow.quick_placeholder_agent';
      const ph = tr(
        phKey,
        kind === 'exec' ? 'Run a standalone shell command in project…' : 'Launch a concurrent agent task…'
      );
      inp.placeholder = ph;
      if (typeof inp.setAttribute === 'function') {
        inp.setAttribute('placeholder', ph);
      }
    }
  }

  function updateNowVisibilityFallback() {
    updateNowButtonState();
  }

  function setupNowObserver() {
    if (state.nowObserver) {
      state.nowObserver.disconnect();
      state.nowObserver = null;
    }
    updateNowButtonState();
  }

  function buildFlowTrackBandHTML(tObj, compact) {
    if (!tObj || (tObj.nodes.length <= 1 && !tObj.title)) return '';
    const compactCls = compact ? ' compact' : '';
    return `<div class="flow-track-band${compactCls}" style="left:${tObj.bandX}px;top:${tObj.bandY}px;width:${tObj.bandW}px;height:${tObj.bandH}px;" data-track-id="${esc(tObj.id)}" aria-hidden="true"></div>`;
  }

  function buildFlowTrackHeaderHTML(tObj, compact) {
    if (!tObj) return '';
    const proj = tObj.projectId ? projectByID(tObj.projectId) : null;
    const mono = proj ? proj.monogram : 'GN';
    const tone = proj ? safeTone(proj.accent_token) : 'neutral';
    const compactCls = compact ? ' compact' : '';
    const runsBadge = tObj.runs && tObj.runs.length > 1
      ? `<span class="flow-track-meta flow-track-runs-badge tabular">${esc(tr('flow.track_runs_badge', '{count} runs', '{count} フロー', { count: tObj.runs.length }))}</span>`
      : '';
    const originLabel = tr('flow.origin_chat', 'Origin Chat', '元のチャット');
    const originBtn = tObj.originSessionId
      ? `<button type="button" class="btn ghost sm flow-track-origin-btn" data-action="flow-open-session" data-sid="${esc(tObj.originSessionId)}" title="${esc(originLabel)}" aria-label="${esc(originLabel)}">${ico('chat', 12)}<span>${esc(originLabel)}</span></button>`
      : '';
    return `<div class="flow-track-header${compactCls}" style="left:${tObj.headerX}px;top:${tObj.headerY}px;max-width:${tObj.headerMaxW}px;" data-track-id="${esc(tObj.id)}">
      ${monogramHTML(mono, tone)}
      <span class="flow-track-title" title="${esc(tObj.title)}">${esc(tObj.title)}</span>
      <span class="flow-track-meta tabular">${esc(tr('flow.track_progress', '{done}/{total} done', '{done}/{total} 完了', { done: tObj.doneCount, total: tObj.totalCount }))}</span>
      ${runsBadge}
      ${originBtn}
    </div>`;
  }

  function renderFlowView(opts) {
    state.flowCanvasHydrated = true;
    state.flowCanvasDirty = false;
    const meta = el('flow-run-meta');
    const canvas = el('dag-canvas');

    const savedScrollLeft = canvas ? (Number(canvas.scrollLeft) || 0) : 0;
    const savedScrollTop = canvas ? (Number(canvas.scrollTop) || 0) : 0;

    const flows = (Array.isArray(state.allFlows) && state.allFlows.length > 0)
      ? state.allFlows
      : (state.currentFlow ? [state.currentFlow] : []);

    let totalNodes = 0;
    let doneNodes = 0;
    for (const f of flows) {
      const ns = Array.isArray(f.nodes) ? f.nodes : [];
      totalNodes += ns.length;
      for (const n of ns) {
        if (n && n.status === 'done') doneNodes++;
      }
    }

    const compact = isPhoneViewport();
    state.flowCompactMode = compact;
    const activeFilter = (state.flowStatusFilter === 'active' || state.flowStatusFilter === 'failed')
      ? state.flowStatusFilter
      : 'all';

    syncFlowFilterButtons();
    renderFlowToolbarRunActions(flows);
    syncFlowQuickBar();

    if (canvas) {
      if (flows.length === 0) {
        lastFlowLayout = null;
        state.flowNowAnchor = null;
        activeSmoothFlowScroll = null;
        lastBoardSize = { w: compact ? 320 : 600, h: 240 };
        canvas.innerHTML = `<div class="flow-empty-state">${esc(tr('flow.empty_runs', 'No flow runs yet. Click New Flow to launch a multi-wave DAG.', 'フロー実行はまだありません。「新規フロー」からマルチウェーブ DAG を開始できます。'))}</div><div class="now-divider" id="now-divider" hidden><span class="now-tag">NOW</span></div>`;
        if (meta) meta.textContent = '';
      } else {
        const vpW = (Number(canvas.clientWidth) > 0)
          ? Number(canvas.clientWidth)
          : (typeof window !== 'undefined' && Number(window.innerWidth) > 0 ? Number(window.innerWidth) : 1280);
        const vpH = Number(canvas.clientHeight) > 0 ? Number(canvas.clientHeight) : 0;
        const layout = computeUnifiedFlowLayout(flows, {
          compact,
          viewportWidth: vpW,
          viewportHeight: vpH,
          statusFilter: activeFilter,
          selectedRunId: state.selectedRunId,
          selectedNodeId: state.selectedNodeId
        });
        lastFlowLayout = layout;
        state.flowNowAnchor = layout.nowAnchor;
        lastBoardSize = { w: layout.boardW, h: layout.boardH };

        if (meta) {
          if (layout.visibleTrackCount < layout.totalTrackCount) {
            let visibleDone = 0;
            let visibleTotal = 0;
            for (const tObj of (layout.tracks || [])) {
              visibleDone += Number(tObj.doneCount) || 0;
              visibleTotal += Number(tObj.totalCount) || 0;
            }
            meta.textContent = tr('flow.meta_filtered', '{visible}/{total} workflows · {done}/{nodes} done', '{visible}/{total} ワークフロー · {done}/{nodes} 完了', {
              visible: layout.visibleTrackCount,
              total: layout.totalTrackCount,
              done: visibleDone,
              nodes: visibleTotal
            });
          } else {
            meta.textContent = tr('flow.meta_summary', '{workflows} workflow{ws} · {done}/{total} done', '{workflows} ワークフロー · {done}/{total} 完了', {
              workflows: layout.totalTrackCount,
              ws: layout.totalTrackCount === 1 ? '' : 's',
              done: doneNodes,
              total: totalNodes
            });
          }
        }

        if (layout.nodes.length === 0) {
          activeSmoothFlowScroll = null;
          const emptyMsg = layout.totalTrackCount > 0 && activeFilter !== 'all'
            ? tr('flow.empty_filtered', 'No {filter} workflows to display.', '該当するワークフロー ({filter}) がありません。', { filter: activeFilter })
            : tr('flow.empty_nodes', 'Flow runs have no nodes yet.', 'フロー実行にノードがまだありません。');
          const resetBtn = layout.totalTrackCount > 0 && activeFilter !== 'all'
            ? ` <button type="button" class="btn ghost sm" data-action="flow-set-filter" data-filter="all">${esc(tr('flow.filter_all', 'All'))}</button>`
            : '';
          canvas.innerHTML = `<div class="flow-empty-state">${esc(emptyMsg)}${resetBtn}</div><div class="now-divider" id="now-divider" hidden><span class="now-tag">NOW</span></div>`;
        } else {
          const intraSVG = layout.intraEdges
            .filter((e) => !e.bundled)
            .map((e) =>
              `<path class="flow-edge-intra ${esc(e.cls)}" d="${e.d}" marker-end="url(#${esc(e.marker)})" data-run-id="${esc(e.runId)}" data-from="${esc(e.from)}" data-to="${esc(e.to)}" data-edge-kind="${esc(e.edgeKind || 'explicit')}" />`
            ).join('');
          const busSVG = (layout.busEdges || []).map((b) =>
            `<path class="flow-edge-bus ${esc(b.cls)}" d="${b.d}"${b.marker ? ` marker-end="url(#${esc(b.marker)})"` : ''} data-track-id="${esc(b.trackId)}" data-bus-role="${esc(b.role)}" />`
          ).join('');

          const svgHTML = `<svg class="flow-svg-layer" width="${layout.boardW}" height="${layout.boardH}" viewBox="0 0 ${layout.boardW} ${layout.boardH}" aria-hidden="true">
            <defs>
              <marker id="arrow-intra" viewBox="0 0 10 10" refX="9" refY="5" markerWidth="7" markerHeight="7" orient="auto-start-reverse"><path d="M 1 1.5 L 9 5 L 1 8.5 z" fill="var(--border-ctrl)" /></marker>
              <marker id="arrow-done" viewBox="0 0 10 10" refX="9" refY="5" markerWidth="7" markerHeight="7" orient="auto-start-reverse"><path d="M 1 1.5 L 9 5 L 1 8.5 z" fill="var(--ef-green)" /></marker>
              <marker id="arrow-active" viewBox="0 0 10 10" refX="9" refY="5" markerWidth="7" markerHeight="7" orient="auto-start-reverse"><path d="M 1 1.5 L 9 5 L 1 8.5 z" fill="var(--ef-purple)" /></marker>
              <marker id="arrow-failed" viewBox="0 0 10 10" refX="9" refY="5" markerWidth="7" markerHeight="7" orient="auto-start-reverse"><path d="M 1 1.5 L 9 5 L 1 8.5 z" fill="var(--ef-red)" /></marker>
              <marker id="arrow-selected" viewBox="0 0 10 10" refX="9" refY="5" markerWidth="8" markerHeight="8" orient="auto-start-reverse"><path d="M 1 1.5 L 9 5 L 1 8.5 z" fill="var(--ef-aqua)" /></marker>
            </defs>
            ${intraSVG}
            ${busSVG}
          </svg>`;

          const bandsHTML = layout.tracks.map((tObj) => buildFlowTrackBandHTML(tObj, compact)).join('');
          const headersHTML = layout.tracks.map((tObj) => buildFlowTrackHeaderHTML(tObj, compact)).join('');
          const nodesHTML = layout.nodes.map((pn) =>
            buildFlowNodeHTML(pn.node, pn.runId, pn, compact)
          ).join('');

          let nowHTML;
          if (layout.nowAnchor && layout.nowAnchor.orientation === 'horizontal') {
            nowHTML = `<div class="now-divider horizontal" id="now-divider" style="left:0px;right:0px;top:${layout.nowAnchor.y}px;"><span class="now-tag">NOW</span></div>`;
          } else if (layout.nowAnchor) {
            nowHTML = `<div class="now-divider" id="now-divider" style="left:${layout.nowAnchor.x}px;top:0px;bottom:0px;"><span class="now-tag">NOW</span></div>`;
          } else {
            nowHTML = `<div class="now-divider" id="now-divider" hidden><span class="now-tag">NOW</span></div>`;
          }

          canvas.innerHTML = `<div class="flow-board" style="width:${layout.boardW}px;height:${layout.boardH}px;">
            ${bandsHTML}
            ${svgHTML}
            ${headersHTML}
            ${nodesHTML}
            ${nowHTML}
          </div>`;

          const shouldCenterNow = Boolean(
            (opts && opts.recenterNow) ||
            (state.flowNeedsInitialNowScroll && !state.flowUserScrolledVisit && state.view === 'flow')
          );
          if (shouldCenterNow && layout.nowAnchor) {
            scrollToNow(false);
            state.flowNeedsInitialNowScroll = false;
          } else if (activeSmoothFlowScroll && Date.now() <= activeSmoothFlowScroll.expiresAt) {
            const { cw, ch, sw, sh } = getFlowCanvasMetrics(canvas);
            const maxLeft = Math.max(0, sw - cw);
            const maxTop = Math.max(0, sh - ch);
            const targetLeft = Math.max(0, Math.min(maxLeft, activeSmoothFlowScroll.left));
            const targetTop = Math.max(0, Math.min(maxTop, activeSmoothFlowScroll.top));
            const curSavedL = Math.max(0, Math.min(maxLeft, Math.round(savedScrollLeft)));
            const curSavedT = Math.max(0, Math.min(maxTop, Math.round(savedScrollTop)));
            const atTarget = Math.abs(curSavedL - targetLeft) <= 2 && Math.abs(curSavedT - targetTop) <= 2;
            const useSmooth = !atTarget && !prefersReducedMotion() && typeof canvas.scrollTo === 'function';
            state.flowProgrammaticScroll = true;
            try {
              if (useSmooth) {
                canvas.scrollLeft = curSavedL;
                canvas.scrollTop = curSavedT;
                canvas.scrollTo({ left: targetLeft, top: targetTop, behavior: 'smooth' });
              } else {
                canvas.scrollLeft = targetLeft;
                canvas.scrollTop = targetTop;
              }
            } finally {
              state.flowProgrammaticScroll = false;
            }
            if (useSmooth) {
              activeSmoothFlowScroll = {
                left: targetLeft,
                top: targetTop,
                startLeft: curSavedL,
                startTop: curSavedT,
                lastLeft: curSavedL,
                lastTop: curSavedT,
                expiresAt: activeSmoothFlowScroll.expiresAt
              };
            } else {
              activeSmoothFlowScroll = null;
            }
            recordExpectedFlowScroll(targetLeft, targetTop);
          } else {
            activeSmoothFlowScroll = null;
            state.flowProgrammaticScroll = true;
            try {
              canvas.scrollLeft = savedScrollLeft;
              canvas.scrollTop = savedScrollTop;
            } finally {
              state.flowProgrammaticScroll = false;
            }
            recordExpectedFlowScroll(savedScrollLeft, savedScrollTop);
          }
        }
      }
    } else if (meta) {
      const wfCount = flows.length > 0 ? buildWorkflowTracks(flows).length : 0;
      meta.textContent = wfCount > 0
        ? tr('flow.meta_summary', '{workflows} workflow{ws} · {done}/{total} done', '{workflows} ワークフロー · {done}/{total} 完了', {
          workflows: wfCount,
          ws: wfCount === 1 ? '' : 's',
          done: doneNodes,
          total: totalNodes
        })
        : '';
    }

    renderNodeInspector();
    updateNowButtonState();
  }

  function proposalSourceTone(kind) {
    const k = String(kind || '').toLowerCase();
    if (k === 'review_finding') return 'purple';
    if (k === 'gate_recovery') return 'orange';
    if (k === 'three_strike') return 'red';
    if (k === 'manual_reflect') return 'aqua';
    if (k === 'tool_failure') return 'yellow';
    if (k === 'human_unlock') return 'green';
    if (k === 'visual_failure') return 'blue';
    if (k === 'handoff_error') return 'orange';
    if (k === 'post_apply_rollback') return 'red';
    if (k === 'flow_repair') return 'aqua';
    return 'neutral';
  }

  function proposalSourceTitle(kind) {
    const k = String(kind || '').toLowerCase();
    if (k === 'review_finding') return 'Extracted from cross-model code review findings';
    if (k === 'gate_recovery') return 'Extracted from a failed-to-passed verification gate recovery';
    if (k === 'three_strike') return 'Extracted from a 3-strike gate failure lock';
    if (k === 'manual_reflect') return 'Created from manual operational reflection';
    if (k === 'tool_failure') return 'Extracted from recurring MCP/ACP tool failures';
    if (k === 'human_unlock') return 'Extracted from operator 3-strike unlock guidance';
    if (k === 'visual_failure') return 'Extracted from Stage B2 DOM or Stage B3 visual verification failures';
    if (k === 'handoff_error') return 'Extracted from handoff error replies or failed verify probes';
    if (k === 'post_apply_rollback') return 'Extracted from a post-apply probe failure rollback';
    if (k === 'flow_repair') return 'Extracted from an auto-repaired Flow execution gate';
    return `Learning source: ${String(kind || 'unknown')}`;
  }

  function proposalSourceLabel(kind) {
    const k = String(kind || '').toLowerCase();
    const key = `knowledge.source.${k}`;
    const dict = AceLab.I18N && AceLab.I18N.en;
    if (dict && Object.prototype.hasOwnProperty.call(dict, key)) {
      return tr(key, dict[key], '');
    }
    return String(kind || 'unknown');
  }

  function getOrderedProjects() {
    if (typeof AceLab.orderedProjects === 'function') {
      return AceLab.orderedProjects();
    }
    return Array.isArray(state.projects) ? state.projects : [];
  }

  function formatReflectToast(res) {
    if (!res || typeof res !== 'object') {
      return tr('knowledge.reflect_keep_base_short', 'Reflect complete: KEEP_BASE', '振り返り抽出完了: KEEP_BASE');
    }
    const decision = String(res.decision || res.verdict || res.status || '').toUpperCase();
    const keptBase = Boolean(res.kept_base ?? res.keep_base);
    const skipped = Number(res.skipped_dedup ?? res.skipped ?? 0);
    const createdNum = typeof res.created === 'number'
      ? res.created
      : (typeof res.created_count === 'number'
        ? res.created_count
        : (Array.isArray(res.proposals)
          ? res.proposals.length
          : (Array.isArray(res.created_proposals) ? res.created_proposals.length : 0)));
    if (decision === 'KEEP_BASE' || keptBase || createdNum === 0) {
      const skippedLabel = Number.isFinite(skipped) && skipped > 0
        ? tr('knowledge.reflect_skipped_suffix', ' · {n} skipped', ' · {n} 件重複スキップ', { n: skipped })
        : '';
      return tr(
        'knowledge.reflect_keep_base',
        'Reflect complete: KEEP_BASE (0 new proposals{skipped})',
        '振り返り抽出完了: KEEP_BASE (新規提案 0 件{skipped})',
        { skipped: skippedLabel }
      );
    }
    return tr(
      'knowledge.reflect_created',
      'Reflect complete: {count} proposal{plural} created',
      '振り返り抽出完了: {count} 件の提案を作成しました',
      { count: createdNum, plural: createdNum === 1 ? '' : 's' }
    );
  }

  function formatProposalActionError(label, err) {
    const msg = (err && err.message) ? String(err.message) : tr('common.request_failed', 'Request failed', 'リクエストに失敗しました');
    if (err && err.status === 409) {
      return `${label} conflict (409): ${msg}`;
    }
    if (err && err.status === 422) {
      return `${label} blocked (422): ${msg}`;
    }
    return msg;
  }

  function parseProposalAdjudication(raw) {
    if (!raw) return null;
    if (typeof raw === 'object' && !Array.isArray(raw)) return raw;
    const txt = String(raw).trim();
    if (!txt || txt === '{}') return null;
    try {
      const parsed = JSON.parse(txt);
      return (parsed && typeof parsed === 'object' && !Array.isArray(parsed)) ? parsed : null;
    } catch (err) {
      return null;
    }
  }

  function formatConsolidateToast(res) {
    const r = (res && typeof res === 'object') ? res : {};
    const epoch = typeof r.epoch === 'number' ? r.epoch : Number(state.knowledgeEpoch || 0);
    const approved = Number(r.approved || 0);
    const rejected = Number(r.rejected || 0);
    const deferred = Number(r.deferred || 0);
    const macros = Number(r.macros_synthesized || 0);
    const archived = Number(r.items_archived || 0);
    return tr(
      'knowledge.consolidate_done_toast',
      'Consolidation complete (Epoch #{epoch}): {approved} applied, {rejected} rejected, {deferred} deferred, {macros} macros, {archived} archived',
      '統合完了 (エポック #{epoch}): 適用 {approved}・却下 {rejected}・保留 {deferred}・マクロ {macros}・アーカイブ {archived}',
      { epoch, approved, rejected, deferred, macros, archived }
    );
  }

  function isConsolidationRunning() {
    return Boolean(opsConsolidateRunning || (state.consolidationStatus && state.consolidationStatus.status === 'running'));
  }

  function formatConsolidateButtonLabel() {
    const running = isConsolidationRunning();
    const st = state.consolidationStatus;
    if (running && st && st.status === 'running' && Number(st.total_batches) > 0 && Number(st.batch) > 0) {
      return tr(
        'knowledge.consolidating_batch',
        'Consolidating ({batch}/{total})…',
        '統合中 ({batch}/{total})…',
        { batch: Number(st.batch), total: Number(st.total_batches) }
      );
    }
    if (running) {
      return tr('knowledge.consolidating', 'Consolidating…', '統合中…');
    }
    return tr('knowledge.consolidate_now', 'Consolidate Now', '今すぐ統合');
  }

  function updateConsolidateButtonsInPlace() {
    if (typeof document === 'undefined' || !document || typeof document.querySelectorAll !== 'function') return 0;
    const running = isConsolidationRunning();
    const label = formatConsolidateButtonLabel();
    const btns = document.querySelectorAll('.ops-consolidate-btn');
    let updated = 0;
    if (btns && typeof btns.length === 'number') {
      for (let i = 0; i < btns.length; i++) {
        const btn = btns[i];
        if (!btn) continue;
        btn.disabled = running;
        if (running) {
          if (typeof btn.setAttribute === 'function') btn.setAttribute('disabled', '');
        } else if (typeof btn.removeAttribute === 'function') {
          btn.removeAttribute('disabled');
        }
        const span = typeof btn.querySelector === 'function' ? btn.querySelector('span') : null;
        if (span) {
          span.textContent = label;
        } else if ('innerHTML' in btn) {
          btn.innerHTML = `${ico('sparkles', 13)}<span>${esc(label)}</span>`;
        } else if ('textContent' in btn) {
          btn.textContent = label;
        }
        updated++;
      }
    }
    return updated;
  }

  function updateEpochPillsInPlace() {
    const curEpoch = Number(state.knowledgeEpoch || 0);
    const epochText = tr('knowledge.epoch.pill', 'Epoch #{n}', 'エポック #{n}', { n: curEpoch });
    for (const pillId of ['knowledge-epoch-pill', 'ops-epoch-pill']) {
      const pill = el(pillId);
      if (pill) {
        pill.textContent = epochText;
        if (typeof pill.setAttribute === 'function') {
          pill.setAttribute('data-epoch', String(curEpoch));
        }
      }
    }
  }

  function flushPendingConsolidationRefresh() {
    if (!state.pendingConsolidationRefresh || hasActiveInlineEditor(state.view)) return false;
    state.pendingConsolidationRefresh = false;
    const refreshes = [refreshKnowledgeAndOps()];
    if (state.view === 'tasks' || state.view === 'ops') {
      if (typeof AceLab.loadTasks === 'function') {
        refreshes.push(AceLab.loadTasks().catch(() => {}));
      }
    }
    Promise.all(refreshes).catch(() => {});
    return true;
  }

  function applyConsolidationStatus(status, opts) {
    if (!status || typeof status !== 'object') return false;
    const nextStatus = typeof status.status === 'string' ? status.status.trim() : '';
    if (!nextStatus) return false;
    const options = (opts && typeof opts === 'object') ? opts : {};
    const fromWS = Boolean(options.fromWS);
    const skipRender = Boolean(options.skipRender);

    if (!fromWS && opsConsolidatePostInFlight && nextStatus === 'idle') {
      return false;
    }

    const prev = state.consolidationStatus;
    if (prev && status.job_id && prev.job_id === status.job_id) {
      const prevUpd = prev.updated_at;
      const nextUpd = status.updated_at;
      if (prevUpd !== undefined && prevUpd !== null && nextUpd !== undefined && nextUpd !== null && nextUpd < prevUpd) {
        return false;
      }
      const prevTerminal = prev.status === 'completed' || prev.status === 'failed';
      if (prevTerminal && nextStatus === 'running') {
        return false;
      }
      if (
        prev.status === 'running' &&
        nextStatus === 'running' &&
        prevUpd !== undefined && prevUpd !== null &&
        nextUpd === prevUpd &&
        Number(status.batch || 0) < Number(prev.batch || 0)
      ) {
        return false;
      }
    }

    state.consolidationStatus = status;
    opsConsolidateRunning = nextStatus === 'running';

    const editorBusy = hasActiveInlineEditor(state.view);
    const jobId = status.job_id ? String(status.job_id) : '';
    const alreadyToasted = Boolean(jobId && jobId === state.lastToastedConsolidationJobId);

    if (fromWS && nextStatus === 'completed' && !alreadyToasted) {
      state.lastToastedConsolidationJobId = jobId;
      const res = (status.result && typeof status.result === 'object') ? status.result : status;
      const rawScope = currentKnowledgeScopeProjectId();
      const activeScope = rawScope === 'global' ? '' : String(rawScope || '').trim();
      const jobProj = String((status && status.project_id) || '').trim();
      const hasGlobalEpoch = Boolean(res && typeof res.global_epoch === 'number' && Number.isFinite(res.global_epoch));
      const hasEpoch = Boolean(res && typeof res.epoch === 'number' && Number.isFinite(res.epoch));
      if (hasGlobalEpoch) {
        state.knowledgeGlobalEpoch = res.global_epoch;
      }
      if (activeScope === '') {
        if (hasGlobalEpoch) {
          state.knowledgeEpoch = res.global_epoch;
          updateEpochPillsInPlace();
        } else if (jobProj === '' && hasEpoch) {
          state.knowledgeEpoch = res.epoch;
          updateEpochPillsInPlace();
        }
      } else if (activeScope === jobProj) {
        if (hasEpoch) {
          state.knowledgeEpoch = res.epoch;
          updateEpochPillsInPlace();
        }
      }
      showToast(formatConsolidateToast(res));
      if (editorBusy) {
        state.pendingConsolidationRefresh = true;
      } else {
        state.pendingConsolidationRefresh = false;
        const refreshes = [refreshKnowledgeAndOps()];
        if (state.view === 'tasks' || state.view === 'ops') {
          if (typeof AceLab.loadTasks === 'function') {
            refreshes.push(AceLab.loadTasks().catch(() => {}));
          }
        }
        Promise.all(refreshes).catch(() => {});
      }
    } else if (fromWS && nextStatus === 'failed' && !alreadyToasted) {
      state.lastToastedConsolidationJobId = jobId;
      const errMsg = (typeof status.error === 'string' && status.error.trim())
        ? status.error.trim()
        : (status.error && typeof status.error === 'object' && status.error.message
            ? String(status.error.message)
            : tr('knowledge.consolidate_failed', 'Consolidation failed', '統合処理に失敗しました'));
      showToast(errMsg, true);
    }

    const updatedInPlace = updateConsolidateButtonsInPlace();
    if (!skipRender && !editorBusy && updatedInPlace === 0) {
      if (state.view === 'knowledge') renderKnowledgeView();
      else if (state.view === 'tasks' || state.view === 'ops') renderTasksView();
    }
    return true;
  }

  function formatKnowledgeItemKind(kind) {
    const k = String(kind || '').trim().toLowerCase();
    if (!k) return '';
    const key = `knowledge.items.kind.${k}`;
    const dict = AceLab.I18N && AceLab.I18N.en;
    if (dict && Object.prototype.hasOwnProperty.call(dict, key)) {
      return tr(key, dict[key], '');
    }
    return String(kind);
  }

  function formatKnowledgeItemOrigin(origin) {
    const o = String(origin || '').trim().toLowerCase();
    if (!o) return '';
    const key = `knowledge.items.origin.${o}`;
    const dict = AceLab.I18N && AceLab.I18N.en;
    if (dict && Object.prototype.hasOwnProperty.call(dict, key)) {
      return tr(key, dict[key], '');
    }
    return String(origin);
  }

  function formatKnowledgeArchiveReason(reason) {
    const r = String(reason || '').trim();
    if (!r) return '';
    const norm = r.toLowerCase();
    const key = `knowledge.items.reason.${norm}`;
    const dict = AceLab.I18N && AceLab.I18N.en;
    if (dict && Object.prototype.hasOwnProperty.call(dict, key)) {
      return tr(key, dict[key], '');
    }
    return r;
  }

  function formatScopeBadgeLabel(scope, projectId) {
    const rawPid = projectId ? String(projectId).trim() : '';
    const rawScope = scope ? String(scope).trim() : '';
    const pid = rawPid || (rawScope.startsWith('project:') ? rawScope.slice('project:'.length) : '');
    if (!pid || pid === 'global' || rawScope === 'global') {
      return tr('knowledge.fact.scope_global', 'Global', 'グローバル');
    }
    const proj = projectByID(pid);
    if (proj) {
      return `[${proj.monogram || 'PR'}] ${proj.display_name || proj.id}`;
    }
    return pid;
  }

  function currentKnowledgeScopeProjectId() {
    const inp = el('knowledge-reflect-project');
    if (inp && typeof inp.value === 'string' && inp.value.trim() !== '') {
      return inp.value.trim();
    }
    return String(state.knowledgeScopeProjectId || reflectProjectId || '').trim();
  }

  async function loadKnowledgeLearningData(opts) {
    const silent = Boolean(opts && opts.silent);
    const seq = ++learningLoadSeq;
    const rawScope = (opts && typeof opts.projectId === 'string')
      ? opts.projectId.trim()
      : String(state.knowledgeScopeProjectId || reflectProjectId || '').trim();
    const qProj = encodeURIComponent(rawScope);
    const fetchSafe = (url) => apiFetch(url).catch((err) => {
      if (!silent) throw err;
      return null;
    });
    const [activeItemsResp, archivedItemsResp, activeMacrosResp, archivedMacrosResp, consolidateStatusResp] = await Promise.all([
      fetchSafe(`/api/v1/ops/knowledge-items?project_id=${qProj}&status=active`),
      fetchSafe(`/api/v1/ops/knowledge-items?project_id=${qProj}&status=archived`),
      fetchSafe(`/api/v1/ops/macros?project_id=${qProj}&status=active`),
      fetchSafe(`/api/v1/ops/macros?project_id=${qProj}&status=archived`),
      apiFetch('/api/v1/ops/consolidate/status').catch(() => null)
    ]);
    if (seq !== learningLoadSeq) return null;

    if (activeItemsResp && typeof activeItemsResp === 'object') {
      if (typeof activeItemsResp.epoch === 'number' && Number.isFinite(activeItemsResp.epoch)) {
        state.knowledgeEpoch = activeItemsResp.epoch;
      }
      if (typeof activeItemsResp.global_epoch === 'number' && Number.isFinite(activeItemsResp.global_epoch)) {
        state.knowledgeGlobalEpoch = activeItemsResp.global_epoch;
      }
      if (Array.isArray(activeItemsResp.items)) {
        state.knowledgeItemsActive = activeItemsResp.items;
      }
    }
    if (archivedItemsResp && typeof archivedItemsResp === 'object') {
      if (Array.isArray(archivedItemsResp.items)) {
        state.knowledgeItemsArchived = archivedItemsResp.items;
      }
    }
    if (activeMacrosResp && typeof activeMacrosResp === 'object') {
      if (
        (!activeItemsResp || typeof activeItemsResp.epoch !== 'number') &&
        typeof activeMacrosResp.epoch === 'number' && Number.isFinite(activeMacrosResp.epoch)
      ) {
        state.knowledgeEpoch = activeMacrosResp.epoch;
      }
      if (Array.isArray(activeMacrosResp.macros)) {
        state.knowledgeMacrosActive = activeMacrosResp.macros;
      }
    }
    if (archivedMacrosResp && typeof archivedMacrosResp === 'object') {
      if (Array.isArray(archivedMacrosResp.macros)) {
        state.knowledgeMacrosArchived = archivedMacrosResp.macros;
      }
    }
    if (consolidateStatusResp && typeof consolidateStatusResp === 'object') {
      applyConsolidationStatus(consolidateStatusResp, { fromWS: false, skipRender: true });
    }
    state.knowledgeLearningLoaded = true;

    if (state.view === 'knowledge' && !hasActiveInlineEditor('knowledge')) {
      renderKnowledgeView();
    } else if ((state.view === 'tasks' || state.view === 'ops') && !hasActiveInlineEditor('tasks')) {
      renderTasksView();
    }
    return {
      epoch: state.knowledgeEpoch,
      global_epoch: state.knowledgeGlobalEpoch,
      active_items: state.knowledgeItemsActive,
      archived_items: state.knowledgeItemsArchived,
      active_macros: state.knowledgeMacrosActive,
      archived_macros: state.knowledgeMacrosArchived
    };
  }

  function formatCronSchedule(raw) {
    const rawStr = String(raw || '');
    const expr = rawStr.trim();
    if (!expr) return '';
    if (/[\x00-\x1f\x7f]/.test(rawStr) || /[^\S ]/.test(rawStr)) return expr;

    const parts = expr.split(/ +/);
    if (parts.length !== 5) return expr;
    const [min, hour, dom, mon, dow] = parts;
    const parseInRange = (tok, lo, hi) => {
      if (!/^\d+$/.test(tok)) return null;
      const n = Number(tok);
      if (!Number.isSafeInteger(n) || n < lo || n > hi) return null;
      return n;
    };
    const parsePositiveStep = (tok) => {
      const m = /^\*\/(\d+)$/.exec(tok);
      if (!m) return null;
      const n = Number(m[1]);
      if (!Number.isSafeInteger(n) || n < 1) return null;
      return n;
    };
    const pad2 = (v) => String(v).padStart(2, '0');

    if (dom === '*' && mon === '*') {
      if (dow === '*') {
        if (min === '*' && hour === '*') {
          return tr('tasks.cron_every_minutes', 'Every {n} min', '{n}分ごと', { n: 1 });
        }
        const minStep = parsePositiveStep(min);
        if (minStep !== null && hour === '*') {
          return tr('tasks.cron_every_minutes', 'Every {n} min', '{n}分ごと', { n: minStep });
        }
        const mVal = parseInRange(min, 0, 59);
        if (mVal !== null && hour === '*') {
          if (mVal === 0) return tr('tasks.cron_hourly', 'Every hour', '毎時');
          return `${tr('tasks.cron_hourly', 'Every hour', '毎時')} (:${pad2(mVal)})`;
        }
        const hrStep = parsePositiveStep(hour);
        if (mVal !== null && hrStep !== null) {
          return tr('tasks.cron_every_hours', 'Every {n} hr', '{n}時間ごと', { n: hrStep });
        }
        const hVal = parseInRange(hour, 0, 23);
        if (mVal !== null && hVal !== null) {
          return `${tr('tasks.cron_daily', 'Every day', '毎日')} ${pad2(hVal)}:${pad2(mVal)}`;
        }
      } else {
        const mVal = parseInRange(min, 0, 59);
        const hVal = parseInRange(hour, 0, 23);
        const dowVal = parseInRange(dow, 0, 7);
        if (mVal !== null && hVal !== null && dowVal !== null) {
          return `${tr('tasks.cron_weekly', 'Every week', '毎週')} ${pad2(hVal)}:${pad2(mVal)}`;
        }
      }
    }
    return expr;
  }

  function isIncidentActive(iv) {
    return Boolean(iv && iv.resolved !== true && Number(iv.last_severity || 0) > 0);
  }

  function isActiveFormControlInHost(hostId) {
    if (typeof document === 'undefined' || !document || !document.activeElement) return false;
    const active = document.activeElement;
    const tag = String(active.tagName || '').toUpperCase();
    if (tag !== 'INPUT' && tag !== 'TEXTAREA' && tag !== 'SELECT') return false;
    const host = el(hostId);
    if (host && typeof host.contains === 'function' && host.contains(active)) return true;
    if (typeof active.closest === 'function' && active.closest(`#${hostId}`)) return true;
    return false;
  }

  function hasActiveInlineEditor(viewName) {
    const view = String(viewName || state.view || '').trim();
    if (view === 'tasks' || view === 'ops') {
      return Boolean(state.editingTaskId) || isActiveFormControlInHost('tasks-host');
    }
    if (view === 'knowledge') {
      return Boolean(
        state.editingProposalId ||
        state.addingFactOpen ||
        state.editingOwnerProfile ||
        state.addingRuleOpen ||
        state.editingRuleName
      ) || isActiveFormControlInHost('knowledge-host');
    }
    if (view === 'profiles') {
      return Boolean(state.profileDirty) || isActiveFormControlInHost('profiles-host');
    }
    return false;
  }

  function formatKnowledgeSource(src) {
    const k = String(src || '').trim().toLowerCase();
    if (!k) return '';
    if (k === 'config' || k === 'config_dir') {
      return tr('knowledge.rule_config_managed', 'Config-managed', '設定ファイル管理');
    }
    if (k === 'knowledge' || k === 'knowledge_dir') {
      return tr('knowledge.source_custom', 'Custom', 'カスタム');
    }
    if (k === 'vendor' || k === 'vendor_skills_dir') {
      return tr('knowledge.source_bundled', 'Bundled', '同梱');
    }
    return String(src);
  }

  /* ===== Scheduled Tasks & Incidents View (#view-tasks) ===== */
  function renderIncidentRowHTML(iv) {
    if (!iv || typeof iv !== 'object') return '';
    const jobId = String(iv.job_id || '');
    const sev = Number(iv.last_severity || 0);
    const active = isIncidentActive(iv);
    const isBusy = Boolean(jobId && pendingIncidentOps.has(jobId));

    let pillCls = 'ok';
    let pillText = tr('tasks.resolved_badge', 'Resolved', '解決済み');
    if (active) {
      pillCls = sev >= 2 ? 'err' : 'warn';
      pillText = tr('tasks.incident_severity', 'Severity {level}', '重大度 {level}', { level: sev });
    }

    const metaParts = [
      esc(tr('tasks.incident_severity', 'Severity {level}', '重大度 {level}', { level: sev })),
      esc(tr('tasks.incident_cooldown', 'Cooldown {sec}s', 'クールダウン {sec}秒', { sec: Number(iv.cooldown_sec || 0) }))
    ];
    if (iv.last_fingerprint) {
      metaParts.push(`${esc(tr('tasks.incident_fingerprint', 'Fingerprint', 'フィンガープリント'))}: <span class="meta-mono">${esc(iv.last_fingerprint)}</span>`);
    }
    if (iv.last_alerted_at) {
      metaParts.push(`${esc(tr('tasks.incident_last_alert', 'Last alerted', '最終通知'))}: <span class="meta-mono">${esc(formatTime(iv.last_alerted_at))}</span>`);
    }

    const openBtn = iv.rolling_session_id
      ? `<button type="button" class="btn ghost sm" data-action="flow-open-session" data-sid="${esc(iv.rolling_session_id)}">${ico('chat', 12)}<span>${esc(tr('tasks.open_session', 'Open session', 'セッションを開く'))}</span></button>`
      : '';
    const resolveBtn = active
      ? `<button type="button" class="btn soft-ok sm" data-action="resolve-incident" data-job-id="${esc(jobId)}"${isBusy ? ' disabled' : ''}>${ico('check', 12)}<span>${esc(tr('tasks.resolve', 'Resolve', '解決済みにする'))}</span></button>`
      : '';

    return `<div class="surface-row" data-incident-job-id="${esc(jobId)}">
      <div class="surface-row-top">
        <div class="surface-row-title">
          <span>${esc(jobId)}</span>
          <span class="status-pill ${pillCls}">${esc(pillText)}</span>
        </div>
        <div class="btn-row">${openBtn}${resolveBtn}</div>
      </div>
      <div class="meta-line">${metaParts.join(' · ')}</div>
    </div>`;
  }

  function buildTasksListHTML(jobs, incidents) {
    const list = Array.isArray(jobs) ? jobs : [];
    const incList = Array.isArray(incidents) ? incidents : [];
    const activeIncidentIds = new Set();
    for (const iv of incList) {
      if (isIncidentActive(iv) && iv.job_id) activeIncidentIds.add(String(iv.job_id));
    }

    const filter = String(state.tasksFilter || 'all');
    const query = String(state.tasksSearch || '').trim().toLowerCase();

    const filtered = list.filter((job) => {
      if (!job || typeof job !== 'object') return false;
      const kind = String(job.kind || '').toLowerCase();
      if (filter === 'enabled' && !job.enabled) return false;
      if (filter === 'disabled' && job.enabled) return false;
      if (filter === 'cron' && kind !== 'cron') return false;
      if (filter === 'webhook' && kind !== 'webhook') return false;
      if (filter === 'incidents' && !activeIncidentIds.has(String(job.id || ''))) return false;

      if (query) {
        const hay = [
          job.id || '',
          job.description || '',
          job.schedule || '',
          job.trigger || '',
          Array.isArray(job.command) ? job.command.join(' ') : ''
        ].join(' ').toLowerCase();
        if (!hay.includes(query)) return false;
      }
      return true;
    });

    if (list.length === 0) {
      return `<div class="surface-empty">${esc(tr('tasks.empty', 'No scheduled tasks are configured.', '定期タスクはまだ設定されていません。'))}</div>`;
    }
    if (filtered.length === 0) {
      return `<div class="surface-empty">${esc(tr('tasks.empty_filtered', 'No tasks match the current filter.', '現在の絞り込み条件に一致するタスクはありません。'))}</div>`;
    }

    return filtered.map((job) => {
      const id = String(job.id || '');
      const kind = String(job.kind || 'manual').toLowerCase();
      const isWebhook = kind === 'webhook';
      const isRunning = Boolean(job.running || (state.runningTasks && state.runningTasks.has(id)));
      const isSaving = Boolean(pendingTaskOps.has(id));
      const isEditing = state.editingTaskId === id;

      let statusCls = 'muted';
      let statusLabel = tr('tasks.status.disabled', 'Disabled', '無効');
      if (isRunning) {
        statusCls = 'aqua';
        statusLabel = tr('tasks.status.running', 'Running', '実行中');
      } else if (job.enabled) {
        statusCls = 'ok';
        statusLabel = tr('tasks.status.enabled', 'Enabled', '有効');
      }

      const kindLabel = tr(`tasks.kind.${kind}`, kind, kind);
      const metaParts = [esc(kindLabel)];
      if (job.schedule) {
        const human = formatCronSchedule(job.schedule);
        if (human && human !== job.schedule) {
          metaParts.push(`${esc(human)} (<span class="meta-mono">${esc(job.schedule)}</span>)`);
        } else {
          metaParts.push(`<span class="meta-mono">${esc(job.schedule)}</span>`);
        }
      } else if (job.trigger) {
        metaParts.push(`${esc(tr('tasks.trigger', 'Trigger', 'トリガー'))}: <span class="meta-mono">${esc(job.trigger)}</span>`);
      }
      if (job.role) {
        metaParts.push(`${esc(tr('tasks.role', 'Role', 'ロール'))}: ${esc(job.role)}`);
      }
      if (job.overridden) {
        metaParts.push(esc(tr('tasks.status.customized', 'Customized', 'カスタム')));
      }
      if (job.last_run && typeof job.last_run === 'object') {
        const lr = job.last_run;
        const lrStKey = `tasks.status.${String(lr.status || 'ok').toLowerCase()}`;
        const lrSt = tr(lrStKey, String(lr.status || 'ok'), String(lr.status || 'ok'));
        const lrTime = formatTime(lr.finished_at || lr.started_at);
        const lrDur = `${Number(lr.duration_ms || 0)}ms`;
        const lrExit = tr('tasks.exit_code', 'Exit {code}', '終了コード {code}', { code: Number(lr.exit_code ?? 0) });
        const runBits = [`${esc(tr('tasks.last_run', 'Last run', '最終実行'))}: ${esc(lrSt)}`];
        if (lrTime) runBits.push(`<span class="meta-mono">${esc(lrTime)}</span>`);
        runBits.push(`<span class="meta-mono">${esc(lrDur)}</span>`);
        runBits.push(esc(lrExit));
        metaParts.push(runBits.join(' · '));
      }

      const descHTML = job.description
        ? `<div class="surface-row-desc">${esc(job.description)}</div>`
        : '';

      let editorHTML = '';
      if (isEditing) {
        const cmdText = Array.isArray(job.command) && job.command.length > 0
          ? job.command.join(' ')
          : tr('tasks.not_runnable', 'No command configured for manual runs.', '手動実行用のコマンドが設定されていません。');
        const scheduleFieldHTML = isWebhook
          ? `<div class="field-hint">${esc(tr('tasks.webhook_note', 'Triggered externally via webhook; cron schedule does not apply.', '外部の Webhook から起動されるため、cron スケジュールは設定できません。'))}</div>`
          : `<input type="text" class="field-input mono" id="task-edit-schedule" value="${esc(job.schedule || '')}" placeholder="${esc(tr('tasks.schedule_placeholder', 'e.g. 0 * * * * or */15 9-17 * * 1-5', '例: 0 * * * * または */15 9-17 * * 1-5'))}" autocomplete="off" />
             <div class="field-hint" id="task-schedule-preview">${esc(job.schedule ? formatCronSchedule(job.schedule) : tr('tasks.cron_hint', 'Standard 5-field cron (min hour day month weekday), e.g. 0 * * * *', '標準の5フィールド cron (分 時 日 月 曜日)。例: 0 * * * *'))}</div>
             ${job.baseline_schedule ? `<div class="field-hint">${esc(tr('tasks.baseline_schedule', 'Config default: {val}', '設定の既定値: {val}', { val: job.baseline_schedule }))}</div>` : ''}`;
        const resetBtnHTML = job.overridden
          ? `<button type="button" class="btn ghost sm" data-action="reset-task-config" data-task-id="${esc(id)}"${isSaving ? ' disabled' : ''}>${esc(tr('tasks.reset', 'Reset to default', '既定に戻す'))}</button>`
          : '';
        const logHTML = job.last_run && typeof job.last_run === 'object'
          ? `<div class="field-group">
              <div class="field-label">${esc(tr('tasks.output', 'Output', '出力'))}</div>
              <pre class="task-log-pre">${esc(job.last_run.output_excerpt || tr('tasks.no_output', 'No output captured.', '出力はありません。'))}</pre>
            </div>`
          : '';
        editorHTML = `<div class="task-editor-panel">
          <div class="field-grid">
            <div class="field-group field-span-2">
              ${isWebhook
                ? `<div class="field-label">${esc(tr('tasks.schedule', 'Schedule', 'スケジュール'))}</div>`
                : `<label class="field-label" for="task-edit-schedule">${esc(tr('tasks.schedule', 'Schedule', 'スケジュール'))}</label>`}
              ${scheduleFieldHTML}
            </div>
            <div class="field-group field-span-2">
              <label class="field-label" for="task-edit-desc">${esc(tr('tasks.description', 'Description', '説明'))}</label>
              <input type="text" class="field-input" id="task-edit-desc" value="${esc(job.description || '')}" placeholder="${esc(tr('tasks.description_placeholder', 'What this task checks or maintains…', 'このタスクが行う確認やメンテナンス内容…'))}" autocomplete="off" />
            </div>
            <div class="field-group field-span-2">
              <div class="field-label">${esc(tr('tasks.command', 'Command', 'コマンド'))}</div>
              <div class="meta-mono">${esc(cmdText)}</div>
            </div>
          </div>
          <div class="btn-row">
            <button type="button" class="btn primary sm" data-action="save-task-config" data-task-id="${esc(id)}"${isSaving ? ' disabled' : ''}>${ico('save', 12)}<span>${esc(isSaving ? tr('tasks.saving', 'Saving…', '保存中…') : tr('tasks.save', 'Save changes', '変更を保存'))}</span></button>
            ${resetBtnHTML}
            <button type="button" class="btn ghost sm" data-action="toggle-task-config" data-task-id="${esc(id)}">${esc(tr('tasks.close_config', 'Close', '閉じる'))}</button>
          </div>
          ${logHTML}
        </div>`;
      }

      const runTitle = job.runnable
        ? tr('tasks.run_now', 'Run now', '今すぐ実行')
        : tr('tasks.not_runnable', 'No command configured for manual runs.', '手動実行用のコマンドが設定されていません。');

      return `<div class="surface-row" data-task-id="${esc(id)}">
        <div class="surface-row-top">
          <div class="surface-row-title">
            <span>${esc(id)}</span>
            <span class="status-pill ${statusCls}">${esc(statusLabel)}</span>
          </div>
          <div class="btn-row">
            <button type="button" class="switch-btn${job.enabled ? ' is-on' : ''}" role="switch" aria-checked="${job.enabled ? 'true' : 'false'}" aria-label="${esc(`${tr('tasks.enabled_label', 'Task enabled', 'タスクを有効化')}: ${id}`)}" data-action="toggle-task-enabled" data-task-id="${esc(id)}"${isSaving ? ' disabled' : ''}><span class="switch-thumb"></span></button>
            <button type="button" class="btn soft-aqua sm" data-action="run-task-now" data-task-id="${esc(id)}" title="${esc(runTitle)}"${(!job.runnable || isRunning) ? ' disabled' : ''}>${ico('play', 12)}<span>${esc(isRunning ? tr('tasks.running', 'Running…', '実行中…') : tr('tasks.run_now', 'Run now', '今すぐ実行'))}</span></button>
            <button type="button" class="btn ghost sm" data-action="toggle-task-config" data-task-id="${esc(id)}">${esc(isEditing ? tr('tasks.close_config', 'Close', '閉じる') : tr('tasks.configure', 'Configure', '設定'))}</button>
          </div>
        </div>
        ${descHTML}
        <div class="meta-line">${metaParts.join(' · ')}</div>
        ${editorHTML}
      </div>`;
    }).join('');
  }

  function renderTasksView() {
    const host = el('tasks-host');
    if (!host) return;
    const data = state.tasksData || state.opsData;
    if (!data) {
      host.innerHTML = `<div class="surface-empty">${esc(tr('tasks.loading', 'Loading scheduled tasks…', '定期タスクを読み込み中…'))}</div>`;
      return;
    }

    const jobs = Array.isArray(data.scheduled_jobs) ? data.scheduled_jobs : [];
    const incidents = Array.isArray(data.incidents) ? data.incidents : [];
    const activeIncidents = incidents.filter(isIncidentActive);
    const enabledCount = jobs.filter((j) => j && j.enabled).length;
    const customizedCount = jobs.filter((j) => j && j.overridden).length;
    const filter = String(state.tasksFilter || 'all');

    const showIncidentsSection = activeIncidents.length > 0 || filter === 'incidents';
    const shownIncidents = filter === 'incidents' ? incidents : activeIncidents;
    const incidentsSectionHTML = showIncidentsSection
      ? `<section class="section-block">
          <div class="section-head">
            <span class="section-head-left">${ico('alert', 14)}<span>${esc(filter === 'incidents' ? tr('tasks.incidents_all_title', 'Tracked Incidents', '追跡中のインシデント') : tr('tasks.incidents_title', 'Active Incidents', 'アクティブなインシデント'))}</span></span>
            <span class="section-meta">${shownIncidents.length}</span>
          </div>
          <div class="surface-list">
            ${shownIncidents.length
              ? shownIncidents.map((iv) => renderIncidentRowHTML(iv)).join('')
              : `<div class="surface-empty">${esc(tr('tasks.incidents_empty', 'No active incidents — all monitored jobs look healthy.', '発生中のインシデントはありません。すべての監視対象ジョブは正常です。'))}</div>`}
          </div>
        </section>`
      : '';

    const filterKeys = ['all', 'enabled', 'disabled', 'cron', 'webhook', 'incidents'];
    const filterPillsHTML = filterKeys.map((fk) => {
      const active = filter === fk;
      return `<button type="button" class="filter-pill${active ? ' active' : ''}" data-action="tasks-set-filter" data-filter="${esc(fk)}" aria-pressed="${active ? 'true' : 'false'}">${esc(tr(`tasks.filter.${fk}`, fk, fk))}</button>`;
    }).join('');

    const curEpoch = Number(state.knowledgeEpoch || 0);
    const epochPillHTML = `<span class="status-pill aqua tabular" id="ops-epoch-pill" data-epoch="${curEpoch}">${esc(tr('knowledge.epoch.pill', 'Epoch #{n}', 'エポック #{n}', { n: curEpoch }))}</span>`;
    const consolidatingNow = isConsolidationRunning();

    host.innerHTML = `
      <div class="page-head">
        <div class="page-head-main">
          <div class="surface-row-title">
            <span class="page-title">${esc(tr('tasks.title', 'Scheduled Tasks', '定期タスク'))}</span>
            ${epochPillHTML}
          </div>
          <div class="page-subtitle">${esc(tr('tasks.subtitle', 'Monitor recurring jobs, run maintenance tasks on demand, and resolve active incidents.', '定期ジョブの監視、手動でのメンテナンス実行、発生中のインシデント対応を行います。'))}</div>
        </div>
        <div class="page-head-actions">
          <button type="button" class="btn ghost sm" data-action="tasks-refresh">${ico('refresh', 13)}<span>${esc(tr('tasks.refresh', 'Refresh', '更新'))}</span></button>
          <button type="button" class="btn primary sm ops-consolidate-btn" data-action="ops-consolidate"${consolidatingNow ? ' disabled' : ''}>${ico('sparkles', 13)}<span>${esc(formatConsolidateButtonLabel())}</span></button>
          <button type="button" class="btn soft-aqua sm" data-action="tasks-run-gc" title="${esc(tr('tasks.gc_desc', 'Prune unreferenced blobs, clean stale checkpoint refs, and rebuild search index.', '未参照ブロブの削除、古いチェックポイント参照の整理、検索インデックスの再構築を行います。'))}"${tasksGCRunning ? ' disabled' : ''}>${ico('sparkles', 13)}<span>${esc(tasksGCRunning ? tr('tasks.running_gc', 'Running GC…', 'GC 実行中…') : tr('tasks.run_gc', 'Run Maintenance GC', 'メンテナンス GC を実行'))}</span></button>
        </div>
      </div>

      <div class="metric-strip">
        <div class="metric-item">
          <span class="metric-label">${esc(tr('tasks.metric.total', 'Total tasks', 'タスク総数'))}</span>
          <span class="metric-val">${jobs.length}</span>
        </div>
        <div class="metric-item">
          <span class="metric-label">${esc(tr('tasks.metric.enabled', 'Enabled', '有効'))}</span>
          <span class="metric-val${enabledCount > 0 ? ' is-ok' : ''}">${enabledCount}</span>
        </div>
        <div class="metric-item">
          <span class="metric-label">${esc(tr('tasks.metric.incidents', 'Active incidents', '未解決インシデント'))}</span>
          <span class="metric-val${activeIncidents.length > 0 ? ' is-err' : ''}">${activeIncidents.length}</span>
        </div>
        <div class="metric-item">
          <span class="metric-label">${esc(tr('tasks.metric.customized', 'Customized', '上書き中'))}</span>
          <span class="metric-val${customizedCount > 0 ? ' is-info' : ''}">${customizedCount}</span>
        </div>
      </div>

      ${incidentsSectionHTML}

      <section class="section-block">
        <div class="filter-bar">
          <div class="search-field">
            ${ico('search', 14)}
            <input type="search" class="search-in" id="tasks-search-in" value="${esc(state.tasksSearch || '')}" placeholder="${esc(tr('tasks.search_placeholder', 'Filter tasks by ID, command, or description…', 'ID・コマンド・説明でタスクを絞り込む…'))}" aria-label="${esc(tr('tasks.search_aria', 'Filter scheduled tasks', '定期タスクを絞り込む'))}" autocomplete="off" />
          </div>
          <div class="filter-pills" role="group" aria-label="${esc(tr('tasks.search_aria', 'Filter scheduled tasks', '定期タスクを絞り込む'))}">
            ${filterPillsHTML}
          </div>
        </div>
        <div class="surface-list" id="tasks-list-body">
          ${buildTasksListHTML(jobs, incidents)}
        </div>
      </section>`;
    if (state.pendingConsolidationRefresh && !hasActiveInlineEditor(state.view)) {
      flushPendingConsolidationRefresh();
    }
  }

  function renderOpsView() {
    if (el('tasks-host')) {
      renderTasksView();
    }
  }

  /* ===== Knowledge Base View (#view-knowledge) ===== */
  function formatLintItem(item) {
    if (!item) return '';
    if (typeof item === 'string') return item;
    const path = item.path ? String(item.path) : '';
    const rule = item.rule ? `[${item.rule}]` : '';
    const msg = item.message ? String(item.message) : '';
    return [path, rule, msg].filter(Boolean).join(' ');
  }

  function renderKnowledgeProposalItem(p) {
    if (!p || typeof p !== 'object') return '';
    const id = String(p.id || '');
    const dim = String(p.dimension || 'DOM');
    const sourceKind = String(p.source_kind || 'manual_reflect');
    const targetKind = String(p.target_kind || 'rule');
    const lintStatus = String(p.lint_status || 'pending');
    const criticVerdict = String(p.critic_verdict || 'pending');
    const status = String(p.status || 'pending');
    const conf = String(p.confidence || 'medium').toLowerCase();
    const lintFailed = lintStatus === 'failed';
    const isBusy = Boolean(id && pendingProposalOps.has(id));
    const isEditing = Boolean(id && state.editingProposalId === id);

    const adjBy = String(p.adjudicated_by || '').trim().toLowerCase();
    const criticVerdictLower = criticVerdict.toLowerCase();
    const statusLower = status.toLowerCase();
    const adj = parseProposalAdjudication(p.adjudication_json) || null;
    const adjOutcome = adj && adj.outcome ? String(adj.outcome).trim().toLowerCase() : '';
    const adjGuard = adj && adj.guard_reason ? String(adj.guard_reason).trim() : '';
    const adjGuardLower = adjGuard.toLowerCase();
    const adjRationale = (adj && adj.rationale ? String(adj.rationale).trim() : '') || String(p.critic_notes || '').trim();
    const adjScore = adj && typeof adj.confidence_score === 'number' && Number.isFinite(adj.confidence_score) && adj.confidence_score > 0
      ? Math.round(adj.confidence_score)
      : 0;
    const adjRetryAfter = adj && typeof adj.retry_after_unix === 'number' && Number.isFinite(adj.retry_after_unix) && adj.retry_after_unix > 0
      ? Math.trunc(adj.retry_after_unix)
      : 0;

    let pillCls = 'muted';
    let pillLabel = status;
    if (lintFailed) {
      pillCls = 'err';
      pillLabel = tr('knowledge.proposal.lint_failed', 'Lint failed', '検査エラー');
    } else if (status === 'rejected') {
      pillCls = 'err';
      pillLabel = tr('knowledge.filter.rejected', 'Rejected', '却下済み');
    } else if (status === 'pending') {
      pillCls = 'warn';
      pillLabel = tr('knowledge.filter.pending', 'Pending', '未審査');
    } else if (status === 'applied') {
      pillCls = 'ok';
      pillLabel = tr('knowledge.filter.applied', 'Applied', '適用済み');
    } else if (status === 'approved') {
      pillCls = 'ok';
      pillLabel = tr('knowledge.filter.approved', 'Approved', '承認済み');
    }

    const adjBadges = [];
    if (adjBy === 'auto_critic' && (statusLower === 'applied' || statusLower === 'approved' || adjOutcome === 'applied')) {
      adjBadges.push(`<span class="ops-badge ops-badge-green" data-adj-badge="auto_applied">${esc(tr('knowledge.adjudication.auto_applied', 'Auto-Applied', '自動適用'))}</span>`);
    }
    if (adjOutcome === 'defer_dirty_worktree' || adjGuardLower === 'dirty_worktree') {
      adjBadges.push(`<span class="ops-badge ops-badge-orange" data-adj-badge="deferred_dirty">${esc(tr('knowledge.adjudication.deferred_dirty', 'Deferred (Dirty Repo)', '保留 (未コミット変更あり)'))}</span>`);
    } else if (adjOutcome === 'defer_human') {
      adjBadges.push(`<span class="ops-badge ops-badge-yellow" data-adj-badge="deferred_human">${esc(tr('knowledge.adjudication.deferred_human', 'Deferred (Human Review)', '保留 (手動確認)'))}</span>`);
    }
    if (adjBy === 'auto_critic' && (statusLower === 'rejected' || adjOutcome === 'reject' || criticVerdictLower === 'fail')) {
      adjBadges.push(`<span class="ops-badge ops-badge-red" data-adj-badge="auto_rejected">${esc(tr('knowledge.adjudication.auto_rejected', 'Auto-Rejected', '自動却下'))}</span>`);
    }
    if (criticVerdictLower === 'pass') {
      adjBadges.push(`<span class="ops-badge ops-badge-aqua" data-adj-badge="critic_pass">${esc(tr('knowledge.adjudication.critic_pass', 'Critic Pass', '検証通過'))}</span>`);
    }
    if (adjScore > 0) {
      adjBadges.push(`<span class="ops-badge ops-badge-neutral tabular" data-adj-badge="score">${esc(tr('knowledge.adjudication.score', 'Score {score}', 'スコア {score}', { score: adjScore }))}</span>`);
    }
    const adjBadgesHTML = adjBadges.length > 0
      ? `<div class="ops-proposal-badges" data-proposal-adjudication="1">${adjBadges.join('')}</div>`
      : '';

    const lintLabel = lintStatus === 'passed'
      ? tr('knowledge.proposal.lint_passed', 'Lint passed', '検査合格')
      : (lintFailed
        ? tr('knowledge.proposal.lint_failed', 'Lint failed', '検査エラー')
        : tr('knowledge.proposal.lint_pending', 'Lint pending', '検査待ち'));
    const targetKindLabel = tr(`knowledge.target.${targetKind.toLowerCase()}`, targetKind, targetKind);
    const criticVerdictLabel = tr(`knowledge.critic.${criticVerdictLower}`, criticVerdict, criticVerdict);
    const metaParts = [
      `<span title="${esc(proposalSourceTitle(sourceKind))}">${esc(proposalSourceLabel(sourceKind))}</span>`,
      `<span class="meta-mono">${esc(dim)}</span>`,
      esc(targetKindLabel),
      esc(lintLabel),
      `${esc(tr('knowledge.proposal.critic_label', 'Critic', '検証判定'))}: ${esc(criticVerdictLabel)}`
    ];
    if (p.confidence) {
      metaParts.push(`${esc(tr('knowledge.proposal.confidence_label', 'Confidence', '確信度'))}: ${esc(tr(`knowledge.proposal.confidence.${conf}`, conf, conf))}`);
    }
    if (adjBy) {
      const actorLabel = adjBy === 'auto_critic'
        ? tr('knowledge.adjudication.actor.auto_critic', 'Auto Critic', '自動批評')
        : (adjBy === 'human' ? tr('knowledge.adjudication.actor.human', 'Human', '手動') : adjBy);
      metaParts.push(esc(actorLabel));
    }

    let bodyHTML = '';
    if (isEditing) {
      const confBtns = ['high', 'medium', 'low'].map((c) => {
        const active = conf === c;
        return `<button type="button" class="seg-btn${active ? ' active' : ''}" role="radio" aria-checked="${active ? 'true' : 'false'}" data-action="knowledge-form-seg" data-target-id="prop-edit-confidence" data-val="${c}">${esc(tr(`knowledge.proposal.confidence.${c}`, c, c))}</button>`;
      }).join('');
      bodyHTML = `<div class="task-editor-panel">
        <div class="field-grid">
          <div class="field-group field-span-2">
            <label class="field-label" for="prop-edit-title">${esc(tr('knowledge.proposal.title_label', 'Title', 'タイトル'))}</label>
            <input type="text" class="field-input" id="prop-edit-title" value="${esc(p.title || '')}" autocomplete="off" />
          </div>
          <div class="field-group">
            <label class="field-label" for="prop-edit-cue">${esc(tr('knowledge.proposal.cue_label', 'Trigger cue / path glob', '適用条件・パスパターン'))}</label>
            <input type="text" class="field-input mono" id="prop-edit-cue" value="${esc(p.cue || '')}" autocomplete="off" />
          </div>
          <div class="field-group">
            <div class="field-label">${esc(tr('knowledge.proposal.confidence_label', 'Confidence', '確信度'))}</div>
            <input type="hidden" id="prop-edit-confidence" value="${esc(conf)}" />
            <div class="seg-group" role="radiogroup" aria-label="${esc(tr('knowledge.proposal.confidence_label', 'Confidence', '確信度'))}" data-seg-for="prop-edit-confidence">${confBtns}</div>
          </div>
          <div class="field-group field-span-2">
            <label class="field-label" for="prop-edit-lesson">${esc(tr('knowledge.proposal.lesson_label', 'Lesson', '教訓・内容'))}</label>
            <textarea class="field-textarea" id="prop-edit-lesson" rows="4">${esc(p.lesson || '')}</textarea>
          </div>
        </div>
        <div class="btn-row">
          <button type="button" class="btn primary sm" data-action="save-proposal-edit" data-id="${esc(id)}"${isBusy ? ' disabled' : ''}>${ico('save', 12)}<span>${esc(tr('knowledge.save_and_lint', 'Save & Lint', '保存して検査'))}</span></button>
          <button type="button" class="btn ghost sm" data-action="cancel-proposal-edit">${esc(tr('common.cancel', 'Cancel', 'キャンセル'))}</button>
        </div>
      </div>`;
    } else {
      const cueHTML = p.cue ? `<div class="ops-proposal-cue">${esc(tr('knowledge.proposal.cue_label', 'Trigger cue / path glob', '適用条件・パスパターン'))}: ${esc(p.cue)}</div>` : '';
      const lessonHTML = p.lesson ? `<div class="ops-proposal-lesson">${esc(p.lesson)}</div>` : '';
      const adjDetailBits = [];
      if (adjRationale) {
        adjDetailBits.push(`<span>${esc(tr('knowledge.adjudication.rationale_label', 'Adjudication rationale', '判定理由'))}: ${esc(adjRationale)}</span>`);
      }
      if (adjGuard) {
        adjDetailBits.push(`<span class="meta-mono">${esc(tr('knowledge.adjudication.guard_label', 'Guard', 'ガード'))}: ${esc(adjGuard)}</span>`);
      }
      if (adjRetryAfter > 0) {
        adjDetailBits.push(`<span class="meta-mono">${esc(tr('knowledge.adjudication.retry_after', 'Retry after {time}', '再試行予定: {time}', { time: formatTime(adjRetryAfter) }))}</span>`);
      }
      const adjRationaleHTML = adjDetailBits.length > 0
        ? `<div class="meta-line" data-proposal-rationale="1">${adjDetailBits.join(' · ')}</div>`
        : '';
      const lintErrHTML = lintFailed && p.lint_report ? `<div class="ops-proposal-lint-err">${esc(p.lint_report)}</div>` : '';
      const actionsHTML = status === 'pending'
        ? `<div class="ops-proposal-actions">
            <button type="button" class="btn soft-ok sm" data-action="approve-proposal" data-id="${esc(id)}" title="${esc(lintFailed ? tr('knowledge.proposal.lint_blocked_hint', 'Fix lint errors before approving.', '承認前に検査エラーを解消してください。') : tr('knowledge.approve', 'Approve', '承認'))}"${(lintFailed || isBusy) ? ' disabled' : ''}><span>✓ ${esc(tr('knowledge.approve', 'Approve', '承認'))}</span></button>
            <button type="button" class="btn ghost sm" data-action="edit-proposal" data-id="${esc(id)}"${isBusy ? ' disabled' : ''}>${ico('edit', 12)}<span>${esc(tr('knowledge.edit', 'Edit', '編集'))}</span></button>
            <button type="button" class="btn soft-red sm" data-action="reject-proposal" data-id="${esc(id)}"${isBusy ? ' disabled' : ''}><span>✕ ${esc(tr('knowledge.reject', 'Reject', '却下'))}</span></button>
          </div>`
        : '';
      bodyHTML = `${cueHTML}${lessonHTML}${adjRationaleHTML}${lintErrHTML}${actionsHTML}`;
    }

    return `<div class="surface-row ops-proposal-item" data-proposal-id="${esc(id)}">
      <div class="surface-row-top">
        <div class="ops-proposal-title">${esc(p.title || '(untitled proposal)')}</div>
        <span class="status-pill ${pillCls}">${esc(pillLabel)}</span>
      </div>
      ${adjBadgesHTML}
      <div class="meta-line">${metaParts.join(' · ')}</div>
      ${bodyHTML}
    </div>`;
  }

  function renderKnowledgeProposalsTab(proposals) {
    const statusFilter = String(state.proposalStatusFilter || 'pending');
    const statusCounts = { all: proposals.length, pending: 0, approved: 0, applied: 0, rejected: 0 };
    for (const p of proposals) {
      if (!p || typeof p !== 'object') continue;
      const st = String(p.status || 'pending');
      if (Object.prototype.hasOwnProperty.call(statusCounts, st)) statusCounts[st]++;
    }
    const statusKeys = ['pending', 'all', 'approved', 'applied', 'rejected'];
    const statusPillsHTML = statusKeys.map((sk) => {
      const active = statusFilter === sk;
      const lbl = tr(`knowledge.filter.${sk}`, sk, sk);
      const cnt = statusCounts[sk] || 0;
      return `<button type="button" class="filter-pill${active ? ' active' : ''}" data-action="filter-proposal-status" data-status="${esc(sk)}" aria-pressed="${active ? 'true' : 'false'}">${esc(lbl)} (${cnt})</button>`;
    }).join('');

    const statusFiltered = statusFilter === 'all'
      ? proposals
      : proposals.filter((p) => p && String(p.status || 'pending') === statusFilter);

    const sourceCounts = new Map();
    for (const p of statusFiltered) {
      if (!p || typeof p !== 'object') continue;
      const sk = String(p.source_kind || 'manual_reflect');
      sourceCounts.set(sk, (sourceCounts.get(sk) || 0) + 1);
    }
    let srcFilter = String(state.proposalSourceFilter || 'all');
    if (statusFiltered.length === 0 || (srcFilter !== 'all' && !sourceCounts.has(srcFilter))) {
      srcFilter = 'all';
      state.proposalSourceFilter = 'all';
    }
    const sourcePillsHTML = statusFiltered.length > 0
      ? `<div class="filter-pills" role="group" aria-label="${esc(tr('knowledge.filter.source_all', 'All sources', 'すべての発生源'))}">` +
        `<button type="button" class="filter-pill${srcFilter === 'all' ? ' active' : ''}" data-action="filter-proposals" data-source="all" aria-pressed="${srcFilter === 'all' ? 'true' : 'false'}">${esc(tr('knowledge.filter.source_all', 'All sources', 'すべての発生源'))} (${statusFiltered.length})</button>` +
        Array.from(sourceCounts.entries()).map(([sk, cnt]) => {
          const active = srcFilter === sk;
          return `<button type="button" class="filter-pill${active ? ' active' : ''}" data-action="filter-proposals" data-source="${esc(sk)}" title="${esc(proposalSourceTitle(sk))}" aria-pressed="${active ? 'true' : 'false'}">${esc(proposalSourceLabel(sk))} (${cnt})</button>`;
        }).join('') +
        `</div>`
      : '';

    const visible = srcFilter === 'all'
      ? statusFiltered
      : statusFiltered.filter((p) => p && String(p.source_kind || 'manual_reflect') === srcFilter);

    const listHTML = visible.length
      ? visible.map((p) => renderKnowledgeProposalItem(p)).join('')
      : `<div class="surface-empty">${esc(tr('knowledge.proposals_empty', 'No proposals in this view. Run Reflect to extract lessons from recent reviews and gate recoveries.', '表示する提案はありません。「振り返り抽出」を実行すると、最近のレビュー指摘やゲート復旧から教訓を抽出します。'))}</div>`;

    return `<section class="section-block">
      <div class="filter-bar">
        <div class="filter-pills" role="group">${statusPillsHTML}</div>
        ${sourcePillsHTML}
      </div>
      <div class="surface-list">${listHTML}</div>
    </section>`;
  }

  function formatFactMetaParts(meta, createdAt) {
    const m = meta && typeof meta === 'object' ? meta : {};
    const parts = [];
    if (m.cue) parts.push(`<span class="meta-mono">${esc(m.cue)}</span>`);
    if (m.kind) {
      parts.push(esc(tr(`knowledge.fact.kind.${m.kind}`, m.kind, m.kind)));
    }
    if (m.confidence) {
      parts.push(esc(tr(`knowledge.proposal.confidence.${m.confidence}`, m.confidence, m.confidence)));
    }
    if (createdAt) {
      parts.push(`<span class="meta-mono">${esc(formatTime(createdAt))}</span>`);
    }
    return parts;
  }

  function renderKnowledgeItemRow(item, isArchived) {
    if (!item || typeof item !== 'object') return '';
    const id = String(item.id || '');
    const title = String(item.title || item.storage_ref || id || '(untitled)');
    const kind = String(item.item_kind || '');
    const origin = String(item.origin || '');
    const pinned = Boolean(item.pinned);
    const isBusy = Boolean(id && pendingLearningItemOps.has(id));
    const scopeLabel = formatScopeBadgeLabel(item.scope, item.project_id);
    const kindLabel = formatKnowledgeItemKind(kind);
    const originLabel = formatKnowledgeItemOrigin(origin);

    const badges = [];
    if (kindLabel) badges.push(`<span class="ops-badge ops-badge-blue">${esc(kindLabel)}</span>`);
    if (originLabel) badges.push(`<span class="ops-badge ops-badge-purple">${esc(originLabel)}</span>`);
    badges.push(`<span class="ops-badge ops-badge-neutral">${esc(scopeLabel)}</span>`);
    if (pinned) {
      badges.push(`<span class="status-pill ok" data-item-pinned="1">${esc(tr('knowledge.items.pinned_badge', 'Pinned', '固定中'))}</span>`);
    }

    const hits = Number(item.hit_count || 0);
    const opps = Number(item.opportunity_count || 0);
    const injects = Number(item.inject_count || 0);
    const helpful = Number(item.helpful_count || 0);
    const harmful = Number(item.harmful_count || 0);
    const createdEp = Number(item.created_epoch || 0);
    const lastHitEp = Number(item.last_hit_epoch || 0);

    const statsParts = [
      `<span class="meta-mono tabular">${esc(tr('knowledge.items.stats_hits', 'Hits {hits}/{opps}', '一致 {hits}/{opps}', { hits, opps }))}</span>`,
      `<span class="meta-mono tabular">${esc(tr('knowledge.items.stats_helpful', 'Helpful {n}', '有効 {n}', { n: helpful }))}</span>`,
      `<span class="meta-mono tabular">${esc(tr('knowledge.items.stats_harmful', 'Harmful {n}', '有害 {n}', { n: harmful }))}</span>`
    ];
    if (injects > 0) {
      statsParts.push(`<span class="meta-mono tabular">${esc(tr('knowledge.items.stats_injects', 'Injects {n}', '注入 {n}', { n: injects }))}</span>`);
    }
    if (createdEp > 0) {
      statsParts.push(`<span class="meta-mono tabular">${esc(tr('knowledge.items.created_epoch', 'Created Epoch #{n}', '作成 エポック #{n}', { n: createdEp }))}</span>`);
    }
    if (lastHitEp > 0) {
      statsParts.push(`<span class="meta-mono tabular">${esc(tr('knowledge.items.last_hit_epoch', 'Last hit Epoch #{n}', '最終一致 エポック #{n}', { n: lastHitEp }))}</span>`);
    }
    if (isArchived && item.archive_reason) {
      statsParts.push(`<span>${esc(tr('knowledge.items.archive_reason_label', 'Archive reason', 'アーカイブ理由'))}: ${esc(formatKnowledgeArchiveReason(item.archive_reason))}</span>`);
    }
    if (isArchived && item.archived_at) {
      statsParts.push(`<span class="meta-mono">${esc(formatTime(item.archived_at))}</span>`);
    }

    const contentSnippet = item.content ? String(item.content).trim() : '';
    const descHTML = contentSnippet && contentSnippet !== title
      ? `<div class="surface-row-desc">${esc(contentSnippet.length > 220 ? `${contentSnippet.slice(0, 219)}…` : contentSnippet)}</div>`
      : '';

    let actionsHTML = '';
    if (isArchived) {
      actionsHTML = `<button type="button" class="btn soft-ok sm" data-action="restore-knowledge-item" data-id="${esc(id)}"${isBusy ? ' disabled' : ''}>${ico('rewind', 12)}<span>${esc(tr('knowledge.items.restore', 'Restore', '復元'))}</span></button>`;
    } else {
      const pinLbl = pinned
        ? tr('knowledge.items.unpin', 'Unpin', '固定解除')
        : tr('knowledge.items.pin', 'Pin', '固定');
      actionsHTML = `
        <button type="button" class="btn ${pinned ? 'soft-aqua' : 'ghost'} sm" data-action="pin-knowledge-item" data-id="${esc(id)}" data-pinned="${pinned ? '0' : '1'}"${isBusy ? ' disabled' : ''}>${ico('target', 12)}<span>${esc(pinLbl)}</span></button>
        <button type="button" class="btn ghost sm" data-action="archive-knowledge-item" data-id="${esc(id)}"${isBusy ? ' disabled' : ''}>${ico('archive', 12)}<span>${esc(tr('knowledge.items.archive', 'Archive', 'アーカイブ'))}</span></button>`;
    }

    return `<div class="surface-row" data-knowledge-item-id="${esc(id)}" data-knowledge-item-status="${isArchived ? 'archived' : 'active'}">
      <div class="surface-row-top">
        <div class="surface-row-title">
          <span>${esc(title)}</span>
        </div>
        <div class="btn-row">${actionsHTML}</div>
      </div>
      <div class="ops-proposal-badges">${badges.join('')}</div>
      ${descHTML}
      <div class="meta-line">${statsParts.join(' · ')}</div>
    </div>`;
  }

  function renderKnowledgeItemsAndArchiveSection(scopeFilter) {
    const sf = String(scopeFilter || 'all');
    const matchesScope = (it) => {
      if (!it || typeof it !== 'object') return false;
      if (sf === 'all') return true;
      const pid = it.project_id ? String(it.project_id).trim() : '';
      const sc = it.scope ? String(it.scope).trim() : '';
      if (sf === 'global') {
        return !pid && (!sc || sc === 'global');
      }
      return pid === sf || sc === `project:${sf}`;
    };
    const activeItems = (Array.isArray(state.knowledgeItemsActive) ? state.knowledgeItemsActive : []).filter(matchesScope);
    const archivedItems = (Array.isArray(state.knowledgeItemsArchived) ? state.knowledgeItemsArchived : []).filter(matchesScope);
    const archivedOpen = Boolean(state.knowledgeArchivedOpen);

    const activeRowsHTML = activeItems.length > 0
      ? activeItems.map((it) => renderKnowledgeItemRow(it, false)).join('')
      : `<div class="surface-empty">${esc(tr('knowledge.items.active_empty', 'No tracked active knowledge items in this scope yet.', 'このスコープに追跡中の有効なナレッジ項目はまだありません。'))}</div>`;

    const toggleLabel = archivedOpen
      ? tr('knowledge.items.hide_archived', 'Hide Archived ({count})', 'アーカイブを隠す ({count})', { count: archivedItems.length })
      : tr('knowledge.items.show_archived', 'Show Archived ({count})', 'アーカイブを表示 ({count})', { count: archivedItems.length });

    const archivedBodyHTML = archivedOpen
      ? `<div class="surface-list" id="knowledge-archived-list">
          ${archivedItems.length > 0
            ? archivedItems.map((it) => renderKnowledgeItemRow(it, true)).join('')
            : `<div class="surface-empty">${esc(tr('knowledge.items.archived_empty', 'No archived knowledge items in this scope.', 'このスコープにアーカイブ済みのナレッジ項目はありません。'))}</div>`}
        </div>`
      : '';

    return `<section class="section-block" id="knowledge-active-items-section" data-section="knowledge-active-items">
      <div class="section-head">
        <span class="section-head-left">${ico('layers', 14)}<span>${esc(tr('knowledge.items.active_title', 'Active Knowledge Items', '有効なナレッジ項目'))}</span></span>
        <span class="section-meta tabular">${activeItems.length}</span>
      </div>
      <div class="surface-list">${activeRowsHTML}</div>
    </section>
    <section class="section-block" id="knowledge-archived-drawer" data-section="knowledge-archived-drawer">
      <div class="section-head">
        <span class="section-head-left">${ico('archive', 14)}<span>${esc(tr('knowledge.items.archived_title', 'Archived Knowledge', 'アーカイブ済みナレッジ'))}</span></span>
        <button type="button" class="btn ghost sm" id="knowledge-archived-toggle-btn" data-action="toggle-archived-knowledge" aria-expanded="${archivedOpen ? 'true' : 'false'}" aria-controls="knowledge-archived-list">
          ${ico(archivedOpen ? 'chevron-down' : 'chevron-right', 12)}
          <span>${esc(toggleLabel)}</span>
        </button>
      </div>
      ${archivedBodyHTML}
    </section>`;
  }

  function renderMacroRow(m, isArchived) {
    if (!m || typeof m !== 'object') return '';
    const id = String(m.id || '');
    const name = String(m.name || id || '(macro)');
    const origin = String(m.origin || '').trim().toLowerCase();
    const isGate = id.startsWith('gate:') || name.startsWith('gate:') || origin === 'config';
    const isAuto = !isGate && (name.startsWith('auto-') || origin === 'auto_macro');
    const runner = String(m.runner || 'shell');
    const pinned = Boolean(m.pinned);
    const readOnly = Boolean(m.read_only);
    const isBusy = Boolean(id && pendingMacroOps.has(id));
    const scopeLabel = formatScopeBadgeLabel(m.scope, m.project_id);

    const badges = [];
    if (isGate) {
      badges.push(`<span class="ops-badge ops-badge-blue" data-macro-kind="gate">${esc(tr('knowledge.macros.badge_gate', 'Gate', 'ゲート'))}</span>`);
    } else if (isAuto) {
      badges.push(`<span class="ops-badge ops-badge-purple" data-macro-kind="auto">${esc(tr('knowledge.macros.badge_auto', 'Auto-Mined', '自動抽出'))}</span>`);
    } else {
      badges.push(`<span class="ops-badge ops-badge-neutral" data-macro-kind="custom">${esc(tr('knowledge.macros.badge_custom', 'Custom', 'カスタム'))}</span>`);
    }
    badges.push(`<span class="ops-badge ops-badge-aqua">${esc(tr('knowledge.macros.runner', 'Runner: {runner}', '実行方式: {runner}', { runner }))}</span>`);
    badges.push(`<span class="ops-badge ops-badge-neutral">${esc(scopeLabel)}</span>`);
    if (readOnly) {
      badges.push(`<span class="ops-badge ops-badge-green">${esc(tr('knowledge.macros.badge_readonly', 'Read-only', '読取専用'))}</span>`);
    }
    if (pinned) {
      badges.push(`<span class="status-pill ok" data-macro-pinned="1">${esc(tr('knowledge.items.pinned_badge', 'Pinned', '固定中'))}</span>`);
    }

    const runs = Number(m.run_count || 0);
    const okCount = Number(m.success_count || 0);
    const failCount = Number(m.fail_count || 0);
    const lastUsedEpoch = Number(m.last_used_epoch || 0);
    const metaParts = [
      `<span class="meta-mono tabular">${esc(tr('knowledge.macros.run_stats', 'Runs {runs} ({ok} ok / {fail} fail)', '実行 {runs}回 (成功 {ok} / 失敗 {fail})', { runs, ok: okCount, fail: failCount }))}</span>`
    ];
    if (lastUsedEpoch > 0) {
      metaParts.push(`<span class="meta-mono tabular">${esc(tr('knowledge.macros.last_used_epoch', 'Last used Epoch #{n}', '最終使用 エポック #{n}', { n: lastUsedEpoch }))}</span>`);
    }

    const steps = Array.isArray(m.steps) ? m.steps.filter(Boolean) : [];
    const stepsHTML = steps.length > 0
      ? `<div class="meta-line"><span class="meta-mono">${esc(steps.join(' && '))}</span></div>`
      : '';
    const descHTML = m.description
      ? `<div class="surface-row-desc">${esc(m.description)}</div>`
      : '';

    let actionsHTML = '';
    if (isGate) {
      actionsHTML = `<span class="status-pill muted">${esc(tr('knowledge.rule_config_managed', 'Config-managed', '設定ファイル管理'))}</span>`;
    } else if (isArchived) {
      actionsHTML = `<button type="button" class="btn soft-ok sm" data-action="restore-macro" data-id="${esc(id)}"${isBusy ? ' disabled' : ''}>${ico('rewind', 12)}<span>${esc(tr('knowledge.items.restore', 'Restore', '復元'))}</span></button>`;
    } else {
      const pinLbl = pinned
        ? tr('knowledge.items.unpin', 'Unpin', '固定解除')
        : tr('knowledge.items.pin', 'Pin', '固定');
      actionsHTML = `
        <button type="button" class="btn ${pinned ? 'soft-aqua' : 'ghost'} sm" data-action="pin-macro" data-id="${esc(id)}" data-pinned="${pinned ? '0' : '1'}"${isBusy ? ' disabled' : ''}>${ico('target', 12)}<span>${esc(pinLbl)}</span></button>
        <button type="button" class="btn ghost sm" data-action="archive-macro" data-id="${esc(id)}"${isBusy ? ' disabled' : ''}>${ico('archive', 12)}<span>${esc(tr('knowledge.items.archive', 'Archive', 'アーカイブ'))}</span></button>`;
    }

    return `<div class="surface-row" data-macro-id="${esc(id)}" data-macro-name="${esc(name)}" data-macro-status="${isArchived ? 'archived' : 'active'}">
      <div class="surface-row-top">
        <div class="surface-row-title">
          <span class="meta-mono">${esc(name)}</span>
        </div>
        <div class="btn-row">${actionsHTML}</div>
      </div>
      <div class="ops-proposal-badges">${badges.join('')}</div>
      ${descHTML}
      ${stepsHTML}
      <div class="meta-line">${metaParts.join(' · ')}</div>
    </div>`;
  }

  function renderKnowledgeMacrosTab() {
    const activeMacros = Array.isArray(state.knowledgeMacrosActive) ? state.knowledgeMacrosActive : [];
    const archivedMacros = Array.isArray(state.knowledgeMacrosArchived) ? state.knowledgeMacrosArchived : [];
    const archivedOpen = Boolean(state.knowledgeArchivedMacrosOpen);

    const activeRowsHTML = activeMacros.length > 0
      ? activeMacros.map((m) => renderMacroRow(m, false)).join('')
      : `<div class="surface-empty">${esc(tr('knowledge.macros.active_empty', 'No active macros in this scope. Project gate:* macros and mined auto-* macros appear here.', 'このスコープに有効なマクロはありません。プロジェクトの gate:* マクロや自動抽出された auto-* マクロがここに表示されます。'))}</div>`;

    const toggleLabel = archivedOpen
      ? tr('knowledge.macros.hide_archived', 'Hide Archived Macros ({count})', 'アーカイブ済みマクロを隠す ({count})', { count: archivedMacros.length })
      : tr('knowledge.macros.show_archived', 'Show Archived Macros ({count})', 'アーカイブ済みマクロを表示 ({count})', { count: archivedMacros.length });

    const archivedBodyHTML = archivedOpen
      ? `<div class="surface-list" id="knowledge-archived-macros-list">
          ${archivedMacros.length > 0
            ? archivedMacros.map((m) => renderMacroRow(m, true)).join('')
            : `<div class="surface-empty">${esc(tr('knowledge.macros.archived_empty', 'No archived macros in this scope.', 'このスコープにアーカイブ済みのマクロはありません。'))}</div>`}
        </div>`
      : '';

    return `<section class="section-block" id="knowledge-active-macros-section" data-section="knowledge-active-macros">
      <div class="section-head">
        <span class="section-head-left">${ico('terminal', 14)}<span>${esc(tr('knowledge.macros.active_title', 'Active Macros', '有効なマクロ'))}</span></span>
        <span class="section-meta tabular">${activeMacros.length}</span>
      </div>
      <div class="surface-list">${activeRowsHTML}</div>
    </section>
    <section class="section-block" id="knowledge-archived-macros-drawer" data-section="knowledge-archived-macros-drawer">
      <div class="section-head">
        <span class="section-head-left">${ico('archive', 14)}<span>${esc(tr('knowledge.macros.archived_title', 'Archived Macros', 'アーカイブ済みマクロ'))}</span></span>
        <button type="button" class="btn ghost sm" id="knowledge-archived-macros-toggle-btn" data-action="toggle-archived-macros" aria-expanded="${archivedOpen ? 'true' : 'false'}" aria-controls="knowledge-archived-macros-list">
          ${ico(archivedOpen ? 'chevron-down' : 'chevron-right', 12)}
          <span>${esc(toggleLabel)}</span>
        </button>
      </div>
      ${archivedBodyHTML}
    </section>`;
  }

  function renderKnowledgeFactsTab(globalFacts, projectFacts, reversibleFacts) {
    const projects = getOrderedProjects();
    let scopeFilter = String(state.knowledgeFactScope || 'all');
    if (scopeFilter !== 'all' && scopeFilter !== 'global' && !projectFacts.some((g) => g && g.project_id === scopeFilter)) {
      scopeFilter = 'all';
      state.knowledgeFactScope = 'all';
    }

    const firstProj = projects.length > 0 ? projects[0] : null;
    const defaultProjId = firstProj ? String(firstProj.id || '') : '';
    const defaultProjLabel = firstProj
      ? `[${firstProj.monogram || 'PR'}] ${firstProj.display_name || firstProj.id}`
      : tr('projects.empty', 'No projects registered yet.', '登録されたプロジェクトはまだありません。');

    const addFormHTML = state.addingFactOpen
      ? `<div class="inline-form-card">
          <div class="field-grid">
            <div class="field-group">
              <div class="field-label">${esc(tr('knowledge.fact.scope_label', 'Scope', 'スコープ'))}</div>
              <input type="hidden" id="knowledge-fact-scope" value="global" />
              <div class="seg-group" role="radiogroup" aria-label="${esc(tr('knowledge.fact.scope_label', 'Scope', 'スコープ'))}" data-seg-for="knowledge-fact-scope">
                <button type="button" class="seg-btn active" role="radio" aria-checked="true" data-action="knowledge-form-seg" data-target-id="knowledge-fact-scope" data-val="global">${esc(tr('knowledge.fact.scope_global', 'Global', 'グローバル'))}</button>
                <button type="button" class="seg-btn" role="radio" aria-checked="false" data-action="knowledge-form-seg" data-target-id="knowledge-fact-scope" data-val="project"${projects.length === 0 ? ' disabled' : ''}>${esc(tr('knowledge.fact.scope_project', 'Project', 'プロジェクト'))}</button>
              </div>
            </div>
            <div class="field-group" id="knowledge-fact-project-wrap" hidden>
              <div class="field-label">${esc(tr('knowledge.fact.project_label', 'Project', 'プロジェクト'))}</div>
              <input type="hidden" id="knowledge-fact-project" value="${esc(defaultProjId)}" />
              <button type="button" class="settings-picker-btn" id="knowledge-fact-project-btn" data-action="knowledge-fact-project-picker" aria-haspopup="menu" aria-expanded="false"${projects.length === 0 ? ' disabled' : ''}>
                <span id="knowledge-fact-project-label">${esc(defaultProjLabel)}</span>
                ${ico('chevron-down', 12)}
              </button>
            </div>
            <div class="field-group field-span-2">
              <label class="field-label" for="knowledge-fact-entry">${esc(tr('knowledge.fact.entry_label', 'Fact statement', 'ファクトの内容'))}</label>
              <input type="text" class="field-input" id="knowledge-fact-entry" placeholder="${esc(tr('knowledge.fact.entry_placeholder', 'Concise, verified rule or invariant agents should remember…', 'エージェントが記憶すべき簡潔で検証済みの事実や不変条件…'))}" autocomplete="off" />
            </div>
            <div class="field-group">
              <label class="field-label" for="knowledge-fact-cue">${esc(tr('knowledge.fact.cue_label', 'Cue (optional)', '適用条件（任意）'))}</label>
              <input type="text" class="field-input mono" id="knowledge-fact-cue" placeholder="${esc(tr('knowledge.fact.cue_placeholder', 'e.g. internal/web/** or migrations', '例: internal/web/** や migrations'))}" autocomplete="off" />
            </div>
            <div class="field-group">
              <div class="field-label">${esc(tr('knowledge.fact.kind_label', 'Kind', '種別'))}</div>
              <input type="hidden" id="knowledge-fact-kind" value="invariant" />
              <div class="seg-group" role="radiogroup" aria-label="${esc(tr('knowledge.fact.kind_label', 'Kind', '種別'))}" data-seg-for="knowledge-fact-kind">
                <button type="button" class="seg-btn active" role="radio" aria-checked="true" data-action="knowledge-form-seg" data-target-id="knowledge-fact-kind" data-val="invariant">${esc(tr('knowledge.fact.kind.invariant', 'Invariant', '不変条件'))}</button>
                <button type="button" class="seg-btn" role="radio" aria-checked="false" data-action="knowledge-form-seg" data-target-id="knowledge-fact-kind" data-val="review_lesson">${esc(tr('knowledge.fact.kind.review_lesson', 'Review lesson', 'レビュー教訓'))}</button>
                <button type="button" class="seg-btn" role="radio" aria-checked="false" data-action="knowledge-form-seg" data-target-id="knowledge-fact-kind" data-val="hypothesis">${esc(tr('knowledge.fact.kind.hypothesis', 'Observation', '知見・メモ'))}</button>
              </div>
            </div>
            <div class="field-group">
              <div class="field-label">${esc(tr('knowledge.proposal.confidence_label', 'Confidence', '確信度'))}</div>
              <input type="hidden" id="knowledge-fact-confidence" value="medium" />
              <div class="seg-group" role="radiogroup" aria-label="${esc(tr('knowledge.proposal.confidence_label', 'Confidence', '確信度'))}" data-seg-for="knowledge-fact-confidence">
                <button type="button" class="seg-btn" role="radio" aria-checked="false" data-action="knowledge-form-seg" data-target-id="knowledge-fact-confidence" data-val="high">${esc(tr('knowledge.proposal.confidence.high', 'High', '高'))}</button>
                <button type="button" class="seg-btn active" role="radio" aria-checked="true" data-action="knowledge-form-seg" data-target-id="knowledge-fact-confidence" data-val="medium">${esc(tr('knowledge.proposal.confidence.medium', 'Medium', '中'))}</button>
                <button type="button" class="seg-btn" role="radio" aria-checked="false" data-action="knowledge-form-seg" data-target-id="knowledge-fact-confidence" data-val="low">${esc(tr('knowledge.proposal.confidence.low', 'Low', '低'))}</button>
              </div>
            </div>
          </div>
          <div class="btn-row">
            <button type="button" class="btn primary sm" data-action="submit-add-fact">${ico('save', 12)}<span>${esc(tr('knowledge.fact.save', 'Save fact', 'ファクトを保存'))}</span></button>
            <button type="button" class="btn ghost sm" data-action="toggle-add-fact">${esc(tr('common.cancel', 'Cancel', 'キャンセル'))}</button>
          </div>
        </div>`
      : '';

    const scopePills = [
      `<button type="button" class="filter-pill${scopeFilter === 'all' ? ' active' : ''}" data-action="knowledge-fact-scope" data-scope="all" aria-pressed="${scopeFilter === 'all' ? 'true' : 'false'}">${esc(tr('knowledge.filter.all', 'All', 'すべて'))}</button>`,
      `<button type="button" class="filter-pill${scopeFilter === 'global' ? ' active' : ''}" data-action="knowledge-fact-scope" data-scope="global" aria-pressed="${scopeFilter === 'global' ? 'true' : 'false'}">${esc(tr('knowledge.fact.scope_global', 'Global', 'グローバル'))} (${globalFacts.length})</button>`
    ];
    for (const g of projectFacts) {
      if (!g || !g.project_id) continue;
      const active = scopeFilter === g.project_id;
      const cnt = Array.isArray(g.facts) ? g.facts.length : 0;
      const lbl = g.monogram ? `[${g.monogram}] ${g.display_name || g.project_id}` : (g.display_name || g.project_id);
      scopePills.push(`<button type="button" class="filter-pill${active ? ' active' : ''}" data-action="knowledge-fact-scope" data-scope="${esc(g.project_id)}" aria-pressed="${active ? 'true' : 'false'}">${esc(lbl)} (${cnt})</button>`);
    }

    const globalSectionHTML = (scopeFilter === 'all' || scopeFilter === 'global')
      ? `<section class="section-block">
          <div class="section-head">
            <span class="section-head-left">${ico('globe', 14)}<span>${esc(tr('knowledge.global_facts', 'Global Facts', 'グローバルファクト'))}</span></span>
            <span class="section-meta">${globalFacts.length}</span>
          </div>
          <div class="surface-list">
            ${globalFacts.length
              ? globalFacts.map((f) => {
                const metaParts = formatFactMetaParts(f.meta, f.created_at);
                const undoBtn = f.reversible && f.id
                  ? `<button type="button" class="btn soft-warn sm" data-action="undo-fact" data-sha="${esc(f.id)}" data-project-id="global">${ico('rewind', 12)}<span>${esc(tr('knowledge.undo', 'Undo', '取り消す'))}</span></button>`
                  : '';
                const delBtn = f.deletable && f.id
                  ? `<button type="button" class="btn ghost sm" data-action="delete-global-fact" data-id="${esc(f.id)}" data-armed="0">${ico('trash', 12)}<span>${esc(tr('knowledge.delete', 'Delete', '削除'))}</span></button>`
                  : '';
                return `<div class="surface-row">
                  <div class="surface-row-top">
                    <div class="surface-row-title">${esc(f.entry || f.raw_line || '')}</div>
                    <div class="btn-row">${undoBtn}${delBtn}</div>
                  </div>
                  ${metaParts.length ? `<div class="meta-line">${metaParts.join(' · ')}</div>` : ''}
                </div>`;
              }).join('')
              : `<div class="surface-empty">${esc(tr('knowledge.global_facts_empty', 'No global facts recorded yet.', 'グローバルファクトはまだ登録されていません。'))}</div>`}
          </div>
        </section>`
      : '';

    const visibleGroups = scopeFilter === 'global'
      ? []
      : (scopeFilter === 'all' ? projectFacts : projectFacts.filter((g) => g && g.project_id === scopeFilter));
    const projectSectionsHTML = scopeFilter !== 'global'
      ? (visibleGroups.length
        ? visibleGroups.map((g) => {
          const facts = Array.isArray(g.facts) ? g.facts : [];
          const grpTitle = `[${g.monogram || 'PR'}] ${g.display_name || g.project_id}`;
          return `<section class="section-block">
            <div class="section-head">
              <span class="section-head-left">${ico('book', 14)}<span>${esc(grpTitle)}</span></span>
              <span class="section-meta">${facts.length}</span>
            </div>
            <div class="surface-list">
              ${facts.length
                ? facts.map((pf) => {
                  const metaParts = formatFactMetaParts(pf.meta, 0);
                  return `<div class="surface-row">
                    <div class="surface-row-title">${esc(pf.text || pf.raw_line || '')}</div>
                    ${metaParts.length ? `<div class="meta-line">${metaParts.join(' · ')}</div>` : ''}
                  </div>`;
                }).join('')
                : `<div class="surface-empty">${esc(tr('knowledge.project_facts_empty', 'No project facts found.', 'プロジェクトファクトはありません。'))}</div>`}
            </div>
          </section>`;
        }).join('')
        : `<section class="section-block">
            <div class="section-head"><span>${esc(tr('knowledge.project_facts', 'Project Facts', 'プロジェクト別ファクト'))}</span></div>
            <div class="surface-list"><div class="surface-empty">${esc(tr('knowledge.project_facts_empty', 'No project facts found.', 'プロジェクトファクトはありません。'))}</div></div>
          </section>`)
      : '';

    const visibleReversible = reversibleFacts.filter((rf) => {
      if (!rf) return false;
      const isGlob = !rf.project_id || rf.project_id === 'global';
      if (scopeFilter === 'global') return isGlob;
      if (scopeFilter !== 'all') return rf.project_id === scopeFilter;
      return true;
    });
    const reversibleSectionHTML = `<section class="section-block">
      <div class="section-head">
        <span class="section-head-left">${ico('rewind', 14)}<span>${esc(tr('knowledge.reversible_facts', 'Recent Reversible Facts (7-day undo)', '直近の取消可能なファクト（7日間）'))}</span></span>
        <span class="section-meta">${visibleReversible.length}</span>
      </div>
      <div class="surface-list">
        ${visibleReversible.length
          ? visibleReversible.map((rf) => {
            const rawSha = String(rf.sha || '');
            const shortRef = rawSha.startsWith('global:') ? `global:${rawSha.slice(7, 15)}` : rawSha.slice(0, 8);
            const isGlob = !rf.project_id || rf.project_id === 'global';
            const proj = !isGlob && rf.project_id ? projectByID(rf.project_id) : null;
            const scopeLabel = isGlob
              ? tr('knowledge.fact.scope_global', 'Global', 'グローバル')
              : (proj ? `[${proj.monogram || 'PR'}] ${proj.display_name || proj.id}` : rf.project_id);
            const scopePill = `<span class="status-pill ${isGlob ? 'aqua' : 'muted'}">${esc(scopeLabel)}</span>`;
            const metaBits = [`<span class="meta-mono">${esc(shortRef)}</span>`];
            if (rf.timestamp) metaBits.push(`<span class="meta-mono">${esc(formatTime(rf.timestamp))}</span>`);
            return `<div class="surface-row">
              <div class="surface-row-top">
                <div class="surface-row-title"><span>${esc(rf.subject || '')}</span>${scopePill}</div>
                <button type="button" class="btn soft-warn sm" data-action="undo-fact" data-sha="${esc(rawSha)}" data-project-id="${esc(rf.project_id || '')}">${ico('rewind', 12)}<span>${esc(tr('knowledge.undo', 'Undo', '取り消す'))}</span></button>
              </div>
              <div class="meta-line">${metaBits.join(' · ')}</div>
            </div>`;
          }).join('')
          : `<div class="surface-empty">${esc(tr('knowledge.reversible_facts_empty', 'No reversible facts in the 7-day undo window.', '7日間の取消ウィンドウ内にファクトはありません。'))}</div>`}
      </div>
    </section>`;

    return `${addFormHTML}
      <div class="filter-bar"><div class="filter-pills" role="group">${scopePills.join('')}</div></div>
      ${globalSectionHTML}
      ${projectSectionsHTML}
      ${reversibleSectionHTML}
      ${renderKnowledgeItemsAndArchiveSection(scopeFilter)}`;
  }

  function renderKnowledgeRulesTab(owner, rules, skills, lint, flags) {
    const estTokens = Number(owner.estimated_tokens || 0);
    const maxTokens = Number(owner.max_tokens || 800);
    const pct = maxTokens > 0 ? Math.min(100, Math.round((estTokens / maxTokens) * 100)) : 0;
    const budgetCls = estTokens > maxTokens ? 'err' : (pct >= 80 ? 'warn' : '');
    const ownerEditable = Boolean(owner.editable);
    const ownerSourceLabel = formatKnowledgeSource(owner.source);
    const ownerSourceHTML = ownerSourceLabel ? `<span>${esc(ownerSourceLabel)}</span> · ` : '';

    let ownerBodyHTML = '';
    if (state.editingOwnerProfile) {
      ownerBodyHTML = `<textarea id="knowledge-owner-textarea" class="field-textarea mono" rows="10">${esc(owner.content || '')}</textarea>
        <div class="btn-row">
          <button type="button" class="btn primary sm" data-action="save-owner-profile">${ico('save', 12)}<span>${esc(tr('tasks.save', 'Save changes', '変更を保存'))}</span></button>
          <button type="button" class="btn ghost sm" data-action="cancel-owner-profile">${esc(tr('common.cancel', 'Cancel', 'キャンセル'))}</button>
        </div>`;
    } else if (owner.exists && owner.content) {
      ownerBodyHTML = `<pre class="task-log-pre">${esc(owner.content)}</pre>`;
    } else {
      ownerBodyHTML = `<div class="surface-empty">${esc(tr('knowledge.owner_profile_empty', 'Owner profile is not set yet.', 'オーナープロファイルはまだ設定されていません。'))}</div>`;
    }

    const ownerSectionHTML = `<section class="section-block">
      <div class="inline-form-card">
        <div class="surface-row-top">
          <div>
            <div class="surface-row-title">${esc(tr('knowledge.owner_profile', 'Owner Profile', 'オーナープロファイル'))}</div>
            <div class="meta-line">${ownerSourceHTML}<span>${esc(tr('knowledge.owner_profile_desc', 'High-priority standing preferences and workspace context shared with every session.', 'すべてのセッションに共有される優先的な方針や作業環境の前提です。'))}</span></div>
          </div>
          ${!state.editingOwnerProfile ? `<button type="button" class="btn ghost sm" data-action="edit-owner-profile"${ownerEditable ? '' : ' disabled'}>${ico('edit', 12)}<span>${esc(tr('knowledge.edit', 'Edit', '編集'))}</span></button>` : ''}
        </div>
        <div class="meta-line">
          <span>${esc(tr('knowledge.token_budget', 'Token budget', 'トークン予算'))}</span>
          <span class="meta-mono tabular" id="owner-token-live" data-max-tokens="${maxTokens}">${estTokens} / ${maxTokens}</span>
        </div>
        <div class="budget-meter"><div class="budget-fill${budgetCls ? ` ${budgetCls}` : ''}" id="owner-budget-fill" style="width:${pct}%"></div></div>
        ${ownerBodyHTML}
      </div>
    </section>`;

    const addRuleFormHTML = state.addingRuleOpen
      ? `<div class="inline-form-card">
          <div class="field-group">
            <label class="field-label" for="knowledge-new-rule-name">${esc(tr('knowledge.rule_name', 'Rule name', 'ルール名'))}</label>
            <input type="text" class="field-input mono" id="knowledge-new-rule-name" placeholder="${esc(tr('knowledge.rule_name_placeholder', 'e.g. testing-discipline', '例: testing-discipline'))}" autocomplete="off" />
          </div>
          <div class="field-group">
            <label class="field-label" for="knowledge-new-rule-content">${esc(tr('knowledge.rule_content', 'Rule content (Markdown)', 'ルール内容 (Markdown)'))}</label>
            <textarea class="field-textarea mono" id="knowledge-new-rule-content" rows="8" placeholder="${esc(tr('knowledge.rule_content_placeholder', 'Write clear, actionable guidelines…', '明確で実践的なガイドラインを記述してください…'))}"></textarea>
          </div>
          <div class="btn-row">
            <button type="button" class="btn primary sm" data-action="submit-new-rule">${ico('save', 12)}<span>${esc(tr('knowledge.rule_save', 'Save rule', 'ルールを保存'))}</span></button>
            <button type="button" class="btn ghost sm" data-action="toggle-add-rule">${esc(tr('common.cancel', 'Cancel', 'キャンセル'))}</button>
          </div>
        </div>`
      : '';

    const rulesRowsHTML = rules.length
      ? rules.map((r) => {
        const name = String(r.name || '');
        const isEditing = state.editingRuleName === name;
        const rawRuleSource = String(r.source || 'knowledge').trim();
        const ruleSourceKey = rawRuleSource.toLowerCase();
        const isConfigManagedRule = ruleSourceKey === 'config' || ruleSourceKey === 'config_dir';
        let pillCls = 'ok';
        let pillText = formatKnowledgeSource(rawRuleSource);
        if (r.overridden) {
          pillCls = 'aqua';
          pillText = tr('tasks.status.customized', 'Customized', 'カスタム');
        } else if (isConfigManagedRule) {
          pillCls = 'muted';
          pillText = tr('knowledge.rule_config_managed', 'Config-managed', '設定ファイル管理');
        }
        const scopeText = r.unconditional || !Array.isArray(r.paths) || r.paths.length === 0
          ? tr('knowledge.rule_unconditional', 'Always active', '常に適用')
          : r.paths.join(', ');
        const linesText = tr('knowledge.budget_usage', '{used} / {limit} lines', '{used} / {limit} 行', { used: Number(r.line_count || 0), limit: 60 });
        const delLabel = r.overridden
          ? tr('tasks.reset', 'Reset to default', '既定に戻す')
          : tr('knowledge.delete', 'Delete', '削除');
        const delBtn = r.deletable
          ? `<button type="button" class="btn ghost sm" data-action="delete-rule" data-name="${esc(name)}" data-overridden="${r.overridden ? '1' : '0'}" data-armed="0">${ico('trash', 12)}<span>${esc(delLabel)}</span></button>`
          : '';
        const editBoxHTML = isEditing
          ? `<div class="task-editor-panel">
              <textarea class="field-textarea mono" id="knowledge-edit-rule-content" rows="8">${esc(r.raw_content || r.content || '')}</textarea>
              <div class="btn-row">
                <button type="button" class="btn primary sm" data-action="save-rule-edit" data-name="${esc(name)}">${ico('save', 12)}<span>${esc(tr('knowledge.rule_save', 'Save rule', 'ルールを保存'))}</span></button>
                <button type="button" class="btn ghost sm" data-action="cancel-rule-edit">${esc(tr('common.cancel', 'Cancel', 'キャンセル'))}</button>
              </div>
            </div>`
          : '';
        return `<div class="surface-row" data-rule-name="${esc(name)}">
          <div class="surface-row-top">
            <div class="surface-row-title">
              <span>${esc(name)}</span>
              <span class="status-pill ${pillCls}">${esc(pillText)}</span>
            </div>
            <div class="btn-row">
              <button type="button" class="btn ghost sm" data-action="edit-rule" data-name="${esc(name)}">${ico('edit', 12)}<span>${esc(tr('knowledge.edit', 'Edit', '編集'))}</span></button>
              ${delBtn}
            </div>
          </div>
          <div class="meta-line">
            <span class="meta-mono">${esc(scopeText)}</span> · <span>${esc(linesText)}</span>${r.estimated_tokens ? ` · <span class="meta-mono">~${Number(r.estimated_tokens)} tok</span>` : ''}
          </div>
          ${editBoxHTML}
        </div>`;
      }).join('')
      : `<div class="surface-empty">${esc(tr('knowledge.rules_empty', 'No standing rules found.', '常駐ルールはまだありません。'))}</div>`;

    const skillsRowsHTML = skills.length
      ? skills.map((sk) => {
        const ok = Boolean(sk.has_trigger_cue);
        const pillCls = ok ? 'ok' : 'warn';
        const pillText = ok
          ? tr('knowledge.trigger_ok', 'Trigger OK', 'トリガー正常')
          : tr('knowledge.trigger_missing', 'Trigger missing', 'トリガー未設定');
        const metaBits = [];
        const skSourceLabel = formatKnowledgeSource(sk.source);
        if (skSourceLabel) metaBits.push(esc(skSourceLabel));
        if (sk.grandfathered) metaBits.push(esc(tr('knowledge.grandfathered', 'Grandfathered', '例外許可')));
        return `<div class="surface-row">
          <div class="surface-row-top">
            <div class="surface-row-title">
              <span>${esc(sk.name || '')}</span>
              <span class="status-pill ${pillCls}">${esc(pillText)}</span>
            </div>
          </div>
          ${metaBits.length ? `<div class="meta-line">${metaBits.join(' · ')}</div>` : ''}
        </div>`;
      }).join('')
      : `<div class="surface-empty">${esc(tr('knowledge.skills_empty', 'No skills discovered.', 'スキルは検出されませんでした。'))}</div>`;

    const lintErrs = Array.isArray(lint.errors) ? lint.errors : [];
    const lintWarns = Array.isArray(lint.warnings) ? lint.warnings : [];
    const lintCalloutsHTML = (lintErrs.length === 0 && lintWarns.length === 0)
      ? `<div class="lint-callout ok">${esc(tr('knowledge.hygiene_clean', 'All knowledge files passed hygiene checks.', 'すべてのナレッジファイルが衛生チェックに合格しました。'))}</div>`
      : [
        ...lintErrs.map((e) => `<div class="lint-callout err">${esc(formatLintItem(e))}</div>`),
        ...lintWarns.map((w) => `<div class="lint-callout">${esc(formatLintItem(w))}</div>`)
      ].join('');

    const staleText = Array.isArray(flags.stale_terms) && flags.stale_terms.length > 0
      ? flags.stale_terms.join(', ')
      : tr('knowledge.stale_terms_none', 'None configured', '未設定');
    const gfText = Array.isArray(flags.grandfathered_skills) && flags.grandfathered_skills.length > 0
      ? flags.grandfathered_skills.join(', ')
      : tr('knowledge.grandfathered_none', 'None', 'なし');

    return `${ownerSectionHTML}
      <section class="section-block">
        <div class="section-head">
          <span class="section-head-left">${ico('shield', 14)}<span>${esc(tr('knowledge.rules', 'Standing Rules', '常駐ルール'))}</span></span>
          <span class="section-meta">${rules.length}</span>
        </div>
        <div class="meta-line">${esc(tr('knowledge.rules_desc', 'Focused markdown rule files injected into agent prompts when matching scope.', '条件に一致した際にエージェントへ適用される簡潔なルール文書です。'))}</div>
        ${addRuleFormHTML}
        <div class="surface-list">${rulesRowsHTML}</div>
      </section>
      <section class="section-block">
        <div class="section-head">
          <span class="section-head-left">${ico('sparkles', 14)}<span>${esc(tr('knowledge.skills', 'Skills', 'スキル'))}</span></span>
          <span class="section-meta">${skills.length}</span>
        </div>
        <div class="meta-line">${esc(tr('knowledge.skills_desc', 'Installed skill definitions checked for clear trigger descriptions and read-only safety.', '導入済みスキルの起動条件（トリガー）と安全性を確認します。'))}</div>
        <div class="surface-list">${skillsRowsHTML}</div>
      </section>
      <section class="section-block">
        <div class="section-head">
          <span class="section-head-left">${ico('check', 14)}<span>${esc(tr('knowledge.hygiene_lint', 'Hygiene Lint', '衛生チェック'))}</span></span>
          <span class="section-meta">${lintErrs.length + lintWarns.length}</span>
        </div>
        ${lintCalloutsHTML}
        <div class="surface-list">
          <div class="surface-row">
            <div class="surface-row-title">${esc(tr('knowledge.stale_terms', 'Stale terms', '廃止語リスト'))}</div>
            <div class="meta-line"><span class="meta-mono">${esc(staleText)}</span></div>
          </div>
          <div class="surface-row">
            <div class="surface-row-title">${esc(tr('knowledge.grandfathered_skills', 'Grandfathered skills', '例外許可スキル'))}</div>
            <div class="meta-line"><span class="meta-mono">${esc(gfText)}</span></div>
          </div>
        </div>
      </section>`;
  }

  function renderKnowledgeView() {
    const host = el('knowledge-host');
    if (!host) return;
    const kd = state.knowledgeData;
    const od = state.opsData;
    if (!kd && !od && !state.knowledgeLearningLoaded) {
      host.innerHTML = `<div class="surface-empty">${esc(tr('knowledge.loading', 'Loading knowledge base…', 'ナレッジベースを読み込み中…'))}</div>`;
      return;
    }

    const proposals = (kd && Array.isArray(kd.proposals))
      ? kd.proposals
      : (od && Array.isArray(od.knowledge_proposals) ? od.knowledge_proposals : []);
    const globalFacts = (kd && Array.isArray(kd.global_facts)) ? kd.global_facts : [];
    const projectFacts = (kd && Array.isArray(kd.project_facts)) ? kd.project_facts : [];
    const reversibleFacts = (kd && Array.isArray(kd.reversible_facts))
      ? kd.reversible_facts
      : (od && Array.isArray(od.reversible_facts) ? od.reversible_facts : []);
    const owner = (kd && kd.owner_profile && typeof kd.owner_profile === 'object')
      ? kd.owner_profile
      : { exists: false, content: '', estimated_tokens: 0, max_tokens: 800, source: '', editable: false };
    const rules = (kd && Array.isArray(kd.rules)) ? kd.rules : [];
    const skills = (kd && Array.isArray(kd.skills)) ? kd.skills : [];
    const lint = (kd && kd.lint && typeof kd.lint === 'object') ? kd.lint : { errors: [], warnings: [] };
    const flags = (kd && kd.flags && typeof kd.flags === 'object')
      ? kd.flags
      : ((od && od.knowledge_flags && typeof od.knowledge_flags === 'object') ? od.knowledge_flags : {});

    const pendingCount = proposals.filter((p) => p && p.status === 'pending').length;
    const projectFactsCount = projectFacts.reduce((acc, g) => acc + (g && Array.isArray(g.facts) ? g.facts.length : 0), 0);
    const totalFactsCount = globalFacts.length + projectFactsCount;
    const activeMacrosCount = Array.isArray(state.knowledgeMacrosActive) ? state.knowledgeMacrosActive.length : 0;
    const lintErrors = Array.isArray(lint.errors) ? lint.errors : [];
    const lintWarnings = Array.isArray(lint.warnings) ? lint.warnings : [];
    const lintIssuesCount = lintErrors.length + lintWarnings.length;
    const subtab = ['proposals', 'facts', 'macros', 'rules'].includes(state.knowledgeSubtab) ? state.knowledgeSubtab : 'proposals';

    const curScope = String(state.knowledgeScopeProjectId || reflectProjectId || '').trim();
    let scopeBtnLabel = tr('knowledge.reflect_scope_all', 'All projects', 'すべてのプロジェクト');
    if (curScope === 'global') {
      scopeBtnLabel = tr('knowledge.fact.scope_global', 'Global', 'グローバル');
    } else if (curScope) {
      const pObj = projectByID(curScope);
      scopeBtnLabel = pObj ? `[${pObj.monogram || 'PR'}] ${pObj.display_name || pObj.id}` : curScope;
    }

    const scopePickerHTML = `<input type="hidden" id="knowledge-reflect-project" value="${esc(curScope)}" />
      <button type="button" class="settings-picker-btn" id="knowledge-scope-btn" data-action="knowledge-open-scope-picker" aria-haspopup="menu" aria-expanded="false" aria-label="${esc(tr('knowledge.reflect_scope', 'Scope', '対象範囲'))}">
        <span class="settings-picker-btn-label">${esc(scopeBtnLabel)}</span>
        ${ico('chevron-down', 12)}
      </button>`;

    const consolidatingNow = isConsolidationRunning();
    const consolidateBtnHTML = `<button type="button" class="btn primary sm ops-consolidate-btn" data-action="ops-consolidate"${consolidatingNow ? ' disabled' : ''}>${ico('sparkles', 13)}<span>${esc(formatConsolidateButtonLabel())}</span></button>`;

    let contextActionsHTML = '';
    if (subtab === 'proposals') {
      contextActionsHTML = `<button type="button" class="btn soft-aqua sm ops-reflect-btn" data-action="ops-reflect"${opsReflectRunning ? ' disabled' : ''}><span>${esc(opsReflectRunning ? `↻ ${tr('knowledge.reflecting', 'Reflecting…', '抽出中…')}` : `↻ ${tr('knowledge.reflect', 'Reflect', '振り返り抽出')}`)}</span></button>`;
    } else if (subtab === 'facts') {
      contextActionsHTML = `<button type="button" class="btn primary sm" data-action="toggle-add-fact">${ico('plus', 13)}<span>${esc(tr('knowledge.add_fact', 'Add Fact', 'ファクトを追加'))}</span></button>`;
    } else if (subtab === 'rules') {
      contextActionsHTML = `<button type="button" class="btn primary sm" data-action="toggle-add-rule">${ico('plus', 13)}<span>${esc(tr('knowledge.new_rule', 'New Rule', '新規ルール'))}</span></button>`;
    }

    const tabs = [
      { id: 'proposals', label: tr('knowledge.tab.proposals', 'Proposals', '提案'), count: pendingCount },
      { id: 'facts', label: tr('knowledge.tab.facts', 'Facts', 'ファクト'), count: totalFactsCount },
      { id: 'macros', label: tr('knowledge.tab.macros', 'Macros', 'マクロ'), count: activeMacrosCount },
      { id: 'rules', label: tr('knowledge.tab.rules', 'Rules & Hygiene', 'ルールと衛生'), count: rules.length + skills.length }
    ];
    const tabsHTML = tabs.map((tb) => {
      const active = subtab === tb.id;
      return `<button type="button" id="knowledge-tab-${esc(tb.id)}" class="subtab-btn${active ? ' active' : ''}" role="tab" aria-selected="${active ? 'true' : 'false'}" aria-controls="knowledge-panel-${esc(tb.id)}" data-action="knowledge-subtab" data-subtab="${esc(tb.id)}">
        <span>${esc(tb.label)}</span>
        <span class="subtab-count">${tb.count}</span>
      </button>`;
    }).join('');

    let bodyHTML = '';
    if (subtab === 'facts') {
      bodyHTML = renderKnowledgeFactsTab(globalFacts, projectFacts, reversibleFacts);
    } else if (subtab === 'macros') {
      bodyHTML = renderKnowledgeMacrosTab();
    } else if (subtab === 'rules') {
      bodyHTML = renderKnowledgeRulesTab(owner, rules, skills, lint, flags);
    } else {
      bodyHTML = renderKnowledgeProposalsTab(proposals);
    }

    const curEpoch = Number(state.knowledgeEpoch || 0);
    const epochPillHTML = `<span class="status-pill aqua tabular" id="knowledge-epoch-pill" data-epoch="${curEpoch}">${esc(tr('knowledge.epoch.pill', 'Epoch #{n}', 'エポック #{n}', { n: curEpoch }))}</span>`;
    const lintMetricCls = lintErrors.length > 0 ? ' is-err' : (lintWarnings.length > 0 ? ' is-warn' : ' is-ok');
    host.innerHTML = `
      <div class="page-head">
        <div class="page-head-main">
          <div class="surface-row-title">
            <span class="page-title">${esc(tr('knowledge.title', 'Knowledge', 'ナレッジ'))}</span>
            ${epochPillHTML}
          </div>
          <div class="page-subtitle">${esc(tr('knowledge.subtitle', 'Review learned proposals, manage verified facts, and maintain rules, owner profile, and skill hygiene.', '学習された提案のレビュー、確定済みファクトの管理、ルール・オーナープロファイル・スキルの衛生管理を行います。'))}</div>
        </div>
        <div class="page-head-actions">
          ${scopePickerHTML}
          <button type="button" class="btn ghost sm" data-action="knowledge-refresh">${ico('refresh', 13)}<span>${esc(tr('knowledge.refresh', 'Refresh', '更新'))}</span></button>
          ${consolidateBtnHTML}
          ${contextActionsHTML}
        </div>
      </div>

      <div class="metric-strip">
        <div class="metric-item">
          <span class="metric-label">${esc(tr('knowledge.metric.pending_proposals', 'Pending proposals', '未審査の提案'))}</span>
          <span class="metric-val${pendingCount > 0 ? ' is-warn' : ''}">${pendingCount}</span>
        </div>
        <div class="metric-item">
          <span class="metric-label">${esc(tr('knowledge.metric.total_facts', 'Stored facts', '登録ファクト数'))}</span>
          <span class="metric-val">${totalFactsCount}</span>
        </div>
        <div class="metric-item">
          <span class="metric-label">${esc(tr('knowledge.metric.reversible_facts', 'Undoable (7d)', '取消可能 (7日以内)'))}</span>
          <span class="metric-val">${reversibleFacts.length}</span>
        </div>
        <div class="metric-item">
          <span class="metric-label">${esc(tr('knowledge.metric.active_macros', 'Active macros', '有効マクロ'))}</span>
          <span class="metric-val${activeMacrosCount > 0 ? ' is-info' : ''}">${activeMacrosCount}</span>
        </div>
        <div class="metric-item">
          <span class="metric-label">${esc(tr('knowledge.metric.rules_skills', 'Rules & skills', 'ルール・スキル'))}</span>
          <span class="metric-val">${rules.length + skills.length}</span>
        </div>
        <div class="metric-item">
          <span class="metric-label">${esc(tr('knowledge.metric.lint_issues', 'Hygiene warnings', '衛生チェック警告'))}</span>
          <span class="metric-val${lintMetricCls}">${lintIssuesCount}</span>
        </div>
      </div>

      <div class="subtab-bar" role="tablist" aria-label="${esc(tr('knowledge.title', 'Knowledge', 'ナレッジ'))}">${tabsHTML}</div>
      <div id="knowledge-panel-${esc(subtab)}" role="tabpanel" aria-labelledby="knowledge-tab-${esc(subtab)}" style="display:flex;flex-direction:column;gap:20px;min-width:0;">${bodyHTML}</div>`;
    if (state.pendingConsolidationRefresh && !hasActiveInlineEditor(state.view)) {
      flushPendingConsolidationRefresh();
    }
  }

  /* ===== Model Behavior Profiles & Engines View (#view-profiles) ===== */
  function cloneProfileEffective(eff) {
    const src = eff && typeof eff === 'object' ? eff : {};
    const po = src.prompt_overlay || {};
    const es = src.edit_strategy || {};
    const tp = src.tool_preset || {};
    const cp = src.context_policy || {};
    const ep = src.engine_passthrough || {};
    const wp = src.workflow_policy || {};
    return {
      match_patterns: Array.isArray(src.match_patterns) ? src.match_patterns.slice() : [],
      prompt_overlay: {
        static_prefix_addendum: String(po.static_prefix_addendum || ''),
        dynamic_tail_reanchor: String(po.dynamic_tail_reanchor || '')
      },
      edit_strategy: {
        mode: String(es.mode || 'acp_native'),
        max_single_edit_lines: Number(es.max_single_edit_lines || 0),
        block_shell_file_mutation: Boolean(es.block_shell_file_mutation)
      },
      tool_preset: {
        preset: String(tp.preset || 'standard'),
        tool_output_max_lines: Number(tp.tool_output_max_lines || 0),
        native_shell_deny_fatal: Boolean(tp.native_shell_deny_fatal)
      },
      context_policy: {
        prune_after_turns: Number(cp.prune_after_turns || 0),
        handoff_threshold_pct: (cp.handoff_threshold_pct !== undefined && cp.handoff_threshold_pct !== null && Number.isFinite(Number(cp.handoff_threshold_pct))) ? Number(cp.handoff_threshold_pct) : 75,
        max_active_skills: Number(cp.max_active_skills || 0),
        subtask_prefix_sharing: Boolean(cp.subtask_prefix_sharing)
      },
      engine_passthrough: {
        reasoning_trace_mode: String(ep.reasoning_trace_mode || 'preserve_all'),
        cache_hint_mode: String(ep.cache_hint_mode || 'implicit_prefix'),
        force_tool_choice_auto: Boolean(ep.force_tool_choice_auto),
        disable_native_tools: Boolean(ep.disable_native_tools)
      },
      workflow_policy: {
        require_plan_above_files: Number(wp.require_plan_above_files || 0),
        max_same_error_before_replan: Number(wp.max_same_error_before_replan || 0),
        review_strictness: String(wp.review_strictness || 'standard'),
        middleware: Array.isArray(wp.middleware) ? wp.middleware.slice() : []
      }
    };
  }

  function findSelectedProfile() {
    const pd = state.profilesData;
    const list = pd && Array.isArray(pd.profiles) ? pd.profiles : [];
    if (list.length === 0) return null;
    if (state.selectedProfileId) {
      const exact = list.find((p) => p && p.profile_id === state.selectedProfileId);
      if (exact) return exact;
    }
    const firstActive = list.find((p) => p && !p.is_base_template);
    return firstActive || list[0] || null;
  }

  function buildProfileSaveBarHTML(selected) {
    const saving = Boolean((selected && pendingProfileOps.has(selected.profile_id)) || state.profileSaveState === 'saving');
    const dirty = Boolean(state.profileDirty);
    const overridden = Boolean(selected && selected.overridden);
    let statusHTML = '';
    if (saving) {
      statusHTML = `<span class="meta-line">${esc(tr('profiles.saving', 'Saving…', '保存中…'))}</span>`;
    } else if (dirty) {
      statusHTML = `<span class="meta-line">${esc(tr('profiles.unsaved_changes', 'Unsaved changes', '未保存の変更があります'))}</span>`;
    } else if (state.profileSaveState === 'saved') {
      statusHTML = `<span class="meta-line">${esc(tr('profiles.saved', 'Saved', '保存済み'))}</span>`;
    }
    const resetBtn = overridden
      ? `<button type="button" class="btn ghost sm" data-action="profile-reset"${saving ? ' disabled' : ''}>${esc(tr('profiles.reset', 'Reset to default', '既定に戻す'))}</button>`
      : '';
    const discardBtn = dirty
      ? `<button type="button" class="btn ghost sm" data-action="profile-discard"${saving ? ' disabled' : ''}>${esc(tr('profiles.discard', 'Discard', '破棄'))}</button>`
      : '';
    const saveBtn = `<button type="button" class="btn primary sm" data-action="profile-save"${(!dirty || saving) ? ' disabled' : ''}>${ico('save', 12)}<span>${esc(saving ? tr('profiles.saving', 'Saving…', '保存中…') : tr('profiles.save', 'Save changes', '変更を保存'))}</span></button>`;
    return `${statusHTML}${resetBtn}${discardBtn}${saveBtn}`;
  }

  function renderProfileSegGroup(fieldPath, currentVal, options, ariaLabel, disabled) {
    const disAttr = disabled ? ' disabled' : '';
    const buttons = options.map((opt) => {
      const active = currentVal === opt.value;
      return `<button type="button" class="seg-btn${active ? ' active' : ''}" role="radio" aria-checked="${active ? 'true' : 'false'}" data-action="profile-seg" data-profile-field="${esc(fieldPath)}" data-val="${esc(opt.value)}"${disAttr}>${esc(opt.label)}</button>`;
    }).join('');
    return `<div class="seg-group" role="radiogroup" aria-label="${esc(ariaLabel)}">${buttons}</div>`;
  }

  function renderProfilesEnginesTab(pd) {
    const rawOverrides = pd.effective_overrides;
    const overrideEntries = [];
    if (Array.isArray(rawOverrides)) {
      for (const item of rawOverrides) {
        if (!item || typeof item !== 'object') continue;
        const slot = String(item.slot || item.role || '').trim();
        const model = String(item.model_id || item.model || '').trim();
        if (!slot && !model) continue;
        overrideEntries.push({
          slot: slot || 'slot',
          engine: String(item.engine_id || item.engine || '').trim(),
          model: model || '—',
          effort: String(item.effort || '').trim(),
          profile: String(item.behavior_profile_id || '').trim()
        });
      }
    } else if (rawOverrides && typeof rawOverrides === 'object') {
      for (const slot of Object.keys(rawOverrides).sort()) {
        const ov = rawOverrides[slot];
        if (!ov || typeof ov !== 'object') continue;
        const model = String(ov.model_id || ov.model || '').trim();
        if (!model) continue;
        overrideEntries.push({
          slot,
          engine: String(ov.engine_id || ov.engine || '').trim(),
          model,
          effort: String(ov.effort || '').trim(),
          profile: String(ov.behavior_profile_id || '').trim()
        });
      }
    }

    const overridesHTML = overrideEntries.length
      ? overrideEntries.map((ov) => {
        const details = [ov.engine, ov.model, ov.effort, ov.profile].filter(Boolean);
        return `<div class="surface-row">
          <div class="surface-row-top">
            <div class="surface-row-title">
              <span>${esc(tr(`settings.slot.${ov.slot}.title`, ov.slot, ov.slot))}</span>
              <span class="status-pill aqua">${esc(tr('profiles.customized', 'Customized', 'カスタム済み'))}</span>
            </div>
          </div>
          <div class="meta-line"><span class="meta-mono">${esc(details.join(' · '))}</span></div>
        </div>`;
      }).join('')
      : `<div class="surface-empty">${esc(tr('profiles.overrides.none', 'All feature slots are using config defaults.', 'すべての機能スロットが設定ファイルの既定値を使用しています。'))}</div>`;

    const engines = (pd.engines && typeof pd.engines === 'object') ? pd.engines : {};
    const engineIds = Object.keys(engines).sort();
    const supLabel = tr('profiles.engines.supported', 'Supported', '対応');
    const unsupLabel = tr('profiles.engines.unsupported', 'Not supported', '非対応');
    const enginesHTML = engineIds.length
      ? engineIds.map((id) => {
        const e = engines[id] || {};
        const cmd = String(e.Command || e.command || '');
        const steer = Boolean(typeof e.SupportsMidTurnSteer === 'boolean' ? e.SupportsMidTurnSteer : e.supports_mid_turn_steer);
        const fork = Boolean(typeof e.SupportsSessionFork === 'boolean' ? e.SupportsSessionFork : e.supports_session_fork);
        const load = Boolean(typeof e.SupportsSessionLoad === 'boolean' ? e.SupportsSessionLoad : e.supports_session_load);
        const hook = Boolean(typeof e.SupportsPreToolUseHook === 'boolean' ? e.SupportsPreToolUseHook : e.supports_pre_tool_use_hook);
        const pillCls = steer ? 'ok' : 'muted';
        const pillText = steer
          ? tr('profiles.engines.steer', 'Mid-turn steer', 'ターン中ステア')
          : tr('profiles.engines.queue_only', 'Queue only', 'キュー待機のみ');
        const metaBits = [
          `${esc(tr('profiles.engines.command', 'Command', 'コマンド'))}: <span class="meta-mono">${esc(cmd || '—')}</span>`,
          `${esc(tr('profiles.engines.fork', 'Session fork', 'セッション分岐'))}: ${esc(fork ? supLabel : unsupLabel)}`,
          `${esc(tr('profiles.engines.load', 'Session reload', 'セッション再読込'))}: ${esc(load ? supLabel : unsupLabel)}`,
          `${esc(tr('profiles.engines.hook', 'Pre-tool hook', 'ツール実行前フック'))}: ${esc(hook ? supLabel : unsupLabel)}`
        ];
        return `<div class="surface-row">
          <div class="surface-row-top">
            <div class="surface-row-title">
              <span>${esc(id)}</span>
              <span class="status-pill ${pillCls}">${esc(pillText)}</span>
            </div>
          </div>
          <div class="meta-line">${metaBits.join(' · ')}</div>
        </div>`;
      }).join('')
      : `<div class="surface-empty">${esc(tr('profiles.engines.empty', 'No engines configured.', 'エンジンが設定されていません。'))}</div>`;

    const audits = (pd.audits && typeof pd.audits === 'object') ? pd.audits : {};
    const roleIds = Object.keys(audits).sort();
    const auditsHTML = roleIds.length
      ? roleIds.map((role) => {
        const a = audits[role] || {};
        const passed = Boolean(a.passed);
        const cacheMode = String(a.cache_hint_mode || '');
        const cacheLabel = cacheMode ? tr(`profiles.cache.${cacheMode}`, cacheMode, cacheMode) : '—';
        const warns = Array.isArray(a.warnings) && a.warnings.length > 0
          ? a.warnings.join('; ')
          : tr('profiles.audits.no_warnings', 'Engine capabilities match profile requirements.', 'エンジンの機能とプロファイル要件が一致しています。');
        return `<div class="surface-row">
          <div class="surface-row-top">
            <div class="surface-row-title">
              <span>${esc(role)}</span>
              <span class="status-pill ${passed ? 'ok' : 'warn'}">${esc(passed ? tr('profiles.audits.passed', 'Passed', '合格') : tr('profiles.audits.warning', 'Warning', '警告'))}</span>
            </div>
          </div>
          <div class="meta-line">${esc(tr('profiles.field.cache_hint.title', 'Prompt cache strategy', 'プロンプトキャッシュ方式'))}: ${esc(cacheLabel)} · ${esc(warns)}</div>
        </div>`;
      }).join('')
      : `<div class="surface-empty">${esc(tr('profiles.audits.empty', 'No role audits available.', 'ロール監査データがありません。'))}</div>`;

    return `
      <div class="page-head">
        <div class="page-head-main">
          <div class="page-title">${esc(tr('profiles.tab.engines', 'Engines & Role Audits', 'エンジンとロール監査'))}</div>
          <div class="page-subtitle">${esc(tr('profiles.subtitle', 'Tune how each model edits files, manages context, runs tools, and enforces reviews.', 'モデルごとのファイル編集方式、コンテキスト管理、ツール制限、レビュー基準を調整します。'))}</div>
        </div>
        <div class="page-head-actions">
          <button type="button" class="btn ghost sm" data-action="profiles-open-settings-models">${ico('sliders', 13)}<span>${esc(tr('settings.title', 'Settings', '設定'))} → ${esc(tr('settings.section.models', 'Models', 'モデル'))}</span></button>
        </div>
      </div>
      <section class="section-block">
        <div class="section-head"><span>${esc(tr('profiles.overrides.title', 'Active Feature Slot Overrides', '有効な機能スロット上書き'))}</span><span class="section-meta">${overrideEntries.length}</span></div>
        <div class="surface-list">${overridesHTML}</div>
      </section>
      <section class="section-block">
        <div class="section-head"><span>${esc(tr('profiles.engines.title', 'Configured Engines', '設定済みエンジン'))}</span><span class="section-meta">${engineIds.length}</span></div>
        <div class="surface-list">${enginesHTML}</div>
      </section>
      <section class="section-block">
        <div class="section-head"><span>${esc(tr('profiles.audits.title', 'Role Compatibility Audits', 'ロール互換性監査'))}</span><span class="section-meta">${roleIds.length}</span></div>
        <div class="surface-list">${auditsHTML}</div>
      </section>`;
  }

  function renderProfileSwitch(fieldPath, checked, label, disabled) {
    return `<button type="button" class="switch-btn${checked ? ' is-on' : ''}" role="switch" aria-checked="${checked ? 'true' : 'false'}" aria-label="${esc(label)}" data-action="profile-toggle" data-profile-field="${esc(fieldPath)}"${disabled ? ' disabled' : ''}><span class="switch-thumb"></span></button>`;
  }

  function renderProfileEditorPane(selected, pd) {
    const draft = state.profileDraft || cloneProfileEffective(selected.effective);
    const isSaving = Boolean((selected && pendingProfileOps.has(selected.profile_id)) || state.profileSaveState === 'saving');
    const disAttr = isSaving ? ' disabled' : '';
    const es = draft.edit_strategy || {};
    const cp = draft.context_policy || {};
    const tp = draft.tool_preset || {};
    const wp = draft.workflow_policy || {};
    const ep = draft.engine_passthrough || {};
    const po = draft.prompt_overlay || {};

    const metaParts = [];
    if (selected.effective && selected.effective.inherits) {
      metaParts.push(esc(tr('profiles.inherits', 'Inherits from {parent}', '継承元: {parent}', { parent: selected.effective.inherits })));
    }
    if (Array.isArray(selected.bound_models) && selected.bound_models.length > 0) {
      const mList = selected.bound_models.map((bm) => `${bm.display_name || bm.model_id} (${bm.engine_id})`).join(', ');
      metaParts.push(`${esc(tr('profiles.bound_models', 'Bound models', '紐づくモデル'))}: ${esc(mList)}`);
    }
    if (Array.isArray(selected.assigned_roles) && selected.assigned_roles.length > 0) {
      metaParts.push(`${esc(tr('profiles.assigned_roles', 'Assigned roles', '割り当てロール'))}: ${esc(selected.assigned_roles.join(', '))}`);
    }

    const curEditMode = es.mode || 'acp_native';
    const curEditModeLabel = tr(`profiles.edit_mode.${curEditMode}`, curEditMode, curEditMode);
    const reasoningSeg = renderProfileSegGroup('engine_passthrough.reasoning_trace_mode', ep.reasoning_trace_mode || 'preserve_all', [
      { value: 'preserve_all', label: tr('profiles.reasoning.preserve_all', 'Keep all traces', 'すべて保持') },
      { value: 'purge_on_user_turn', label: tr('profiles.reasoning.purge_on_user_turn', 'Clear on new prompt', '新規ユーザー発言で消去') },
      { value: 'none', label: tr('profiles.reasoning.none', 'Do not pass', '使用しない') }
    ], tr('profiles.field.reasoning_mode.title', 'Reasoning trace retention', '思考トレースの保持'), isSaving);

    const toolPresetSeg = renderProfileSegGroup('tool_preset.preset', tp.preset || 'standard', [
      { value: 'standard', label: tr('profiles.tool_preset.standard', 'Standard', '標準') },
      { value: 'minimal', label: tr('profiles.tool_preset.minimal', 'Minimal', '最小限') }
    ], tr('profiles.field.tool_preset.title', 'Tool set', 'ツールセット'), isSaving);

    const reviewStrictSeg = renderProfileSegGroup('workflow_policy.review_strictness', wp.review_strictness || 'standard', [
      { value: 'standard', label: tr('profiles.review.standard', 'Standard', '標準') },
      { value: 'strict', label: tr('profiles.review.strict', 'Strict', '厳格') },
      { value: 'mandatory', label: tr('profiles.review.mandatory', 'Mandatory', '必須') }
    ], tr('profiles.field.review_strictness.title', 'Review strictness', 'レビュー厳格度'), isSaving);

    const cacheHintSeg = renderProfileSegGroup('engine_passthrough.cache_hint_mode', ep.cache_hint_mode || 'implicit_prefix', [
      { value: 'implicit_prefix', label: tr('profiles.cache.implicit_prefix', 'Automatic prefix cache', '自動プレフィックスキャッシュ') },
      { value: 'explicit_breakpoints', label: tr('profiles.cache.explicit_breakpoints', 'Explicit cache breakpoints', '明示的キャッシュ区切り') }
    ], tr('profiles.field.cache_hint.title', 'Prompt cache strategy', 'プロンプトキャッシュ方式'), isSaving);

    const activeMwSet = new Set(Array.isArray(wp.middleware) ? wp.middleware : []);
    const allMwSet = new Set(Array.isArray(pd.middleware_ids) ? pd.middleware_ids : []);
    for (const mwId of activeMwSet) allMwSet.add(mwId);
    const mwIds = Array.from(allMwSet).filter(Boolean).sort();
    const mwChecksHTML = mwIds.length > 0
      ? `<div class="btn-row">${mwIds.map((mwId) => {
        const chk = activeMwSet.has(mwId);
        return `<label class="modal-check-row"><input type="checkbox" data-profile-field="workflow_policy.middleware" data-mw-id="${esc(mwId)}"${chk ? ' checked' : ''}${disAttr} /><span>${esc(mwId)}</span></label>`;
      }).join('')}</div>`
      : `<div class="meta-line">—</div>`;

    const errorNoteHTML = state.profileSaveError
      ? `<div class="profile-note err" role="alert">${esc(state.profileSaveError)}</div>`
      : '';

    return `
      <div class="page-head">
        <div class="page-head-main">
          <div class="surface-row-title">
            <span class="page-title">${esc(selected.profile_id)}</span>
            <span class="status-pill ${selected.overridden ? 'aqua' : 'muted'}">${esc(selected.overridden ? tr('profiles.customized', 'Customized', 'カスタム済み') : tr('profiles.default_badge', 'Default', '既定'))}</span>
          </div>
          ${metaParts.length ? `<div class="meta-line">${metaParts.join(' · ')}</div>` : ''}
        </div>
        <div class="page-head-actions" id="profile-save-bar">${buildProfileSaveBarHTML(selected)}</div>
      </div>
      ${errorNoteHTML}
      <div class="profile-note">${esc(tr('profiles.kv_prefix_note', 'Changes apply to new turns and fresh workers; keep static prefixes stable to preserve KV prompt cache hits.', '変更は新しいターンとワーカーから適用されます。プロンプトキャッシュ効率を保つため、静的プレフィックスは安定した内容にしてください。'))}</div>

      <section class="profile-section">
        <div>
          <div class="profile-section-title">${esc(tr('profiles.sec.edit.title', 'Editing & File Safety', 'ファイル編集と安全性'))}</div>
          <div class="meta-line">${esc(tr('profiles.sec.edit.desc', 'Control how the model modifies files and guard against oversized or unreviewed shell edits.', 'モデルのファイル変更手段や1回あたりの編集上限、シェル経由の書き換え制限を設定します。'))}</div>
        </div>
        <div class="profile-field-row">
          <div class="setting-meta">
            <div class="setting-title">${esc(tr('profiles.field.edit_mode.title', 'Edit method', '編集方式'))}</div>
            <div class="setting-desc">${esc(tr('profiles.field.edit_mode.desc', 'Strategy used when applying code changes to workspace files.', 'ワークスペースのファイルへ変更を適用する方式。'))}</div>
          </div>
          <div class="setting-ctrl">
            <button type="button" class="settings-picker-btn" data-action="profile-open-edit-mode" aria-haspopup="menu" aria-expanded="false" aria-label="${esc(tr('profiles.field.edit_mode.title', 'Edit method', '編集方式'))}"${disAttr}>
              <span class="settings-picker-btn-label">${esc(curEditModeLabel)}</span>
              ${ico('chevron-down', 12)}
            </button>
          </div>
        </div>
        <div class="profile-field-row">
          <div class="setting-meta">
            <div class="setting-title">${esc(tr('profiles.field.max_edit_lines.title', 'Max lines per edit', '1回あたりの最大編集行数'))}</div>
            <div class="setting-desc">${esc(tr('profiles.field.max_edit_lines.desc', 'Maximum lines changed in a single edit call (0 disables the cap).', '1回の編集呼び出しで変更できる最大行数（0 で上限なし）。'))}</div>
          </div>
          <div class="setting-ctrl">
            <input type="number" min="0" class="field-input tabular" data-profile-field="edit_strategy.max_single_edit_lines" value="${esc(String(es.max_single_edit_lines ?? 0))}" aria-label="${esc(tr('profiles.field.max_edit_lines.title', 'Max lines per edit', '1回あたりの最大編集行数'))}"${disAttr} />
          </div>
        </div>
        <div class="profile-field-row">
          <div class="setting-meta">
            <div class="setting-title">${esc(tr('profiles.field.block_shell_mutation.title', 'Block file edits via shell', 'シェル経由のファイル変更を禁止'))}</div>
            <div class="setting-desc">${esc(tr('profiles.field.block_shell_mutation.desc', 'Prevent shell commands from rewriting files directly so edits stay auditable.', '編集履歴を追跡できるよう、シェルコマンドによる直接のファイル書き換えを阻止します。'))}</div>
          </div>
          <div class="setting-ctrl">${renderProfileSwitch('edit_strategy.block_shell_file_mutation', Boolean(es.block_shell_file_mutation), tr('profiles.field.block_shell_mutation.title', 'Block file edits via shell', 'シェル経由のファイル変更を禁止'), isSaving)}</div>
        </div>
      </section>

      <section class="profile-section">
        <div>
          <div class="profile-section-title">${esc(tr('profiles.sec.context.title', 'Context & Memory', 'コンテキストと記憶'))}</div>
          <div class="meta-line">${esc(tr('profiles.sec.context.desc', 'Keep long sessions sharp by pruning stale tool outputs and handing off before the context window fills.', '古いツール出力の整理やコンテキスト上限前の引き継ぎによって、長いセッションでも精度を維持します。'))}</div>
        </div>
        <div class="profile-field-row">
          <div class="setting-meta">
            <div class="setting-title">${esc(tr('profiles.field.handoff_pct.title', 'Context handoff threshold (%)', '引き継ぎ開始しきい値 (%)'))}</div>
            <div class="setting-desc">${esc(tr('profiles.field.handoff_pct.desc', 'Prompt a clean session handoff once context usage reaches this percentage (1–99).', 'コンテキスト使用率がこの割合に達したら新しいセッションへの引き継ぎを促します（1〜99）。'))}</div>
          </div>
          <div class="setting-ctrl">
            <input type="number" min="1" max="99" class="field-input tabular" data-profile-field="context_policy.handoff_threshold_pct" value="${esc(String(cp.handoff_threshold_pct ?? 75))}" aria-label="${esc(tr('profiles.field.handoff_pct.title', 'Context handoff threshold (%)', '引き継ぎ開始しきい値 (%)'))}"${disAttr} />
          </div>
        </div>
        <div class="profile-field-row">
          <div class="setting-meta">
            <div class="setting-title">${esc(tr('profiles.field.prune_turns.title', 'Prune tool output after turns', 'ツール出力を圧縮するターン数'))}</div>
            <div class="setting-desc">${esc(tr('profiles.field.prune_turns.desc', 'Compact older tool outputs after this many turns (0 disables pruning).', '指定ターン数を過ぎた古いツール出力を圧縮します（0 で無効）。'))}</div>
          </div>
          <div class="setting-ctrl">
            <input type="number" min="0" class="field-input tabular" data-profile-field="context_policy.prune_after_turns" value="${esc(String(cp.prune_after_turns ?? 0))}" aria-label="${esc(tr('profiles.field.prune_turns.title', 'Prune tool output after turns', 'ツール出力を圧縮するターン数'))}"${disAttr} />
          </div>
        </div>
        <div class="profile-field-row">
          <div class="setting-meta">
            <div class="setting-title">${esc(tr('profiles.field.max_skills.title', 'Max active skills', '同時有効スキルの上限'))}</div>
            <div class="setting-desc">${esc(tr('profiles.field.max_skills.desc', 'Maximum number of skill guides loaded simultaneously in a session.', '1つのセッションで同時に読み込むスキルガイドの最大数。'))}</div>
          </div>
          <div class="setting-ctrl">
            <input type="number" min="0" class="field-input tabular" data-profile-field="context_policy.max_active_skills" value="${esc(String(cp.max_active_skills ?? 0))}" aria-label="${esc(tr('profiles.field.max_skills.title', 'Max active skills', '同時有効スキルの上限'))}"${disAttr} />
          </div>
        </div>
        <div class="profile-field-row">
          <div class="setting-meta">
            <div class="setting-title">${esc(tr('profiles.field.prefix_sharing.title', 'Share prompt prefix with subtasks', 'サブタスクとプレフィックスを共有'))}</div>
            <div class="setting-desc">${esc(tr('profiles.field.prefix_sharing.desc', 'Reuse the parent session static prompt prefix in spawned subtasks to speed up KV caching.', '子タスクで親セッションと同じ静的プレフィックスを再利用し、キャッシュヒット率を高めます。'))}</div>
          </div>
          <div class="setting-ctrl">${renderProfileSwitch('context_policy.subtask_prefix_sharing', Boolean(cp.subtask_prefix_sharing), tr('profiles.field.prefix_sharing.title', 'Share prompt prefix with subtasks', 'サブタスクとプレフィックスを共有'), isSaving)}</div>
        </div>
      </section>

      <section class="profile-section">
        <div>
          <div class="profile-section-title">${esc(tr('profiles.sec.tools.title', 'Tools & Output', 'ツールと出力'))}</div>
          <div class="meta-line">${esc(tr('profiles.sec.tools.desc', 'Limit the exposed tool surface and keep noisy command output within readable bounds.', 'モデルに公開するツール構成と、コマンド出力の最大行数を管理します。'))}</div>
        </div>
        <div class="profile-field-row">
          <div class="setting-meta">
            <div class="setting-title">${esc(tr('profiles.field.tool_preset.title', 'Tool set', 'ツールセット'))}</div>
            <div class="setting-desc">${esc(tr('profiles.field.tool_preset.desc', 'Choose between the full standard toolkit or a minimal low-distraction tool surface.', '標準のフルツール群か、最小限のツールセットかを選択します。'))}</div>
          </div>
          <div class="setting-ctrl">${toolPresetSeg}</div>
        </div>
        <div class="profile-field-row">
          <div class="setting-meta">
            <div class="setting-title">${esc(tr('profiles.field.tool_output_lines.title', 'Max tool output lines', 'ツール出力の最大行数'))}</div>
            <div class="setting-desc">${esc(tr('profiles.field.tool_output_lines.desc', 'Truncate individual tool outputs beyond this many lines (0 for unlimited).', '1回のツール出力がこの行数を超えた場合に切り詰めます（0 で無制限）。'))}</div>
          </div>
          <div class="setting-ctrl">
            <input type="number" min="0" class="field-input tabular" data-profile-field="tool_preset.tool_output_max_lines" value="${esc(String(tp.tool_output_max_lines ?? 0))}" aria-label="${esc(tr('profiles.field.tool_output_lines.title', 'Max tool output lines', 'ツール出力の最大行数'))}"${disAttr} />
          </div>
        </div>
        <div class="profile-field-row">
          <div class="setting-meta">
            <div class="setting-title">${esc(tr('profiles.field.native_shell_fatal.title', 'Treat blocked native shell as fatal', '禁止された標準シェル呼び出しを即座に遮断'))}</div>
            <div class="setting-desc">${esc(tr('profiles.field.native_shell_fatal.desc', 'Immediately stop a turn if the model attempts a disallowed native shell call.', 'モデルが禁止されたネイティブシェルを実行しようとした際、ターンを即座に停止します。'))}</div>
          </div>
          <div class="setting-ctrl">${renderProfileSwitch('tool_preset.native_shell_deny_fatal', Boolean(tp.native_shell_deny_fatal), tr('profiles.field.native_shell_fatal.title', 'Treat blocked native shell as fatal', '禁止された標準シェル呼び出しを即座に遮断'), isSaving)}</div>
        </div>
      </section>

      <section class="profile-section">
        <div>
          <div class="profile-section-title">${esc(tr('profiles.sec.workflow.title', 'Workflow & Review', 'ワークフローとレビュー'))}</div>
          <div class="meta-line">${esc(tr('profiles.sec.workflow.desc', 'Require upfront planning on larger edits, break error loops early, and set code review rigor.', '大規模変更時の事前計画、エラーの繰り返し検知、コードレビューの厳格さを設定します。'))}</div>
        </div>
        <div class="profile-field-row">
          <div class="setting-meta">
            <div class="setting-title">${esc(tr('profiles.field.plan_above_files.title', 'Require plan above files', '計画を必須とするファイル数'))}</div>
            <div class="setting-desc">${esc(tr('profiles.field.plan_above_files.desc', 'Ask the model to outline a plan before touching more than this many files (0 disables).', 'この数より多くのファイルを変更する前に事前計画を求めます（0 で無効）。'))}</div>
          </div>
          <div class="setting-ctrl">
            <input type="number" min="0" class="field-input tabular" data-profile-field="workflow_policy.require_plan_above_files" value="${esc(String(wp.require_plan_above_files ?? 0))}" aria-label="${esc(tr('profiles.field.plan_above_files.title', 'Require plan above files', '計画を必須とするファイル数'))}"${disAttr} />
          </div>
        </div>
        <div class="profile-field-row">
          <div class="setting-meta">
            <div class="setting-title">${esc(tr('profiles.field.replan_errors.title', 'Replan after repeated errors', '同一エラーで再計画する回数'))}</div>
            <div class="setting-desc">${esc(tr('profiles.field.replan_errors.desc', 'Trigger a fresh approach after hitting the same error this many times (0 disables).', '同じエラーがこの回数連続したらアプローチの見直しを促します（0 で無効）。'))}</div>
          </div>
          <div class="setting-ctrl">
            <input type="number" min="0" class="field-input tabular" data-profile-field="workflow_policy.max_same_error_before_replan" value="${esc(String(wp.max_same_error_before_replan ?? 0))}" aria-label="${esc(tr('profiles.field.replan_errors.title', 'Replan after repeated errors', '同一エラーで再計画する回数'))}"${disAttr} />
          </div>
        </div>
        <div class="profile-field-row">
          <div class="setting-meta">
            <div class="setting-title">${esc(tr('profiles.field.review_strictness.title', 'Review strictness', 'レビュー厳格度'))}</div>
            <div class="setting-desc">${esc(tr('profiles.field.review_strictness.desc', 'How strictly cross-model verification gates inspect changes before completion.', '完了前にクロスモデル検証ゲートが変更をチェックする厳しさ。'))}</div>
          </div>
          <div class="setting-ctrl">${reviewStrictSeg}</div>
        </div>
        <div class="profile-field-row is-stacked">
          <div class="setting-meta">
            <div class="setting-title">${esc(tr('profiles.field.middleware.title', 'Active middleware', '有効なミドルウェア'))}</div>
            <div class="setting-desc">${esc(tr('profiles.field.middleware.desc', 'Optional processing hooks enabled for turns using this profile.', 'このプロファイルを使用するターンで有効化する処理フック。'))}</div>
          </div>
          ${mwChecksHTML}
        </div>
      </section>

      <section class="profile-section">
        <div>
          <div class="profile-section-title">${esc(tr('profiles.sec.advanced.title', 'Engine Passthrough & Prompt Overlay', 'エンジン連携とプロンプト追加'))}</div>
          <div class="meta-line">${esc(tr('profiles.sec.advanced.desc', 'Low-level reasoning trace, caching hints, and custom static or dynamic prompt instructions.', '思考トレースの扱い、キャッシュヒント、静的・動的な追加プロンプトを設定します。'))}</div>
        </div>
        <div class="profile-field-row">
          <div class="setting-meta">
            <div class="setting-title">${esc(tr('profiles.field.reasoning_mode.title', 'Reasoning trace retention', '思考トレースの保持'))}</div>
            <div class="setting-desc">${esc(tr('profiles.field.reasoning_mode.desc', 'How prior model thinking blocks are passed back on subsequent turns.', '後続ターンで過去の思考ブロックをどのように引き継ぐかを指定します。'))}</div>
          </div>
          <div class="setting-ctrl">${reasoningSeg}</div>
        </div>
        <div class="profile-field-row">
          <div class="setting-meta">
            <div class="setting-title">${esc(tr('profiles.field.cache_hint.title', 'Prompt cache strategy', 'プロンプトキャッシュ方式'))}</div>
            <div class="setting-desc">${esc(tr('profiles.field.cache_hint.desc', 'Hint style sent to the engine for KV cache reuse.', 'エンジンに伝える KV キャッシュ再利用ヒントの方式。'))}</div>
          </div>
          <div class="setting-ctrl">${cacheHintSeg}</div>
        </div>
        <div class="profile-field-row">
          <div class="setting-meta">
            <div class="setting-title">${esc(tr('profiles.field.force_tool_auto.title', 'Force automatic tool choice', 'ツール選択を自動に固定'))}</div>
            <div class="setting-desc">${esc(tr('profiles.field.force_tool_auto.desc', 'Always send tool_choice=auto to avoid engine-specific forced tool loops.', 'エンジン固有のツール呼び出しループを防ぐため、常に tool_choice=auto を指定します。'))}</div>
          </div>
          <div class="setting-ctrl">${renderProfileSwitch('engine_passthrough.force_tool_choice_auto', Boolean(ep.force_tool_choice_auto), tr('profiles.field.force_tool_auto.title', 'Force automatic tool choice', 'ツール選択を自動に固定'), isSaving)}</div>
        </div>
        <div class="profile-field-row">
          <div class="setting-meta">
            <div class="setting-title">${esc(tr('profiles.field.disable_native_tools.title', 'Disable engine built-in tools', 'エンジン内蔵ツールを無効化'))}</div>
            <div class="setting-desc">${esc(tr('profiles.field.disable_native_tools.desc', 'Route all file and command work exclusively through ace-lab MCP tools.', 'すべてのファイル操作やコマンド実行を ace-lab MCP ツール経由のみに統一します。'))}</div>
          </div>
          <div class="setting-ctrl">${renderProfileSwitch('engine_passthrough.disable_native_tools', Boolean(ep.disable_native_tools), tr('profiles.field.disable_native_tools.title', 'Disable engine built-in tools', 'エンジン内蔵ツールを無効化'), isSaving)}</div>
        </div>
        <div class="profile-field-row is-stacked">
          <div class="setting-meta">
            <div class="setting-title">${esc(tr('profiles.field.static_prefix.title', 'Static prefix addendum', '静的プレフィックス追記'))}</div>
            <div class="setting-desc">${esc(tr('profiles.field.static_prefix.desc', 'Appended to the cacheable system prefix at session start.', 'セッション開始時のキャッシュ可能なシステムプロンプト末尾に追記されます。'))}</div>
          </div>
          <textarea class="field-textarea mono" rows="4" data-profile-field="prompt_overlay.static_prefix_addendum" aria-label="${esc(tr('profiles.field.static_prefix.title', 'Static prefix addendum', '静的プレフィックス追記'))}"${disAttr}>${esc(po.static_prefix_addendum || '')}</textarea>
        </div>
        <div class="profile-field-row is-stacked">
          <div class="setting-meta">
            <div class="setting-title">${esc(tr('profiles.field.dynamic_tail.title', 'Dynamic tail re-anchor', '動的テール再固定テキスト'))}</div>
            <div class="setting-desc">${esc(tr('profiles.field.dynamic_tail.desc', 'Injected near the latest user turn. Allowed placeholders: {project_monograms}, {worktree_path}, {target_paths}, {gate_names}, {remaining_strikes}.', '最新ターン付近に挿入されます。使用可能な変数: {project_monograms}, {worktree_path}, {target_paths}, {gate_names}, {remaining_strikes}。'))}</div>
          </div>
          <textarea class="field-textarea mono" rows="4" data-profile-field="prompt_overlay.dynamic_tail_reanchor" aria-label="${esc(tr('profiles.field.dynamic_tail.title', 'Dynamic tail re-anchor', '動的テール再固定テキスト'))}"${disAttr}>${esc(po.dynamic_tail_reanchor || '')}</textarea>
        </div>
      </section>`;
  }

  function renderProfileRailItem(p, selectedId) {
    const id = String(p.profile_id || '');
    const active = id === selectedId;
    const subParts = [];
    if (Array.isArray(p.bound_models) && p.bound_models.length > 0) {
      subParts.push(p.bound_models.map((bm) => `${bm.display_name || bm.model_id} (${bm.engine_id})`).join(', '));
    }
    if (Array.isArray(p.assigned_roles) && p.assigned_roles.length > 0) {
      subParts.push(p.assigned_roles.join(', '));
    }
    const custPill = p.overridden
      ? `<span class="status-pill aqua">${esc(tr('profiles.customized', 'Customized', 'カスタム済み'))}</span>`
      : '';
    return `<button type="button" class="profiles-rail-item${active ? ' active' : ''}" data-action="select-profile" data-profile-id="${esc(id)}" aria-current="${active ? 'true' : 'false'}">
      <span class="profiles-rail-item-title"><span>${esc(id)}</span>${custPill}</span>
      ${subParts.length ? `<span class="profiles-rail-item-sub">${esc(subParts.join(' · '))}</span>` : ''}
    </button>`;
  }

  function renderProfilesView(opts) {
    const force = Boolean(opts && opts.force);
    const host = el('profiles-host');
    if (!host) return;
    const pd = state.profilesData;
    if (!pd) {
      host.innerHTML = `<div class="profiles-detail-pane"><div class="profiles-detail-inner"><div class="surface-empty">${esc(tr('profiles.loading', 'Loading model profiles…', 'モデルプロファイルを読み込み中…'))}</div></div></div>`;
      return;
    }
    if (!force && hasActiveInlineEditor('profiles') && host.innerHTML && host.innerHTML.includes('profiles-shell')) {
      return;
    }

    const prevShell = typeof host.querySelector === 'function' ? host.querySelector('.profiles-shell') : null;
    const prevRail = typeof host.querySelector === 'function' ? host.querySelector('.profiles-rail') : null;
    const prevPane = typeof host.querySelector === 'function' ? host.querySelector('.profiles-detail-pane') : null;
    const prevShellScroll = prevShell ? Number(prevShell.scrollTop || 0) : 0;
    const prevRailScroll = prevRail ? Number(prevRail.scrollTop || 0) : 0;
    const prevPaneScroll = prevPane ? Number(prevPane.scrollTop || 0) : 0;

    const profilesList = Array.isArray(pd.profiles) ? pd.profiles : [];
    const activeModels = profilesList.filter((p) => p && !p.is_base_template);
    const baseTemplates = profilesList.filter((p) => p && p.is_base_template);
    const subtab = state.profilesSubtab === 'engines' ? 'engines' : 'profiles';
    const isEngines = subtab === 'engines';

    const selected = findSelectedProfile();
    if (selected) {
      const requestedId = state.selectedProfileId;
      if (state.selectedProfileId !== selected.profile_id || profileDraftOwnerId !== selected.profile_id) {
        state.selectedProfileId = selected.profile_id;
        state.profileDraft = cloneProfileEffective(selected.effective);
        profileDraftOwnerId = selected.profile_id;
        state.profileDirty = false;
        state.profileSaveState = pendingProfileOps.has(selected.profile_id) ? 'saving' : 'idle';
        state.profileSaveError = '';
        if (requestedId && requestedId !== selected.profile_id && typeof AceLab.syncViewHash === 'function' && state.view === 'profiles') {
          AceLab.syncViewHash('profiles', { profileId: selected.profile_id });
        }
      } else if (!state.profileDraft || (!state.profileDirty && state.profileSaveState !== 'error')) {
        state.profileDraft = cloneProfileEffective(selected.effective);
        profileDraftOwnerId = selected.profile_id;
      }
    }

    const selectedId = selected ? selected.profile_id : '';
    const activeTabId = isEngines ? 'profiles-tab-engines' : 'profiles-tab-profiles';
    const activePanelId = isEngines ? 'profiles-panel-engines' : 'profiles-panel-profiles';
    const topBarHTML = `<div class="profiles-top-bar">
      <div class="subtab-bar" role="tablist" aria-label="${esc(tr('profiles.title', 'Model Profiles', 'モデルプロファイル'))}">
        <button type="button" id="profiles-tab-profiles" class="subtab-btn${!isEngines ? ' active' : ''}" role="tab" aria-selected="${!isEngines ? 'true' : 'false'}" aria-controls="profiles-panel-profiles" data-action="profiles-subtab" data-subtab="profiles">${esc(tr('profiles.tab.profiles', 'Behavior Profiles', '動作プロファイル'))}</button>
        <button type="button" id="profiles-tab-engines" class="subtab-btn${isEngines ? ' active' : ''}" role="tab" aria-selected="${isEngines ? 'true' : 'false'}" aria-controls="profiles-panel-engines" data-action="profiles-subtab" data-subtab="engines">${esc(tr('profiles.tab.engines', 'Engines & Role Audits', 'エンジンとロール監査'))}</button>
      </div>
    </div>`;

    let railHTML = '';
    if (!isEngines) {
      const activeGroupHTML = `<div class="profiles-rail-group">
        <div class="profiles-rail-group-label">${esc(tr('profiles.active_models', 'Active Models', '使用中のモデル'))}</div>
        ${activeModels.length
          ? activeModels.map((p) => renderProfileRailItem(p, selectedId)).join('')
          : `<div class="surface-empty">${esc(tr('profiles.empty', 'No behavior profiles configured.', '動作プロファイルが設定されていません。'))}</div>`}
      </div>`;
      const baseOpen = baseTemplates.some((p) => p.profile_id === selectedId);
      const baseGroupHTML = baseTemplates.length > 0
        ? `<details class="profiles-rail-group"${baseOpen ? ' open' : ''}>
            <summary class="profiles-rail-group-label" style="cursor:pointer;">${esc(tr('profiles.base_templates', 'Base Templates', 'ベーステンプレート'))} (${baseTemplates.length})</summary>
            ${baseTemplates.map((p) => renderProfileRailItem(p, selectedId)).join('')}
          </details>`
        : '';
      railHTML = `<aside class="profiles-rail" aria-label="${esc(tr('profiles.title', 'Model Profiles', 'モデルプロファイル'))}">
        ${activeGroupHTML}${baseGroupHTML}
      </aside>`;
    }

    let detailHTML = '';
    if (isEngines) {
      detailHTML = renderProfilesEnginesTab(pd);
    } else if (selected) {
      detailHTML = renderProfileEditorPane(selected, pd);
    } else {
      detailHTML = `<div class="surface-empty">${esc(profilesList.length ? tr('profiles.select_prompt', 'Select a profile from the list to inspect or customize its behavior.', '左の一覧からプロファイルを選択して設定を確認・編集します。') : tr('profiles.empty', 'No behavior profiles configured.', '動作プロファイルが設定されていません。'))}</div>`;
    }

    host.innerHTML = `${topBarHTML}
    <div class="profiles-shell${isEngines ? ' is-single-pane' : ''}" id="${activePanelId}" role="tabpanel" aria-labelledby="${activeTabId}">
      ${railHTML}
      <div class="profiles-detail-pane">
        <div class="profiles-detail-inner">${detailHTML}</div>
      </div>
    </div>`;

    const nextShell = typeof host.querySelector === 'function' ? host.querySelector('.profiles-shell') : null;
    const nextRail = typeof host.querySelector === 'function' ? host.querySelector('.profiles-rail') : null;
    const nextPane = typeof host.querySelector === 'function' ? host.querySelector('.profiles-detail-pane') : null;
    if (nextShell) nextShell.scrollTop = prevShellScroll;
    if (nextRail) nextRail.scrollTop = prevRailScroll;
    if (nextPane) nextPane.scrollTop = prevPaneScroll;
  }

  /* ===== Borderless Operate Settings View (#view-settings) ===== */
  function browserNotificationPermission() {
    try {
      const NotifCtor = (typeof Notification !== 'undefined' && Notification) ||
        (typeof window !== 'undefined' && window && window.Notification);
      if (typeof NotifCtor !== 'function') return 'unavailable';
      const perm = String(NotifCtor.permission || 'default');
      if (perm === 'granted' || perm === 'denied' || perm === 'default') return perm;
      return 'default';
    } catch (err) {
      return 'unavailable';
    }
  }

  function settingsAvailableModels() {
    const isReadOnly = (m) => typeof AceLab.isReadOnlyModelChoice === 'function' && AceLab.isReadOnlyModelChoice(m);
    const rawList = state.settingsPayload && Array.isArray(state.settingsPayload.available_models) && state.settingsPayload.available_models.length > 0
      ? state.settingsPayload.available_models
      : (Array.isArray(state.availableModels) && state.availableModels.length > 0 ? state.availableModels : null);
    if (rawList && typeof AceLab.normalizeAvailableModel === 'function') {
      const seen = new Set();
      const out = [];
      for (const item of rawList) {
        if (isReadOnly(item)) continue;
        const norm = AceLab.normalizeAvailableModel(item);
        if (!norm || seen.has(norm.key) || isReadOnly(norm)) continue;
        seen.add(norm.key);
        out.push(norm);
      }
      return out;
    }
    const fallback = typeof AceLab.availableModelChoices === 'function' ? AceLab.availableModelChoices() : [];
    return fallback.filter((m) => !isReadOnly(m));
  }

  function findSettingsModelChoice(modelId, engineId) {
    const mId = String(modelId || '').trim();
    const eId = String(engineId || '').trim();
    if (!mId) return null;
    const choices = settingsAvailableModels();
    if (eId) {
      const exact = choices.find((c) => c.model_id === mId && c.engine_id === eId);
      if (exact) return exact;
    }
    return choices.find((c) => c.model_id === mId) || null;
  }

  async function loadSettings() {
    const seq = ++settingsLoadSeq;
    const data = await apiFetch('/api/v1/settings');
    if (seq !== settingsLoadSeq) return data;
    const incomingRev = (data && typeof data.revision === 'number' && Number.isFinite(data.revision))
      ? data.revision
      : null;
    const isStale = incomingRev !== null &&
      typeof state.settingsRevision === 'number' &&
      incomingRev < state.settingsRevision;
    if (!isStale && data && typeof data === 'object') {
      state.settingsPayload = data;
      if (Array.isArray(data.quota_buckets)) {
        state.quotaBuckets = data.quota_buckets;
      }
      if (Array.isArray(data.available_models) && data.available_models.length > 0) {
        state.availableModels = data.available_models;
      }
      if (data.settings && typeof AceLab.applyResolvedSettings === 'function') {
        AceLab.applyResolvedSettings(
          data.settings,
          Number(data.revision || 0),
          data.default_chat_model || null,
          { fromServer: true }
        );
      }
      if (
        data.system_info &&
        typeof data.system_info.effective_max_warm_workers === 'number' &&
        data.system_info.effective_max_warm_workers > 0
      ) {
        const effWarm = data.system_info.effective_max_warm_workers;
        const prevMax = state.workersSummary ? Number(state.workersSummary.max_warm || 0) : 0;
        if (effWarm !== prevMax) {
          state.workersSummary = Object.assign(
            {},
            state.workersSummary || { warm: 0, max_warm: 0, running: 0 },
            { max_warm: effWarm }
          );
          if (typeof AceLab.renderTopStatus === 'function') {
            AceLab.renderTopStatus();
          }
        }
      }
    }
    renderSettingsView();
    return data;
  }

  function computeSettingsSectionTarget(sec) {
    const host = el('settings-host');
    const pane = host && typeof host.querySelector === 'function' ? host.querySelector('.settings-pane') : null;
    const target = el(`settings-sec-${sec}`) ||
      (pane && typeof pane.querySelector === 'function' ? pane.querySelector(`#settings-sec-${sec}`) : null);
    if (!pane || !target) return null;
    const head = typeof pane.querySelector === 'function' ? pane.querySelector('.settings-head') : null;
    const headH = head ? (head.offsetHeight || 0) : 0;
    const paneOffset = target.offsetParent !== pane ? (pane.offsetTop || 0) : 0;
    const nextTop = Math.max(0, (target.offsetTop || 0) - paneOffset - headH - 12);
    return { pane, target, nextTop };
  }

  function attachSettingsScrollGuard(pane) {
    if (!pane || pane._aceScrollGuard || typeof pane.addEventListener !== 'function') return;
    pane._aceScrollGuard = true;
    const clearPending = () => {
      pendingSettingsScroll = null;
    };
    pane.addEventListener('wheel', clearPending, { passive: true });
    pane.addEventListener('pointerdown', clearPending, { passive: true });
    pane.addEventListener('touchstart', clearPending, { passive: true });
  }

  function scrollToSettingsSection(sec) {
    const info = computeSettingsSectionTarget(sec);
    if (!info) return;
    const { pane, nextTop } = info;
    attachSettingsScrollGuard(pane);
    pendingSettingsScroll = { section: sec, until: Date.now() + 700 };
    const reduceMotion = prefersReducedMotion();
    if (typeof pane.scrollTo === 'function') {
      pane.scrollTo({ top: nextTop, behavior: reduceMotion ? 'auto' : 'smooth' });
    } else {
      pane.scrollTop = nextTop;
    }
  }

  function readSettingsFocusAttr(node, attr, dsKey) {
    if (!node) return '';
    if (typeof node.getAttribute === 'function') {
      const val = node.getAttribute(attr);
      if (val !== null && val !== undefined && val !== '') return String(val);
    }
    if (dsKey && node.dataset && node.dataset[dsKey] !== undefined && node.dataset[dsKey] !== '') {
      return String(node.dataset[dsKey]);
    }
    return '';
  }

  function cssAttrEscape(val) {
    return String(val || '').replace(/\\/g, '\\\\').replace(/"/g, '\\"');
  }

  function captureSettingsFocus(host) {
    if (!host || typeof document === 'undefined' || !document || !document.activeElement) return null;
    const active = document.activeElement;
    if (active === host) return null;
    if (typeof host.contains !== 'function' || !host.contains(active)) return null;
    const retentionField = readSettingsFocusAttr(active, 'data-settings-retention-field', 'settingsRetentionField');
    const learningField = readSettingsFocusAttr(active, 'data-settings-learning-field', 'settingsLearningField');
    const spec = {
      id: active.id ? String(active.id) : '',
      action: readSettingsFocusAttr(active, 'data-action', 'action'),
      field: readSettingsFocusAttr(active, 'data-field', 'field'),
      val: readSettingsFocusAttr(active, 'data-val', 'val'),
      slot: readSettingsFocusAttr(active, 'data-slot', 'slot'),
      theme: readSettingsFocusAttr(active, 'data-theme', 'theme'),
      section: readSettingsFocusAttr(active, 'data-section', 'section'),
      dir: readSettingsFocusAttr(active, 'data-dir', 'dir')
    };
    if (retentionField || learningField) {
      if (retentionField) spec.retentionField = retentionField;
      if (learningField) spec.learningField = learningField;
      const curVal = String(active.value ?? '');
      const committedVal = readSettingsFocusAttr(active, 'data-committed-value', 'committedValue');
      if (committedVal !== '' && curVal !== committedVal) {
        spec.retentionValue = curVal;
        if (typeof active.selectionStart === 'number' && Number.isFinite(active.selectionStart)) {
          spec.selectionStart = active.selectionStart;
        }
        if (typeof active.selectionEnd === 'number' && Number.isFinite(active.selectionEnd)) {
          spec.selectionEnd = active.selectionEnd;
        }
      }
    }
    if (!spec.id && !spec.action && !spec.retentionField && !spec.learningField) return null;
    return spec;
  }

  function restoreSettingsFocus(host, spec) {
    if (!host || !spec || typeof host.querySelector !== 'function') return;
    let nextFocus = null;
    if (spec.id) {
      nextFocus = host.querySelector(`[id="${cssAttrEscape(spec.id)}"]`);
      if (!nextFocus) {
        const byId = el(spec.id);
        if (byId && (typeof host.contains !== 'function' || host.contains(byId))) {
          nextFocus = byId;
        }
      }
    }
    if (!nextFocus && spec.retentionField) {
      nextFocus = host.querySelector(`[data-settings-retention-field="${cssAttrEscape(spec.retentionField)}"]`);
    }
    if (!nextFocus && spec.learningField) {
      nextFocus = host.querySelector(`[data-settings-learning-field="${cssAttrEscape(spec.learningField)}"]`);
    }
    if (!nextFocus && spec.action) {
      let sel = `[data-action="${cssAttrEscape(spec.action)}"]`;
      for (const k of ['field', 'val', 'slot', 'theme', 'section', 'dir']) {
        if (spec[k]) {
          sel += `[data-${k}="${cssAttrEscape(spec[k])}"]`;
        }
      }
      nextFocus = host.querySelector(sel);
    }
    if (nextFocus) {
      const nextRetentionField = readSettingsFocusAttr(nextFocus, 'data-settings-retention-field', 'settingsRetentionField');
      const nextLearningField = readSettingsFocusAttr(nextFocus, 'data-settings-learning-field', 'settingsLearningField');
      const matchesNumericField = Boolean(
        (nextRetentionField && (!spec.retentionField || nextRetentionField === spec.retentionField)) ||
        (nextLearningField && (!spec.learningField || nextLearningField === spec.learningField))
      );
      if (
        spec.retentionValue !== undefined &&
        String(nextFocus.tagName || '').toUpperCase() === 'INPUT' &&
        matchesNumericField
      ) {
        nextFocus.value = spec.retentionValue;
      }
      if (typeof nextFocus.focus === 'function') {
        try {
          nextFocus.focus({ preventScroll: true });
        } catch (_) {
          nextFocus.focus();
        }
      }
      if (
        spec.retentionValue !== undefined &&
        typeof nextFocus.setSelectionRange === 'function' &&
        typeof spec.selectionStart === 'number' &&
        typeof spec.selectionEnd === 'number'
      ) {
        try {
          nextFocus.setSelectionRange(spec.selectionStart, spec.selectionEnd);
        } catch (_) {
          // Ignore InvalidStateError on input[type="number"] in browsers that reject setSelectionRange.
        }
      }
    }
  }

  function renderConcurrencyRow(field, title, desc, rawOverride, defaultVal, minVal, maxVal) {
    const rawNum = Number(rawOverride);
    const rawVal = Number.isFinite(rawNum) && rawNum > 0 ? Math.trunc(rawNum) : 0;
    const defNum = Number(defaultVal);
    const defVal = Number.isFinite(defNum) && defNum > 0 ? Math.trunc(defNum) : minVal;
    const eff = rawVal > 0 ? rawVal : defVal;
    const overridden = rawVal > 0;
    const defaultHint = tr('settings.concurrency.default_hint', 'Default: {val}', '既定: {val}', { val: defVal });
    const provenanceText = overridden
      ? `${tr('settings.concurrency.overridden', 'Overridden', '上書き中')} · ${defaultHint}`
      : defaultHint;
    const decLabel = `${tr('settings.concurrency.decrease', 'Decrease', '減らす')} ${title}`;
    const incLabel = `${tr('settings.concurrency.increase', 'Increase', '増やす')} ${title}`;
    const resetBtnHTML = overridden
      ? `<button type="button" class="btn ghost sm" data-action="settings-reset-concurrency" data-field="${esc(field)}" title="${esc(tr('settings.slot.reset_slot', 'Reset to default', '既定に戻す'))}">${esc(tr('settings.slot.reset_short', 'Reset', 'リセット'))}</button>`
      : '';
    return `<div class="setting-row" data-concurrency-row="${esc(field)}">
      <div class="setting-meta">
        <div class="setting-title">${esc(title)}</div>
        <div class="setting-desc">${esc(desc)}</div>
        <div class="setting-provenance">${esc(provenanceText)}</div>
      </div>
      <div class="setting-ctrl">
        <div class="num-stepper" role="group" aria-label="${esc(title)}">
          <button type="button" class="num-stepper-btn" data-action="settings-step-concurrency" data-field="${esc(field)}" data-dir="-1" data-min="${minVal}" data-max="${maxVal}" data-eff="${eff}" aria-label="${esc(decLabel)}"${eff <= minVal ? ' disabled' : ''}>−</button>
          <span class="num-stepper-val tabular">${eff}</span>
          <button type="button" class="num-stepper-btn" data-action="settings-step-concurrency" data-field="${esc(field)}" data-dir="1" data-min="${minVal}" data-max="${maxVal}" data-eff="${eff}" aria-label="${esc(incLabel)}"${eff >= maxVal ? ' disabled' : ''}>+</button>
        </div>
        ${resetBtnHTML}
      </div>
    </div>`;
  }

  function formatRetentionDuration(hours) {
    const h = Math.trunc(Number(hours) || 0);
    if (h <= 0) {
      return tr('settings.retention.off', 'Off', 'オフ');
    }
    if (h < 24) {
      return tr('settings.retention.duration_hours', '{h}h', '{h}時間', { h });
    }
    const d = Math.floor(h / 24);
    const rem = h % 24;
    if (rem === 0) {
      return tr('settings.retention.duration_days', '{h}h ({d}d)', '{h}時間 ({d}日)', { h, d });
    }
    return tr('settings.retention.duration_days_hours', '{h}h ({d}d {rem}h)', '{h}時間 ({d}日{rem}時間)', { h, d, rem });
  }

  function renderRetentionRow(field, title, desc, rawOverride, defaultVal, minVal, maxVal, allowZero) {
    const rawNum = Number(rawOverride);
    const rawVal = Number.isFinite(rawNum) && rawNum > 0 ? Math.trunc(rawNum) : 0;
    const defNum = Number(defaultVal);
    const defVal = Number.isFinite(defNum) && (allowZero ? defNum >= 0 : defNum > 0)
      ? Math.trunc(defNum)
      : (allowZero ? 0 : minVal);
    const eff = rawVal > 0 ? rawVal : defVal;
    const overridden = rawVal > 0;
    const defaultHint = tr('settings.retention.default_hint', 'Default: {val}', '既定: {val}', {
      val: formatRetentionDuration(defVal)
    });
    const provenanceText = overridden
      ? `${tr('settings.retention.overridden', 'Overridden', '上書き中')}: ${formatRetentionDuration(eff)} · ${defaultHint}`
      : defaultHint;
    const unitLabel = tr('settings.retention.unit_hours', 'h', '時間');
    const resetBtnHTML = overridden
      ? `<button type="button" class="btn ghost sm" data-action="settings-reset-retention" data-field="${esc(field)}" title="${esc(tr('settings.slot.reset_slot', 'Reset to default', '既定に戻す'))}">${esc(tr('settings.slot.reset_short', 'Reset', 'リセット'))}</button>`
      : '';
    return `<div class="setting-row" data-retention-row="${esc(field)}">
      <div class="setting-meta">
        <div class="setting-title">${esc(title)}</div>
        <div class="setting-desc">${esc(desc)}</div>
        <div class="setting-provenance">${esc(provenanceText)}</div>
      </div>
      <div class="setting-ctrl settings-retention-ctrl">
        <input type="number" id="settings-retention-${esc(field)}" class="field-input tabular settings-hours-input" min="${minVal}" max="${maxVal}" step="1" inputmode="numeric" data-settings-retention-field="${esc(field)}" data-min="${minVal}" data-max="${maxVal}" data-allow-zero="${allowZero ? '1' : '0'}" data-committed-value="${eff}" value="${eff}" aria-label="${esc(title)}" />
        <span class="settings-unit">${esc(unitLabel)}</span>
        ${resetBtnHTML}
      </div>
    </div>`;
  }

  function renderSettingsLearningGroup(s) {
    const autoAdj = typeof s.auto_adjudicate === 'boolean' ? s.auto_adjudicate : true;
    const autoMacro = typeof s.auto_macro_synthesis === 'boolean' ? s.auto_macro_synthesis : true;
    const rawPrune = Number(s.prune_idle_epochs || 0);
    const pruneVal = Number.isInteger(rawPrune) && (rawPrune === 0 || (rawPrune >= 10 && rawPrune <= 1000)) ? rawPrune : 0;
    const pruneOverridden = pruneVal > 0;
    const pruneTitle = tr('settings.learning.prune_idle_epochs.label', 'Idle epoch prune threshold', 'アイドル知識の整理しきい値 (エポック)');
    const pruneDesc = tr('settings.learning.prune_idle_epochs.desc', 'Archive unused unpinned knowledge after this many idle epochs (0 inherits daemon default; 10–1000).', '未使用かつ未固定のナレッジを自動アーカイブするまでのアイドルエポック数（0 でデーモン既定値を継承、10〜1000）。');
    const pruneProvenance = pruneOverridden
      ? tr('settings.learning.prune_idle_epochs.overridden', 'Overridden: {val} epochs · 0 = inherit daemon default', '上書き中: {val} エポック · 0 = デーモン既定値を継承', { val: pruneVal })
      : tr('settings.learning.prune_idle_epochs.inherit', 'Daemon default (inherit)', 'デーモン既定値を継承');
    const decLabel = `${tr('settings.concurrency.decrease', 'Decrease', '減らす')} ${pruneTitle}`;
    const incLabel = `${tr('settings.concurrency.increase', 'Increase', '増やす')} ${pruneTitle}`;
    const unitLabel = tr('settings.learning.prune_idle_epochs.unit', 'epochs', 'エポック');
    const resetPruneBtnHTML = pruneOverridden
      ? `<button type="button" class="btn ghost sm" data-action="settings-reset-prune-epochs" title="${esc(tr('settings.slot.reset_slot', 'Reset to default', '既定に戻す'))}">${esc(tr('settings.slot.reset_short', 'Reset', 'リセット'))}</button>`
      : '';

    return `<div class="setting-desc">${esc(tr('settings.learning.group_title', 'Knowledge & Autonomous Learning', 'ナレッジと自律学習'))}</div>
      <div class="settings-group" id="settings-learning-group" data-settings-group="learning">
        <div class="setting-row" data-learning-row="auto_adjudicate">
          <div class="setting-meta">
            <div class="setting-title">${esc(tr('settings.learning.auto_adjudicate.label', 'Auto-adjudicate proposals', '提案の自動審査・適用'))}</div>
            <div class="setting-desc">${esc(tr('settings.learning.auto_adjudicate.desc', 'Let the reviewer critic automatically approve or reject pending knowledge proposals during consolidation.', '統合処理中にレビュー批評モデルが未審査のナレッジ提案を自動で承認・却下できるようにします。'))}</div>
          </div>
          <div class="setting-ctrl">
            <button type="button" class="switch-btn${autoAdj ? ' is-on' : ''}" role="switch" aria-checked="${autoAdj ? 'true' : 'false'}" aria-label="${esc(tr('settings.learning.auto_adjudicate.label', 'Auto-adjudicate proposals', '提案の自動審査・適用'))}" data-action="settings-toggle-learning" data-field="auto_adjudicate"><span class="switch-thumb"></span></button>
          </div>
        </div>
        <div class="setting-row" data-learning-row="auto_macro_synthesis">
          <div class="setting-meta">
            <div class="setting-title">${esc(tr('settings.learning.auto_macro_synthesis.label', 'Auto-synthesize tool macros', 'ツールマクロの自動合成'))}</div>
            <div class="setting-desc">${esc(tr('settings.learning.auto_macro_synthesis.desc', 'Automatically mine recurring command sequences into reusable auto-* tool macros during consolidation.', '統合処理中に繰り返し実行されるコマンド列を抽出し、再利用可能な auto-* マクロを自動合成します。'))}</div>
          </div>
          <div class="setting-ctrl">
            <button type="button" class="switch-btn${autoMacro ? ' is-on' : ''}" role="switch" aria-checked="${autoMacro ? 'true' : 'false'}" aria-label="${esc(tr('settings.learning.auto_macro_synthesis.label', 'Auto-synthesize tool macros', 'ツールマクロの自動合成'))}" data-action="settings-toggle-learning" data-field="auto_macro_synthesis"><span class="switch-thumb"></span></button>
          </div>
        </div>
        <div class="setting-row" data-learning-row="prune_idle_epochs">
          <div class="setting-meta">
            <div class="setting-title">${esc(pruneTitle)}</div>
            <div class="setting-desc">${esc(pruneDesc)}</div>
            <div class="setting-provenance">${esc(pruneProvenance)}</div>
          </div>
          <div class="setting-ctrl settings-retention-ctrl">
            <div class="num-stepper" role="group" aria-label="${esc(pruneTitle)}">
              <button type="button" class="num-stepper-btn" data-action="settings-step-prune-epochs" data-dir="-1" data-cur="${pruneVal}" aria-label="${esc(decLabel)}"${pruneVal <= 0 ? ' disabled' : ''}>−</button>
              <input type="number" id="settings-learning-prune-idle-epochs" class="field-input tabular settings-hours-input" min="0" max="1000" step="1" inputmode="numeric" data-settings-learning-field="prune_idle_epochs" data-committed-value="${pruneVal}" value="${pruneVal}" aria-label="${esc(pruneTitle)}" />
              <button type="button" class="num-stepper-btn" data-action="settings-step-prune-epochs" data-dir="1" data-cur="${pruneVal}" aria-label="${esc(incLabel)}"${pruneVal >= 1000 ? ' disabled' : ''}>+</button>
            </div>
            <span class="settings-unit">${esc(unitLabel)}</span>
            ${resetPruneBtnHTML}
          </div>
        </div>
      </div>`;
  }

  function formatQuotaBucketUSD(val) {
    const n = Number(val || 0);
    if (!Number.isFinite(n) || n <= 0) return '$0.00';
    return n < 0.01 ? `$${n.toFixed(4)}` : `$${n.toFixed(2)}`;
  }

  function renderSettingsQuotaBucketsGroup() {
    const buckets = (Array.isArray(state.quotaBuckets) && state.quotaBuckets.length > 0)
      ? state.quotaBuckets
      : ((state.settingsPayload && Array.isArray(state.settingsPayload.quota_buckets)) ? state.settingsPayload.quota_buckets : []);
    const groupTitle = tr('settings.quota_buckets.group_title', 'Quota Buckets', 'クォータバケット');
    if (buckets.length === 0) {
      return `<div class="setting-desc">${esc(groupTitle)}</div>
        <div class="settings-group" id="settings-quota-buckets-group" data-settings-group="quota-buckets">
          <div class="setting-row">
            <div class="setting-meta">
              <div class="setting-desc">${esc(tr('settings.quota_buckets.empty', 'No quota bucket telemetry available.', 'クォータバケットの計測データはまだありません。'))}</div>
            </div>
          </div>
        </div>`;
    }

    const rowsHTML = buckets.map((b) => {
      if (!b || typeof b !== 'object') return '';
      const bucketName = String(b.bucket || 'default');
      const mode = String(b.mode || 'budget_rate');
      const allowed = b.allowed !== false;
      const warn = Boolean(b.quota_warning);
      const statusCls = !allowed ? 'ops-badge-red' : (warn ? 'ops-badge-yellow' : 'ops-badge-green');
      const statusLabel = !allowed
        ? tr('settings.quota_buckets.blocked', 'Exhausted', '上限到達')
        : (warn ? tr('settings.quota_buckets.warning', 'Warning', '警告') : tr('settings.quota_buckets.ok', 'Healthy', '正常'));
      const softTag = b.soft_daily_limit
        ? `<span class="ops-badge ops-badge-blue">${esc(tr('settings.quota_buckets.soft_fallback', 'soft-fallback', 'ソフトフォールバック'))}</span>`
        : '';

      const dailyUsed = Number(b.daily_used_usd || 0);
      const dailyLimit = Number(b.daily_limit_usd || 0);
      const dailyText = dailyLimit > 0
        ? `${formatQuotaBucketUSD(dailyUsed)} / ${formatQuotaBucketUSD(dailyLimit)}`
        : `${formatQuotaBucketUSD(dailyUsed)} / ∞`;

      const rollUsed = Number(b.rolling_24h_used_usd || 0);
      const rollLimit = Number(b.rolling_24h_limit_usd || 0);
      const rollText = rollLimit > 0
        ? `${formatQuotaBucketUSD(rollUsed)} / ${formatQuotaBucketUSD(rollLimit)}`
        : `${formatQuotaBucketUSD(rollUsed)} / ∞`;

      const monthUsed = Number(b.monthly_used_usd || 0);
      const monthLimit = Number(b.monthly_limit_usd || 0);
      const monthText = monthLimit > 0
        ? `${formatQuotaBucketUSD(monthUsed)} / ${formatQuotaBucketUSD(monthLimit)}`
        : `${formatQuotaBucketUSD(monthUsed)} / ∞`;

      const rawCache = Number(b.cache_hit_ratio_24h || 0);
      const cachePct = (Number.isFinite(rawCache) && rawCache > 0)
        ? `${Math.round(Math.max(0, Math.min(1, rawCache)) * 100)}%`
        : '0%';

      const fbEngine = String(b.fallback_engine || '').trim();
      const fbModel = String(b.fallback_model || '').trim();
      const fbEffort = String(b.fallback_effort || '').trim();
      let fbLabel = '';
      if (fbEngine && fbModel) {
        fbLabel = `${fbEngine}/${fbModel}${fbEffort ? ' · ' + fbEffort : ''}`;
      } else if (fbModel || fbEngine) {
        fbLabel = `${fbModel || fbEngine}${fbEffort ? ' · ' + fbEffort : ''}`;
      }
      const fbHTML = fbLabel
        ? `<div class="setting-provenance mono">${esc(tr('settings.quota_buckets.fallback', 'Fallback', 'フォールバック'))}: ${esc(fbLabel)}</div>`
        : '';
      const reasonHTML = b.reason
        ? `<div class="setting-desc">${esc(String(b.reason))}</div>`
        : '';

      return `<div class="setting-row is-stacked quota-bucket-row" data-quota-bucket="${esc(bucketName)}">
        <div class="surface-row-top">
          <div class="setting-title">
            <span class="mono">${esc(bucketName)}</span>
            <span class="ops-badge ops-badge-neutral">${esc(mode)}</span>
            <span class="ops-badge ${statusCls}">${esc(statusLabel)}</span>
            ${softTag}
          </div>
          <span class="ops-badge ops-badge-aqua tabular">${esc(tr('settings.quota_buckets.cache_24h', '24h Cache', '24hキャッシュ'))}: ${esc(cachePct)}</span>
        </div>
        <div class="settings-sys-grid quota-bucket-metrics">
          <div class="settings-sys-item">
            <span class="settings-sys-label">${esc(tr('settings.quota_buckets.daily', 'Daily spend', '日次コスト'))}${b.soft_daily_limit ? ' · soft-fallback' : ''}</span>
            <span class="settings-sys-val tabular">${esc(dailyText)}</span>
          </div>
          <div class="settings-sys-item">
            <span class="settings-sys-label">${esc(tr('settings.quota_buckets.rolling_24h', 'Rolling 24h', '24時間移動枠'))}</span>
            <span class="settings-sys-val tabular">${esc(rollText)}</span>
          </div>
          <div class="settings-sys-item">
            <span class="settings-sys-label">${esc(tr('settings.quota_buckets.monthly', 'Monthly cycle', '月次サイクル'))}</span>
            <span class="settings-sys-val tabular">${esc(monthText)}</span>
          </div>
          <div class="settings-sys-item">
            <span class="settings-sys-label">${esc(tr('settings.quota_buckets.cache_hit', '24h cache hit', '24hキャッシュ率'))}</span>
            <span class="settings-sys-val tabular">${esc(cachePct)}</span>
          </div>
        </div>
        ${fbHTML}
        ${reasonHTML}
      </div>`;
    }).filter(Boolean).join('');

    return `<div class="setting-desc">${esc(groupTitle)}</div>
      <div class="settings-group" id="settings-quota-buckets-group" data-settings-group="quota-buckets">
        ${rowsHTML}
      </div>`;
  }

  function renderSegmentedGroup(field, currentVal, options, ariaLabel) {
    const buttons = options.map((opt) => {
      const active = currentVal === opt.value;
      return `<button type="button" class="seg-btn${active ? ' active' : ''}" role="radio" aria-checked="${active ? 'true' : 'false'}" data-action="settings-set-field" data-field="${esc(field)}" data-val="${esc(opt.value)}">${esc(opt.label)}</button>`;
    }).join('');
    return `<div class="seg-group" role="radiogroup" aria-label="${esc(ariaLabel)}">${buttons}</div>`;
  }

  function renderSettingsModelRow(slotName, slotObj) {
    const titleKey = `settings.slot.${slotName}.title`;
    const descKey = `settings.slot.${slotName}.desc`;
    const s = state.settings || {};
    const localOv = (s.feature_models && s.feature_models[slotName]) || null;

    let base = {};
    let eff = {};
    let overridden = false;
    let staleReason = '';

    if (slotObj && typeof slotObj === 'object') {
      base = slotObj.baseline || {};
      eff = slotObj.effective || base;
      overridden = Boolean(slotObj.overridden);
      staleReason = String(slotObj.stale_reason || '').trim();
    } else if (localOv && localOv.model) {
      eff = {
        engine_id: localOv.engine || '',
        model_id: localOv.model || '',
        display_name: localOv.model || '',
        effort: localOv.effort || ''
      };
      overridden = true;
    } else {
      eff = {
        engine_id: '',
        model_id: '',
        display_name: tr('settings.loading', 'Loading…', '読み込み中…'),
        effort: ''
      };
    }

    const choice = findSettingsModelChoice(eff.model_id, eff.engine_id);
    const effDisplay = eff.display_name || (choice && choice.display_name) || eff.model_id || tr('settings.slot.use_config_default', 'Config default', '設定ファイルの既定値');
    const efforts = (choice && Array.isArray(choice.efforts)) ? choice.efforts : [];
    const effEffort = efforts.length > 0
      ? (typeof AceLab.resolveEffortForModel === 'function' ? AceLab.resolveEffortForModel(choice, eff.effort || '') : (eff.effort || efforts[0]))
      : '';
    const effEffortLabel = effEffort
      ? (typeof AceLab.formatEffortLabel === 'function' ? (AceLab.formatEffortLabel(effEffort) || effEffort) : effEffort)
      : '';

    const baseName = base.display_name || base.model_id || '—';
    const baseEffortRaw = base.effort ? String(base.effort).trim() : '';
    const baseEffortFmt = baseEffortRaw
      ? (typeof AceLab.formatEffortLabel === 'function' ? (AceLab.formatEffortLabel(baseEffortRaw) || baseEffortRaw) : baseEffortRaw)
      : '';
    const baseSummary = baseEffortFmt ? `${baseName} · ${baseEffortFmt}` : baseName;
    const provenanceText = overridden
      ? `${tr('settings.slot.override_badge', 'Overridden', '上書き中')} · ${tr('settings.slot.default_prefix', 'Default: {val}', '既定: {val}', { val: baseSummary })}`
      : tr('settings.slot.default_prefix', 'Default: {val}', '既定: {val}', { val: baseSummary });
    const stalePillHTML = staleReason
      ? `<span class="settings-stale-pill" title="${esc(staleReason)}">${esc(tr('settings.slot.stale_badge', 'Stale override', '無効な上書き'))}: ${esc(staleReason)}</span>`
      : '';

    const effortBtnHTML = efforts.length > 0
      ? `<button type="button" class="status-pill-btn effort-pill-btn" data-action="settings-open-effort" data-slot="${esc(slotName)}" aria-haspopup="menu" aria-expanded="false" aria-label="${esc(tr('settings.slot.effort_label', 'Reasoning effort', '推論強度'))}"><span>${esc(effEffortLabel)}</span>${ico('chevron-down', 12)}</button>`
      : '';
    const resetBtnHTML = overridden
      ? `<button type="button" class="btn ghost sm" data-action="settings-reset-slot" data-slot="${esc(slotName)}" title="${esc(tr('settings.slot.reset_slot', 'Reset to default', '既定に戻す'))}">${esc(tr('settings.slot.reset_short', 'Reset', 'リセット'))}</button>`
      : '';

    return `<div class="setting-row" data-slot-row="${esc(slotName)}">
      <div class="setting-meta">
        <div class="setting-title"><span>${esc(tr(titleKey, slotName, slotName))}</span>${stalePillHTML}</div>
        <div class="setting-desc">${esc(tr(descKey, '', ''))}</div>
        <div class="setting-provenance">${esc(provenanceText)}</div>
      </div>
      <div class="setting-ctrl">
        <button type="button" class="settings-picker-btn" data-action="settings-open-model" data-slot="${esc(slotName)}" aria-haspopup="menu" aria-expanded="false" aria-label="${esc(tr('settings.slot.model_label', 'Model', 'モデル'))}">
          <span class="settings-picker-btn-label">${esc(effDisplay)}</span>
          ${ico('chevron-down', 12)}
        </button>
        ${effortBtnHTML}
        ${resetBtnHTML}
      </div>
    </div>`;
  }

  function renderSettingsBehaviorSection(s) {
    const defaultModeCtrl = renderSegmentedGroup('default_mode', s.default_mode || 'act', [
      { value: 'ask_plan', label: tr('settings.default_mode.ask_plan', 'Ask', 'Ask') },
      { value: 'act', label: tr('settings.default_mode.act', 'Act', 'Act') }
    ], tr('settings.default_mode.label', 'Default session mode', '新規セッションの既定モード'));

    const sendKeyCtrl = renderSegmentedGroup('send_key', s.send_key || 'enter', [
      { value: 'enter', label: tr('settings.send_key.enter_short', 'Enter', 'Enter') },
      { value: 'ctrl_enter', label: tr('settings.send_key.ctrl_enter_short', 'Ctrl+Enter', 'Ctrl+Enter') }
    ], tr('settings.send_key.label', 'Send shortcut', '送信ショートカット'));

    const thinkingCtrl = renderSegmentedGroup('thinking_display', s.thinking_display || 'collapse_on_reply', [
      { value: 'collapse_on_reply', label: tr('settings.thinking_display.collapse_on_reply', 'Collapse on reply', '応答完了で折りたたむ') },
      { value: 'always_expanded', label: tr('settings.thinking_display.always_expanded', 'Always expanded', '常に展開') },
      { value: 'always_collapsed', label: tr('settings.thinking_display.always_collapsed', 'Always collapsed', '常に折りたたむ') }
    ], tr('settings.thinking_display.label', 'Reasoning trace display', '思考トレースの表示'));

    const notifPerm = browserNotificationPermission();
    const notifPermTone = notifPerm === 'granted'
      ? 'green'
      : (notifPerm === 'denied' ? 'red' : (notifPerm === 'unavailable' ? 'yellow' : 'neutral'));
    const notifBrowserOn = Boolean(s.notify_browser) && notifPerm === 'granted';

    return `<section class="settings-section" id="settings-sec-behavior" aria-labelledby="settings-sec-behavior-heading">
      <div class="settings-section-head">
        <span class="settings-section-head-left">${ico('sliders', 14)}<span id="settings-sec-behavior-heading">${esc(tr('settings.section.behavior_title', 'Behavior & Notifications', 'チャットと動作'))}</span></span>
      </div>
      <div class="settings-group">
        <div class="setting-row">
          <div class="setting-meta">
            <div class="setting-title">${esc(tr('settings.default_mode.label', 'Default execution mode', '新規セッションの既定モード'))}</div>
            <div class="setting-desc">${esc(tr('settings.default_mode.desc', 'Initial Ask or Act mode for newly created drafts.', '新しい下書き作成時の Ask / Act モード既定値。'))}</div>
          </div>
          <div class="setting-ctrl">${defaultModeCtrl}</div>
        </div>
        <div class="setting-row">
          <div class="setting-meta">
            <div class="setting-title">${esc(tr('settings.default_unattended.label', 'Default Unattended mode', '既定で Unattended Auto を有効化'))}</div>
            <div class="setting-desc">${esc(tr('settings.default_unattended.desc', 'Enable autonomous reversible decisions on new sessions automatically.', '新規セッション作成時に可逆な自律判断を自動で有効にします。'))}</div>
          </div>
          <div class="setting-ctrl">
            <button type="button" class="switch-btn${s.default_unattended ? ' is-on' : ''}" role="switch" aria-checked="${s.default_unattended ? 'true' : 'false'}" aria-label="${esc(tr('settings.default_unattended.label', 'Default Unattended mode', '既定で Unattended Auto を有効化'))}" data-action="settings-toggle-field" data-field="default_unattended"><span class="switch-thumb"></span></button>
          </div>
        </div>
        <div class="setting-row">
          <div class="setting-meta">
            <div class="setting-title">${esc(tr('settings.send_key.label', 'Send message shortcut', '送信ショートカット'))}</div>
            <div class="setting-desc">${esc(tr('settings.send_key.desc', 'Keyboard shortcut to submit messages in the desktop composer.', 'デスクトップ入力欄でメッセージを送信するキー操作。'))}</div>
          </div>
          <div class="setting-ctrl">${sendKeyCtrl}</div>
        </div>
        <div class="setting-row">
          <div class="setting-meta">
            <div class="setting-title">${esc(tr('settings.thinking_display.label', 'Thinking trace display', '思考トレースの表示'))}</div>
            <div class="setting-desc">${esc(tr('settings.thinking_display.desc', 'Control how model thinking blocks expand or collapse.', 'モデルの思考ブロックの開閉動作を設定します。'))}</div>
          </div>
          <div class="setting-ctrl">${thinkingCtrl}</div>
        </div>
        <div class="setting-row">
          <div class="setting-meta">
            <div class="setting-title">${esc(tr('settings.hide_flow_sessions.label', 'Hide flow worker sessions', 'フローワーカーセッションを非表示'))}</div>
            <div class="setting-desc">${esc(tr('settings.hide_flow_sessions.desc', 'Keep Flow-spawned worker sessions out of the main sidebar list.', 'フローから起動されたワーカーセッションをサイドバー一覧から隠します。'))}</div>
          </div>
          <div class="setting-ctrl">
            <button type="button" class="switch-btn${s.hide_flow_sessions ? ' is-on' : ''}" role="switch" aria-checked="${s.hide_flow_sessions ? 'true' : 'false'}" aria-label="${esc(tr('settings.hide_flow_sessions.label', 'Hide flow worker sessions', 'フローワーカーセッションを非表示'))}" data-action="settings-toggle-field" data-field="hide_flow_sessions"><span class="switch-thumb"></span></button>
          </div>
        </div>
        <div class="setting-row">
          <div class="setting-meta">
            <div class="setting-title">
              <span>${esc(tr('settings.notify_browser.label', 'Browser notifications', 'ブラウザ通知'))}</span>
              <span class="ops-badge ops-badge-${notifPermTone}">${esc(tr(`settings.perm.${notifPerm}`, notifPerm, notifPerm))}</span>
            </div>
            <div class="setting-desc">${esc(tr('settings.notify_browser.desc', 'Show desktop notifications for handoff cards and completed turns.', 'ハンドオフやターン完了時にデスクトップ通知を表示します。'))}</div>
          </div>
          <div class="setting-ctrl">
            <button type="button" class="btn ghost sm" data-action="settings-test-notify">${esc(tr('settings.notify_test_short', 'Test', 'テスト'))}</button>
            <button type="button" class="switch-btn${notifBrowserOn ? ' is-on' : ''}" role="switch" aria-checked="${notifBrowserOn ? 'true' : 'false'}" aria-label="${esc(tr('settings.notify_browser.label', 'Browser notifications', 'ブラウザ通知'))}" data-action="settings-toggle-notify-browser"><span class="switch-thumb"></span></button>
          </div>
        </div>
        <div class="setting-row">
          <div class="setting-meta">
            <div class="setting-title">${esc(tr('settings.notify_sound.label', 'Notification sound', '通知チャイム'))}</div>
            <div class="setting-desc">${esc(tr('settings.notify_sound.desc', 'Play a subtle chime when attention is needed.', '要対応イベント時に控えめなチャイム音を鳴らします。'))}</div>
          </div>
          <div class="setting-ctrl">
            <button type="button" class="btn ghost sm" data-action="settings-test-sound">${esc(tr('settings.notify_test_short', 'Test', 'テスト'))}</button>
            <button type="button" class="switch-btn${s.notify_sound ? ' is-on' : ''}" role="switch" aria-checked="${s.notify_sound ? 'true' : 'false'}" aria-label="${esc(tr('settings.notify_sound.label', 'Notification sound', '通知チャイム'))}" data-action="settings-toggle-field" data-field="notify_sound"><span class="switch-thumb"></span></button>
          </div>
        </div>
      </div>
    </section>`;
  }

  function renderSettingsView() {
    const host = el('settings-host');
    if (!host) return;
    const existingShell = typeof host.querySelector === 'function' ? host.querySelector('.settings-shell') : null;
    const existingNav = typeof host.querySelector === 'function' ? host.querySelector('.settings-nav') : null;
    const existingPane = typeof host.querySelector === 'function' ? host.querySelector('.settings-pane') : null;
    const existingContent = typeof host.querySelector === 'function' ? host.querySelector('.settings-content') : null;
    const prevPaneScrollTop = existingPane ? Number(existingPane.scrollTop || 0) : 0;
    const prevNavScrollTop = existingNav ? Number(existingNav.scrollTop || 0) : 0;
    const prevNavScrollLeft = existingNav ? Number(existingNav.scrollLeft || 0) : 0;
    const focusSpec = captureSettingsFocus(host);

    const s = state.settings || AceLab.DEFAULT_USER_SETTINGS || {};
    const activeSec = state.settingsSection || 'models';

    let saveCls = '';
    let saveText = '';
    if (state.settingsSaveState === 'saving') {
      saveCls = 'is-saving';
      saveText = tr('settings.status.saving', 'Saving…', '保存中…');
    } else if (state.settingsSaveState === 'saved') {
      saveCls = 'is-saved';
      saveText = tr('settings.status.saved', 'Saved', '保存済み');
    } else if (state.settingsSaveState === 'error') {
      saveCls = 'is-error';
      saveText = tr('settings.status.error', 'Save failed', '保存に失敗しました');
    }

    const errorBannerHTML = state.settingsSaveState === 'error'
      ? `<div class="settings-error-banner" role="alert">
          <span>${esc(state.settingsError || tr('settings.status.error', 'Save failed', '保存に失敗しました'))}</span>
          <button type="button" class="btn soft-red sm" data-action="settings-retry-save">${esc(tr('settings.status.retry', 'Retry', '再試行'))}</button>
        </div>`
      : '';

    const navHTML = SETTINGS_SECTIONS.map((sec) => {
      const isActive = activeSec === sec.id;
      return `<button type="button" class="settings-nav-btn${isActive ? ' active' : ''}" data-action="settings-nav" data-section="${esc(sec.id)}" aria-current="${isActive ? 'true' : 'false'}">
        ${ico(sec.icon, 16)}
        <span>${esc(tr(sec.labelKey, sec.id, sec.id))}</span>
      </button>`;
    }).join('');

    const payloadSlots = state.settingsPayload && Array.isArray(state.settingsPayload.feature_slots)
      ? state.settingsPayload.feature_slots
      : [];
    const slotMap = Object.create(null);
    for (const item of payloadSlots) {
      if (item && item.slot) slotMap[item.slot] = item;
    }
    const modelRowsHTML = FEATURE_SLOT_ORDER.map((slotName) =>
      renderSettingsModelRow(slotName, slotMap[slotName] || null)
    ).join('');

    const themeSwatchesHTML = THEME_SWATCHES.map((theme) => {
      const checked = s.theme === theme.id;
      const dotsHTML = theme.colors.map((hex) =>
        `<span class="theme-swatch-chip" style="background:${hex};"></span>`
      ).join('');
      return `<button type="button" class="theme-swatch${checked ? ' active' : ''}" role="radio" aria-checked="${checked ? 'true' : 'false'}" data-action="settings-set-theme" data-theme="${esc(theme.id)}">
        <span class="theme-swatch-chips" aria-hidden="true">${dotsHTML}</span>
        <span class="theme-swatch-label">${esc(tr(`settings.theme.${theme.id}`, theme.id, theme.id))}</span>
      </button>`;
    }).join('');

    const fontScaleCtrl = renderSegmentedGroup('font_scale', s.font_scale || 'default', [
      { value: 'compact', label: tr('settings.font_scale.compact', 'Compact', 'コンパクト') },
      { value: 'default', label: tr('settings.font_scale.default', 'Default', '標準') },
      { value: 'comfortable', label: tr('settings.font_scale.comfortable', 'Comfortable', 'ゆったり') }
    ], tr('settings.font_scale.label', 'Font scale', '文字サイズ'));

    const uiLangCtrl = renderSegmentedGroup('ui_language', s.ui_language || 'auto', [
      { value: 'auto', label: tr('settings.ui_language.auto', 'Auto (Browser)', '自動 (ブラウザ設定)') },
      { value: 'en', label: tr('settings.ui_language.en', 'English', 'English') },
      { value: 'ja', label: tr('settings.ui_language.ja', '日本語', '日本語') }
    ], tr('settings.ui_language.label', 'Interface language', '表示言語'));

    const agentLangCtrl = renderSegmentedGroup('agent_language', s.agent_language || 'default', [
      { value: 'default', label: tr('settings.agent_language.default', 'Default (Model / Prompt)', '既定 (モデル・プロンプト任せ)') },
      { value: 'en', label: tr('settings.agent_language.en', 'English', '英語') },
      { value: 'ja', label: tr('settings.agent_language.ja', 'Japanese', '日本語') }
    ], tr('settings.agent_language.label', 'Agent response language', 'エージェントの応答言語'));

    const sys = (state.settingsPayload && state.settingsPayload.system_info) || null;
    const defWarm = (sys && typeof sys.default_max_warm_workers === 'number' && sys.default_max_warm_workers > 0)
      ? sys.default_max_warm_workers
      : 3;
    const defLight = (sys && typeof sys.default_light_concurrency === 'number' && sys.default_light_concurrency > 0)
      ? sys.default_light_concurrency
      : 4;
    const defHeavy = (sys && typeof sys.default_heavy_concurrency === 'number' && sys.default_heavy_concurrency > 0)
      ? sys.default_heavy_concurrency
      : 1;
    const concurrencyRowsHTML = [
      renderConcurrencyRow(
        'max_warm_workers',
        tr('settings.concurrency.max_warm.label', 'Max warm workers', '最大ウォームワーカー数'),
        tr('settings.concurrency.max_warm.desc', 'Maximum number of ACP agent workers kept warm in parallel (1–16).', '並列に常駐させる ACP ワーカーの最大数 (1〜16)。'),
        Number(s.max_warm_workers || 0),
        defWarm,
        1,
        16
      ),
      renderConcurrencyRow(
        'light_concurrency',
        tr('settings.concurrency.light.label', 'Light exec concurrency', '軽量実行の同時実行数'),
        tr('settings.concurrency.light.desc', 'Maximum parallel light-class verification and shell commands (1–16).', 'light クラスの検証・コマンドを同時に実行できる最大数 (1〜16)。'),
        Number(s.light_concurrency || 0),
        defLight,
        1,
        16
      ),
      renderConcurrencyRow(
        'heavy_concurrency',
        tr('settings.concurrency.heavy.label', 'Heavy exec concurrency', '重量実行の同時実行数'),
        tr('settings.concurrency.heavy.desc', 'Maximum parallel heavy builds and test suites (1–4).', 'heavy クラスのビルド・テストを同時に実行できる最大数 (1〜4)。'),
        Number(s.heavy_concurrency || 0),
        defHeavy,
        1,
        4
      )
    ].join('');

    const defFlowSessionRet = (sys && typeof sys.default_flow_session_retention_hours === 'number' && sys.default_flow_session_retention_hours > 0)
      ? Math.trunc(sys.default_flow_session_retention_hours)
      : 72;
    const defFlowNodeRet = (sys && typeof sys.default_flow_node_retention_hours === 'number' && sys.default_flow_node_retention_hours > 0)
      ? Math.trunc(sys.default_flow_node_retention_hours)
      : 168;
    const defFlowAutoDismiss = (sys && typeof sys.default_flow_node_auto_dismiss_hours === 'number' && sys.default_flow_node_auto_dismiss_hours > 0)
      ? Math.trunc(sys.default_flow_node_auto_dismiss_hours)
      : 24;
    const defSessionAutoArchive = (sys && typeof sys.default_session_auto_archive_hours === 'number' && sys.default_session_auto_archive_hours >= 0)
      ? Math.trunc(sys.default_session_auto_archive_hours)
      : 0;
    const retentionRowsHTML = [
      renderRetentionRow(
        'flow_session_retention_hours',
        tr('settings.retention.flow_session.label', 'Auto-delete flow worker sessions', 'フローワーカーセッションの自動削除'),
        tr('settings.retention.flow_session.desc', 'Delete finished flow worker sessions older than this duration (1–2160h).', '完了したフローワーカーセッションをこの時間経過後に自動削除します (1〜2160時間)。'),
        Number(s.flow_session_retention_hours || 0),
        defFlowSessionRet,
        1,
        2160,
        false
      ),
      renderRetentionRow(
        'flow_node_retention_hours',
        tr('settings.retention.flow_node.label', 'Auto-delete inactive flow nodes', '非アクティブなフローノードの自動削除'),
        tr('settings.retention.flow_node.desc', 'Prune inactive completed or failed flow nodes older than this duration (1–2160h).', '非アクティブな完了・失敗フローノードをこの時間経過後に自動削除します (1〜2160時間)。'),
        Number(s.flow_node_retention_hours || 0),
        defFlowNodeRet,
        1,
        2160,
        false
      ),
      renderRetentionRow(
        'flow_node_auto_dismiss_hours',
        tr('settings.retention.flow_auto_dismiss.label', 'Auto-dismiss failed/skipped flow nodes', '失敗・スキップ済みフローノードの自動確認'),
        tr('settings.retention.flow_auto_dismiss.desc', 'Automatically dismiss unresolved failed or skipped flow nodes after this duration (1–720h).', '未解決の失敗・スキップ済みフローノードをこの時間経過後に自動で確認済みにします (1〜720時間)。'),
        Number(s.flow_node_auto_dismiss_hours || 0),
        defFlowAutoDismiss,
        1,
        720,
        false
      ),
      renderRetentionRow(
        'session_auto_archive_hours',
        tr('settings.retention.session_auto_archive.label', 'Auto-archive idle chat sessions', 'アイドル状態のチャットセッションの自動アーカイブ'),
        tr('settings.retention.session_auto_archive.desc', 'Archive idle interactive chat sessions after this duration (0 disables, 1–8760h).', '操作のない対話チャットセッションをこの時間経過後に自動アーカイブします (0で無効、1〜8760時間)。'),
        Number(s.session_auto_archive_hours || 0),
        defSessionAutoArchive,
        0,
        8760,
        true
      )
    ].join('');

    const yesLabel = tr('settings.system.enabled', 'Enabled', '有効');
    const noLabel = tr('settings.system.disabled', 'Disabled', '無効');
    const attachedLabel = tr('settings.system.attached', 'Attached', '接続済み');
    const detachedLabel = tr('settings.system.not_attached', 'Not attached', '未接続');

    const sysItems = [
      {
        label: tr('settings.system.engines', 'Configured engines', '設定済みエンジン'),
        value: sys && typeof sys.engines_count === 'number' ? String(sys.engines_count) : '—'
      },
      {
        label: tr('settings.system.projects', 'Registered projects', '登録プロジェクト数'),
        value: sys && typeof sys.projects_count === 'number' ? String(sys.projects_count) : '—'
      },
      {
        label: tr('settings.system.quota_mode', 'Quota mode', 'クォータモード'),
        value: sys && sys.quota_mode ? String(sys.quota_mode) : '—'
      },
      {
        label: tr('settings.system.auth_enabled', 'Access token auth', 'トークン認証'),
        value: sys && typeof sys.auth_enabled === 'boolean' ? (sys.auth_enabled ? yesLabel : noLabel) : '—'
      },
      {
        label: tr('settings.system.archive_attached', 'Archive database', 'アーカイブ DB'),
        value: sys && typeof sys.archive_attached === 'boolean' ? (sys.archive_attached ? attachedLabel : detachedLabel) : '—'
      },
      {
        label: tr('settings.system.disallow_models', 'Disallowed model rules', '禁止モデルルール'),
        value: sys && typeof sys.disallow_models_count === 'number' ? String(sys.disallow_models_count) : '—'
      }
    ];
    const sysGridHTML = sysItems.map((item) => `<div class="settings-sys-item">
      <span class="settings-sys-label">${esc(item.label)}</span>
      <span class="settings-sys-val tabular">${esc(item.value)}</span>
    </div>`).join('');

    const resetArmed = Boolean(state.settingsResetArmedUntil && Date.now() < state.settingsResetArmedUntil);
    const resetAnnounce = resetArmed
      ? tr('settings.reset.armed_announce', 'Reset armed. Click Confirm reset within 3 seconds to reset all settings, or press Escape to cancel.', 'リセット確認待ちです。3秒以内に「リセットを確定」を押すと初期化されます。Escape でキャンセルできます。')
      : '';

    const navAriaLabel = tr('settings.nav_aria', 'Settings sections', '設定セクション');
    const contentInnerHTML = `
          <div class="settings-head">
            <div class="settings-title">${esc(tr('settings.title', 'Settings', '設定'))}</div>
            <span class="settings-save-status ${saveCls}" role="status" aria-live="polite">${esc(saveText)}</span>
          </div>
          ${errorBannerHTML}

          <section class="settings-section" id="settings-sec-models" aria-labelledby="settings-sec-models-heading">
            <div class="settings-section-head">
              <span class="settings-section-head-left">${ico('cpu', 14)}<span id="settings-sec-models-heading">${esc(tr('settings.section.models_title', 'Models & Features', 'モデルと機能'))}</span></span>
            </div>
            <div class="setting-desc">${esc(tr('settings.models_scope', 'Applies to new sessions, unsent drafts, and upcoming runs. Active sessions keep their current model.', '新しいセッション、未送信の下書き、次回以降の実行に適用されます。進行中のセッションは現在のモデルを維持します。'))}</div>
            <div class="settings-group">${modelRowsHTML}</div>
          </section>

          <section class="settings-section" id="settings-sec-appearance" aria-labelledby="settings-sec-appearance-heading">
            <div class="settings-section-head">
              <span class="settings-section-head-left">${ico('palette', 14)}<span id="settings-sec-appearance-heading">${esc(tr('settings.section.appearance_title', 'Appearance & Language', '外観と言語'))}</span></span>
            </div>
            <div class="settings-group">
              <div class="setting-row is-stacked">
                <div class="setting-meta">
                  <div class="setting-title">${esc(tr('settings.theme.label', 'Color theme', 'テーマ'))}</div>
                  <div class="setting-desc">${esc(tr('settings.theme.desc', 'Color palette applied across the entire workspace.', 'ワークスペース全体に適用されるカラーパレット。'))}</div>
                </div>
                <div class="theme-grid" role="radiogroup" aria-label="${esc(tr('settings.theme.label', 'Color theme', 'テーマ'))}">${themeSwatchesHTML}</div>
              </div>
              <div class="setting-row">
                <div class="setting-meta">
                  <div class="setting-title">${esc(tr('settings.font_scale.label', 'Font scale', '文字サイズ'))}</div>
                  <div class="setting-desc">${esc(tr('settings.font_scale.desc', 'Adjust interface text density.', 'UI の文字サイズと情報密度を調整します。'))}</div>
                </div>
                <div class="setting-ctrl">${fontScaleCtrl}</div>
              </div>
              <div class="setting-row">
                <div class="setting-meta">
                  <div class="setting-title">${esc(tr('settings.code_wrap.label', 'Wrap long code lines', '長いコード行を折り返す'))}</div>
                  <div class="setting-desc">${esc(tr('settings.code_wrap.desc', 'Soft-wrap long lines in code blocks and diffs instead of horizontal scrolling.', 'コードブロックや差分で横スクロールせずに長い行を折り返します。'))}</div>
                </div>
                <div class="setting-ctrl">
                  <button type="button" class="switch-btn${s.code_wrap ? ' is-on' : ''}" role="switch" aria-checked="${s.code_wrap ? 'true' : 'false'}" aria-label="${esc(tr('settings.code_wrap.label', 'Wrap long code lines', '長いコード行を折り返す'))}" data-action="settings-toggle-field" data-field="code_wrap"><span class="switch-thumb"></span></button>
                </div>
              </div>
              <div class="setting-row">
                <div class="setting-meta">
                  <div class="setting-title">${esc(tr('settings.ui_language.label', 'UI Language', '表示言語'))}</div>
                  <div class="setting-desc">${esc(tr('settings.ui_language.desc', 'Language used for menus, buttons, and labels.', 'メニューやボタン、ラベルの表示言語。'))}</div>
                </div>
                <div class="setting-ctrl">${uiLangCtrl}</div>
              </div>
              <div class="setting-row">
                <div class="setting-meta">
                  <div class="setting-title">${esc(tr('settings.agent_language.label', 'Agent response language', 'エージェントの応答言語'))}</div>
                  <div class="setting-desc">${esc(tr('settings.agent_language.scope_desc', 'Applies to interactive chat prose; code, commits, and autonomous Flow workers stay unaffected.', '対話チャットの応答本文に適用されます。コード・コミット・自律フローワーカーには影響しません。'))}</div>
                </div>
                <div class="setting-ctrl">${agentLangCtrl}</div>
              </div>
            </div>
          </section>

          ${renderSettingsBehaviorSection(s)}

          <section class="settings-section" id="settings-sec-system" aria-labelledby="settings-sec-system-heading">
            <div class="settings-section-head">
              <span class="settings-section-head-left">${ico('settings', 14)}<span id="settings-sec-system-heading">${esc(tr('settings.section.system_title', 'System & Reset', 'システムとリセット'))}</span></span>
            </div>
            <div class="setting-desc">${esc(tr('settings.concurrency.group_title', 'Worker & Execution Concurrency', 'ワーカーと実行の同時実行数'))}</div>
            <div class="settings-group">${concurrencyRowsHTML}</div>
            <div class="setting-desc">${esc(tr('settings.retention.group_title', 'Retention & Auto-Cleanup', '保持期間と自動クリーンアップ'))}</div>
            <div class="settings-group">${retentionRowsHTML}</div>
            ${renderSettingsLearningGroup(s)}
            ${renderSettingsQuotaBucketsGroup()}
            <div class="settings-group">
              <div class="settings-sys-grid">${sysGridHTML}</div>
              <div class="setting-row">
                <div class="setting-meta">
                  <div class="setting-title">${esc(tr('settings.system.ops_title', 'Operations & Inspector', '運用・インスペクタ'))}</div>
                  <div class="setting-desc">${esc(tr('settings.section.system_desc', 'Inspect workspace runtime details and reset all saved preferences.', 'ランタイム情報を確認し、保存済み設定を初期化します。'))}</div>
                </div>
                <div class="setting-ctrl">
                  <button type="button" class="btn ghost sm" data-action="settings-open-profiles">${esc(tr('settings.system.open_profiles', 'Open Model Profiles', 'モデルプロファイルを開く'))}</button>
                  <button type="button" class="btn ghost sm" data-action="settings-open-tasks">${esc(tr('settings.system.open_tasks', 'Open Scheduled Tasks', '定期タスクを開く'))}</button>
                </div>
              </div>
              <div class="setting-row">
                <div class="setting-meta">
                  <div class="setting-title">${esc(tr('settings.reset.title', 'Reset settings', '設定のリセット'))}</div>
                  <div class="setting-desc">${esc(tr('settings.reset.desc', 'Restore all UI preferences and model overrides to factory defaults.', 'すべてのUI設定とモデル上書きを初期値に戻します。'))}</div>
                </div>
                <div class="setting-ctrl">
                  <button type="button" class="btn ${resetArmed ? 'soft-red' : 'ghost'} sm" id="settings-reset-all-btn" data-action="settings-reset-all" data-armed="${resetArmed ? '1' : '0'}">${esc(resetArmed ? tr('settings.reset.confirm', 'Confirm reset', 'リセットを確定') : tr('settings.reset.arm', 'Reset all settings', 'すべての設定をリセット'))}</button>
                  <span class="sr-only" id="settings-reset-live" aria-live="assertive">${esc(resetAnnounce)}</span>
                </div>
              </div>
            </div>
          </section>`;

    if (existingShell && existingNav && existingPane && existingContent) {
      if (typeof existingNav.setAttribute === 'function') {
        existingNav.setAttribute('aria-label', navAriaLabel);
      }
      existingNav.innerHTML = navHTML;
      existingContent.innerHTML = contentInnerHTML;
    } else {
      host.innerHTML = `<div class="settings-shell">
      <nav class="settings-nav" aria-label="${esc(navAriaLabel)}">
        ${navHTML}
      </nav>
      <div class="settings-pane">
        <div class="settings-content">${contentInnerHTML}
        </div>
      </div>
    </div>`;
    }

    const nextPane = existingPane || (typeof host.querySelector === 'function' ? host.querySelector('.settings-pane') : null);
    const nextNav = existingNav || (typeof host.querySelector === 'function' ? host.querySelector('.settings-nav') : null);
    let resumeSection = '';
    if (pendingSettingsScroll && Date.now() < pendingSettingsScroll.until && pendingSettingsScroll.section) {
      const targetInfo = computeSettingsSectionTarget(pendingSettingsScroll.section);
      if (targetInfo && targetInfo.pane === nextPane) {
        const maxScroll = (nextPane && nextPane.scrollHeight > 0 && nextPane.clientHeight > 0)
          ? Math.max(0, nextPane.scrollHeight - nextPane.clientHeight)
          : null;
        const effectiveTop = maxScroll !== null ? Math.min(targetInfo.nextTop, maxScroll) : targetInfo.nextTop;
        if (Math.abs(prevPaneScrollTop - effectiveTop) > 1) {
          resumeSection = pendingSettingsScroll.section;
        } else {
          pendingSettingsScroll = null;
        }
      } else {
        pendingSettingsScroll = null;
      }
    } else if (pendingSettingsScroll) {
      pendingSettingsScroll = null;
    }

    if (!resumeSection && nextPane) nextPane.scrollTop = prevPaneScrollTop;
    if (nextNav) {
      nextNav.scrollTop = prevNavScrollTop;
      nextNav.scrollLeft = prevNavScrollLeft;
    }
    if (focusSpec) {
      restoreSettingsFocus(host, focusSpec);
      if (!resumeSection && nextPane) nextPane.scrollTop = prevPaneScrollTop;
      if (nextNav) {
        nextNav.scrollTop = prevNavScrollTop;
        nextNav.scrollLeft = prevNavScrollLeft;
      }
    }
    if (resumeSection) {
      scrollToSettingsSection(resumeSection);
    }
  }

  function dispatchFlowNodeOp(runID, nodeID, op) {
    const payload = { action: op };
    if (op === 'steer') {
      const inp = el('node-steer-in');
      const txt = inp ? inp.value.trim() : '';
      if (!txt) {
        showToast('Enter steer text first', true);
        return;
      }
      payload.text = txt;
    }
    if (typeof AceLab.closePopover === 'function') AceLab.closePopover(false);
    apiFetch(`/api/v1/flows/${encodeURIComponent(runID)}/nodes/${encodeURIComponent(nodeID)}/steer`, {
      method: 'POST',
      json: payload
    }).then(() => {
      if (op === 'steer') {
        const inp = el('node-steer-in');
        if (inp) inp.value = '';
      }
      showToast(op === 'retry' ? 'Retry & downstream resume started' : `Node ${op} dispatched`);
      if (op === 'cancel' || op === 'retry') {
        if (typeof AceLab.loadBootstrap === 'function') AceLab.loadBootstrap(true).catch(() => {});
      }
      return AceLab.loadFlow(runID).then(() => {
        if (state.selectedRunId === runID && state.selectedNodeId === nodeID) {
          hydrateSelectedFlowNode({ silent: true });
        }
      });
    }).catch((err) => showToast(err.message, true));
  }

  function dispatchFlowNodeAck(runID, nodeID) {
    if (typeof AceLab.closePopover === 'function') AceLab.closePopover(false);
    apiFetch(`/api/v1/flows/${encodeURIComponent(runID)}/nodes/${encodeURIComponent(nodeID)}/ack`, {
      method: 'POST',
      json: {}
    }).then(() => {
      showToast('Node acknowledged');
      return AceLab.loadFlow(runID).then(() => {
        if (state.selectedRunId === runID && state.selectedNodeId === nodeID) {
          hydrateSelectedFlowNode({ silent: true });
        }
      });
    }).catch((err) => showToast(err.message, true));
  }

  AceLab.registerView('flow', {
    render: renderFlowView,
    onActivate: () => {
      AceLab.refreshFlowList().catch((err) => showToast(err.message, true));
    }
  });

  AceLab.registerView('tasks', {
    render: renderTasksView,
    onActivate: () => {
      AceLab.loadTasks().catch((err) => showToast(err.message, true));
      loadKnowledgeLearningData({ silent: true }).catch(() => {});
    }
  });

  AceLab.registerView('ops', {
    render: renderTasksView,
    onActivate: () => {
      AceLab.loadTasks().catch((err) => showToast(err.message, true));
      loadKnowledgeLearningData({ silent: true }).catch(() => {});
    }
  });

  AceLab.registerView('knowledge', {
    render: renderKnowledgeView,
    onActivate: () => {
      AceLab.loadKnowledge().catch((err) => showToast(err.message, true));
      loadKnowledgeLearningData({ silent: true }).catch(() => {});
    }
  });

  AceLab.registerView('profiles', {
    render: () => renderProfilesView({ force: true }),
    onActivate: () => {
      AceLab.loadProfiles().catch((err) => showToast(err.message, true));
    }
  });

  AceLab.registerView('settings', {
    render: renderSettingsView,
    onActivate: () => {
      renderSettingsView();
      loadSettings().catch((err) => showToast(err.message, true));
    }
  });

  function refreshTasksAndOps() {
    const opsP = typeof AceLab.loadOps === 'function' ? AceLab.loadOps().catch(() => {}) : Promise.resolve();
    const tasksP = typeof AceLab.loadTasks === 'function' ? AceLab.loadTasks() : Promise.resolve();
    const learnP = loadKnowledgeLearningData({ silent: true }).catch(() => {});
    return Promise.all([tasksP, opsP, learnP]);
  }

  function refreshKnowledgeAndOps() {
    if (!hasActiveInlineEditor(state.view)) {
      state.pendingConsolidationRefresh = false;
    }
    const opsP = typeof AceLab.loadOps === 'function' ? AceLab.loadOps().catch(() => {}) : Promise.resolve();
    const kP = typeof AceLab.loadKnowledge === 'function' ? AceLab.loadKnowledge() : Promise.resolve();
    const learnP = loadKnowledgeLearningData({ silent: true }).catch(() => {});
    return Promise.all([kP, opsP, learnP]);
  }

  AceLab.registerActions({
    'scroll-to-now': () => {
      scrollToNow(true);
    },
    'open-flow': (target) => {
      const rid = target.dataset.runId || '';
      if (rid) {
        state.pendingOpenFlowRunId = rid;
        state.focusedRunId = rid;
        state.currentFlowId = rid;
      }
      AceLab.switchView('flow');
      AceLab.refreshFlowList().then(() => {
        if (rid) {
          panToFlowRun(rid);
        }
      }).catch((err) => showToast(err.message, true));
    },
    'flow-set-filter': (target) => {
      const next = String((target && target.dataset && target.dataset.filter) || 'all').trim().toLowerCase();
      state.flowStatusFilter = (next === 'active' || next === 'failed') ? next : 'all';
      activeSmoothFlowScroll = null;
      renderFlowView();
    },
    'toggle-inspector-dock': () => {
      state.flowInspectorDock = state.flowInspectorDock === 'bottom' ? 'right' : 'bottom';
      try {
        localStorage.setItem(AceLab.INSPECTOR_DOCK_KEY || 'ace_lab_inspector_dock_v1', state.flowInspectorDock);
      } catch (err) {
        // Ignore storage failures in private browsing.
      }
      if (typeof AceLab.syncInspectorDockLayout === 'function') {
        AceLab.syncInspectorDockLayout();
      }
      renderFlowView();
    },
    'copy-inspector-text': (target) => {
      const text = (target && target.dataset && target.dataset.copy) || '';
      if (!text) return;
      if (typeof AceLab.copyTextToClipboard === 'function') {
        AceLab.copyTextToClipboard(text, tr('flow.copied', 'Copied to clipboard', 'クリップボードにコピーしました'));
      }
    },
    'flow-quick-set-project': (target) => {
      state.flowQuickProject = String((target && target.dataset && target.dataset.projectId) || '').trim();
      if (typeof AceLab.closePopover === 'function') AceLab.closePopover(true);
      syncFlowQuickBar();
    },
    'flow-quick-kind': (target) => {
      const k = String((target && target.dataset && target.dataset.kind) || '').trim().toLowerCase();
      state.flowQuickKind = k === 'exec' ? 'exec' : 'agent';
      syncFlowQuickBar();
    },
    'flow-quick-run': () => {
      if (flowQuickSubmitting) return;
      const inp = el('flow-quick-input');
      const text = inp ? String(inp.value || '').trim() : '';
      if (!text) {
        if (inp && typeof inp.focus === 'function') inp.focus();
        showToast(tr('flow.quick_empty', 'Enter a task or command first', 'タスクまたはコマンドを入力してください'), true);
        return;
      }
      const pid = String(state.flowQuickProject || '').trim();
      const kind = state.flowQuickKind === 'exec' ? 'exec' : 'agent';
      const nodeId = typeof AceLab.generateUniqueNodeId === 'function'
        ? AceLab.generateUniqueNodeId(kind)
        : `${kind}-${Date.now().toString(36)}`;
      const shortTitle = text.slice(0, 60);
      const payload = {
        title: shortTitle,
        primary_project_id: pid || null,
        start: true,
        nodes: [{
          id: nodeId,
          kind,
          project_id: pid,
          title: shortTitle,
          prompt_spec: text
        }]
      };
      flowQuickSubmitting = true;
      const runBtn = el('flow-quick-run-btn');
      if (runBtn) runBtn.disabled = true;
      apiFetch('/api/v1/flows', { method: 'POST', json: payload }).then((res) => {
        if (inp) inp.value = '';
        if (res && res.id) {
          state.flowsByID[res.id] = res;
          state.currentFlowId = res.id;
          state.currentFlow = res;
          state.focusedRunId = res.id;
        }
        showToast(tr('flow.quick_started', 'Flow started', 'フローを開始しました'));
        if (typeof AceLab.refreshFlowList === 'function') {
          return AceLab.refreshFlowList();
        }
        return null;
      }).catch((err) => {
        showToast((err && err.message) || 'Failed to start flow', true);
      }).finally(() => {
        flowQuickSubmitting = false;
        const doneBtn = el('flow-quick-run-btn');
        if (doneBtn) doneBtn.disabled = false;
      });
    },
    'flow-inline-retry': (target) => {
      dispatchFlowNodeOp(target.dataset.runId, target.dataset.nodeId, 'retry');
    },
    'flow-node-op': (target) => {
      dispatchFlowNodeOp(target.dataset.runId, target.dataset.nodeId, target.dataset.op);
    },
    'flow-inline-ack': (target) => {
      dispatchFlowNodeAck(target.dataset.runId, target.dataset.nodeId);
    },
    'flow-inline-cancel': (target) => {
      const rid = target.dataset.runId;
      if (!rid) return;
      apiFetch(`/api/v1/flows/${encodeURIComponent(rid)}/cancel`, {
        method: 'POST',
        json: {}
      }).then(() => {
        showToast('Flow cancelled');
        if (typeof AceLab.loadBootstrap === 'function') AceLab.loadBootstrap(true).catch(() => {});
        return AceLab.loadFlow(rid).then(() => AceLab.refreshFlowList());
      }).catch((err) => showToast(err.message, true));
    },
    'flow-node-ack': (target) => {
      dispatchFlowNodeAck(target.dataset.runId, target.dataset.nodeId);
    },
    'inspect-node': (target) => {
      if (typeof AceLab.closePopover === 'function') AceLab.closePopover(false);
      const prevRunId = state.selectedRunId;
      const prevNodeId = state.selectedNodeId;
      const runId = (target && target.dataset && target.dataset.runId) || state.selectedRunId || state.currentFlowId || null;
      const nodeId = (target && target.dataset && target.dataset.nodeId) || null;
      state.selectedRunId = runId;
      state.selectedNodeId = nodeId;
      if (runId) {
        state.focusedRunId = runId;
      }
      if (prevRunId !== runId || prevNodeId !== nodeId) {
        state.flowInspectorDetail = null;
        state.flowInspectorLoading = false;
      }
      renderFlowView();
      hydrateSelectedFlowNode();
      if (target && target.dataset && target.dataset.pan === '1' && runId && nodeId) {
        panToNode(runId, nodeId);
      }
    },
    'close-inspector': () => {
      state.selectedNodeId = null;
      state.selectedRunId = null;
      state.focusedRunId = null;
      state.flowInspectorDetail = null;
      state.flowInspectorLoading = false;
      state.flowInspectorReqSeq = (state.flowInspectorReqSeq || 0) + 1;
      renderFlowView();
    },
    /* --- Scheduled Tasks Actions --- */
    'tasks-refresh': () => {
      refreshTasksAndOps().catch((err) => showToast(err.message, true));
    },
    'tasks-run-gc': (target) => {
      if (tasksGCRunning || (target && target.disabled)) return;
      tasksGCRunning = true;
      renderTasksView();
      apiFetch('/api/v1/ops/gc', {
        method: 'POST',
        json: {}
      }).then((res) => {
        tasksGCRunning = false;
        const blobs = Number((res && res.blobs_deleted) || 0);
        const checkpoints = Number((res && res.checkpoints_pruned) || 0);
        showToast(tr('tasks.gc_done_toast', 'Maintenance complete: {blobs} blobs removed, {checkpoints} checkpoints pruned', 'メンテナンス完了: ブロブ {blobs} 件削除、チェックポイント {checkpoints} 件整理', { blobs, checkpoints }));
        renderTasksView();
      }).catch((err) => {
        tasksGCRunning = false;
        showToast(err.message, true);
        renderTasksView();
      });
    },
    'tasks-set-filter': (target) => {
      const next = String((target && target.dataset && target.dataset.filter) || 'all').trim() || 'all';
      state.tasksFilter = next;
      renderTasksView();
    },
    'toggle-task-enabled': (target) => {
      const id = String((target && target.dataset && target.dataset.taskId) || '').trim();
      if (!id || pendingTaskOps.has(id)) return;
      const data = state.tasksData || state.opsData;
      const jobs = data && Array.isArray(data.scheduled_jobs) ? data.scheduled_jobs : [];
      const job = jobs.find((j) => j && j.id === id);
      if (!job) return;
      pendingTaskOps.add(id);
      renderTasksView();
      apiFetch(`/api/v1/tasks/${encodeURIComponent(id)}`, {
        method: 'PATCH',
        json: { enabled: !Boolean(job.enabled) }
      }).then(() => {
        pendingTaskOps.delete(id);
        showToast(tr('tasks.saved_toast', 'Task settings saved', 'タスク設定を保存しました'));
        return refreshTasksAndOps();
      }).catch((err) => {
        pendingTaskOps.delete(id);
        showToast(err.message, true);
        renderTasksView();
      });
    },
    'run-task-now': (target) => {
      const id = String((target && target.dataset && target.dataset.taskId) || '').trim();
      if (!(state.runningTasks instanceof Set)) state.runningTasks = new Set();
      if (!id || (target && target.disabled) || state.runningTasks.has(id)) return;
      state.runningTasks.add(id);
      renderTasksView();
      apiFetch(`/api/v1/tasks/${encodeURIComponent(id)}/run`, {
        method: 'POST',
        json: {}
      }).then((res) => {
        state.runningTasks.delete(id);
        const ok = res && res.status === 'ok';
        showToast(
          ok
            ? tr('tasks.run_ok_toast', 'Task finished successfully', 'タスクが正常に完了しました')
            : tr('tasks.run_failed_toast', 'Task finished with errors', 'タスクがエラーで終了しました'),
          !ok
        );
        return refreshTasksAndOps();
      }).catch((err) => {
        state.runningTasks.delete(id);
        showToast(err.message, true);
        return refreshTasksAndOps().catch(() => renderTasksView());
      });
    },
    'toggle-task-config': (target) => {
      const id = String((target && target.dataset && target.dataset.taskId) || '').trim();
      if (!id) return;
      const wasEditing = state.editingTaskId === id;
      state.editingTaskId = wasEditing ? null : id;
      renderTasksView();
      if (wasEditing) {
        flushPendingConsolidationRefresh();
      }
    },
    'save-task-config': (target) => {
      const id = String((target && target.dataset && target.dataset.taskId) || '').trim();
      if (!id || (target && target.disabled) || pendingTaskOps.has(id)) return;
      const schedEl = el('task-edit-schedule');
      const descEl = el('task-edit-desc');
      const payload = { description: descEl ? String(descEl.value || '') : '' };
      if (schedEl) {
        payload.schedule = String(schedEl.value || '').trim();
      }
      pendingTaskOps.add(id);
      if (target) target.disabled = true;
      apiFetch(`/api/v1/tasks/${encodeURIComponent(id)}`, {
        method: 'PATCH',
        json: payload
      }).then(() => {
        pendingTaskOps.delete(id);
        showToast(tr('tasks.saved_toast', 'Task settings saved', 'タスク設定を保存しました'));
        return refreshTasksAndOps();
      }).catch((err) => {
        pendingTaskOps.delete(id);
        if (target) target.disabled = false;
        showToast((err && err.message) ? err.message : tr('common.request_failed', 'Request failed', 'リクエストに失敗しました'), true);
      }).finally(() => {
        pendingTaskOps.delete(id);
        if (target) target.disabled = false;
      });
    },
    'reset-task-config': (target) => {
      const id = String((target && target.dataset && target.dataset.taskId) || '').trim();
      if (!id || pendingTaskOps.has(id)) return;
      pendingTaskOps.add(id);
      renderTasksView();
      apiFetch(`/api/v1/tasks/${encodeURIComponent(id)}/override`, {
        method: 'DELETE'
      }).then(() => {
        pendingTaskOps.delete(id);
        showToast(tr('tasks.reset_toast', 'Task reset to config defaults', 'タスクを既定設定に戻しました'));
        return refreshTasksAndOps();
      }).catch((err) => {
        pendingTaskOps.delete(id);
        showToast(err.message, true);
        renderTasksView();
      });
    },
    'resolve-incident': (target) => {
      const jobId = String((target && target.dataset && target.dataset.jobId) || '').trim();
      if (!jobId || pendingIncidentOps.has(jobId)) return;
      pendingIncidentOps.add(jobId);
      renderTasksView();
      apiFetch(`/api/v1/incidents/${encodeURIComponent(jobId)}/resolve`, {
        method: 'POST',
        json: {}
      }).then(() => {
        pendingIncidentOps.delete(jobId);
        showToast(tr('tasks.resolved_toast', 'Incident marked resolved', 'インシデントを解決済みにしました'));
        return refreshTasksAndOps();
      }).catch((err) => {
        pendingIncidentOps.delete(jobId);
        showToast(err.message, true);
        renderTasksView();
      });
    },
    /* --- Knowledge Actions --- */
    'knowledge-refresh': () => {
      refreshKnowledgeAndOps().catch((err) => showToast(err.message, true));
    },
    'knowledge-subtab': (target) => {
      const next = String((target && target.dataset && target.dataset.subtab) || 'proposals').trim();
      if (!['proposals', 'facts', 'macros', 'rules'].includes(next)) return;
      state.knowledgeSubtab = next;
      if (typeof AceLab.syncViewHash === 'function') {
        AceLab.syncViewHash('knowledge', { subtab: next });
      }
      renderKnowledgeView();
    },
    'knowledge-open-scope-picker': (target) => {
      if (typeof AceLab.openPopover !== 'function') return;
      const cur = String(state.knowledgeScopeProjectId || reflectProjectId || '').trim();
      const projects = getOrderedProjects();
      const rows = [
        `<button type="button" class="menu-item" data-action="knowledge-set-scope" data-project-id="">
          <span class="menu-item-left"><span>${esc(tr('knowledge.reflect_scope_all', 'All projects', 'すべてのプロジェクト'))}</span></span>
          ${cur === '' ? `<span class="menu-badge-ok">${ico('check', 13)}</span>` : ''}
        </button>`,
        `<button type="button" class="menu-item" data-action="knowledge-set-scope" data-project-id="global">
          <span class="menu-item-left"><span>${esc(tr('knowledge.fact.scope_global', 'Global', 'グローバル'))}</span></span>
          ${cur === 'global' ? `<span class="menu-badge-ok">${ico('check', 13)}</span>` : ''}
        </button>`
      ];
      if (projects.length > 0) {
        rows.push('<div class="menu-sep"></div>');
        for (const p of projects) {
          const same = cur === p.id;
          rows.push(`<button type="button" class="menu-item" data-action="knowledge-set-scope" data-project-id="${esc(p.id)}">
            <span class="menu-item-left">${monogramHTML(p.monogram, p.accent_token)}<span>${esc(p.display_name || p.id)}</span></span>
            ${same ? `<span class="menu-badge-ok">${ico('check', 13)}</span>` : ''}
          </button>`);
        }
      }
      const html = `<div class="menu-section-label">${esc(tr('knowledge.reflect_scope', 'Scope', '対象範囲'))}</div>${rows.join('')}`;
      AceLab.openPopover('knowledge-scope', html, { anchorEl: target || el('knowledge-scope-btn'), placement: 'bottom-end', width: 248 });
    },
    'knowledge-set-scope': (target) => {
      const pid = String((target && target.dataset && target.dataset.projectId) || '').trim();
      reflectProjectId = pid;
      state.knowledgeScopeProjectId = pid;
      const hiddenEl = el('knowledge-reflect-project');
      if (hiddenEl) hiddenEl.value = pid;
      if (typeof AceLab.closePopover === 'function') AceLab.closePopover(true);
      if (state.view === 'knowledge') renderKnowledgeView();
      loadKnowledgeLearningData({ projectId: pid, silent: true }).catch(() => {});
    },
    'knowledge-form-seg': (target) => {
      const targetId = String((target && target.dataset && target.dataset.targetId) || '').trim();
      const val = String((target && target.dataset && target.dataset.val) || '').trim();
      if (!targetId || !val || (target && target.disabled)) return;
      const inp = el(targetId);
      if (inp) inp.value = val;
      if (targetId === 'knowledge-fact-scope') {
        const wrap = el('knowledge-fact-project-wrap');
        if (wrap) wrap.hidden = val !== 'project';
      }
      const group = target && typeof target.closest === 'function' ? target.closest('.seg-group') : null;
      if (group && typeof group.querySelectorAll === 'function') {
        group.querySelectorAll('.seg-btn').forEach((btn) => {
          const isMatch = btn && btn.dataset && btn.dataset.val === val;
          if (btn.classList) btn.classList.toggle('active', Boolean(isMatch));
          if (typeof btn.setAttribute === 'function') btn.setAttribute('aria-checked', isMatch ? 'true' : 'false');
        });
      }
    },
    'knowledge-fact-project-picker': (target) => {
      if (typeof AceLab.openPopover !== 'function') return;
      const projects = getOrderedProjects();
      if (projects.length === 0) return;
      const hiddenEl = el('knowledge-fact-project');
      const cur = hiddenEl ? String(hiddenEl.value || '').trim() : '';
      const rows = projects.map((p) => {
        const same = cur === p.id;
        return `<button type="button" class="menu-item" data-action="knowledge-fact-project-select" data-project-id="${esc(p.id)}">
          <span class="menu-item-left">${monogramHTML(p.monogram, p.accent_token)}<span>${esc(p.display_name || p.id)}</span></span>
          ${same ? `<span class="menu-badge-ok">${ico('check', 13)}</span>` : ''}
        </button>`;
      }).join('');
      const html = `<div class="menu-section-label">${esc(tr('knowledge.fact.project_label', 'Project', 'プロジェクト'))}</div>${rows}`;
      AceLab.openPopover('knowledge-fact-project', html, { anchorEl: target || el('knowledge-fact-project-btn'), placement: 'bottom-start', width: 248 });
    },
    'knowledge-fact-project-select': (target) => {
      const pid = String((target && target.dataset && target.dataset.projectId) || '').trim();
      if (!pid) return;
      const hiddenEl = el('knowledge-fact-project');
      if (hiddenEl) hiddenEl.value = pid;
      const lblEl = el('knowledge-fact-project-label');
      const p = projectByID(pid);
      if (lblEl) {
        lblEl.textContent = p ? `[${p.monogram || 'PR'}] ${p.display_name || p.id}` : pid;
      }
      if (typeof AceLab.closePopover === 'function') AceLab.closePopover(true);
    },
    'ops-consolidate': (target) => {
      if (isConsolidationRunning() || (target && target.disabled)) return;
      const rawScope = currentKnowledgeScopeProjectId();
      const projectId = rawScope === 'global' ? '' : rawScope;
      opsConsolidatePostInFlight = true;
      opsConsolidateRunning = true;
      const editorBusyStart = hasActiveInlineEditor(state.view);
      const updatedStart = updateConsolidateButtonsInPlace();
      if (!editorBusyStart && updatedStart === 0) {
        if (state.view === 'knowledge') renderKnowledgeView();
        else if (state.view === 'tasks' || state.view === 'ops') renderTasksView();
      }
      apiFetch('/api/v1/ops/consolidate', {
        method: 'POST',
        json: { project_id: projectId, dry_run: false, async: true }
      }).then((res) => {
        opsConsolidatePostInFlight = false;
        if (res && res.status === 'running') {
          const alreadyTerminal = Boolean(
            state.consolidationStatus &&
            res.job_id &&
            state.consolidationStatus.job_id === res.job_id &&
            (state.consolidationStatus.status === 'completed' || state.consolidationStatus.status === 'failed')
          );
          applyConsolidationStatus(res, { fromWS: false });
          if (!alreadyTerminal) {
            showToast(
              res.already_running
                ? tr('knowledge.consolidate_already_running', 'Consolidation is already running in background', '統合処理はすでにバックグラウンドで実行中です')
                : tr('knowledge.consolidate_started', 'Consolidation started in background', 'バックグラウンドで統合を開始しました')
            );
          }
          return;
        }
        const resultObj = (res && res.result && typeof res.result === 'object') ? res.result : res;
        opsConsolidateRunning = false;
        if (res && typeof res.status === 'string' && res.status && res.status !== 'running') {
          state.consolidationStatus = res;
          if (res.job_id) state.lastToastedConsolidationJobId = String(res.job_id);
        }
        const curRawScope = currentKnowledgeScopeProjectId();
        const curActiveScope = curRawScope === 'global' ? '' : String(curRawScope || '').trim();
        const jobProj = String((res && res.project_id !== undefined ? res.project_id : projectId) || '').trim();
        const hasGlobalEpoch = Boolean(resultObj && typeof resultObj.global_epoch === 'number' && Number.isFinite(resultObj.global_epoch));
        const hasEpoch = Boolean(resultObj && typeof resultObj.epoch === 'number' && Number.isFinite(resultObj.epoch));
        if (hasGlobalEpoch) {
          state.knowledgeGlobalEpoch = resultObj.global_epoch;
        }
        if (curActiveScope === '') {
          if (hasGlobalEpoch) {
            state.knowledgeEpoch = resultObj.global_epoch;
            updateEpochPillsInPlace();
          } else if (jobProj === '' && hasEpoch) {
            state.knowledgeEpoch = resultObj.epoch;
            updateEpochPillsInPlace();
          }
        } else if (curActiveScope === jobProj && hasEpoch) {
          state.knowledgeEpoch = resultObj.epoch;
          updateEpochPillsInPlace();
        }
        showToast(formatConsolidateToast(resultObj));
        updateConsolidateButtonsInPlace();
        if (hasActiveInlineEditor(state.view)) {
          state.pendingConsolidationRefresh = true;
        } else {
          state.pendingConsolidationRefresh = false;
          const refreshes = [refreshKnowledgeAndOps()];
          if (state.view === 'tasks' || state.view === 'ops') {
            if (typeof AceLab.loadTasks === 'function') refreshes.push(AceLab.loadTasks().catch(() => {}));
          }
          return Promise.all(refreshes);
        }
      }).catch((err) => {
        opsConsolidatePostInFlight = false;
        opsConsolidateRunning = false;
        showToast((err && err.message) ? err.message : tr('knowledge.consolidate_failed', 'Consolidation failed', '統合処理に失敗しました'), true);
        const editorBusyErr = hasActiveInlineEditor(state.view);
        const updatedErr = updateConsolidateButtonsInPlace();
        if (!editorBusyErr && updatedErr === 0) {
          if (state.view === 'knowledge') renderKnowledgeView();
          else if (state.view === 'tasks' || state.view === 'ops') renderTasksView();
        }
      });
    },
    'toggle-archived-knowledge': () => {
      state.knowledgeArchivedOpen = !Boolean(state.knowledgeArchivedOpen);
      renderKnowledgeView();
      if (state.knowledgeArchivedOpen) {
        loadKnowledgeLearningData({ silent: true }).catch(() => {});
      }
    },
    'pin-knowledge-item': (target) => {
      const id = String((target && target.dataset && target.dataset.id) || '').trim();
      if (!id || (target && target.disabled) || pendingLearningItemOps.has(id)) return;
      const nextPinned = String((target && target.dataset && target.dataset.pinned) || '1') === '1';
      pendingLearningItemOps.add(id);
      if (state.view === 'knowledge') renderKnowledgeView();
      apiFetch(`/api/v1/ops/knowledge-items/${encodeURIComponent(id)}/pin`, {
        method: 'POST',
        json: { pinned: nextPinned }
      }).then(() => {
        pendingLearningItemOps.delete(id);
        showToast(nextPinned
          ? tr('knowledge.items.pinned_toast', 'Knowledge item pinned', 'ナレッジ項目を固定しました')
          : tr('knowledge.items.unpinned_toast', 'Knowledge item unpinned', 'ナレッジ項目の固定を解除しました'));
        return refreshKnowledgeAndOps();
      }).catch((err) => {
        pendingLearningItemOps.delete(id);
        showToast((err && err.message) ? err.message : tr('common.request_failed', 'Request failed', 'リクエストに失敗しました'), true);
        if (state.view === 'knowledge') renderKnowledgeView();
      });
    },
    'archive-knowledge-item': (target) => {
      const id = String((target && target.dataset && target.dataset.id) || '').trim();
      if (!id || (target && target.disabled) || pendingLearningItemOps.has(id)) return;
      pendingLearningItemOps.add(id);
      if (state.view === 'knowledge') renderKnowledgeView();
      apiFetch(`/api/v1/ops/knowledge-items/${encodeURIComponent(id)}/archive`, {
        method: 'POST',
        json: {}
      }).then(() => {
        pendingLearningItemOps.delete(id);
        showToast(tr('knowledge.items.archived_toast', 'Knowledge item archived', 'ナレッジ項目をアーカイブしました'));
        return refreshKnowledgeAndOps();
      }).catch((err) => {
        pendingLearningItemOps.delete(id);
        showToast((err && err.message) ? err.message : tr('common.request_failed', 'Request failed', 'リクエストに失敗しました'), true);
        if (state.view === 'knowledge') renderKnowledgeView();
      });
    },
    'restore-knowledge-item': (target) => {
      const id = String((target && target.dataset && target.dataset.id) || '').trim();
      if (!id || (target && target.disabled) || pendingLearningItemOps.has(id)) return;
      pendingLearningItemOps.add(id);
      if (state.view === 'knowledge') renderKnowledgeView();
      apiFetch(`/api/v1/ops/knowledge-items/${encodeURIComponent(id)}/restore`, {
        method: 'POST',
        json: {}
      }).then(() => {
        pendingLearningItemOps.delete(id);
        showToast(tr('knowledge.items.restored_toast', 'Knowledge item restored', 'ナレッジ項目を復元しました'));
        return refreshKnowledgeAndOps();
      }).catch((err) => {
        pendingLearningItemOps.delete(id);
        showToast((err && err.message) ? err.message : tr('common.request_failed', 'Request failed', 'リクエストに失敗しました'), true);
        if (state.view === 'knowledge') renderKnowledgeView();
      });
    },
    'toggle-archived-macros': () => {
      state.knowledgeArchivedMacrosOpen = !Boolean(state.knowledgeArchivedMacrosOpen);
      renderKnowledgeView();
      if (state.knowledgeArchivedMacrosOpen) {
        loadKnowledgeLearningData({ silent: true }).catch(() => {});
      }
    },
    'pin-macro': (target) => {
      const id = String((target && target.dataset && target.dataset.id) || '').trim();
      if (!id || (target && target.disabled) || pendingMacroOps.has(id)) return;
      const nextPinned = String((target && target.dataset && target.dataset.pinned) || '1') === '1';
      pendingMacroOps.add(id);
      if (state.view === 'knowledge') renderKnowledgeView();
      apiFetch(`/api/v1/ops/macros/${encodeURIComponent(id)}/pin`, {
        method: 'POST',
        json: { pinned: nextPinned }
      }).then(() => {
        pendingMacroOps.delete(id);
        showToast(nextPinned
          ? tr('knowledge.macros.pinned_toast', 'Macro pinned', 'マクロを固定しました')
          : tr('knowledge.macros.unpinned_toast', 'Macro unpinned', 'マクロの固定を解除しました'));
        return refreshKnowledgeAndOps();
      }).catch((err) => {
        pendingMacroOps.delete(id);
        showToast((err && err.message) ? err.message : tr('common.request_failed', 'Request failed', 'リクエストに失敗しました'), true);
        if (state.view === 'knowledge') renderKnowledgeView();
      });
    },
    'archive-macro': (target) => {
      const id = String((target && target.dataset && target.dataset.id) || '').trim();
      if (!id || (target && target.disabled) || pendingMacroOps.has(id)) return;
      pendingMacroOps.add(id);
      if (state.view === 'knowledge') renderKnowledgeView();
      apiFetch(`/api/v1/ops/macros/${encodeURIComponent(id)}/archive`, {
        method: 'POST',
        json: {}
      }).then(() => {
        pendingMacroOps.delete(id);
        showToast(tr('knowledge.macros.archived_toast', 'Macro archived', 'マクロをアーカイブしました'));
        return refreshKnowledgeAndOps();
      }).catch((err) => {
        pendingMacroOps.delete(id);
        showToast((err && err.message) ? err.message : tr('common.request_failed', 'Request failed', 'リクエストに失敗しました'), true);
        if (state.view === 'knowledge') renderKnowledgeView();
      });
    },
    'restore-macro': (target) => {
      const id = String((target && target.dataset && target.dataset.id) || '').trim();
      if (!id || (target && target.disabled) || pendingMacroOps.has(id)) return;
      pendingMacroOps.add(id);
      if (state.view === 'knowledge') renderKnowledgeView();
      apiFetch(`/api/v1/ops/macros/${encodeURIComponent(id)}/restore`, {
        method: 'POST',
        json: {}
      }).then(() => {
        pendingMacroOps.delete(id);
        showToast(tr('knowledge.macros.restored_toast', 'Macro restored', 'マクロを復元しました'));
        return refreshKnowledgeAndOps();
      }).catch((err) => {
        pendingMacroOps.delete(id);
        showToast((err && err.message) ? err.message : tr('common.request_failed', 'Request failed', 'リクエストに失敗しました'), true);
        if (state.view === 'knowledge') renderKnowledgeView();
      });
    },
    'filter-proposal-status': (target) => {
      const next = String((target && target.dataset && target.dataset.status) || 'pending').trim() || 'pending';
      state.proposalStatusFilter = next;
      renderKnowledgeView();
    },
    'filter-proposals': (target) => {
      const next = String((target && target.dataset && target.dataset.source) || 'all').trim() || 'all';
      state.proposalSourceFilter = next;
      if (state.view === 'knowledge') renderKnowledgeView();
    },
    'ops-reflect': (target) => {
      if (opsReflectRunning || (target && target.disabled)) return;
      const rawPid = currentKnowledgeScopeProjectId();
      const pid = rawPid === 'global' ? '' : rawPid;
      reflectProjectId = rawPid;
      opsReflectRunning = true;
      if (state.view === 'knowledge') renderKnowledgeView();
      apiFetch('/api/v1/ops/reflect', {
        method: 'POST',
        json: pid ? { project_id: pid } : {}
      }).then((res) => {
        opsReflectRunning = false;
        showToast(formatReflectToast(res));
        return refreshKnowledgeAndOps();
      }).catch((err) => {
        opsReflectRunning = false;
        showToast(formatProposalActionError('Reflect', err), true);
        if (state.view === 'knowledge') renderKnowledgeView();
      });
    },
    'edit-proposal': (target) => {
      const id = String((target && target.dataset && target.dataset.id) || '').trim();
      if (!id) return;
      state.editingProposalId = id;
      renderKnowledgeView();
    },
    'cancel-proposal-edit': () => {
      state.editingProposalId = null;
      renderKnowledgeView();
      flushPendingConsolidationRefresh();
    },
    'save-proposal-edit': (target) => {
      const id = String((target && target.dataset && target.dataset.id) || '').trim();
      if (!id || (target && target.disabled) || pendingProposalOps.has(id)) return;
      const titleEl = el('prop-edit-title');
      const cueEl = el('prop-edit-cue');
      const lessonEl = el('prop-edit-lesson');
      const confEl = el('prop-edit-confidence');
      pendingProposalOps.add(id);
      if (target) target.disabled = true;
      apiFetch(`/api/v1/proposals/${encodeURIComponent(id)}`, {
        method: 'PATCH',
        json: {
          title: titleEl ? String(titleEl.value || '').trim() : '',
          cue: cueEl ? String(cueEl.value || '').trim() : '',
          lesson: lessonEl ? String(lessonEl.value || '').trim() : '',
          confidence: confEl ? String(confEl.value || 'medium').trim() : 'medium'
        }
      }).then(() => {
        pendingProposalOps.delete(id);
        state.editingProposalId = null;
        showToast(tr('knowledge.proposal.saved_toast', 'Proposal updated and re-linted', '提案を更新して再検査しました'));
        return refreshKnowledgeAndOps();
      }).catch((err) => {
        pendingProposalOps.delete(id);
        if (target) target.disabled = false;
        showToast(formatProposalActionError('Save', err), true);
      }).finally(() => {
        pendingProposalOps.delete(id);
        if (target) target.disabled = false;
      });
    },
    'approve-proposal': (target) => {
      const id = String((target && target.dataset && target.dataset.id) || '').trim();
      if (!id || (target && target.disabled) || pendingProposalOps.has(id)) return;
      pendingProposalOps.add(id);
      if (state.view === 'knowledge') renderKnowledgeView();
      apiFetch(`/api/v1/proposals/${encodeURIComponent(id)}/approve`, {
        method: 'POST',
        json: {}
      }).then((res) => {
        pendingProposalOps.delete(id);
        const ref = res && res.applied_ref ? ` (${res.applied_ref})` : '';
        showToast(`${tr('knowledge.proposal.approved_toast', 'Proposal approved', '提案を承認しました')}${ref}`);
        return refreshKnowledgeAndOps();
      }).catch((err) => {
        pendingProposalOps.delete(id);
        showToast(formatProposalActionError('Approve', err), true);
        if (err && (err.status === 409 || err.status === 422)) {
          return refreshKnowledgeAndOps().catch(() => {
            if (state.view === 'knowledge') renderKnowledgeView();
          });
        }
        if (state.view === 'knowledge') renderKnowledgeView();
      });
    },
    'reject-proposal': (target) => {
      const id = String((target && target.dataset && target.dataset.id) || '').trim();
      if (!id || (target && target.disabled) || pendingProposalOps.has(id)) return;
      pendingProposalOps.add(id);
      if (state.view === 'knowledge') renderKnowledgeView();
      apiFetch(`/api/v1/proposals/${encodeURIComponent(id)}/reject`, {
        method: 'POST',
        json: {}
      }).then(() => {
        pendingProposalOps.delete(id);
        showToast(tr('knowledge.proposal.rejected_toast', 'Proposal rejected', '提案を却下しました'));
        return refreshKnowledgeAndOps();
      }).catch((err) => {
        pendingProposalOps.delete(id);
        showToast(formatProposalActionError('Reject', err), true);
        if (err && (err.status === 409 || err.status === 422)) {
          return refreshKnowledgeAndOps().catch(() => {
            if (state.view === 'knowledge') renderKnowledgeView();
          });
        }
        if (state.view === 'knowledge') renderKnowledgeView();
      });
    },
    'toggle-add-fact': () => {
      state.addingFactOpen = !Boolean(state.addingFactOpen);
      renderKnowledgeView();
      if (!state.addingFactOpen) {
        flushPendingConsolidationRefresh();
      }
    },
    'submit-add-fact': (target) => {
      const opKey = 'add-fact';
      if (pendingKnowledgeOps.has(opKey) || (target && target.disabled)) return;
      const scopeEl = el('knowledge-fact-scope');
      const projEl = el('knowledge-fact-project');
      const entryEl = el('knowledge-fact-entry');
      const cueEl = el('knowledge-fact-cue');
      const kindEl = el('knowledge-fact-kind');
      const confEl = el('knowledge-fact-confidence');
      const scope = scopeEl ? String(scopeEl.value || 'global').trim() : 'global';
      const entry = entryEl ? String(entryEl.value || '').trim() : '';
      if (!entry) {
        showToast(tr('knowledge.fact.entry_required_error', 'Enter a fact statement before saving.', '保存する前にファクト内容を入力してください。'), true);
        return;
      }
      const projectID = projEl ? String(projEl.value || '').trim() : '';
      if (scope === 'project' && !projectID) {
        showToast(tr('knowledge.fact.project_required_error', 'Select a project for project-scoped facts.', 'プロジェクト単位のファクトにはプロジェクトを選択してください。'), true);
        return;
      }
      const payload = {
        scope,
        entry,
        cue: cueEl ? String(cueEl.value || '').trim() : '',
        kind: kindEl ? String(kindEl.value || 'invariant').trim() : 'invariant',
        confidence: confEl ? String(confEl.value || 'medium').trim() : 'medium'
      };
      if (scope === 'project') {
        payload.project_id = projectID;
      }
      pendingKnowledgeOps.add(opKey);
      if (target) target.disabled = true;
      apiFetch('/api/v1/knowledge/facts', {
        method: 'POST',
        json: payload
      }).then(() => {
        state.addingFactOpen = false;
        showToast(tr('knowledge.fact.added_toast', 'Fact added', 'ファクトを追加しました'));
        return refreshKnowledgeAndOps();
      }).catch((err) => showToast((err && err.message) ? err.message : tr('common.request_failed', 'Request failed', 'リクエストに失敗しました'), true)).finally(() => {
        pendingKnowledgeOps.delete(opKey);
        if (target) target.disabled = false;
      });
    },
    'knowledge-fact-scope': (target) => {
      state.knowledgeFactScope = String((target && target.dataset && target.dataset.scope) || 'all').trim() || 'all';
      renderKnowledgeView();
    },
    'undo-fact': (target) => {
      const sha = String((target && target.dataset && target.dataset.sha) || '').trim();
      const projectID = String((target && target.dataset && target.dataset.projectId) || '').trim();
      if (!sha) return;
      const opKey = `undo-fact:${projectID}:${sha}`;
      if (pendingKnowledgeOps.has(opKey) || (target && target.disabled)) return;
      pendingKnowledgeOps.add(opKey);
      if (target) target.disabled = true;
      apiFetch(`/api/v1/facts/${encodeURIComponent(sha)}/undo`, {
        method: 'POST',
        json: { project_id: projectID }
      }).then(() => {
        showToast(tr('knowledge.fact.undone_toast', 'Fact reverted', 'ファクトを取り消しました'));
        return refreshKnowledgeAndOps();
      }).catch((err) => showToast((err && err.message) ? err.message : tr('common.request_failed', 'Request failed', 'リクエストに失敗しました'), true)).finally(() => {
        pendingKnowledgeOps.delete(opKey);
        if (target) target.disabled = false;
      });
    },
    'delete-global-fact': (target) => {
      const id = String((target && target.dataset && target.dataset.id) || '').trim();
      if (!id) return;
      const opKey = `delete-global-fact:${id}`;
      if (pendingKnowledgeOps.has(opKey) || (target && target.disabled)) return;
      if (target.dataset.armed !== '1') {
        target.dataset.armed = '1';
        if (target.classList) {
          target.classList.remove('ghost');
          target.classList.add('soft-red');
        }
        target.innerHTML = `${ico('trash', 12)}<span>${esc(tr('knowledge.delete_confirm', 'Confirm delete', '削除を確定'))}</span>`;
        if (target._aceDisarmTimer) clearTimeout(target._aceDisarmTimer);
        target._aceDisarmTimer = setTimeout(() => {
          target._aceDisarmTimer = null;
          if (pendingKnowledgeOps.has(opKey) || target.isConnected === false) return;
          if (!target.dataset || target.dataset.armed !== '1') return;
          target.dataset.armed = '0';
          if (target.classList) {
            target.classList.remove('soft-red');
            target.classList.add('ghost');
          }
          target.innerHTML = `${ico('trash', 12)}<span>${esc(tr('knowledge.delete', 'Delete', '削除'))}</span>`;
        }, 3000);
        return;
      }
      if (target._aceDisarmTimer) {
        clearTimeout(target._aceDisarmTimer);
        target._aceDisarmTimer = null;
      }
      pendingKnowledgeOps.add(opKey);
      if (target) target.disabled = true;
      apiFetch(`/api/v1/knowledge/global-facts/${encodeURIComponent(id)}`, {
        method: 'DELETE'
      }).then(() => {
        showToast(tr('knowledge.fact.deleted_toast', 'Fact removed', 'ファクトを削除しました'));
        return refreshKnowledgeAndOps();
      }).catch((err) => showToast((err && err.message) ? err.message : tr('common.request_failed', 'Request failed', 'リクエストに失敗しました'), true)).finally(() => {
        pendingKnowledgeOps.delete(opKey);
        if (target) target.disabled = false;
      });
    },
    'edit-owner-profile': () => {
      state.editingOwnerProfile = true;
      renderKnowledgeView();
    },
    'cancel-owner-profile': () => {
      state.editingOwnerProfile = false;
      renderKnowledgeView();
      flushPendingConsolidationRefresh();
    },
    'save-owner-profile': (target) => {
      const opKey = 'save-owner-profile';
      if (pendingKnowledgeOps.has(opKey) || (target && target.disabled)) return;
      const ta = el('knowledge-owner-textarea');
      const content = ta ? String(ta.value || '') : '';
      pendingKnowledgeOps.add(opKey);
      if (target) target.disabled = true;
      apiFetch('/api/v1/knowledge/owner-profile', {
        method: 'PUT',
        json: { content }
      }).then(() => {
        state.editingOwnerProfile = false;
        showToast(tr('knowledge.owner_profile_saved', 'Owner profile saved', 'オーナープロファイルを保存しました'));
        if (state.pendingConsolidationRefresh) {
          state.pendingConsolidationRefresh = false;
          return refreshKnowledgeAndOps();
        }
        return AceLab.loadKnowledge();
      }).catch((err) => showToast((err && err.message) ? err.message : tr('common.request_failed', 'Request failed', 'リクエストに失敗しました'), true)).finally(() => {
        pendingKnowledgeOps.delete(opKey);
        if (target) target.disabled = false;
      });
    },
    'toggle-add-rule': () => {
      state.addingRuleOpen = !Boolean(state.addingRuleOpen);
      renderKnowledgeView();
      if (!state.addingRuleOpen) {
        flushPendingConsolidationRefresh();
      }
    },
    'submit-new-rule': (target) => {
      const opKey = 'new-rule';
      if (pendingKnowledgeOps.has(opKey) || (target && target.disabled)) return;
      const nameEl = el('knowledge-new-rule-name');
      const bodyEl = el('knowledge-new-rule-content');
      const name = nameEl ? String(nameEl.value || '').trim() : '';
      const content = bodyEl ? String(bodyEl.value || '') : '';
      if (!name || !content.trim()) {
        showToast(tr('knowledge.rule_required_error', 'Enter both a rule name and rule content.', 'ルール名とルール内容の両方を入力してください。'), true);
        return;
      }
      pendingKnowledgeOps.add(opKey);
      if (target) target.disabled = true;
      apiFetch(`/api/v1/knowledge/rules/${encodeURIComponent(name)}`, {
        method: 'PUT',
        json: { content }
      }).then(() => {
        state.addingRuleOpen = false;
        showToast(tr('knowledge.rule_saved_toast', 'Rule saved', 'ルールを保存しました'));
        if (state.pendingConsolidationRefresh) {
          state.pendingConsolidationRefresh = false;
          return refreshKnowledgeAndOps();
        }
        return AceLab.loadKnowledge();
      }).catch((err) => showToast((err && err.message) ? err.message : tr('common.request_failed', 'Request failed', 'リクエストに失敗しました'), true)).finally(() => {
        pendingKnowledgeOps.delete(opKey);
        if (target) target.disabled = false;
      });
    },
    'edit-rule': (target) => {
      const name = String((target && target.dataset && target.dataset.name) || '').trim();
      if (!name) return;
      state.editingRuleName = name;
      renderKnowledgeView();
    },
    'cancel-rule-edit': () => {
      state.editingRuleName = null;
      renderKnowledgeView();
      flushPendingConsolidationRefresh();
    },
    'save-rule-edit': (target) => {
      const name = String((target && target.dataset && target.dataset.name) || '').trim();
      const bodyEl = el('knowledge-edit-rule-content');
      if (!name) return;
      const opKey = `save-rule:${name}`;
      if (pendingKnowledgeOps.has(opKey) || (target && target.disabled)) return;
      const content = bodyEl ? String(bodyEl.value || '') : '';
      pendingKnowledgeOps.add(opKey);
      if (target) target.disabled = true;
      apiFetch(`/api/v1/knowledge/rules/${encodeURIComponent(name)}`, {
        method: 'PUT',
        json: { content }
      }).then(() => {
        state.editingRuleName = null;
        showToast(tr('knowledge.rule_saved_toast', 'Rule saved', 'ルールを保存しました'));
        if (state.pendingConsolidationRefresh) {
          state.pendingConsolidationRefresh = false;
          return refreshKnowledgeAndOps();
        }
        return AceLab.loadKnowledge();
      }).catch((err) => showToast((err && err.message) ? err.message : tr('common.request_failed', 'Request failed', 'リクエストに失敗しました'), true)).finally(() => {
        pendingKnowledgeOps.delete(opKey);
        if (target) target.disabled = false;
      });
    },
    'delete-rule': (target) => {
      const name = String((target && target.dataset && target.dataset.name) || '').trim();
      if (!name) return;
      const opKey = `delete-rule:${name}`;
      if (pendingKnowledgeOps.has(opKey) || (target && target.disabled)) return;
      if (target.dataset.armed !== '1') {
        target.dataset.armed = '1';
        if (target.classList) {
          target.classList.remove('ghost');
          target.classList.add('soft-red');
        }
        target.innerHTML = `${ico('trash', 12)}<span>${esc(tr('knowledge.delete_confirm', 'Confirm delete', '削除を確定'))}</span>`;
        if (target._aceDisarmTimer) clearTimeout(target._aceDisarmTimer);
        target._aceDisarmTimer = setTimeout(() => {
          target._aceDisarmTimer = null;
          if (pendingKnowledgeOps.has(opKey) || target.isConnected === false) return;
          if (!target.dataset || target.dataset.armed !== '1') return;
          target.dataset.armed = '0';
          if (target.classList) {
            target.classList.remove('soft-red');
            target.classList.add('ghost');
          }
          const origLabel = target.dataset.overridden === '1'
            ? tr('tasks.reset', 'Reset to default', '既定に戻す')
            : tr('knowledge.delete', 'Delete', '削除');
          target.innerHTML = `${ico('trash', 12)}<span>${esc(origLabel)}</span>`;
        }, 3000);
        return;
      }
      if (target._aceDisarmTimer) {
        clearTimeout(target._aceDisarmTimer);
        target._aceDisarmTimer = null;
      }
      pendingKnowledgeOps.add(opKey);
      if (target) target.disabled = true;
      apiFetch(`/api/v1/knowledge/rules/${encodeURIComponent(name)}`, {
        method: 'DELETE'
      }).then((res) => {
        const reverted = Boolean(res && res.reverted_to_config);
        showToast(
          reverted
            ? tr('knowledge.rule_reverted_toast', 'Rule reverted to config default', 'ルールを設定の既定値に戻しました')
            : tr('knowledge.rule_deleted_toast', 'Rule deleted', 'ルールを削除しました')
        );
        return AceLab.loadKnowledge();
      }).catch((err) => showToast((err && err.message) ? err.message : tr('common.request_failed', 'Request failed', 'リクエストに失敗しました'), true)).finally(() => {
        pendingKnowledgeOps.delete(opKey);
        if (target) target.disabled = false;
      });
    },
    /* --- Model Profiles Actions --- */
    'profiles-subtab': (target) => {
      const next = String((target && target.dataset && target.dataset.subtab) || 'profiles').trim();
      state.profilesSubtab = next === 'engines' ? 'engines' : 'profiles';
      renderProfilesView({ force: true });
    },
    'profiles-open-settings-models': () => {
      if (typeof AceLab.switchView === 'function') {
        AceLab.switchView('settings', { section: 'models' });
      }
    },
    'select-profile': (target) => {
      const pid = String((target && target.dataset && target.dataset.profileId) || '').trim();
      if (!pid) return;
      state.selectedProfileId = pid;
      state.profilesSubtab = 'profiles';
      const sel = findSelectedProfile();
      if (sel) {
        state.profileDraft = cloneProfileEffective(sel.effective);
        profileDraftOwnerId = sel.profile_id;
      }
      const resolvedPid = (sel && sel.profile_id) || pid;
      state.profileDirty = false;
      state.profileSaveState = pendingProfileOps.has(resolvedPid) ? 'saving' : 'idle';
      state.profileSaveError = '';
      if (typeof AceLab.syncViewHash === 'function') {
        AceLab.syncViewHash('profiles', { profileId: resolvedPid });
      }
      renderProfilesView({ force: true });
      flushPendingConsolidationRefresh();
    },
    'profile-toggle': (target) => {
      const fieldPath = String((target && target.dataset && target.dataset.profileField) || '').trim();
      const parts = fieldPath.split('.');
      if (parts.length !== 2) return;
      const sel = findSelectedProfile();
      if (!sel) return;
      const activePid = state.selectedProfileId || sel.profile_id;
      if (pendingProfileOps.has(activePid) || pendingProfileOps.has(sel.profile_id)) return;
      if (!state.profileDraft || profileDraftOwnerId !== sel.profile_id) {
        state.profileDraft = cloneProfileEffective(sel.effective);
        profileDraftOwnerId = sel.profile_id;
      }
      const [sec, key] = parts;
      if (!state.profileDraft[sec] || typeof state.profileDraft[sec] !== 'object') return;
      state.profileDraft[sec][key] = !Boolean(state.profileDraft[sec][key]);
      state.profileDirty = true;
      if (!pendingProfileOps.has(activePid)) {
        state.profileSaveState = 'idle';
      }
      state.profileSaveError = '';
      renderProfilesView({ force: true });
    },
    'profile-seg': (target) => {
      const fieldPath = String((target && target.dataset && target.dataset.profileField) || '').trim();
      const val = String((target && target.dataset && target.dataset.val) || '').trim();
      const parts = fieldPath.split('.');
      if (parts.length !== 2 || !val) return;
      const sel = findSelectedProfile();
      if (!sel) return;
      const activePid = state.selectedProfileId || sel.profile_id;
      if (pendingProfileOps.has(activePid) || pendingProfileOps.has(sel.profile_id)) return;
      if (!state.profileDraft || profileDraftOwnerId !== sel.profile_id) {
        state.profileDraft = cloneProfileEffective(sel.effective);
        profileDraftOwnerId = sel.profile_id;
      }
      const [sec, key] = parts;
      if (!state.profileDraft[sec] || typeof state.profileDraft[sec] !== 'object') return;
      state.profileDraft[sec][key] = val;
      state.profileDirty = true;
      if (!pendingProfileOps.has(activePid)) {
        state.profileSaveState = 'idle';
      }
      state.profileSaveError = '';
      renderProfilesView({ force: true });
    },
    'profile-discard': () => {
      const sel = findSelectedProfile();
      if (!sel) return;
      const activePid = state.selectedProfileId || sel.profile_id;
      if (pendingProfileOps.has(activePid) || pendingProfileOps.has(sel.profile_id)) return;
      state.profileDraft = cloneProfileEffective(sel.effective);
      profileDraftOwnerId = sel.profile_id;
      state.profileDirty = false;
      state.profileSaveState = 'idle';
      state.profileSaveError = '';
      renderProfilesView({ force: true });
      flushPendingConsolidationRefresh();
    },
    'profile-save': (target) => {
      if (state.profileSaveState === 'saving' || (target && target.disabled)) return;
      const sel = findSelectedProfile();
      if (!sel || !state.profileDraft) return;
      const pid = state.selectedProfileId || sel.profile_id;
      if (!pid || pendingProfileOps.has(pid)) return;
      if (!state.selectedProfileId) state.selectedProfileId = pid;
      const rawHandoff = state.profileDraft.context_policy
        ? state.profileDraft.context_policy.handoff_threshold_pct
        : undefined;
      const handoffPct = Number(rawHandoff);
      if (
        rawHandoff === '' ||
        rawHandoff === null ||
        rawHandoff === undefined ||
        !Number.isInteger(handoffPct) ||
        handoffPct < 1 ||
        handoffPct > 99
      ) {
        const msg = tr(
          'profiles.field.handoff_pct.invalid',
          'Context handoff threshold must be an integer between 1 and 99.',
          '引き継ぎ開始しきい値は 1〜99 の整数で指定してください。'
        );
        state.profileSaveState = 'error';
        state.profileSaveError = msg;
        showToast(msg, true);
        renderProfilesView({ force: true });
        return;
      }
      const payload = cloneProfileEffective(state.profileDraft);
      pendingProfileOps.add(pid);
      state.profileSaveState = 'saving';
      state.profileSaveError = '';
      const bar = el('profile-save-bar');
      if (bar) bar.innerHTML = buildProfileSaveBarHTML(sel);
      apiFetch(`/api/v1/profiles/${encodeURIComponent(pid)}`, {
        method: 'PATCH',
        json: payload
      }).then((updated) => {
        pendingProfileOps.delete(pid);
        if (updated && state.profilesData && Array.isArray(state.profilesData.profiles)) {
          const idx = state.profilesData.profiles.findIndex((p) => p && p.profile_id === pid);
          if (idx >= 0) state.profilesData.profiles[idx] = updated;
        }
        if (state.selectedProfileId === pid) {
          state.profileDraft = cloneProfileEffective((updated && updated.effective) || payload);
          profileDraftOwnerId = pid;
          state.profileDirty = false;
          state.profileSaveState = 'saved';
          state.profileSaveError = '';
        }
        showToast(tr('profiles.saved_toast', 'Profile changes saved', 'プロファイルの変更を保存しました'));
        if (state.selectedProfileId === pid) {
          renderProfilesView({ force: true });
        } else if (!hasActiveInlineEditor('profiles')) {
          renderProfilesView();
        }
        if (typeof AceLab.loadProfiles === 'function' && !hasActiveInlineEditor('profiles')) {
          AceLab.loadProfiles().catch(() => {});
        }
        if (!flushPendingConsolidationRefresh() && typeof AceLab.loadOps === 'function') {
          AceLab.loadOps().catch(() => {});
        }
      }).catch((err) => {
        pendingProfileOps.delete(pid);
        const errMsg = (err && err.message) ? String(err.message) : tr('profiles.save_failed', 'Save failed', '保存に失敗しました');
        if (state.selectedProfileId === pid) {
          state.profileSaveState = 'error';
          state.profileSaveError = errMsg;
          renderProfilesView({ force: true });
        }
        showToast(errMsg, true);
      }).finally(() => {
        pendingProfileOps.delete(pid);
      });
    },
    'profile-reset': (target) => {
      if (state.profileSaveState === 'saving' || (target && target.disabled)) return;
      const sel = findSelectedProfile();
      if (!sel) return;
      const pid = state.selectedProfileId || sel.profile_id;
      if (!pid || pendingProfileOps.has(pid)) return;
      if (!state.selectedProfileId) state.selectedProfileId = pid;
      pendingProfileOps.add(pid);
      state.profileSaveState = 'saving';
      state.profileSaveError = '';
      const bar = el('profile-save-bar');
      if (bar) bar.innerHTML = buildProfileSaveBarHTML(sel);
      apiFetch(`/api/v1/profiles/${encodeURIComponent(pid)}/override`, {
        method: 'DELETE'
      }).then((resetView) => {
        pendingProfileOps.delete(pid);
        if (resetView && state.profilesData && Array.isArray(state.profilesData.profiles)) {
          const idx = state.profilesData.profiles.findIndex((p) => p && p.profile_id === pid);
          if (idx >= 0) state.profilesData.profiles[idx] = resetView;
        }
        if (state.selectedProfileId === pid) {
          state.profileDraft = cloneProfileEffective((resetView && resetView.effective) || sel.baseline);
          profileDraftOwnerId = pid;
          state.profileDirty = false;
          state.profileSaveState = 'idle';
          state.profileSaveError = '';
        }
        showToast(tr('profiles.reset_toast', 'Profile reset to config defaults', 'プロファイルを既定値に戻しました'));
        if (state.selectedProfileId === pid) {
          renderProfilesView({ force: true });
        } else if (!hasActiveInlineEditor('profiles')) {
          renderProfilesView();
        }
        if (typeof AceLab.loadProfiles === 'function' && !hasActiveInlineEditor('profiles')) {
          AceLab.loadProfiles().catch(() => {});
        }
        if (!flushPendingConsolidationRefresh() && typeof AceLab.loadOps === 'function') {
          AceLab.loadOps().catch(() => {});
        }
      }).catch((err) => {
        pendingProfileOps.delete(pid);
        const errMsg = (err && err.message) ? String(err.message) : tr('profiles.save_failed', 'Save failed', '保存に失敗しました');
        if (state.selectedProfileId === pid) {
          state.profileSaveState = 'error';
          state.profileSaveError = errMsg;
          renderProfilesView({ force: true });
        }
        showToast(errMsg, true);
      }).finally(() => {
        pendingProfileOps.delete(pid);
      });
    },
    'profile-open-edit-mode': (target) => {
      if (typeof AceLab.openPopover !== 'function') return;
      const sel = findSelectedProfile();
      if (!sel) return;
      const draft = state.profileDraft || cloneProfileEffective(sel.effective);
      const cur = (draft.edit_strategy && draft.edit_strategy.mode) || 'acp_native';
      const modes = ['acp_native', 'fuzzy_4stage', 'hashline', 'v4a_apply_patch', 'read_only'];
      const rows = modes.map((m) => {
        const same = cur === m;
        return `<button type="button" class="menu-item" data-action="profile-select-edit-mode" data-val="${m}">
          <span class="menu-item-left"><span>${esc(tr(`profiles.edit_mode.${m}`, m, m))}</span></span>
          ${same ? `<span class="menu-badge-ok">${ico('check', 13)}</span>` : ''}
        </button>`;
      }).join('');
      const html = `<div class="menu-section-label">${esc(tr('profiles.field.edit_mode.title', 'Edit method', '編集方式'))}</div>${rows}`;
      AceLab.openPopover('profile-edit-mode', html, { anchorEl: target, placement: 'bottom-end', width: 248 });
    },
    'profile-select-edit-mode': (target) => {
      const val = String((target && target.dataset && target.dataset.val) || '').trim();
      if (!val) return;
      if (typeof AceLab.closePopover === 'function') AceLab.closePopover(true);
      const sel = findSelectedProfile();
      if (!sel) return;
      const activePid = state.selectedProfileId || sel.profile_id;
      if (pendingProfileOps.has(activePid) || pendingProfileOps.has(sel.profile_id)) return;
      if (!state.profileDraft || profileDraftOwnerId !== sel.profile_id) {
        state.profileDraft = cloneProfileEffective(sel.effective);
        profileDraftOwnerId = sel.profile_id;
      }
      state.profileDraft.edit_strategy.mode = val;
      state.profileDirty = true;
      if (!pendingProfileOps.has(activePid)) {
        state.profileSaveState = 'idle';
      }
      state.profileSaveError = '';
      renderProfilesView({ force: true });
    },
    /* --- Learning Settings Actions --- */
    'settings-toggle-learning': (target) => {
      const field = String((target && target.dataset && target.dataset.field) || '').trim();
      if (field !== 'auto_adjudicate' && field !== 'auto_macro_synthesis') return;
      const curVal = state.settings && typeof state.settings[field] === 'boolean'
        ? state.settings[field]
        : true;
      dispatchLearningSettingsPatch({ [field]: !curVal });
    },
    'settings-step-prune-epochs': (target) => {
      const ds = (target && target.dataset) || {};
      const dir = Number(ds.dir || 0);
      if (!Number.isFinite(dir) || dir === 0) return;
      const curRaw = Number((state.settings && state.settings.prune_idle_epochs) ?? ds.cur ?? 0);
      const cur = Number.isInteger(curRaw) && (curRaw === 0 || (curRaw >= 10 && curRaw <= 1000)) ? curRaw : 0;
      let next = cur;
      if (dir > 0) {
        next = cur === 0 ? 10 : Math.min(1000, cur + 10);
      } else {
        next = cur <= 10 ? 0 : Math.max(10, cur - 10);
      }
      if (next !== cur) {
        dispatchLearningSettingsPatch({ prune_idle_epochs: next });
      }
    },
    'settings-reset-prune-epochs': () => {
      dispatchLearningSettingsPatch({ prune_idle_epochs: 0 });
    }
  });

  function dispatchLearningSettingsPatch(partialPatch) {
    const patchFn = typeof AceLab.dispatchSettingsPatch === 'function'
      ? AceLab.dispatchSettingsPatch
      : (typeof AceLab.patchSettings === 'function' ? AceLab.patchSettings : null);
    if (patchFn) {
      Promise.resolve(patchFn(partialPatch)).catch((err) => showToast((err && err.message) || String(err), true));
    }
  }

  function handleViewFieldChange(evt) {
    const target = evt && evt.target;
    if (!target) return;

    if (target.dataset && target.dataset.settingsLearningField === 'prune_idle_epochs') {
      const curRaw = Number((state.settings && state.settings.prune_idle_epochs) || 0);
      const curVal = Number.isInteger(curRaw) && (curRaw === 0 || (curRaw >= 10 && curRaw <= 1000)) ? curRaw : 0;
      const rawText = String(target.value !== undefined ? target.value : '').trim();
      const validInt = /^\d+$/.test(rawText);
      const parsed = validInt ? Number(rawText) : Number.NaN;
      const inRange = validInt && Number.isInteger(parsed) && (parsed === 0 || (parsed >= 10 && parsed <= 1000));
      if (!inRange) {
        target.value = String(curVal);
        showToast(tr(
          'settings.learning.prune_idle_epochs.invalid',
          'Enter 0 (inherit daemon default) or an integer between 10 and 1000 epochs.',
          '0（デーモン既定値を継承）または 10〜1000 の整数を入力してください。'
        ), true);
        renderSettingsView();
        return;
      }
      target.value = String(parsed);
      if (parsed !== curVal) {
        dispatchLearningSettingsPatch({ prune_idle_epochs: parsed });
      }
      return;
    }

    handleViewFieldMutation(evt);
  }

  function handleViewFieldMutation(evt) {
    const target = evt && evt.target;
    if (!target) return;

    if (target.id === 'tasks-search-in') {
      state.tasksSearch = String(target.value || '');
      const body = el('tasks-list-body');
      const data = state.tasksData || state.opsData;
      if (body && data) {
        const jobs = Array.isArray(data.scheduled_jobs) ? data.scheduled_jobs : [];
        const incidents = Array.isArray(data.incidents) ? data.incidents : [];
        body.innerHTML = buildTasksListHTML(jobs, incidents);
      }
      return;
    }

    if (target.id === 'task-edit-schedule') {
      const preview = el('task-schedule-preview');
      if (preview) {
        const val = String(target.value || '').trim();
        preview.textContent = val
          ? formatCronSchedule(val)
          : tr('tasks.cron_hint', 'Standard 5-field cron (min hour day month weekday), e.g. 0 * * * *', '標準の5フィールド cron (分 時 日 月 曜日)。例: 0 * * * *');
      }
      return;
    }

    if (target.id === 'knowledge-owner-textarea') {
      const val = String(target.value || '');
      const approx = Math.ceil(val.length / 4);
      const liveEl = el('owner-token-live');
      const fillEl = el('owner-budget-fill');
      const kd = state.knowledgeData;
      const maxTok = Number(
        (liveEl && liveEl.dataset && liveEl.dataset.maxTokens) ||
        (kd && kd.owner_profile && kd.owner_profile.max_tokens) ||
        800
      );
      if (liveEl) liveEl.textContent = `${approx} / ${maxTok}`;
      if (fillEl) {
        const pct = maxTok > 0 ? Math.min(100, Math.round((approx / maxTok) * 100)) : 0;
        if (fillEl.style) fillEl.style.width = `${pct}%`;
        if (fillEl.classList) {
          fillEl.classList.toggle('err', approx > maxTok);
          fillEl.classList.toggle('warn', approx <= maxTok && pct >= 80);
        }
      }
      return;
    }

    if (target.id === 'knowledge-fact-scope') {
      const wrap = el('knowledge-fact-project-wrap');
      if (wrap) {
        wrap.hidden = String(target.value || 'global') !== 'project';
      }
      return;
    }

    if (target.id === 'knowledge-reflect-project') {
      reflectProjectId = String(target.value || '').trim();
      return;
    }

    const fieldPath = (target.dataset && target.dataset.profileField) ||
      (typeof target.getAttribute === 'function' ? target.getAttribute('data-profile-field') : '');
    if (!fieldPath) return;

    const profilesHost = el('profiles-host');
    const inProfiles = Boolean(
      (typeof target.closest === 'function' && target.closest('#profiles-host')) ||
      (profilesHost && typeof profilesHost.contains === 'function' && profilesHost.contains(target)) ||
      state.view === 'profiles'
    );
    if (!inProfiles) return;

    const parts = String(fieldPath).split('.');
    if (parts.length !== 2) return;
    const sel = findSelectedProfile();
    if (!sel) return;
    const activePid = state.selectedProfileId || sel.profile_id;
    if (pendingProfileOps.has(activePid) || pendingProfileOps.has(sel.profile_id)) {
      state.profileSaveState = 'saving';
      const bar = el('profile-save-bar');
      if (bar) {
        bar.innerHTML = buildProfileSaveBarHTML(sel);
      }
      return;
    }
    if (!state.profileDraft || profileDraftOwnerId !== sel.profile_id) {
      state.profileDraft = cloneProfileEffective(sel.effective);
      profileDraftOwnerId = sel.profile_id;
    }
    const [sec, key] = parts;
    if (!state.profileDraft[sec] || typeof state.profileDraft[sec] !== 'object') return;

    if (sec === 'workflow_policy' && key === 'middleware') {
      const mwId = String((target.dataset && target.dataset.mwId) || target.value || '').trim();
      if (!mwId) return;
      const cur = Array.isArray(state.profileDraft.workflow_policy.middleware)
        ? state.profileDraft.workflow_policy.middleware.slice()
        : [];
      const has = cur.includes(mwId);
      if (target.checked && !has) {
        cur.push(mwId);
      } else if (!target.checked && has) {
        cur.splice(cur.indexOf(mwId), 1);
      }
      state.profileDraft.workflow_policy.middleware = cur;
    } else if (target.type === 'number') {
      const rawStr = String(target.value ?? '').trim();
      if (sec === 'context_policy' && key === 'handoff_threshold_pct') {
        const num = rawStr === '' ? 0 : Number(rawStr);
        state.profileDraft[sec][key] = Number.isFinite(num) ? num : 0;
      } else {
        const parsed = rawStr === '' ? 0 : parseInt(rawStr, 10);
        state.profileDraft[sec][key] = Number.isFinite(parsed) && parsed >= 0 ? parsed : 0;
      }
    } else {
      state.profileDraft[sec][key] = String(target.value ?? '');
    }

    state.profileDirty = true;
    if (!pendingProfileOps.has(activePid)) {
      state.profileSaveState = 'idle';
    }
    state.profileSaveError = '';
    const bar = el('profile-save-bar');
    if (bar) {
      bar.innerHTML = buildProfileSaveBarHTML(sel);
    }
  }

  let pendingFocusOutFlushTimer = null;
  function handleViewFieldFocusOut(evt) {
    if (!state.pendingConsolidationRefresh) return;
    const target = evt && evt.target;
    const tag = String((target && target.tagName) || '').toUpperCase();
    if (tag !== 'INPUT' && tag !== 'TEXTAREA' && tag !== 'SELECT') return;
    if (pendingFocusOutFlushTimer !== null) {
      clearTimeout(pendingFocusOutFlushTimer);
      pendingFocusOutFlushTimer = null;
    }
    pendingFocusOutFlushTimer = setTimeout(() => {
      pendingFocusOutFlushTimer = null;
      flushPendingConsolidationRefresh();
    }, 0);
  }

  if (typeof document !== 'undefined' && document && typeof document.addEventListener === 'function') {
    document.addEventListener('input', handleViewFieldMutation);
    document.addEventListener('change', handleViewFieldChange);
    document.addEventListener('focusout', handleViewFieldFocusOut);
  }

  Object.assign(AceLab, {
    isFlowNodeFailed,
    flowNodeClass,
    flowNodeStatusLabel,
    computeUnifiedFlowLayout,
    buildFlowNodeHTML,
    hydrateSelectedFlowNode,
    renderNodeInspector,
    panToFlowRun,
    panToNode,
    syncFlowQuickBar,
    scrollToNow,
    updateNowButtonState,
    handleFlowViewportResize,
    isExpectedFlowScroll,
    setupNowObserver,
    updateNowVisibilityFallback,
    renderFlowView,
    renderOpsView,
    renderTasksView,
    renderKnowledgeView,
    renderProfilesView,
    hasActiveInlineEditor,
    isIncidentActive,
    formatKnowledgeSource,
    formatCronSchedule,
    proposalSourceTone,
    proposalSourceTitle,
    loadKnowledgeLearningData,
    parseProposalAdjudication,
    formatConsolidateToast,
    isConsolidationRunning,
    formatConsolidateButtonLabel,
    applyConsolidationStatus,
    flushPendingConsolidationRefresh,
    loadSettings,
    renderSettingsView,
    scrollToSettingsSection,
    settingsAvailableModels,
    findSettingsModelChoice
  });
})();
