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
  const pendingProposalOps = new Set();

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

    state.flowProgrammaticScroll = true;
    try {
      if (typeof canvas.scrollTo === 'function') {
        canvas.scrollTo({ left: targetLeft, top: targetTop, behavior: smooth ? 'smooth' : 'auto' });
      }
      if (!smooth || typeof canvas.scrollTo !== 'function') {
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
    return 'neutral';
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
      `<span class="ops-badge ops-badge-${proposalSourceTone(sourceKind)}">${esc(sourceKind)}</span>`,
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

    const staleTerms = Array.isArray(kFlags.stale_terms) ? kFlags.stale_terms.join(', ') : '';
    const grandfathered = Array.isArray(kFlags.grandfathered_skills) ? kFlags.grandfathered_skills.join(', ') : '';

    const pendingProposalsCount = proposals.filter((p) => p && p.status === 'pending').length;
    const proposalsHTML = proposals.length
      ? proposals.map((p) => renderKnowledgeProposalItem(p)).join('')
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
        <div class="ops-group">${proposalsHTML}</div>
      </div>
      <div>
        <div class="sb-head"><span>KNOWLEDGE HYGIENE · Facts (7-day undo window)</span><span class="tabular">${facts.length} reversible</span></div>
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
    renderOpsView
  });
})();
