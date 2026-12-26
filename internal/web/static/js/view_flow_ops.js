'use strict';

(() => {
  const AceLab = (window.AceLab = window.AceLab || {});
  const {
    state, el, esc, safeTone, monogramHTML, showToast, apiFetch,
    projectByID, formatTime, isPhoneViewport, findFlowNode
  } = AceLab;

  const MAX_NODES_PER_COL = 3;
  const CLUSTER_HEAD_H = 44;
  const CLUSTER_PAD_X = 24;
  const CLUSTER_PAD_TOP = 24;
  const CLUSTER_PAD_BOTTOM = 28;
  const LINEAR_DIAG_STEP = 28;
  const SINGLETON_STAGGER = 22;
  const FLOW_ROW0_ODD_STAGGER = 24;
  const FLOW_GAP_X = 76;
  const FLOW_GAP_Y = 72;
  const BOARD_PAD_X = 28;
  const BOARD_PAD_Y = 24;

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
    const nodeW = isCompact ? 192 : 214;
    const nodeH = isCompact ? 84 : 86;
    const colGap = isCompact ? 44 : 58;
    const rowGap = isCompact ? 20 : 24;
    const bandGap = isCompact ? 44 : 52;

    const nodes = run && Array.isArray(run.nodes) ? run.nodes.filter(Boolean) : [];
    const edges = run && Array.isArray(run.edges) ? run.edges.filter(Boolean) : [];

    if (nodes.length === 0) {
      return {
        width: Math.max(300, nodeW + CLUSTER_PAD_X * 2),
        height: CLUSTER_HEAD_H + 88,
        nodes: [],
        bands: [],
        colCount: 0,
        isLinear: false,
        nodeW,
        nodeH,
        colGap,
        rowGap,
        bandGap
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
    const logicalCols = [];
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
      for (let i = 0; i < waveNodes.length; i += MAX_NODES_PER_COL) {
        logicalCols.push({
          wave: w,
          subIdx: Math.floor(i / MAX_NODES_PER_COL),
          nodes: waveNodes.slice(i, i + MAX_NODES_PER_COL)
        });
      }
    }

    const isLinear = logicalCols.every((c) => c.nodes.length === 1);
    const K = isLinear ? 2 : (isCompact ? 2 : 3);
    const bandBuckets = new Map();
    let maxGridCol = 0;

    logicalCols.forEach((col, colIdx) => {
      const band = Math.floor(colIdx / K);
      const posInBand = colIdx % K;
      const gridCol = (band % 2 === 0) ? posInBand : (K - 1 - posInBand);
      if (gridCol > maxGridCol) maxGridCol = gridCol;
      if (!bandBuckets.has(band)) bandBuckets.set(band, []);
      bandBuckets.get(band).push({
        band,
        gridCol,
        wave: col.wave,
        nodes: col.nodes
      });
    });

    const colCount = maxGridCol + 1;
    const placedNodes = [];
    const bands = [];
    let curY = CLUSTER_HEAD_H + CLUSTER_PAD_TOP;
    const bandKeys = Array.from(bandBuckets.keys()).sort((a, b) => a - b);

    for (const band of bandKeys) {
      const cols = bandBuckets.get(band);
      let bandH = 0;
      const bandTop = curY;

      for (const c of cols) {
        const x = CLUSTER_PAD_X + c.gridCol * (nodeW + colGap);
        let staggerY = 0;
        if (isLinear && c.gridCol % 2 === 1) {
          staggerY = LINEAR_DIAG_STEP;
        } else if (!isLinear && c.nodes.length === 1 && c.gridCol % 2 === 1) {
          const hasAdjSingleton = cols.some(
            (other) => other.nodes.length === 1 && Math.abs(other.gridCol - c.gridCol) === 1
          );
          if (hasAdjSingleton) staggerY = SINGLETON_STAGGER;
        }

        c.nodes.forEach((node, rowIdx) => {
          const y = bandTop + staggerY + rowIdx * (nodeH + rowGap);
          const bottomRel = staggerY + rowIdx * (nodeH + rowGap) + nodeH;
          if (bottomRel > bandH) bandH = bottomRel;
          placedNodes.push({
            node,
            id: node.id,
            x,
            y,
            w: nodeW,
            h: nodeH,
            band,
            gridCol: c.gridCol,
            rowIdx
          });
        });
      }

      bands.push({
        band,
        top: bandTop,
        bottom: bandTop + bandH,
        height: bandH
      });
      curY = bandTop + bandH + bandGap;
    }

    const totalContentBottom = bands.length > 0 ? bands[bands.length - 1].bottom : (CLUSTER_HEAD_H + 64);
    const width = Math.max(
      300,
      CLUSTER_PAD_X * 2 + colCount * nodeW + Math.max(0, colCount - 1) * colGap
    );
    const height = totalContentBottom + CLUSTER_PAD_BOTTOM;

    return {
      width,
      height,
      nodes: placedNodes,
      bands,
      colCount,
      isLinear,
      nodeW,
      nodeH,
      colGap,
      rowGap,
      bandGap
    };
  }

  function routeIntraFlowEdge(src, dst, cluster, obstacles, edgeIdx) {
    const colGap = cluster.colGap;
    const bandGap = cluster.bandGap;
    const bands = cluster.bands;
    const jitter = ((edgeIdx % 3) - 1) * 4;

    // 1. Adjacent same-band nodes (horizontal cubic Bezier)
    if (src.band === dst.band && Math.abs(dst.gridCol - src.gridCol) === 1) {
      const goRight = dst.gridCol > src.gridCol;
      const sx = goRight ? src.right : src.x;
      const ex = goRight ? dst.x : dst.right;
      const sy = src.cy;
      const ey = dst.cy;
      const dx = (ex - sx) * 0.45;
      const d = `M ${roundCoord(sx)} ${roundCoord(sy)} C ${roundCoord(sx + dx)} ${roundCoord(sy)}, ${roundCoord(ex - dx)} ${roundCoord(ey)}, ${roundCoord(ex)} ${roundCoord(ey)}`;
      return {
        kind: 'bezier-h',
        d,
        points: [{ x: sx, y: sy }, { x: ex, y: ey }]
      };
    }

    // 2. Same-column nodes: smooth vertical Bezier if clear, otherwise side-gutter rounded orthogonal
    if (src.gridCol === dst.gridCol) {
      const goDown = dst.y > src.y;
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
      const gutterOffset = Math.min(colGap * 0.45, 22);
      const rightGutter = Math.min(cluster.x + cluster.w - 8, src.right + gutterOffset + jitter);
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
          { x: cluster.x + cluster.w - 8, y: src.cy },
          { x: cluster.x + cluster.w - 8, y: dst.cy },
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
      const fallbackPts = sideCandidates[0];
      return { kind: 'ortho-side', d: roundedOrthogonalPath(fallbackPts, 10), points: simplifyPoints(fallbackPts) };
    }

    // 3. Cross-band or same-band skip spans: route via clear horizontal gutter
    const candidateYs = [];
    if (src.band === dst.band) {
      const bInfo = bands[src.band];
      if (bInfo) {
        candidateYs.push(bInfo.bottom + Math.min(bandGap / 2, 16) + jitter);
        candidateYs.push(bInfo.top - Math.min(CLUSTER_PAD_TOP / 2, 12) + jitter);
      }
    } else {
      const minB = Math.min(src.band, dst.band);
      const maxB = Math.max(src.band, dst.band);
      for (let b = minB; b < maxB; b++) {
        if (bands[b]) {
          candidateYs.push(bands[b].bottom + bandGap / 2 + jitter);
        }
      }
      if (bands[maxB]) {
        candidateYs.push(bands[maxB].bottom + 14);
      }
    }
    // Always include outer top/bottom cluster gutters as guaranteed clear fallbacks
    candidateYs.push(cluster.y + cluster.h - 10);
    candidateYs.push(cluster.y + CLUSTER_HEAD_H + 10);

    const sideOff = Math.min(colGap * 0.42, 20);
    const buildGutterPolyline = (gy, useSrcSide, useDstSide) => {
      const pts = [];
      if (!useSrcSide) {
        pts.push({ x: src.cx, y: gy >= src.cy ? src.bottom : src.y });
        pts.push({ x: src.cx, y: gy });
      } else {
        const goRight = useSrcSide === 'right';
        const gx = goRight
          ? Math.min(cluster.x + cluster.w - 8, src.right + sideOff)
          : Math.max(cluster.x + 8, src.x - sideOff);
        pts.push({ x: goRight ? src.right : src.x, y: src.cy });
        pts.push({ x: gx, y: src.cy });
        pts.push({ x: gx, y: gy });
      }
      if (!useDstSide) {
        pts.push({ x: dst.cx, y: gy });
        pts.push({ x: dst.cx, y: gy >= dst.cy ? dst.bottom : dst.y });
      } else {
        const goRight = useDstSide === 'right';
        const gx = goRight
          ? Math.min(cluster.x + cluster.w - 8, dst.right + sideOff)
          : Math.max(cluster.x + 8, dst.x - sideOff);
        pts.push({ x: gx, y: gy });
        pts.push({ x: gx, y: dst.cy });
        pts.push({ x: goRight ? dst.right : dst.x, y: dst.cy });
      }
      return pts;
    };

    const sideCombos = [
      [null, null],
      [dst.cx >= src.cx ? 'right' : 'left', null],
      [null, dst.cx >= src.cx ? 'left' : 'right'],
      [dst.cx >= src.cx ? 'right' : 'left', dst.cx >= src.cx ? 'left' : 'right'],
      ['left', 'left'],
      ['right', 'right']
    ];

    for (const gy of candidateYs) {
      for (const combo of sideCombos) {
        const pts = buildGutterPolyline(gy, combo[0], combo[1]);
        if (!polylineHitsObstacles(pts, obstacles, 3)) {
          return { kind: 'ortho-gutter', d: roundedOrthogonalPath(pts, 10), points: simplifyPoints(pts) };
        }
      }
    }

    const fallback = buildGutterPolyline(candidateYs[0], null, null);
    return { kind: 'ortho-gutter', d: roundedOrthogonalPath(fallback, 10), points: simplifyPoints(fallback) };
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
    const viewportWidth = Number(options.viewportWidth) || (typeof window !== 'undefined' && window.innerWidth) || 1280;
    const selectedRunId = options.selectedRunId || null;
    const selectedNodeId = options.selectedNodeId || null;
    const list = Array.isArray(flows) ? flows.filter((f) => f && f.id) : [];

    if (list.length === 0) {
      return {
        boardW: 600,
        boardH: 240,
        clusters: [],
        nodes: [],
        nodesByKey: {},
        intraEdges: [],
        interEdges: [],
        nowAnchor: null
      };
    }

    const flowCols = (!compact && viewportWidth >= 1720 && list.length >= 5) ? 3 : 2;
    const locals = list.map((run) => layoutFlowNodes2D(run, compact));

    const gridMeta = list.map((run, i) => {
      const gridRow = Math.floor(i / flowCols);
      const posInRow = i % flowCols;
      const gridCol = (gridRow % 2 === 0) ? posInRow : (flowCols - 1 - posInRow);
      const staggerY = (gridRow === 0 && gridCol % 2 === 1) ? FLOW_ROW0_ODD_STAGGER : 0;
      return { run, seq: i + 1, gridRow, gridCol, staggerY, local: locals[i] };
    });

    const colWidths = [];
    const rowHeights = [];
    for (const gm of gridMeta) {
      colWidths[gm.gridCol] = Math.max(colWidths[gm.gridCol] || 0, gm.local.width);
      rowHeights[gm.gridRow] = Math.max(rowHeights[gm.gridRow] || 0, gm.staggerY + gm.local.height);
    }

    const colX = [];
    let accX = BOARD_PAD_X;
    for (let c = 0; c < colWidths.length; c++) {
      colX[c] = accX;
      accX += (colWidths[c] || 300) + FLOW_GAP_X;
    }

    const rowY = [];
    let accY = BOARD_PAD_Y;
    for (let r = 0; r < rowHeights.length; r++) {
      rowY[r] = accY;
      accY += (rowHeights[r] || 160) + FLOW_GAP_Y;
    }

    const clusters = [];
    const allPlacedNodes = [];
    const nodesByKey = Object.create(null);
    const intraEdges = [];
    let maxBoardX = 0;
    let maxBoardY = 0;

    for (const gm of gridMeta) {
      const cx = colX[gm.gridCol];
      const cy = rowY[gm.gridRow] + gm.staggerY;
      const cw = gm.local.width;
      const ch = gm.local.height;
      if (cx + cw > maxBoardX) maxBoardX = cx + cw;
      if (cy + ch > maxBoardY) maxBoardY = cy + ch;

      const globalBands = gm.local.bands.map((b) => ({
        band: b.band,
        top: cy + b.top,
        bottom: cy + b.bottom,
        height: b.height
      }));

      const clusterNodes = [];
      const clusterNodesById = Object.create(null);

      for (const ln of gm.local.nodes) {
        const gx = cx + ln.x;
        const gy = cy + ln.y;
        const placed = {
          runId: gm.run.id,
          seq: gm.seq,
          id: ln.id,
          node: ln.node,
          x: gx,
          y: gy,
          w: ln.w,
          h: ln.h,
          right: gx + ln.w,
          bottom: gy + ln.h,
          cx: gx + ln.w / 2,
          cy: gy + ln.h / 2,
          band: ln.band,
          gridCol: ln.gridCol,
          rowIdx: ln.rowIdx
        };
        const key = `${gm.run.id}:${ln.id}`;
        nodesByKey[key] = placed;
        clusterNodes.push(placed);
        clusterNodesById[ln.id] = placed;
        allPlacedNodes.push(placed);
      }

      const clusterObj = {
        run: gm.run,
        id: gm.run.id,
        seq: gm.seq,
        gridRow: gm.gridRow,
        gridCol: gm.gridCol,
        x: cx,
        y: cy,
        w: cw,
        h: ch,
        right: cx + cw,
        bottom: cy + ch,
        colGap: gm.local.colGap,
        bandGap: gm.local.bandGap,
        bands: globalBands,
        nodes: clusterNodes
      };
      clusters.push(clusterObj);

      const rawEdges = Array.isArray(gm.run.edges) ? gm.run.edges : [];
      rawEdges.forEach((edge, edgeIdx) => {
        if (!edge || !edge.from || !edge.to) return;
        const src = clusterNodesById[edge.from];
        const dst = clusterNodesById[edge.to];
        if (!src || !dst || src.id === dst.id) return;
        const obstacles = clusterNodes.filter((other) => other.id !== src.id && other.id !== dst.id);
        const routed = routeIntraFlowEdge(src, dst, clusterObj, obstacles, edgeIdx);
        const isSel = Boolean(
          selectedNodeId &&
          (!selectedRunId || selectedRunId === gm.run.id) &&
          (edge.from === selectedNodeId || edge.to === selectedNodeId)
        );
        const vis = intraEdgeVisualClass(src.node, dst.node, isSel);
        intraEdges.push({
          runId: gm.run.id,
          from: edge.from,
          to: edge.to,
          kind: routed.kind,
          d: routed.d,
          points: routed.points,
          cls: vis.cls,
          marker: vis.marker
        });
      });
    }

    const interEdges = [];
    for (let i = 0; i < clusters.length - 1; i++) {
      const cA = clusters[i];
      const cB = clusters[i + 1];
      let sx;
      let sy;
      let ex;
      let ey;
      let d;

      if (cA.gridRow === cB.gridRow) {
        const goRight = cB.gridCol > cA.gridCol;
        sx = goRight ? cA.right : cA.x;
        ex = goRight ? cB.x : cB.right;
        sy = cA.y + CLUSTER_HEAD_H / 2 + 24;
        ey = cB.y + CLUSTER_HEAD_H / 2 + 24;
        const dx = (ex - sx) * 0.45;
        d = `M ${roundCoord(sx)} ${roundCoord(sy)} C ${roundCoord(sx + dx)} ${roundCoord(sy)}, ${roundCoord(ex - dx)} ${roundCoord(ey)}, ${roundCoord(ex)} ${roundCoord(ey)}`;
      } else {
        sx = cA.x + cA.w / 2;
        sy = cA.bottom;
        ex = cB.x + cB.w / 2;
        ey = cB.y;
        const dy = (ey - sy) * 0.45;
        d = `M ${roundCoord(sx)} ${roundCoord(sy)} C ${roundCoord(sx)} ${roundCoord(sy + dy)}, ${roundCoord(ex)} ${roundCoord(ey - dy)}, ${roundCoord(ex)} ${roundCoord(ey)}`;
      }

      const label = `#${cA.seq} → #${cB.seq}`;
      const labelX = roundCoord((sx + ex) / 2);
      const labelY = roundCoord((sy + ey) / 2);
      const pillW = Math.max(58, Math.round(label.length * 7.6 + 14));
      const pillH = 20;
      interEdges.push({
        fromRunId: cA.id,
        toRunId: cB.id,
        fromSeq: cA.seq,
        toSeq: cB.seq,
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

    let nowAnchor = null;
    if (allPlacedNodes.length > 0) {
      let target = null;
      let placeAfter = false;
      const revClusters = clusters.slice().reverse();
      for (const cl of revClusters) {
        target = cl.nodes.find((pn) => pn.node.status === 'running' || (isFlowNodeFailed(pn.node) && pn.node.resolution_state === 'unresolved'));
        if (target) break;
      }
      if (!target) {
        for (const cl of revClusters) {
          target = cl.nodes.find((pn) => pn.node.status !== 'done');
          if (target) break;
        }
      }
      if (!target) {
        const newestCluster = clusters[clusters.length - 1];
        if (newestCluster && newestCluster.nodes.length > 0) {
          target = newestCluster.nodes[newestCluster.nodes.length - 1];
          placeAfter = true;
        }
      }
      if (target) {
        nowAnchor = {
          x: roundCoord(placeAfter ? target.right + 10 : target.x - 10),
          y: roundCoord(target.y - 6),
          h: roundCoord(target.h + 12)
        };
      }
    }

    return {
      boardW: Math.max(600, Math.round(maxBoardX + BOARD_PAD_X)),
      boardH: Math.max(240, Math.round(maxBoardY + BOARD_PAD_Y)),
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

  function updateNowVisibilityFallback() {
    const canvas = el('dag-canvas');
    const divider = el('now-divider');
    const btn = el('nowBtn');
    if (!canvas || !divider || !btn || divider.hidden) return;
    const cr = canvas.getBoundingClientRect();
    const dr = divider.getBoundingClientRect();
    const out = dr.right < cr.left || dr.left > cr.right || dr.bottom < cr.top || dr.top > cr.bottom;
    btn.classList.toggle('show', out && cr.width > 0);
  }

  function setupNowObserver() {
    const canvas = el('dag-canvas');
    const divider = el('now-divider');
    const btn = el('nowBtn');
    if (!canvas || !divider || !btn) return;
    if (state.nowObserver) {
      state.nowObserver.disconnect();
      state.nowObserver = null;
    }
    if (divider.hidden) {
      btn.classList.remove('show');
      return;
    }
    if (typeof IntersectionObserver === 'function') {
      state.nowObserver = new IntersectionObserver((entries) => {
        const entry = entries[0];
        if (!entry) return;
        const visibleView = el('view-flow') && el('view-flow').classList.contains('active');
        btn.classList.toggle('show', visibleView && !entry.isIntersecting);
      }, { root: canvas, threshold: 0.01 });
      state.nowObserver.observe(divider);
    } else {
      updateNowVisibilityFallback();
    }
  }

  function flowStatusDotClass(status) {
    if (status === 'running') return 'purple pulse';
    if (status === 'failed') return 'red';
    if (status === 'done' || status === 'completed') return 'green';
    return 'muted';
  }

  function renderFlowView() {
    const runLabel = el('flow-run-label');
    const meta = el('flow-run-meta');
    const canvas = el('dag-canvas');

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
        runLabel.innerHTML = `<span>No flow runs</span>`;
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

    if (canvas) {
      if (flows.length === 0) {
        canvas.innerHTML = `<div class="flow-empty-state">No flow runs yet. Click New Flow to launch a multi-wave DAG.</div><div class="now-divider" id="now-divider" hidden><span class="now-tag">NOW</span></div>`;
      } else {
        const compact = isPhoneViewport();
        const layout = computeUnifiedFlowLayout(flows, {
          compact,
          viewportWidth: typeof window !== 'undefined' ? window.innerWidth : 1280,
          selectedRunId: state.selectedRunId,
          selectedNodeId: state.selectedNodeId
        });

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

        const nowHTML = layout.nowAnchor
          ? `<div class="now-divider" id="now-divider" style="left:${layout.nowAnchor.x}px;top:${layout.nowAnchor.y}px;height:${layout.nowAnchor.h}px;"><span class="now-tag">NOW</span></div>`
          : `<div class="now-divider" id="now-divider" hidden><span class="now-tag">NOW</span></div>`;

        canvas.innerHTML = `<div class="flow-board" style="width:${layout.boardW}px;height:${layout.boardH}px;">
          ${clustersHTML}
          ${svgHTML}
          ${nodesHTML}
          ${nowHTML}
        </div>`;
      }
    }

    renderNodeInspector();
    setupNowObserver();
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
      ? facts.map((f) => `<div class="list-row">
        <div class="row-main">
          <div class="row-title">${esc(f.subject)}</div>
          <div class="row-sub">${esc(f.project_id)} · ${esc(f.sha.slice(0, 8))} · ${esc(formatTime(f.timestamp))}</div>
        </div>
        <button type="button" class="btn soft-warn sm" data-action="undo-fact" data-sha="${esc(f.sha)}" data-project-id="${esc(f.project_id)}">${ico('rewind', 13)}<span>Undo</span></button>
      </div>`).join('')
      : `<div class="sb-empty">No reversible .ace/facts.md commits in the 7-day window.</div>`;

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

    const staleTerms = Array.isArray(kFlags.stale_terms) ? kFlags.stale_terms.join(', ') : '';
    const grandfathered = Array.isArray(kFlags.grandfathered_skills) ? kFlags.grandfathered_skills.join(', ') : '';

    host.innerHTML = `
      <div>
        <div class="sb-head"><span>INCIDENTS &amp; SCHEDULED JOBS</span><span class="tabular">${incidents.length} tracked</span></div>
        <div class="ops-group">${incHTML}</div>
      </div>
      <div>
        <div class="sb-head"><span>KNOWLEDGE HYGIENE · .ace/facts.md (7d Undo)</span><span class="tabular">${facts.length} reversible</span></div>
        <div class="ops-group">${factsHTML}</div>
      </div>
      <div>
        <div class="sb-head"><span>ACTIVE ENGINES &amp; MODEL PROFILES (Layer A / B)</span></div>
        <div class="ops-group">${engineRows || '<div class="sb-empty">No engines configured.</div>'}${profRows}${auditRows}</div>
      </div>
      <div>
        <div class="sb-head"><span>KNOWLEDGE FLAGS</span></div>
        <div class="ops-group"><div class="list-row"><div class="row-main">
          <div class="row-title">Stale terms &amp; grandfathered skills</div>
          <div class="row-sub">stale: ${esc(staleTerms || 'none')} · grandfathered: ${esc(grandfathered || 'none')}</div>
        </div></div></div>
      </div>`;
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

  AceLab.registerActions({
    'open-flow': (target) => {
      const rid = target.dataset.runId || '';
      if (rid) {
        state.focusedRunId = rid;
        state.currentFlowId = rid;
      }
      AceLab.switchView('flow');
      AceLab.refreshFlowList().then(() => {
        if (rid) {
          const clusterEl = el(`flow-cluster-${rid}`);
          if (clusterEl && typeof clusterEl.scrollIntoView === 'function') {
            clusterEl.scrollIntoView({ behavior: 'smooth', block: 'center', inline: 'center' });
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
      const sha = target.dataset.sha;
      const projectID = target.dataset.projectId;
      apiFetch(`/api/v1/facts/${encodeURIComponent(sha)}/undo`, {
        method: 'POST',
        json: { project_id: projectID }
      }).then(() => {
        showToast('Reverted .ace/facts.md commit');
        return AceLab.loadOps();
      }).catch((err) => showToast(err.message, true));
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
    setupNowObserver,
    updateNowVisibilityFallback,
    renderFlowView,
    renderOpsView
  });
})();
