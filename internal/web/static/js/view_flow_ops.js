'use strict';

(() => {
  const AceLab = (window.AceLab = window.AceLab || {});
  const {
    state, el, esc, safeTone, monogramHTML, showToast, apiFetch,
    projectByID, formatTime, isPhoneViewport, findFlowNode
  } = AceLab;

  const MAX_NODES_PER_COL = 3;
  const MAX_NODES_PER_ROW_COMPACT = 2;
  const CLUSTER_HEAD_H = 44;
  const CLUSTER_PAD_X = 24;
  const CLUSTER_PAD_X_COMPACT = 18;
  const CLUSTER_PAD_TOP = 24;
  const CLUSTER_PAD_TOP_COMPACT = 18;
  const CLUSTER_PAD_BOTTOM = 28;
  const CLUSTER_PAD_BOTTOM_COMPACT = 22;
  const LINEAR_Y_WAVE = [0, 28, 52, 20];
  const LINEAR_X_WAVE_COMPACT = [0, 36, 16, 48];
  const SINGLETON_PARITY_Y = 12;
  const SINGLETON_PARITY_X_COMPACT = 14;
  const FLOW_GAP_X = 64;
  const FLOW_GAP_Y_COMPACT = 46;
  const CLUSTER_WAVE_Y = [0, 32, 16, 44];
  const CLUSTER_WAVE_X_COMPACT = [0, 14, 7];
  const BOARD_PAD_X = 28;
  const BOARD_PAD_Y = 24;
  const BOARD_PAD_X_COMPACT = 14;
  const BOARD_PAD_Y_COMPACT = 16;

  let expectedFlowScroll = null;
  let lastBoardSize = { w: 600, h: 240 };
  let opsReflectRunning = false;
  let proposalSourceFilter = 'all';
  let settingsLoadSeq = 0;
  let pendingSettingsScroll = null;
  const pendingProposalOps = new Set();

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

  function flowNodeClass(n) {
    if (n.status === 'done') return 'done';
    if (isFlowNodeFailed(n)) return n.resolution_state === 'unresolved' ? 'failed' : 'resolved';
    if (n.status === 'canceled') return 'resolved';
    if (n.status === 'running') return n.kind === 'exec' ? 'exec' : 'review';
    return 'queued';
  }

  function flowNodeStatusLabel(n) {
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
    if (n.status === 'canceled') return { text: 'CANCELED', cls: '' };
    return { text: 'QUEUED', cls: '' };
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

  function layoutFlowNodes2D(run, compact) {
    const isCompact = Boolean(compact);
    const nodeW = isCompact ? 168 : 214;
    const nodeH = isCompact ? 84 : 86;
    const colGap = isCompact ? 14 : 58;
    const rowGap = isCompact ? 34 : 24;
    const padX = isCompact ? CLUSTER_PAD_X_COMPACT : CLUSTER_PAD_X;
    const padTop = isCompact ? CLUSTER_PAD_TOP_COMPACT : CLUSTER_PAD_TOP;
    const padBottom = isCompact ? CLUSTER_PAD_BOTTOM_COMPACT : CLUSTER_PAD_BOTTOM;
    const groupCap = isCompact ? MAX_NODES_PER_ROW_COMPACT : MAX_NODES_PER_COL;

    const nodes = run && Array.isArray(run.nodes) ? run.nodes.filter(Boolean) : [];
    const edges = run && Array.isArray(run.edges) ? run.edges.filter(Boolean) : [];

    if (nodes.length === 0) {
      return {
        width: Math.max(isCompact ? 280 : 300, nodeW + padX * 2),
        height: CLUSTER_HEAD_H + 88,
        nodes: [],
        colCount: 0,
        rowCount: 0,
        isLinear: false,
        contentLeft: padX,
        contentRight: padX + nodeW,
        contentTop: CLUSTER_HEAD_H + padTop,
        contentBottom: CLUSTER_HEAD_H + padTop + nodeH,
        nodeW,
        nodeH,
        colGap,
        rowGap,
        padX,
        padTop,
        padBottom
      };
    }

    const nodeSet = new Set(nodes.map((n) => n.id));
    const parentsById = new Map();
    for (const e of edges) {
      if (!nodeSet.has(e.from) || !nodeSet.has(e.to) || e.from === e.to) continue;
      if (!parentsById.has(e.to)) parentsById.set(e.to, []);
      parentsById.get(e.to).push(e.from);
    }

    const byWave = new Map();
    for (const n of nodes) {
      const w = Number(n.wave_index || 1);
      if (!byWave.has(w)) byWave.set(w, []);
      byWave.get(w).push(n);
    }
    const waveKeys = Array.from(byWave.keys()).sort((a, b) => a - b);

    const orderInPrev = new Map();
    const logicalGroups = [];
    for (const w of waveKeys) {
      const waveNodes = byWave.get(w).slice();
      const baryMap = new Map();
      for (const n of waveNodes) {
        const ps = parentsById.get(n.id) || [];
        let sum = 0;
        let cnt = 0;
        for (const pid of ps) {
          if (orderInPrev.has(pid)) {
            sum += orderInPrev.get(pid);
            cnt++;
          }
        }
        baryMap.set(n.id, cnt > 0 ? sum / cnt : Number.POSITIVE_INFINITY);
      }
      waveNodes.sort((a, b) => {
        const ba = baryMap.get(a.id);
        const bb = baryMap.get(b.id);
        if (ba !== bb) {
          if (!Number.isFinite(ba)) return 1;
          if (!Number.isFinite(bb)) return -1;
          return ba - bb;
        }
        const ca = a.completed_order > 0 ? a.completed_order : Number.MAX_SAFE_INTEGER;
        const cb = b.completed_order > 0 ? b.completed_order : Number.MAX_SAFE_INTEGER;
        if (ca !== cb) return ca - cb;
        return String(a.id).localeCompare(String(b.id));
      });
      waveNodes.forEach((n, idx) => {
        orderInPrev.set(n.id, idx);
      });
      for (let i = 0; i < waveNodes.length; i += groupCap) {
        logicalGroups.push({
          wave: w,
          subIdx: Math.floor(i / groupCap),
          nodes: waveNodes.slice(i, i + groupCap)
        });
      }
    }

    const isLinear = logicalGroups.every((g) => g.nodes.length === 1);
    const placedNodes = [];
    const contentTop = CLUSTER_HEAD_H + padTop;
    const contentLeft = padX;

    if (!isCompact) {
      // Desktop: strictly Left -> Right (gridCol = colIdx)
      const colCount = logicalGroups.length;
      let contentH = 0;

      if (isLinear) {
        logicalGroups.forEach((group, colIdx) => {
          const node = group.nodes[0];
          const x = contentLeft + colIdx * (nodeW + colGap);
          const waveOff = colCount >= 2 ? LINEAR_Y_WAVE[colIdx % LINEAR_Y_WAVE.length] : 0;
          const y = contentTop + waveOff;
          if (waveOff + nodeH > contentH) contentH = waveOff + nodeH;
          placedNodes.push({
            node,
            id: node.id,
            x,
            y,
            w: nodeW,
            h: nodeH,
            gridCol: colIdx,
            gridRow: 0,
            rowIdx: 0,
            colInRow: 0
          });
        });
      } else {
        let maxNodesInCol = 1;
        for (const g of logicalGroups) {
          if (g.nodes.length > maxNodesInCol) maxNodesInCol = g.nodes.length;
        }
        const maxColH = maxNodesInCol * nodeH + Math.max(0, maxNodesInCol - 1) * rowGap;
        contentH = maxColH;

        logicalGroups.forEach((group, colIdx) => {
          const x = contentLeft + colIdx * (nodeW + colGap);
          const colH = group.nodes.length * nodeH + Math.max(0, group.nodes.length - 1) * rowGap;
          let offsetY = (maxColH - colH) / 2;
          if (group.nodes.length === 1) {
            const parity = (colIdx % 2 === 0) ? -SINGLETON_PARITY_Y : SINGLETON_PARITY_Y;
            offsetY = Math.max(0, Math.min(maxColH - nodeH, offsetY + parity));
          }
          group.nodes.forEach((node, rIdx) => {
            const y = roundCoord(contentTop + offsetY + rIdx * (nodeH + rowGap));
            placedNodes.push({
              node,
              id: node.id,
              x,
              y,
              w: nodeW,
              h: nodeH,
              gridCol: colIdx,
              gridRow: rIdx,
              rowIdx: rIdx,
              colInRow: 0
            });
          });
        });
      }

      const contentW = colCount * nodeW + Math.max(0, colCount - 1) * colGap;
      const width = Math.max(300, padX * 2 + contentW);
      const height = contentTop + contentH + padBottom;

      return {
        width,
        height,
        nodes: placedNodes,
        colCount,
        rowCount: isLinear ? 1 : Math.max(1, ...logicalGroups.map((g) => g.nodes.length)),
        isLinear,
        contentLeft,
        contentRight: contentLeft + contentW,
        contentTop,
        contentBottom: contentTop + contentH,
        nodeW,
        nodeH,
        colGap,
        rowGap,
        padX,
        padTop,
        padBottom
      };
    }

    // Mobile (compact): strictly Top -> Bottom (gridRow = rowIdx)
    const rowCount = logicalGroups.length;
    let contentW = nodeW;

    if (isLinear) {
      let maxWaveX = 0;
      if (rowCount >= 2) {
        for (let r = 0; r < rowCount; r++) {
          const wx = LINEAR_X_WAVE_COMPACT[r % LINEAR_X_WAVE_COMPACT.length];
          if (wx > maxWaveX) maxWaveX = wx;
        }
      }
      contentW = nodeW + maxWaveX;
      logicalGroups.forEach((group, rowIdx) => {
        const node = group.nodes[0];
        const waveOffX = rowCount >= 2 ? LINEAR_X_WAVE_COMPACT[rowIdx % LINEAR_X_WAVE_COMPACT.length] : 0;
        const x = contentLeft + waveOffX;
        const y = contentTop + rowIdx * (nodeH + rowGap);
        placedNodes.push({
          node,
          id: node.id,
          x,
          y,
          w: nodeW,
          h: nodeH,
          gridCol: 0,
          gridRow: rowIdx,
          rowIdx,
          colInRow: 0
        });
      });
    } else {
      let maxNodesInRow = 1;
      for (const g of logicalGroups) {
        if (g.nodes.length > maxNodesInRow) maxNodesInRow = g.nodes.length;
      }
      const maxRowW = maxNodesInRow * nodeW + Math.max(0, maxNodesInRow - 1) * colGap;
      contentW = maxRowW;

      logicalGroups.forEach((group, rowIdx) => {
        const y = contentTop + rowIdx * (nodeH + rowGap);
        const rowW = group.nodes.length * nodeW + Math.max(0, group.nodes.length - 1) * colGap;
        let offsetX = (maxRowW - rowW) / 2;
        if (group.nodes.length === 1) {
          const parity = (rowIdx % 2 === 0) ? -SINGLETON_PARITY_X_COMPACT : SINGLETON_PARITY_X_COMPACT;
          offsetX = Math.max(0, Math.min(maxRowW - nodeW, offsetX + parity));
        }
        group.nodes.forEach((node, cIdx) => {
          const x = roundCoord(contentLeft + offsetX + cIdx * (nodeW + colGap));
          placedNodes.push({
            node,
            id: node.id,
            x,
            y,
            w: nodeW,
            h: nodeH,
            gridCol: cIdx,
            gridRow: rowIdx,
            rowIdx,
            colInRow: cIdx
          });
        });
      });
    }

    const contentH = rowCount * nodeH + Math.max(0, rowCount - 1) * rowGap;
    const width = Math.max(280, padX * 2 + contentW);
    const height = contentTop + contentH + padBottom;

    return {
      width,
      height,
      nodes: placedNodes,
      colCount: isLinear ? 1 : Math.max(1, ...logicalGroups.map((g) => g.nodes.length)),
      rowCount,
      isLinear,
      contentLeft,
      contentRight: contentLeft + contentW,
      contentTop,
      contentBottom: contentTop + contentH,
      nodeW,
      nodeH,
      colGap,
      rowGap,
      padX,
      padTop,
      padBottom
    };
  }

  function routeIntraFlowEdge(src, dst, cluster, obstacles, edgeIdx, compact) {
    const colGap = cluster.colGap;
    const rowGap = cluster.rowGap;
    const jitter = ((edgeIdx % 3) - 1) * 3;

    if (!compact) {
      // Desktop: strictly Left -> Right
      // 1. Adjacent columns: forward horizontal cubic Bezier (src.right, src.cy) -> (dst.x, dst.cy)
      if (dst.gridCol - src.gridCol === 1) {
        const sx = src.right;
        const sy = src.cy;
        const ex = dst.x;
        const ey = dst.cy;
        const dx = Math.max(16, (ex - sx) * 0.45);
        const d = `M ${roundCoord(sx)} ${roundCoord(sy)} C ${roundCoord(sx + dx)} ${roundCoord(sy)}, ${roundCoord(ex - dx)} ${roundCoord(ey)}, ${roundCoord(ex)} ${roundCoord(ey)}`;
        return {
          kind: 'bezier-h',
          d,
          points: [{ x: sx, y: sy }, { x: ex, y: ey }]
        };
      }

      // 2. Same-column nodes (same wave): smooth vertical Bezier if clear, else side-gutter orthogonal
      if (src.gridCol === dst.gridCol) {
        const goDown = dst.y >= src.y;
        const sx = src.cx;
        const sy = goDown ? src.bottom : src.y;
        const ex = dst.cx;
        const ey = goDown ? dst.y : dst.bottom;
        const directHits = obstacles.some((obs) => segmentIntersectsBox(sx, sy, ex, ey, obs, 4));
        if (!directHits) {
          const dy = (ey - sy) * 0.45;
          const d = `M ${roundCoord(sx)} ${roundCoord(sy)} C ${roundCoord(sx)} ${roundCoord(sy + dy)}, ${roundCoord(ex)} ${roundCoord(ey - dy)}, ${roundCoord(ex)} ${roundCoord(ey)}`;
          return {
            kind: 'bezier-v',
            d,
            points: [{ x: sx, y: sy }, { x: ex, y: ey }]
          };
        }
        const gutterOffset = Math.min(colGap * 0.42, 22);
        const rightGutter = Math.min(cluster.right - 8, src.right + gutterOffset + jitter);
        const leftGutter = Math.max(cluster.x + 8, src.x - gutterOffset + jitter);
        const sideCandidates = [
          [
            { x: src.right, y: src.cy },
            { x: rightGutter, y: src.cy },
            { x: rightGutter, y: dst.cy },
            { x: dst.right, y: dst.cy }
          ],
          [
            { x: src.x, y: src.cy },
            { x: leftGutter, y: src.cy },
            { x: leftGutter, y: dst.cy },
            { x: dst.x, y: dst.cy }
          ],
          [
            { x: src.right, y: src.cy },
            { x: cluster.right - 8, y: src.cy },
            { x: cluster.right - 8, y: dst.cy },
            { x: dst.right, y: dst.cy }
          ],
          [
            { x: src.x, y: src.cy },
            { x: cluster.x + 8, y: src.cy },
            { x: cluster.x + 8, y: dst.cy },
            { x: dst.x, y: dst.cy }
          ]
        ];
        for (const pts of sideCandidates) {
          if (!polylineHitsObstacles(pts, obstacles, 3)) {
            return { kind: 'ortho-side', d: roundedOrthogonalPath(pts, 10), points: simplifyPoints(pts) };
          }
        }
        return { kind: 'ortho-side', d: roundedOrthogonalPath(sideCandidates[0], 10), points: simplifyPoints(sideCandidates[0]) };
      }

      // 3. Multi-column forward skip edges: obstacle-avoiding orthogonal horizontal gutter (sx < leadX < approachX < dst.x)
      const leadOff = Math.min(colGap * 0.36, 20);
      const leadX = roundCoord(src.right + leadOff);
      const approachX = roundCoord(dst.x - leadOff);
      const topGutter = roundCoord(Math.max(cluster.y + CLUSTER_HEAD_H + 7, Math.min(cluster.contentTop - 7, cluster.contentTop - 12 + jitter)));
      const botGutter = roundCoord(Math.min(cluster.bottom - 7, Math.max(cluster.contentBottom + 7, cluster.contentBottom + 14 + jitter)));
      const midY = (cluster.contentTop + cluster.contentBottom) / 2;
      const preferTop = (src.cy + dst.cy) / 2 < midY;
      const candidateYs = preferTop
        ? [topGutter, botGutter, cluster.y + CLUSTER_HEAD_H + 8, cluster.bottom - 8]
        : [botGutter, topGutter, cluster.bottom - 8, cluster.y + CLUSTER_HEAD_H + 8];

      const buildForwardHorizontalGutter = (gy) => [
        { x: src.right, y: src.cy },
        { x: leadX, y: src.cy },
        { x: leadX, y: gy },
        { x: approachX, y: gy },
        { x: approachX, y: dst.cy },
        { x: dst.x, y: dst.cy }
      ];

      for (const gy of candidateYs) {
        const pts = buildForwardHorizontalGutter(gy);
        if (!polylineHitsObstacles(pts, obstacles, 3)) {
          return { kind: 'ortho-gutter', d: roundedOrthogonalPath(pts, 10), points: simplifyPoints(pts) };
        }
      }
      const fallbackPts = buildForwardHorizontalGutter(candidateYs[0]);
      return { kind: 'ortho-gutter', d: roundedOrthogonalPath(fallbackPts, 10), points: simplifyPoints(fallbackPts) };
    }

    // Mobile (compact): strictly Top -> Bottom
    // 1. Adjacent rows: downward vertical cubic Bezier (src.cx, src.bottom) -> (dst.cx, dst.y)
    if (dst.gridRow - src.gridRow === 1) {
      const sx = src.cx;
      const sy = src.bottom;
      const ex = dst.cx;
      const ey = dst.y;
      const dy = Math.max(14, (ey - sy) * 0.45);
      const d = `M ${roundCoord(sx)} ${roundCoord(sy)} C ${roundCoord(sx)} ${roundCoord(sy + dy)}, ${roundCoord(ex)} ${roundCoord(ey - dy)}, ${roundCoord(ex)} ${roundCoord(ey)}`;
      return {
        kind: 'bezier-v',
        d,
        points: [{ x: sx, y: sy }, { x: ex, y: ey }]
      };
    }

    // 2. Same-row nodes (same wave side-by-side): horizontal Bezier if clear, else top/bottom gutter
    if (src.gridRow === dst.gridRow) {
      const goRight = dst.x >= src.x;
      const sx = goRight ? src.right : src.x;
      const sy = src.cy;
      const ex = goRight ? dst.x : dst.right;
      const ey = dst.cy;
      const directHits = obstacles.some((obs) => segmentIntersectsBox(sx, sy, ex, ey, obs, 4));
      if (!directHits) {
        const dx = (ex - sx) * 0.45;
        const d = `M ${roundCoord(sx)} ${roundCoord(sy)} C ${roundCoord(sx + dx)} ${roundCoord(sy)}, ${roundCoord(ex - dx)} ${roundCoord(ey)}, ${roundCoord(ex)} ${roundCoord(ey)}`;
        return {
          kind: 'bezier-h',
          d,
          points: [{ x: sx, y: sy }, { x: ex, y: ey }]
        };
      }
      const gOff = Math.min(rowGap * 0.4, 14);
      const botG = Math.min(cluster.bottom - 7, src.bottom + gOff + jitter);
      const topG = Math.max(cluster.y + CLUSTER_HEAD_H + 7, src.y - gOff + jitter);
      const rowCandidates = [
        [
          { x: src.cx, y: src.bottom },
          { x: src.cx, y: botG },
          { x: dst.cx, y: botG },
          { x: dst.cx, y: dst.bottom }
        ],
        [
          { x: src.cx, y: src.y },
          { x: src.cx, y: topG },
          { x: dst.cx, y: topG },
          { x: dst.cx, y: dst.y }
        ]
      ];
      for (const pts of rowCandidates) {
        if (!polylineHitsObstacles(pts, obstacles, 3)) {
          return { kind: 'ortho-side', d: roundedOrthogonalPath(pts, 8), points: simplifyPoints(pts) };
        }
      }
      return { kind: 'ortho-side', d: roundedOrthogonalPath(rowCandidates[0], 8), points: simplifyPoints(rowCandidates[0]) };
    }

    // 3. Multi-row downward skip edges: obstacle-avoiding vertical gutter (src.bottom < leadY < approachY < dst.y)
    const leadOff = Math.min(rowGap * 0.36, 13);
    const leadY = roundCoord(src.bottom + leadOff);
    const approachY = roundCoord(dst.y - leadOff);
    const leftGutter = roundCoord(Math.max(cluster.x + 6, Math.min(cluster.contentLeft - 6, cluster.x + 9 + jitter)));
    const rightGutter = roundCoord(Math.min(cluster.right - 6, Math.max(cluster.contentRight + 6, cluster.right - 9 + jitter)));
    const midX = (cluster.contentLeft + cluster.contentRight) / 2;
    const preferRight = (src.cx + dst.cx) / 2 >= midX;
    const candidateXs = preferRight
      ? [rightGutter, leftGutter, cluster.right - 6, cluster.x + 6]
      : [leftGutter, rightGutter, cluster.x + 6, cluster.right - 6];

    const buildDownwardVerticalGutter = (gx) => [
      { x: src.cx, y: src.bottom },
      { x: src.cx, y: leadY },
      { x: gx, y: leadY },
      { x: gx, y: approachY },
      { x: dst.cx, y: approachY },
      { x: dst.cx, y: dst.y }
    ];

    for (const gx of candidateXs) {
      const pts = buildDownwardVerticalGutter(gx);
      if (!polylineHitsObstacles(pts, obstacles, 3)) {
        return { kind: 'ortho-gutter-v', d: roundedOrthogonalPath(pts, 9), points: simplifyPoints(pts) };
      }
    }
    const fallbackPts = buildDownwardVerticalGutter(candidateXs[0]);
    return { kind: 'ortho-gutter-v', d: roundedOrthogonalPath(fallbackPts, 9), points: simplifyPoints(fallbackPts) };
  }

  function intraEdgeVisualClass(srcNode, dstNode, isSelected) {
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
    if (isSelected) {
      return { cls: `${base} selected`, marker: 'arrow-selected' };
    }
    return { cls: base, marker };
  }

  function computeUnifiedFlowLayout(flows, opts) {
    const options = opts || {};
    const compact = Boolean(options.compact);
    const selectedRunId = options.selectedRunId || null;
    const selectedNodeId = options.selectedNodeId || null;
    const list = Array.isArray(flows) ? flows.filter((f) => f && f.id) : [];

    if (list.length === 0) {
      return {
        boardW: compact ? 320 : 600,
        boardH: 240,
        clusters: [],
        nodes: [],
        nodesByKey: {},
        intraEdges: [],
        interEdges: [],
        nowAnchor: null
      };
    }

    const boardPadX = compact ? BOARD_PAD_X_COMPACT : BOARD_PAD_X;
    const boardPadY = compact ? BOARD_PAD_Y_COMPACT : BOARD_PAD_Y;
    const locals = list.map((run) => layoutFlowNodes2D(run, compact));

    const clusters = [];
    const allPlacedNodes = [];
    const nodesByKey = Object.create(null);
    const intraEdges = [];
    let maxBoardX = 0;
    let maxBoardY = 0;
    let accX = boardPadX;
    let accY = boardPadY;

    list.forEach((run, i) => {
      const local = locals[i];
      let cx;
      let cy;
      if (!compact) {
        cx = accX;
        cy = boardPadY + CLUSTER_WAVE_Y[i % CLUSTER_WAVE_Y.length];
        accX += local.width + FLOW_GAP_X;
      } else {
        cx = boardPadX + CLUSTER_WAVE_X_COMPACT[i % CLUSTER_WAVE_X_COMPACT.length];
        cy = accY;
        accY += local.height + FLOW_GAP_Y_COMPACT;
      }
      const cw = local.width;
      const ch = local.height;
      if (cx + cw > maxBoardX) maxBoardX = cx + cw;
      if (cy + ch > maxBoardY) maxBoardY = cy + ch;

      const clusterNodes = [];
      const clusterNodesById = Object.create(null);

      for (const ln of local.nodes) {
        const gx = roundCoord(cx + ln.x);
        const gy = roundCoord(cy + ln.y);
        const placed = {
          runId: run.id,
          seq: i + 1,
          id: ln.id,
          node: ln.node,
          x: gx,
          y: gy,
          w: ln.w,
          h: ln.h,
          right: roundCoord(gx + ln.w),
          bottom: roundCoord(gy + ln.h),
          cx: roundCoord(gx + ln.w / 2),
          cy: roundCoord(gy + ln.h / 2),
          gridCol: ln.gridCol,
          gridRow: ln.gridRow,
          rowIdx: ln.rowIdx,
          colInRow: ln.colInRow
        };
        const key = `${run.id}:${ln.id}`;
        nodesByKey[key] = placed;
        clusterNodes.push(placed);
        clusterNodesById[ln.id] = placed;
        allPlacedNodes.push(placed);
      }

      const clusterObj = {
        run,
        id: run.id,
        seq: i + 1,
        clusterIdx: i,
        x: cx,
        y: cy,
        w: cw,
        h: ch,
        cx: roundCoord(cx + cw / 2),
        cy: roundCoord(cy + ch / 2),
        right: roundCoord(cx + cw),
        bottom: roundCoord(cy + ch),
        contentLeft: roundCoord(cx + local.contentLeft),
        contentRight: roundCoord(cx + local.contentRight),
        contentTop: roundCoord(cy + local.contentTop),
        contentBottom: roundCoord(cy + local.contentBottom),
        colGap: local.colGap,
        rowGap: local.rowGap,
        nodes: clusterNodes
      };
      clusters.push(clusterObj);

      const rawEdges = Array.isArray(run.edges) ? run.edges : [];
      rawEdges.forEach((edge, edgeIdx) => {
        if (!edge || !edge.from || !edge.to) return;
        const src = clusterNodesById[edge.from];
        const dst = clusterNodesById[edge.to];
        if (!src || !dst || src.id === dst.id) return;
        const obstacles = clusterNodes.filter((other) => other.id !== src.id && other.id !== dst.id);
        const routed = routeIntraFlowEdge(src, dst, clusterObj, obstacles, edgeIdx, compact);
        const isSel = Boolean(
          selectedNodeId &&
          (!selectedRunId || selectedRunId === run.id) &&
          (edge.from === selectedNodeId || edge.to === selectedNodeId)
        );
        const vis = intraEdgeVisualClass(src.node, dst.node, isSel);
        intraEdges.push({
          runId: run.id,
          from: edge.from,
          to: edge.to,
          kind: routed.kind,
          d: routed.d,
          points: routed.points,
          cls: vis.cls,
          marker: vis.marker
        });
      });
    });

    const interEdges = [];
    for (let i = 0; i < clusters.length - 1; i++) {
      const cA = clusters[i];
      const cB = clusters[i + 1];
      let sx;
      let sy;
      let ex;
      let ey;
      let d;

      if (!compact) {
        // Desktop: strictly Left -> Right (cA.right < cB.x)
        sx = cA.right;
        ex = cB.x;
        const overlapTop = Math.max(cA.y + CLUSTER_HEAD_H, cB.y + CLUSTER_HEAD_H);
        const overlapBot = Math.min(cA.bottom, cB.bottom);
        if (overlapBot > overlapTop) {
          const portY = roundCoord((overlapTop + overlapBot) / 2);
          sy = portY;
          ey = portY;
        } else {
          sy = roundCoord(cA.y + cA.h / 2);
          ey = roundCoord(cB.y + cB.h / 2);
        }
        const dx = Math.max(16, (ex - sx) * 0.45);
        d = `M ${roundCoord(sx)} ${roundCoord(sy)} C ${roundCoord(sx + dx)} ${roundCoord(sy)}, ${roundCoord(ex - dx)} ${roundCoord(ey)}, ${roundCoord(ex)} ${roundCoord(ey)}`;
      } else {
        // Mobile: strictly Top -> Bottom (cA.bottom < cB.y)
        sx = cA.cx;
        sy = cA.bottom;
        ex = cB.cx;
        ey = cB.y;
        const dy = Math.max(14, (ey - sy) * 0.45);
        d = `M ${roundCoord(sx)} ${roundCoord(sy)} C ${roundCoord(sx)} ${roundCoord(sy + dy)}, ${roundCoord(ex)} ${roundCoord(ey - dy)}, ${roundCoord(ex)} ${roundCoord(ey)}`;
      }

      const label = `#${cA.seq} → #${cB.seq}`;
      const labelX = roundCoord((sx + ex) / 2);
      const labelY = roundCoord((sy + ey) / 2);
      const pillW = Math.max(52, Math.round(label.length * 7 + 12));
      const pillH = 20;
      interEdges.push({
        fromRunId: cA.id,
        toRunId: cB.id,
        fromSeq: cA.seq,
        toSeq: cB.seq,
        sx,
        sy,
        ex,
        ey,
        d,
        label,
        labelX,
        labelY,
        pillX: roundCoord(labelX - pillW / 2),
        pillY: roundCoord(labelY - pillH / 2),
        pillW,
        pillH
      });
    }

    let boardW = Math.max(compact ? 320 : 600, Math.round(maxBoardX + boardPadX));
    let boardH = Math.max(240, Math.round(maxBoardY + boardPadY));

    let nowAnchor = null;
    if (allPlacedNodes.length > 0) {
      let target = null;
      let targetCluster = null;
      let placeAfter = false;

      const pickEarliest = (matches) => {
        if (!matches || matches.length === 0) return null;
        return matches.reduce((best, pn) => {
          const bKey = compact ? best.gridRow : best.gridCol;
          const pKey = compact ? pn.gridRow : pn.gridCol;
          return pKey < bKey ? pn : best;
        }, matches[0]);
      };

      const pickLatest = (matches) => {
        if (!matches || matches.length === 0) return null;
        return matches.reduce((best, pn) => {
          const bKey = compact ? best.gridRow : best.gridCol;
          const pKey = compact ? pn.gridRow : pn.gridCol;
          return pKey > bKey ? pn : best;
        }, matches[0]);
      };

      const revClusters = clusters.slice().reverse();
      for (const cl of revClusters) {
        const activeMatches = cl.nodes.filter(
          (pn) => pn.node.status === 'running' || (isFlowNodeFailed(pn.node) && pn.node.resolution_state === 'unresolved')
        );
        if (activeMatches.length > 0) {
          target = pickEarliest(activeMatches);
          targetCluster = cl;
          break;
        }
      }
      if (!target) {
        for (const cl of revClusters) {
          const pendingMatches = cl.nodes.filter((pn) => pn.node.status !== 'done');
          if (pendingMatches.length > 0) {
            target = pickEarliest(pendingMatches);
            targetCluster = cl;
            break;
          }
        }
      }
      if (!target) {
        for (const cl of revClusters) {
          if (cl.nodes.length > 0) {
            target = pickLatest(cl.nodes);
            targetCluster = cl;
            placeAfter = true;
            break;
          }
        }
      }

      if (target && targetCluster) {
        if (!compact) {
          let nowX;
          if (placeAfter) {
            nowX = roundCoord(targetCluster.right + 18);
            boardW = Math.max(boardW, Math.round(nowX + boardPadX));
          } else if (target.gridCol > 0) {
            nowX = roundCoord(target.x - targetCluster.colGap / 2);
          } else if (targetCluster.clusterIdx > 0) {
            nowX = roundCoord(targetCluster.x - FLOW_GAP_X / 2);
          } else {
            nowX = roundCoord(Math.max(8, targetCluster.x - Math.min(14, boardPadX / 2)));
          }
          nowAnchor = {
            orientation: 'vertical',
            x: nowX,
            y: 0,
            w: 2,
            h: boardH,
            focusX: nowX,
            focusY: roundCoord(target.cy)
          };
        } else {
          let nowY;
          if (placeAfter) {
            nowY = roundCoord(targetCluster.bottom + 16);
            boardH = Math.max(boardH, Math.round(nowY + boardPadY));
          } else if (target.gridRow > 0) {
            nowY = roundCoord(target.y - targetCluster.rowGap / 2);
          } else if (targetCluster.clusterIdx > 0) {
            nowY = roundCoord(targetCluster.y - FLOW_GAP_Y_COMPACT / 2);
          } else {
            nowY = roundCoord(Math.max(8, targetCluster.y - Math.min(8, boardPadY / 2)));
          }
          nowAnchor = {
            orientation: 'horizontal',
            x: 0,
            y: nowY,
            w: boardW,
            h: 2,
            focusX: roundCoord(target.cx),
            focusY: nowY
          };
        }
      }
    }

    return {
      boardW,
      boardH,
      clusters,
      nodes: allPlacedNodes,
      nodesByKey,
      intraEdges,
      interEdges,
      nowAnchor
    };
  }

  function buildFlowNodeHTML(n, runId, pos, compact) {
    const proj = n.project_id ? projectByID(n.project_id) : null;
    const mono = proj ? proj.monogram : 'GN';
    const tone = proj ? safeTone(proj.accent_token) : 'neutral';
    const st = flowNodeStatusLabel(n);
    const sel = (n.id === state.selectedNodeId && (!state.selectedRunId || state.selectedRunId === runId))
      ? ' selected'
      : '';
    const compactCls = compact ? ' compact' : '';
    const sub = n.kind === 'exec'
      ? `0 ACP · lock:${n.lock_class || 'light'}`
      : `agent · wave ${n.wave_index || 1}`;
    const orderBadge = n.status === 'done' && n.completed_order
      ? `<span class="node-order-badge">#${esc(n.completed_order)}</span>`
      : '';
    const posStyle = pos
      ? ` style="left:${pos.x}px;top:${pos.y}px;width:${pos.w}px;height:${pos.h}px;"`
      : '';
    return `<button type="button" class="dag-node ${flowNodeClass(n)}${compactCls}${sel}"${posStyle} data-action="inspect-node" data-run-id="${esc(runId || '')}" data-node-id="${esc(n.id)}" data-ctx="flow-node">
      <div class="node-top">${monogramHTML(mono, tone)}<span class="node-top-right">${orderBadge}<span class="${st.cls}">${esc(st.text)}</span></span></div>
      <div class="node-title">${esc(n.title)}</div>
      <div class="node-sub">${esc(sub)}</div>
    </button>`;
  }

  function renderNodeInspector() {
    const panel = el('node-inspector');
    const resizer = el('inspector-resizer');
    if (!panel) return;
    const found = findFlowNode(state.selectedRunId, state.selectedNodeId);

    if (!found) {
      panel.hidden = true;
      panel.innerHTML = '';
      if (resizer) resizer.hidden = true;
      return;
    }

    const { run, node: n } = found;
    panel.hidden = false;
    if (resizer) resizer.hidden = false;

    const seqIdx = (state.allFlows || []).findIndex((f) => f && f.id === run.id);
    const flowSub = seqIdx >= 0
      ? `FLOW #${seqIdx + 1} · ${run.title}`
      : `FLOW · ${run.title}`;

    const logLines = [];
    logLines.push(`kind: ${n.kind} · wave: ${n.wave_index || 1} · lock: ${n.lock_class || 'light'}`);
    if (n.resolution_state && (isFlowNodeFailed(n) || n.status === 'skipped')) logLines.push(`resolution: ${n.resolution_state}`);
    if (n.error_summary) logLines.push(`[error] ${n.error_summary}`);
    else if (n.prompt_spec) logLines.push(n.prompt_spec);

    let controls = '';
    const hasChat = n.kind === 'agent' && Boolean(n.worker_session_id);
    const chatBtn = hasChat
      ? `<button type="button" class="btn primary sm" data-action="flow-open-session" data-sid="${esc(n.worker_session_id)}">${ico('chat', 13)}<span>Open Chat</span></button>`
      : '';

    if (n.status === 'done') {
      controls = chatBtn ? `<div class="btn-row">${chatBtn}</div>` : '';
    } else if (n.status === 'running' && n.kind === 'exec') {
      controls = `<div class="btn-row"><button type="button" class="btn soft-red sm" data-action="flow-node-op" data-op="cancel" data-run-id="${esc(run.id)}" data-node-id="${esc(n.id)}">${ico('stop', 12)}<span>Cancel</span></button></div>`;
    } else if (n.status === 'running') {
      controls = `<input type="text" class="modal-input" id="node-steer-in" placeholder="Steer running node…" aria-label="Steer running node" />
        <div class="btn-row">
          <button type="button" class="btn soft-aqua sm" data-action="flow-node-op" data-op="steer" data-run-id="${esc(run.id)}" data-node-id="${esc(n.id)}">${ico('zap', 13)}<span>Steer</span></button>
          ${chatBtn}
        </div>`;
    } else if (isFlowNodeFailed(n)) {
      const ackBtn = n.resolution_state === 'unresolved'
        ? `<button type="button" class="btn soft-ok sm" data-action="flow-node-ack" data-run-id="${esc(run.id)}" data-node-id="${esc(n.id)}">${ico('check', 13)}<span>Ack</span></button>`
        : '';
      controls = `<div class="btn-row">
        <button type="button" class="btn soft-warn sm" data-action="flow-node-op" data-op="retry" data-run-id="${esc(run.id)}" data-node-id="${esc(n.id)}">${ico('retry', 13)}<span>Retry</span></button>
        ${ackBtn}
        <button type="button" class="btn ghost sm" data-action="flow-node-op" data-op="skip" data-run-id="${esc(run.id)}" data-node-id="${esc(n.id)}">Skip</button>
      </div>${chatBtn ? `<div class="btn-row">${chatBtn}</div>` : ''}`;
    } else if (n.status === 'skipped' || n.status === 'canceled') {
      const ackBtn = n.status === 'skipped' && n.resolution_state === 'unresolved'
        ? `<button type="button" class="btn soft-ok sm" data-action="flow-node-ack" data-run-id="${esc(run.id)}" data-node-id="${esc(n.id)}">${ico('check', 13)}<span>Ack</span></button>`
        : '';
      controls = (ackBtn || chatBtn) ? `<div class="btn-row">${ackBtn}${chatBtn}</div>` : '';
    } else {
      controls = `<div class="btn-row">
        <button type="button" class="btn ghost sm" data-action="flow-node-op" data-op="skip" data-run-id="${esc(run.id)}" data-node-id="${esc(n.id)}">Skip / Cancel</button>
      </div>`;
    }

    panel.innerHTML = `<div class="drawer-head">
        <div class="drawer-head-left"><span>NODE INSPECTOR</span><span class="inspector-st">${esc(String(n.status || '').toUpperCase())}</span></div>
        <button type="button" class="close-btn" data-action="close-inspector" aria-label="Close node inspector">${ico('close', 18)}</button>
      </div>
      <div class="inspector-flow-sub">${esc(flowSub)}</div>
      <div class="inspector-title">${esc(n.title)}</div>
      <pre class="inspector-log">${esc(logLines.join('\n'))}</pre>
      ${controls}`;
  }

  function recordExpectedFlowScroll(left, top) {
    expectedFlowScroll = {
      left: Math.round(Number(left) || 0),
      top: Math.round(Number(top) || 0),
      untilMs: Date.now() + 250
    };
  }

  function isExpectedFlowScroll() {
    if (!expectedFlowScroll) return false;
    if (Date.now() > expectedFlowScroll.untilMs) {
      expectedFlowScroll = null;
      return false;
    }
    const canvas = el('dag-canvas');
    if (!canvas) return false;
    const curL = Math.round(Number(canvas.scrollLeft) || 0);
    const curT = Math.round(Number(canvas.scrollTop) || 0);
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

  function scrollToNow(smooth) {
    const canvas = el('dag-canvas');
    const anchor = state.flowNowAnchor;
    if (!canvas || !anchor) {
      updateNowButtonState();
      return;
    }
    const { cw, ch, sw, sh } = getFlowCanvasMetrics(canvas);
    const maxLeft = Math.max(0, sw - cw);
    const maxTop = Math.max(0, sh - ch);
    const targetLeft = Math.max(0, Math.min(maxLeft, Math.round(anchor.focusX - cw / 2)));
    const targetTop = Math.max(0, Math.min(maxTop, Math.round(anchor.focusY - ch / 2)));

    const useSmooth = Boolean(smooth) && !prefersReducedMotion();
    state.flowProgrammaticScroll = true;
    try {
      if (typeof canvas.scrollTo === 'function') {
        canvas.scrollTo({ left: targetLeft, top: targetTop, behavior: useSmooth ? 'smooth' : 'auto' });
      }
      if (!useSmooth || typeof canvas.scrollTo !== 'function') {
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

  function flowStatusDotClass(status) {
    if (status === 'running') return 'purple pulse';
    if (status === 'failed') return 'red';
    if (status === 'done' || status === 'completed') return 'green';
    return 'muted';
  }

  function renderFlowView(opts) {
    state.flowCanvasHydrated = true;
    state.flowCanvasDirty = false;
    const runLabel = el('flow-run-label');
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

    if (runLabel) {
      if (flows.length === 0) {
        runLabel.innerHTML = `<span>${esc(tr('flow.no_runs', 'No flow runs'))}</span>`;
      } else {
        const focusedIdx = state.focusedRunId
          ? flows.findIndex((f) => f.id === state.focusedRunId)
          : -1;
        if (focusedIdx >= 0) {
          const focused = flows[focusedIdx];
          runLabel.innerHTML = `<i class="sdot ${flowStatusDotClass(focused.status)}"></i><span>All flows (${flows.length}) · #${focusedIdx + 1} ${esc(focused.title)}</span>`;
        } else {
          const anyRunning = flows.some((f) => f.status === 'running');
          const anyFailed = flows.some((f) => f.status === 'failed');
          const dotCls = anyRunning ? 'purple pulse' : (anyFailed ? 'red' : 'green');
          runLabel.innerHTML = `<i class="sdot ${dotCls}"></i><span>All flows (${flows.length})</span>`;
        }
      }
    }

    if (meta) {
      meta.textContent = flows.length > 0
        ? `${flows.length} run${flows.length === 1 ? '' : 's'} · ${doneNodes}/${totalNodes} nodes done`
        : '';
    }

    const compact = isPhoneViewport();
    state.flowCompactMode = compact;

    if (canvas) {
      if (flows.length === 0) {
        state.flowNowAnchor = null;
        lastBoardSize = { w: compact ? 320 : 600, h: 240 };
        canvas.innerHTML = `<div class="flow-empty-state">No flow runs yet. Click New Flow to launch a multi-wave DAG.</div><div class="now-divider" id="now-divider" hidden><span class="now-tag">NOW</span></div>`;
      } else {
        const layout = computeUnifiedFlowLayout(flows, {
          compact,
          viewportWidth: typeof window !== 'undefined' ? window.innerWidth : 1280,
          selectedRunId: state.selectedRunId,
          selectedNodeId: state.selectedNodeId
        });
        state.flowNowAnchor = layout.nowAnchor;
        lastBoardSize = { w: layout.boardW, h: layout.boardH };

        const clustersHTML = layout.clusters.map((c) => {
          const run = c.run;
          const isFocused = Boolean(state.focusedRunId && state.focusedRunId === run.id);
          const firstProjId = run.primary_project_id || (Array.isArray(run.nodes) && run.nodes[0] && run.nodes[0].project_id) || '';
          const proj = firstProjId ? projectByID(firstProjId) : null;
          const mono = proj ? proj.monogram : 'GN';
          const tone = proj ? safeTone(proj.accent_token) : 'neutral';
          const originBtn = run.origin_session_id
            ? `<button type="button" class="btn ghost sm" data-action="flow-open-session" data-sid="${esc(run.origin_session_id)}" title="Open origin chat session">${ico('chat', 12)}<span>Origin</span></button>`
            : '';
          const cancelBtn = (run.status === 'queued' || run.status === 'running')
            ? `<button type="button" class="btn soft-red sm" data-action="flow-inline-cancel" data-run-id="${esc(run.id)}" title="Cancel flow run">${ico('stop', 11)}<span>Cancel</span></button>`
            : '';
          return `<section class="flow-cluster${isFocused ? ' focused' : ''}" id="flow-cluster-${esc(run.id)}" data-run-id="${esc(run.id)}" style="left:${c.x}px;top:${c.y}px;width:${c.w}px;height:${c.h}px;">
            <div class="flow-cluster-head">
              <div class="flow-cluster-head-left">
                <span class="flow-seq-badge">#${c.seq}</span>
                ${monogramHTML(mono, tone)}
                <span class="flow-cluster-title" title="${esc(run.title)}">${esc(run.title)}</span>
              </div>
              <div class="flow-cluster-head-right">
                <span class="flow-cluster-meta tabular">W${run.current_wave || 1}/${run.total_waves || 1} · ${esc(run.status || 'queued')}</span>
                ${originBtn}
                ${cancelBtn}
              </div>
            </div>
          </section>`;
        }).join('');

        const intraSVG = layout.intraEdges.map((e) =>
          `<path class="flow-edge-intra ${esc(e.cls)}" d="${e.d}" marker-end="url(#${esc(e.marker)})" data-run-id="${esc(e.runId)}" data-from="${esc(e.from)}" data-to="${esc(e.to)}" />`
        ).join('');

        const interSVG = layout.interEdges.map((ie) =>
          `<path class="flow-edge-inter" d="${ie.d}" marker-end="url(#arrow-inter)" data-from-run="${esc(ie.fromRunId)}" data-to-run="${esc(ie.toRunId)}" />
          <g class="flow-edge-tag">
            <rect class="flow-edge-pill" x="${ie.pillX}" y="${ie.pillY}" width="${ie.pillW}" height="${ie.pillH}" rx="10" />
            <text class="flow-edge-label" x="${ie.labelX}" y="${ie.labelY}">${esc(ie.label)}</text>
          </g>`
        ).join('');

        const svgHTML = `<svg class="flow-svg-layer" width="${layout.boardW}" height="${layout.boardH}" viewBox="0 0 ${layout.boardW} ${layout.boardH}" aria-hidden="true">
          <defs>
            <marker id="arrow-intra" viewBox="0 0 10 10" refX="9" refY="5" markerWidth="7" markerHeight="7" orient="auto-start-reverse"><path d="M 1 1.5 L 9 5 L 1 8.5 z" fill="var(--border-ctrl)" /></marker>
            <marker id="arrow-done" viewBox="0 0 10 10" refX="9" refY="5" markerWidth="7" markerHeight="7" orient="auto-start-reverse"><path d="M 1 1.5 L 9 5 L 1 8.5 z" fill="var(--ef-green)" /></marker>
            <marker id="arrow-active" viewBox="0 0 10 10" refX="9" refY="5" markerWidth="7" markerHeight="7" orient="auto-start-reverse"><path d="M 1 1.5 L 9 5 L 1 8.5 z" fill="var(--ef-purple)" /></marker>
            <marker id="arrow-failed" viewBox="0 0 10 10" refX="9" refY="5" markerWidth="7" markerHeight="7" orient="auto-start-reverse"><path d="M 1 1.5 L 9 5 L 1 8.5 z" fill="var(--ef-red)" /></marker>
            <marker id="arrow-selected" viewBox="0 0 10 10" refX="9" refY="5" markerWidth="8" markerHeight="8" orient="auto-start-reverse"><path d="M 1 1.5 L 9 5 L 1 8.5 z" fill="var(--ef-aqua)" /></marker>
            <marker id="arrow-inter" viewBox="0 0 12 12" refX="10" refY="6" markerWidth="9" markerHeight="9" orient="auto-start-reverse"><path d="M 1 1.5 L 10.5 6 L 1 10.5 z" fill="var(--ef-aqua)" /></marker>
          </defs>
          ${intraSVG}
          ${interSVG}
        </svg>`;

        const nodesHTML = layout.nodes.map((pn) =>
          buildFlowNodeHTML(pn.node, pn.runId, pn, compact)
        ).join('');

        let nowHTML;
        if (layout.nowAnchor && layout.nowAnchor.orientation === 'horizontal') {
          nowHTML = `<div class="now-divider horizontal" id="now-divider" style="left:0px;top:${layout.nowAnchor.y}px;width:${layout.nowAnchor.w}px;"><span class="now-tag">NOW</span></div>`;
        } else if (layout.nowAnchor) {
          nowHTML = `<div class="now-divider" id="now-divider" style="left:${layout.nowAnchor.x}px;top:0px;height:${layout.nowAnchor.h}px;"><span class="now-tag">NOW</span></div>`;
        } else {
          nowHTML = `<div class="now-divider" id="now-divider" hidden><span class="now-tag">NOW</span></div>`;
        }

        canvas.innerHTML = `<div class="flow-board" style="width:${layout.boardW}px;height:${layout.boardH}px;">
          ${clustersHTML}
          ${svgHTML}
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
        } else {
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

    renderNodeInspector();
    updateNowButtonState();
  }

  function proposalDimensionTone(dim) {
    const d = String(dim || '').toUpperCase();
    if (d === 'INV') return 'aqua';
    if (d === 'DOM') return 'blue';
    return 'neutral';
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

  function proposalLintTone(status) {
    const s = String(status || '').toLowerCase();
    if (s === 'passed') return 'green';
    if (s === 'failed') return 'red';
    return 'yellow';
  }

  function proposalVerdictTone(verdict) {
    const v = String(verdict || '').toLowerCase();
    if (v === 'approved' || v === 'pass' || v === 'passed') return 'green';
    if (v === 'rejected' || v === 'fail' || v === 'failed') return 'red';
    if (v === 'pending' || v === 'needs_revision' || v === 'warn') return 'yellow';
    return 'neutral';
  }

  function proposalStatusTone(status) {
    const s = String(status || '').toLowerCase();
    if (s === 'approved' || s === 'applied') return 'green';
    if (s === 'rejected') return 'red';
    if (s === 'pending') return 'yellow';
    return 'neutral';
  }

  function formatReflectToast(res) {
    if (!res || typeof res !== 'object') return 'Reflect complete: KEEP_BASE';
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
        ? ` · ${skipped} skipped`
        : '';
      return `Reflect complete: KEEP_BASE (0 new proposals${skippedLabel})`;
    }
    return `Reflect complete: ${createdNum} proposal${createdNum === 1 ? '' : 's'} created`;
  }

  function formatProposalActionError(label, err) {
    const msg = (err && err.message) ? String(err.message) : 'Request failed';
    if (err && err.status === 409) {
      return `${label} conflict (409): ${msg}`;
    }
    if (err && err.status === 422) {
      return `${label} blocked (422): ${msg}`;
    }
    return msg;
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
    const lintFailed = lintStatus === 'failed';
    const isBusy = Boolean(id && pendingProposalOps.has(id));

    const badgesHTML = [
      `<span class="ops-badge ops-badge-${proposalDimensionTone(dim)}">${esc(dim)}</span>`,
      `<span class="ops-badge ops-badge-${proposalSourceTone(sourceKind)}" title="${esc(proposalSourceTitle(sourceKind))}">${esc(sourceKind)}</span>`,
      `<span class="ops-badge ops-badge-neutral">${esc(targetKind)}</span>`,
      `<span class="ops-badge ops-badge-${proposalLintTone(lintStatus)}">lint: ${esc(lintStatus)}</span>`,
      `<span class="ops-badge ops-badge-${proposalVerdictTone(criticVerdict)}">critic: ${esc(criticVerdict)}</span>`,
      `<span class="ops-badge ops-badge-${proposalStatusTone(status)}">${esc(status)}</span>`
    ].join('');

    const cueHTML = p.cue
      ? `<div class="ops-proposal-cue">Cue: ${esc(p.cue)}</div>`
      : '';
    const lessonHTML = p.lesson
      ? `<div class="ops-proposal-lesson">${esc(p.lesson)}</div>`
      : '';
    const lintErrHTML = lintFailed && p.lint_report
      ? `<div class="ops-proposal-lint-err">Lint: ${esc(p.lint_report)}</div>`
      : '';
    const actionsHTML = status === 'pending'
      ? `<div class="ops-proposal-actions">
          <button type="button" class="btn soft-ok sm" data-action="approve-proposal" data-id="${esc(id)}" title="${esc(lintFailed ? 'Cannot approve: lint failed' : 'Approve proposal')}"${(lintFailed || isBusy) ? ' disabled' : ''}><span>✓ Approve</span></button>
          <button type="button" class="btn soft-red sm" data-action="reject-proposal" data-id="${esc(id)}" title="Reject proposal"${isBusy ? ' disabled' : ''}><span>✕ Reject</span></button>
        </div>`
      : '';

    return `<div class="ops-proposal-item" data-proposal-id="${esc(id)}">
      <div class="ops-proposal-head">
        <div class="ops-proposal-title">${esc(p.title || '(untitled proposal)')}</div>
        <div class="ops-proposal-badges">${badgesHTML}</div>
      </div>
      ${cueHTML}
      ${lessonHTML}
      ${lintErrHTML}
      ${actionsHTML}
    </div>`;
  }

  function renderOpsView() {
    const host = el('ops-host');
    if (!host) return;
    if (!state.opsData) {
      host.innerHTML = `<div class="sb-empty">Loading ops status…</div>`;
      return;
    }
    const incidents = Array.isArray(state.opsData.incidents) ? state.opsData.incidents : [];
    const facts = Array.isArray(state.opsData.reversible_facts) ? state.opsData.reversible_facts : [];
    const proposals = Array.isArray(state.opsData.knowledge_proposals) ? state.opsData.knowledge_proposals : [];
    const inspector = state.opsData.engine_inspector || {};
    const engines = inspector.engines || {};
    const profiles = inspector.profiles || {};
    const audits = inspector.audits || {};
    const kFlags = state.opsData.knowledge_flags || {};

    const incHTML = incidents.length
      ? incidents.map((iv) => {
        const jumpBtn = iv.rolling_session_id
          ? `<button type="button" class="btn ghost sm" data-action="flow-open-session" data-sid="${esc(iv.rolling_session_id)}">Open</button>`
          : '';
        return `<div class="list-row">
          <div class="row-main">
            <div class="row-title">${esc(iv.job_id)}</div>
            <div class="row-sub">severity: ${iv.last_severity} · cooldown: ${iv.cooldown_sec}s${iv.last_fingerprint ? ` · fp: ${esc(iv.last_fingerprint)}` : ''}</div>
          </div>
          ${jumpBtn}
        </div>`;
      }).join('')
      : `<div class="sb-empty">0 unresolved incidents.</div>`;

    const factsHTML = facts.length
      ? facts.map((f) => {
        const rawSha = String(f.sha || '');
        const shortRef = rawSha.startsWith('global:')
          ? `global:${rawSha.slice(7, 15)}`
          : rawSha.slice(0, 8);
        const isGlobalScope = !f.project_id || f.project_id === 'global';
        const scopeHTML = isGlobalScope
          ? '<span class="menu-badge-purple">GLOBAL</span>'
          : esc(f.project_id);
        return `<div class="list-row">
        <div class="row-main">
          <div class="row-title">${esc(f.subject)}</div>
          <div class="row-sub">${scopeHTML} · ${esc(shortRef)} · ${esc(formatTime(f.timestamp))}</div>
        </div>
        <button type="button" class="btn soft-warn sm" data-action="undo-fact" data-sha="${esc(rawSha)}" data-project-id="${esc(f.project_id || '')}">${ico('rewind', 13)}<span>Undo</span></button>
      </div>`;
      }).join('')
      : `<div class="sb-empty">No reversible facts in the 7-day undo window.</div>`;

    const engineRows = Object.keys(engines).sort().map((id) => {
      const e = engines[id] || {};
      const steer = e.supports_mid_turn_steer ? 'ON' : 'Queue';
      const fork = e.supports_session_fork ? 'ON' : 'OFF';
      const load = e.supports_session_load ? 'ON' : 'OFF';
      const hook = e.supports_pre_tool_use_hook ? 'ON' : 'OFF';
      return `<div class="list-row"><div class="row-main">
        <div class="row-title">${esc(id)} · ${esc(e.command || '')}</div>
        <div class="row-sub">steer:${steer} · fork:${fork} · load:${load} · PreToolUse:${hook}</div>
      </div></div>`;
    }).join('');

    const profRows = Object.keys(profiles).sort().map((id) => {
      const p = profiles[id] || {};
      const es = p.edit_strategy || {};
      const tp = p.tool_preset || {};
      const cp = p.context_policy || {};
      const ep = p.engine_passthrough || {};
      const wp = p.workflow_policy || {};
      return `<div class="list-row"><div class="row-main">
        <div class="row-title">${esc(id)}</div>
        <div class="row-sub">edit:${esc(es.mode || 'default')} (${es.max_single_edit_lines ?? 0}L) · tools:${esc(tp.preset || 'standard')} · handoff:${cp.handoff_threshold_pct ?? 0}% · prune:${cp.prune_after_turns ?? 0}T · trace:${esc(ep.reasoning_trace_mode || '')} · review:${esc(wp.review_strictness || '')}</div>
      </div></div>`;
    }).join('');

    const auditRows = Object.keys(audits).sort().map((role) => {
      const a = audits[role] || {};
      const warns = Array.isArray(a.warnings) && a.warnings.length ? a.warnings.join('; ') : 'no warnings';
      return `<div class="list-row"><div class="row-main">
        <div class="row-title">role:${esc(role)} · ${a.passed ? 'PASS' : 'WARN'}</div>
        <div class="row-sub">cache:${esc(a.cache_hint_mode || '')} · ${esc(warns)}</div>
      </div></div>`;
    }).join('');

    const rawOverrides = inspector.effective_overrides;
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
          effort: String(item.effort || '').trim()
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
          effort: String(ov.effort || '').trim()
        });
      }
    }
    const overrideHeadBadge = overrideEntries.length > 0
      ? `<span class="ops-badge ops-badge-aqua">Override (${overrideEntries.length})</span>`
      : '';
    const overrideSummaryRow = overrideEntries.length > 0
      ? `<div class="list-row"><div class="row-main">
          <div class="row-title"><span>Settings Model Overrides</span><span class="ops-badge ops-badge-aqua">Override</span></div>
          <div class="row-sub">${overrideEntries.map((ov) => {
            const detail = [ov.engine, ov.model, ov.effort].filter(Boolean).join(' · ');
            return `${esc(ov.slot)}: ${esc(detail)}`;
          }).join(' | ')}</div>
        </div></div>`
      : '';

    const staleTerms = Array.isArray(kFlags.stale_terms) ? kFlags.stale_terms.join(', ') : '';
    const grandfathered = Array.isArray(kFlags.grandfathered_skills) ? kFlags.grandfathered_skills.join(', ') : '';

    const pendingProposalsCount = proposals.filter((p) => p && p.status === 'pending').length;
    const sourceCounts = new Map();
    for (const p of proposals) {
      if (!p || typeof p !== 'object') continue;
      const sk = String(p.source_kind || 'manual_reflect');
      sourceCounts.set(sk, (sourceCounts.get(sk) || 0) + 1);
    }
    if (proposals.length === 0 || (proposalSourceFilter !== 'all' && !sourceCounts.has(proposalSourceFilter))) {
      proposalSourceFilter = 'all';
    }
    const proposalFiltersHTML = proposals.length > 0
      ? `<div class="ops-proposal-filters ops-proposal-badges" role="group" aria-label="Filter proposals by source" style="padding: 4px 2px 6px;">` +
        `<button type="button" class="btn ${proposalSourceFilter === 'all' ? 'soft-aqua active' : 'ghost'} sm" data-action="filter-proposals" data-source="all" aria-pressed="${proposalSourceFilter === 'all' ? 'true' : 'false'}">All (${proposals.length})</button>` +
        Array.from(sourceCounts.entries()).map(([sk, cnt]) => {
          const isActive = proposalSourceFilter === sk;
          return `<button type="button" class="btn ${isActive ? 'soft-aqua active' : 'ghost'} sm" data-action="filter-proposals" data-source="${esc(sk)}" title="${esc(proposalSourceTitle(sk))}" aria-pressed="${isActive ? 'true' : 'false'}">${esc(sk)} (${cnt})</button>`;
        }).join('') +
        `</div>`
      : '';
    const visibleProposals = proposalSourceFilter === 'all'
      ? proposals
      : proposals.filter((p) => p && String(p.source_kind || 'manual_reflect') === proposalSourceFilter);
    const proposalsHTML = visibleProposals.length
      ? visibleProposals.map((p) => renderKnowledgeProposalItem(p)).join('')
      : `<div class="sb-empty">No pending proposals. Click Reflect to analyze recent review findings and gate recoveries.</div>`;

    host.innerHTML = `
      <div>
        <div class="sb-head"><span>INCIDENTS &amp; SCHEDULED JOBS</span><span class="tabular">${incidents.length} tracked</span></div>
        <div class="ops-group">${incHTML}</div>
      </div>
      <div>
        <div class="sb-head ops-sec-head">
          <span>Knowledge Proposals</span>
          <span class="ops-sec-head-actions">
            <span class="tabular">${pendingProposalsCount} pending</span>
            <button type="button" class="btn soft-aqua sm ops-reflect-btn" data-action="ops-reflect"${opsReflectRunning ? ' disabled' : ''}><span>${opsReflectRunning ? '↻ Reflecting…' : '↻ Reflect'}</span></button>
          </span>
        </div>
        ${proposalFiltersHTML}
        <div class="ops-group">${proposalsHTML}</div>
      </div>
      <div>
        <div class="sb-head"><span>KNOWLEDGE HYGIENE · Facts (7-day undo window)</span><span class="tabular">${facts.length} reversible</span></div>
        <div class="ops-group">${factsHTML}</div>
      </div>
      <div>
        <div class="sb-head"><span>ACTIVE ENGINES &amp; MODEL PROFILES (Layer A / B)</span>${overrideHeadBadge}</div>
        <div class="ops-group">${overrideSummaryRow}${engineRows || '<div class="sb-empty">No engines configured.</div>'}${profRows}${auditRows}</div>
      </div>
      <div>
        <div class="sb-head"><span>KNOWLEDGE FLAGS</span></div>
        <div class="ops-group"><div class="list-row"><div class="row-main">
          <div class="row-title">Stale terms &amp; grandfathered skills</div>
          <div class="row-sub">stale: ${esc(staleTerms || 'none')} · grandfathered: ${esc(grandfathered || 'none')}</div>
        </div></div></div>
      </div>`;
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
    if (!spec.id && !spec.action) return null;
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
    if (!nextFocus && spec.action) {
      let sel = `[data-action="${cssAttrEscape(spec.action)}"]`;
      for (const k of ['field', 'val', 'slot', 'theme', 'section', 'dir']) {
        if (spec[k]) {
          sel += `[data-${k}="${cssAttrEscape(spec[k])}"]`;
        }
      }
      nextFocus = host.querySelector(sel);
    }
    if (nextFocus && typeof nextFocus.focus === 'function') {
      try {
        nextFocus.focus({ preventScroll: true });
      } catch (_) {
        nextFocus.focus();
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
            <div class="settings-group">
              <div class="settings-sys-grid">${sysGridHTML}</div>
              <div class="setting-row">
                <div class="setting-meta">
                  <div class="setting-title">${esc(tr('settings.system.ops_title', 'Operations & Inspector', '運用・インスペクタ'))}</div>
                  <div class="setting-desc">${esc(tr('settings.section.system_desc', 'Inspect workspace runtime details and reset all saved preferences.', 'ランタイム情報を確認し、保存済み設定を初期化します。'))}</div>
                </div>
                <div class="setting-ctrl">
                  <button type="button" class="btn ghost sm" data-action="settings-open-ops">${esc(tr('settings.system.inspect_ops', 'Inspect engines & profiles → Operations', 'エンジンとプロファイルを確認 → 運用'))}</button>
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
      showToast(op === 'retry' ? 'Retry & downstream resume started' : `Node ${op} dispatched`);
      return AceLab.loadFlow(runID);
    }).catch((err) => showToast(err.message, true));
  }

  function dispatchFlowNodeAck(runID, nodeID) {
    if (typeof AceLab.closePopover === 'function') AceLab.closePopover(false);
    apiFetch(`/api/v1/flows/${encodeURIComponent(runID)}/nodes/${encodeURIComponent(nodeID)}/ack`, {
      method: 'POST',
      json: {}
    }).then(() => {
      showToast('Node acknowledged');
      return AceLab.loadFlow(runID);
    }).catch((err) => showToast(err.message, true));
  }

  AceLab.registerView('flow', {
    render: renderFlowView,
    onActivate: () => {
      AceLab.refreshFlowList().catch((err) => showToast(err.message, true));
    }
  });

  AceLab.registerView('ops', {
    render: renderOpsView,
    onActivate: () => {
      AceLab.loadOps().catch((err) => showToast(err.message, true));
    }
  });

  AceLab.registerView('settings', {
    render: renderSettingsView,
    onActivate: () => {
      renderSettingsView();
      loadSettings().catch((err) => showToast(err.message, true));
    }
  });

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
          const clusterEl = el(`flow-cluster-${rid}`);
          if (clusterEl && typeof clusterEl.scrollIntoView === 'function') {
            const reduceMotion = prefersReducedMotion();
            clusterEl.scrollIntoView({ behavior: reduceMotion ? 'auto' : 'smooth', block: 'center', inline: 'center' });
          }
        }
      }).catch((err) => showToast(err.message, true));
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
        return AceLab.loadFlow(rid).then(() => AceLab.refreshFlowList());
      }).catch((err) => showToast(err.message, true));
    },
    'flow-node-ack': (target) => {
      dispatchFlowNodeAck(target.dataset.runId, target.dataset.nodeId);
    },
    'inspect-node': (target) => {
      if (typeof AceLab.closePopover === 'function') AceLab.closePopover(false);
      state.selectedRunId = target.dataset.runId || state.selectedRunId || state.currentFlowId || null;
      state.selectedNodeId = target.dataset.nodeId;
      if (target.dataset.runId) {
        state.focusedRunId = target.dataset.runId;
      }
      renderFlowView();
    },
    'close-inspector': () => {
      state.selectedNodeId = null;
      state.selectedRunId = null;
      renderFlowView();
    },
    'undo-fact': (target) => {
      const sha = target.dataset.sha || '';
      const projectID = target.dataset.projectId || '';
      const isGlobal = sha.startsWith('global:') || !projectID || projectID === 'global';
      apiFetch(`/api/v1/facts/${encodeURIComponent(sha)}/undo`, {
        method: 'POST',
        json: { project_id: projectID }
      }).then(() => {
        showToast(isGlobal ? 'Reverted global fact' : 'Reverted .ace/facts.md commit');
        return AceLab.loadOps();
      }).catch((err) => showToast(err.message, true));
    },
    'filter-proposals': (target) => {
      const next = String((target && target.dataset && target.dataset.source) || 'all').trim() || 'all';
      proposalSourceFilter = next;
      if (state.view === 'ops') renderOpsView();
    },
    'ops-reflect': (target) => {
      if (opsReflectRunning || (target && target.disabled)) return;
      opsReflectRunning = true;
      if (state.view === 'ops') renderOpsView();
      apiFetch('/api/v1/ops/reflect', {
        method: 'POST',
        json: {}
      }).then((res) => {
        opsReflectRunning = false;
        showToast(formatReflectToast(res));
        return AceLab.loadOps();
      }).catch((err) => {
        opsReflectRunning = false;
        showToast(formatProposalActionError('Reflect', err), true);
        if (state.view === 'ops') renderOpsView();
      });
    },
    'approve-proposal': (target) => {
      const id = String((target && target.dataset && target.dataset.id) || '').trim();
      if (!id || (target && target.disabled) || pendingProposalOps.has(id)) return;
      pendingProposalOps.add(id);
      if (state.view === 'ops') renderOpsView();
      apiFetch(`/api/v1/proposals/${encodeURIComponent(id)}/approve`, {
        method: 'POST',
        json: {}
      }).then((res) => {
        pendingProposalOps.delete(id);
        const ref = res && res.applied_ref ? ` (${res.applied_ref})` : '';
        showToast(`Proposal approved${ref}`);
        return AceLab.loadOps();
      }).catch((err) => {
        pendingProposalOps.delete(id);
        showToast(formatProposalActionError('Approve', err), true);
        if (err && (err.status === 409 || err.status === 422)) {
          return AceLab.loadOps().catch(() => {
            if (state.view === 'ops') renderOpsView();
          });
        }
        if (state.view === 'ops') renderOpsView();
      });
    },
    'reject-proposal': (target) => {
      const id = String((target && target.dataset && target.dataset.id) || '').trim();
      if (!id || (target && target.disabled) || pendingProposalOps.has(id)) return;
      pendingProposalOps.add(id);
      if (state.view === 'ops') renderOpsView();
      apiFetch(`/api/v1/proposals/${encodeURIComponent(id)}/reject`, {
        method: 'POST',
        json: {}
      }).then(() => {
        pendingProposalOps.delete(id);
        showToast('Proposal rejected');
        return AceLab.loadOps();
      }).catch((err) => {
        pendingProposalOps.delete(id);
        showToast(formatProposalActionError('Reject', err), true);
        if (err && (err.status === 409 || err.status === 422)) {
          return AceLab.loadOps().catch(() => {
            if (state.view === 'ops') renderOpsView();
          });
        }
        if (state.view === 'ops') renderOpsView();
      });
    }
  });

  Object.assign(AceLab, {
    isFlowNodeFailed,
    flowNodeClass,
    flowNodeStatusLabel,
    layoutFlowNodes2D,
    computeUnifiedFlowLayout,
    buildFlowNodeHTML,
    renderNodeInspector,
    scrollToNow,
    updateNowButtonState,
    handleFlowViewportResize,
    isExpectedFlowScroll,
    setupNowObserver,
    updateNowVisibilityFallback,
    renderFlowView,
    renderOpsView,
    proposalSourceTone,
    proposalSourceTitle,
    loadSettings,
    renderSettingsView,
    scrollToSettingsSection,
    settingsAvailableModels,
    findSettingsModelChoice
  });
})();
