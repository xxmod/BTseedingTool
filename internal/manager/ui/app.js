(() => {
  const $ = (id) => document.getElementById(id);

  let nodes = [];
  let clusterData = null;
  let selectedNodeId = null; // null = cluster overview
  let activeSubTab = 'overview';
  let currentNodeConfig = null;
  let latestTorrents = [];
  let latestPeers = [];
  let pollTimer = null;
  let clusterTimer = null;
  let toastTimer = null;
  const selectedHashes = new Set();
  let lastCheckedHash = null;

  function initTheme() {
    applyTheme(localStorage.getItem('btseeder_mgr_theme') || 'light');
  }

  function applyTheme(theme) {
    document.documentElement.setAttribute('data-theme', theme);
    localStorage.setItem('btseeder_mgr_theme', theme);
    const btn = $('theme-toggle');
    if (btn) btn.textContent = theme === 'dark' ? '亮色' : '暗色';
  }

  function fmtBytes(bytes) {
    if (!bytes || bytes <= 0) return '0 B';
    const units = ['B', 'KB', 'MB', 'GB', 'TB'];
    let i = 0;
    let val = Number(bytes);
    while (val >= 1024 && i < units.length - 1) {
      val /= 1024;
      i++;
    }
    return `${val.toFixed(i === 0 ? 0 : 2)} ${units[i]}`;
  }

  function fmtSpeed(bps) { return `${fmtBytes(bps)}/s`; }

  function fmtTime(iso) {
    if (!iso || iso.startsWith('0001-')) return '-';
    const d = new Date(iso);
    return Number.isNaN(d.getTime()) ? '-' : d.toLocaleString('zh-CN', { hour12: false });
  }

  function fmtDate(iso) {
    if (!iso || iso.startsWith('0001-')) return '-';
    const d = new Date(iso);
    if (Number.isNaN(d.getTime())) return '-';
    return `${d.getFullYear()}-${String(d.getMonth() + 1).padStart(2, '0')}-${String(d.getDate()).padStart(2, '0')}`;
  }

  function fmtDuration(sec) {
    sec = Math.max(0, Math.floor(sec || 0));
    const d = Math.floor(sec / 86400);
    const h = Math.floor((sec % 86400) / 3600);
    const m = Math.floor((sec % 3600) / 60);
    const s = sec % 60;
    if (d > 0) return `${d}天 ${h}小时`;
    if (h > 0) return `${h}小时 ${m}分`;
    if (m > 0) return `${m}分 ${s}秒`;
    return `${s}秒`;
  }

  function esc(str) {
    return String(str == null ? '' : str)
      .replace(/&/g, '&amp;')
      .replace(/</g, '&lt;')
      .replace(/>/g, '&gt;')
      .replace(/"/g, '&quot;');
  }

  function showToast(msg, isErr = false) {
    const el = $('toast');
    el.textContent = msg;
    el.classList.toggle('toast-error', isErr);
    el.classList.remove('hidden');
    clearTimeout(toastTimer);
    toastTimer = setTimeout(() => el.classList.add('hidden'), 3200);
  }

  async function api(method, path, body) {
    const opts = { method, credentials: 'same-origin', headers: {} };
    if (body instanceof FormData) {
      opts.body = body;
    } else if (body !== undefined) {
      opts.headers['Content-Type'] = 'application/json';
      opts.body = JSON.stringify(body);
    }
    const res = await fetch(path, opts);
    const data = await res.json().catch(() => ({}));
    if (!res.ok) {
      const err = new Error(data.error || `请求失败 (${res.status})`);
      err.status = res.status;
      throw err;
    }
    return data;
  }

  function proxyPath(sub) {
    return `/api/proxy/${selectedNodeId}/${sub.replace(/^\/+/, '')}`;
  }

  // --- Navigation & Sidebar ---

  function selectCluster() {
    selectedNodeId = null;
    selectedHashes.clear();
    lastCheckedHash = null;
    syncTorrentSelectionUI([]);
    $('nav-cluster').classList.add('active');
    $('view-cluster').classList.remove('hidden');
    $('view-node').classList.add('hidden');
    renderSidebarNodes();
    refreshCluster();
  }

  function selectNode(id) {
    const node = nodes.find((n) => n.id === id);
    if (!node) {
      selectCluster();
      return;
    }
    selectedNodeId = id;
    currentNodeConfig = null;
    latestTorrents = [];
    latestPeers = [];
    selectedHashes.clear();
    lastCheckedHash = null;
    syncTorrentSelectionUI([]);
    $('nav-cluster').classList.remove('active');
    $('view-cluster').classList.add('hidden');
    $('view-node').classList.remove('hidden');
    $('nd-name').textContent = node.name;
    $('nd-addr').textContent = node.address;
    $('nd-offline-banner').classList.add('hidden');
    $('nd-monthly-banner').classList.add('hidden');
    $('nd-backend-banner').classList.add('hidden');
    renderSidebarNodes();
    switchSubTab(activeSubTab);
  }

  function switchSubTab(tab) {
    activeSubTab = tab;
    document.querySelectorAll('.sub-tab').forEach((b) => {
      b.classList.toggle('active', b.dataset.tab === tab);
    });
    document.querySelectorAll('.ntab-panel').forEach((p) => {
      p.classList.toggle('hidden', p.id !== `ntab-${tab}`);
    });
    if (!selectedNodeId) return;
    if (tab === 'settings') {
      loadNodeSettings();
    } else {
      refreshSelectedNode();
    }
  }

  function renderSidebarNodes() {
    const statusMap = new Map();
    if (clusterData && clusterData.nodes) {
      for (const st of clusterData.nodes) {
        statusMap.set(st.node.id, st);
      }
    }

    const box = $('node-list');
    if (nodes.length === 0) {
      box.innerHTML = `<div class="side-empty">暂未添加服务器</div>`;
      return;
    }
    box.innerHTML = nodes.map((n) => {
      const st = statusMap.get(n.id);
      let dotCls = 'dot-offline';
      let rateText = '离线';
      if (st && st.online && st.overview) {
        dotCls = st.overview.monthly && st.overview.monthly.tripped ? 'dot-tripped' : 'dot-online';
        rateText = st.overview.monthly && st.overview.monthly.tripped ? '熔断' : fmtSpeed(st.overview.upload_speed);
      } else if (!st) {
        rateText = '...';
      }
      return `
        <button class="side-item ${selectedNodeId === n.id ? 'active' : ''}" data-node-id="${esc(n.id)}">
          <span class="side-node-left">
            <span class="status-dot ${dotCls}"></span>
            <span class="side-title" title="${esc(n.name)}">${esc(n.name)}</span>
          </span>
          <span class="side-rate">${esc(rateText)}</span>
        </button>`;
    }).join('');
  }

  // --- Cluster Overview ---

  async function refreshCluster() {
    try {
      nodes = await api('GET', '/api/nodes');
      clusterData = await api('GET', '/api/cluster/overview');
      $('side-cluster-badge').textContent = `${clusterData.online_nodes}/${clusterData.total_nodes}`;
      renderSidebarNodes();
      renderClusterView();
    } catch (_) {
      // keep existing state on transient error
    }
  }

  function renderClusterView() {
    if (!clusterData) return;
    const isEmpty = clusterData.total_nodes === 0;
    $('cluster-empty').classList.toggle('hidden', !isEmpty);
    $('cluster-content').classList.toggle('hidden', isEmpty);
    if (isEmpty) return;

    $('cl-up-speed').textContent = fmtSpeed(clusterData.upload_speed);
    $('cl-down-speed').textContent = fmtSpeed(clusterData.download_speed);
    $('cl-total-up').textContent = fmtBytes(clusterData.total_uploaded);
    $('cl-total-down').textContent = fmtBytes(clusterData.total_downloaded);
    $('cl-disk-used').textContent = fmtBytes(clusterData.disk_used_bytes);
    $('cl-disk-limit').textContent = clusterData.disk_limit_bytes > 0 ? fmtBytes(clusterData.disk_limit_bytes) : '不限';
    $('cl-online').textContent = clusterData.online_nodes;
    $('cl-total-nodes').textContent = clusterData.total_nodes;
    $('cl-peers').textContent = clusterData.total_peers;
    $('cl-seeding').textContent = clusterData.seeding_torrents;
    $('cl-torrents').textContent = clusterData.total_torrents;

    const tbody = $('cluster-nodes-tbody');
    tbody.innerHTML = (clusterData.nodes || []).map((st) => {
      const n = st.node;
      const ov = st.overview;
      let statusCell = `<span class="badge badge-danger">${esc(st.error || '离线')}</span>`;
      if (st.online && ov) {
        if (ov.monthly && ov.monthly.tripped) {
          statusCell = `<span class="badge badge-danger">月流量熔断 · ${st.latency_ms}ms</span>`;
        } else {
          statusCell = `<span class="badge badge-ok">在线 · ${st.latency_ms}ms</span>`;
        }
      }
      const diskText = ov ? `${fmtBytes(ov.disk_used_bytes)} / ${ov.disk_limit_bytes > 0 ? fmtBytes(ov.disk_limit_bytes) : '不限'}` : '-';
      const monthText = ov && ov.monthly ? fmtBytes(ov.monthly.total) : '-';
      return `
        <tr>
          <td><strong>${esc(n.name)}</strong> ${ov && ov.global_pt_mode ? '<span class="badge badge-warn">全局PT</span>' : ''}</td>
          <td>${esc(n.address)}</td>
          <td>${statusCell}</td>
          <td class="text-up">${ov ? fmtSpeed(ov.upload_speed) : '-'}</td>
          <td class="text-down">${ov ? fmtSpeed(ov.download_speed) : '-'}</td>
          <td>${diskText}</td>
          <td>${monthText}</td>
          <td>${ov ? `${ov.peer_count} / ${ov.torrent_count}` : '-'}</td>
          <td class="col-actions">
            <div class="row-actions">
              <button class="btn btn-xs btn-primary" data-cl-act="open" data-id="${esc(n.id)}">管理</button>
              <button class="btn btn-xs" data-cl-act="edit" data-id="${esc(n.id)}">编辑</button>
              <button class="btn btn-xs text-danger" data-cl-act="del" data-id="${esc(n.id)}">删除</button>
            </div>
          </td>
        </tr>`;
    }).join('');
  }

  // --- Single Node Management ---

  async function refreshSelectedNode() {
    if (!selectedNodeId) return;
    const targetId = selectedNodeId;
    try {
      const ov = await api('GET', proxyPath('api/overview'));
      if (selectedNodeId !== targetId) return;
      $('nd-offline-banner').classList.add('hidden');
      $('nd-dot').className = `status-dot ${ov.monthly && ov.monthly.tripped ? 'dot-tripped' : 'dot-online'}`;
      $('nd-status-badge').textContent = ov.monthly && ov.monthly.tripped ? '月流量熔断' : '在线';
      $('nd-status-badge').className = `badge ${ov.monthly && ov.monthly.tripped ? 'badge-danger' : 'badge-ok'}`;
      renderNodeOverview(ov);

      if (activeSubTab === 'torrents') {
        latestTorrents = await api('GET', proxyPath('api/torrents'));
        if (selectedNodeId === targetId) renderTorrents();
      } else if (activeSubTab === 'peers') {
        latestPeers = await api('GET', proxyPath('api/peers'));
        if (selectedNodeId === targetId) renderPeers();
      }
    } catch (err) {
      if (selectedNodeId !== targetId) return;
      $('nd-dot').className = 'status-dot dot-offline';
      $('nd-status-badge').textContent = '离线';
      $('nd-status-badge').className = 'badge badge-danger';
      $('nd-offline-msg').textContent = err.message;
      $('nd-offline-banner').classList.remove('hidden');
    }
  }

  function setProgressBar(el, pct, isDanger = false) {
    const clamped = Math.min(100, Math.max(0, pct || 0));
    el.style.width = `${clamped.toFixed(1)}%`;
    el.classList.toggle('bar-danger', isDanger || clamped >= 95);
    el.classList.toggle('bar-warn', !isDanger && clamped >= 80 && clamped < 95);
  }

  function renderNodeOverview(ov) {
    $('ov-up-speed').textContent = fmtSpeed(ov.upload_speed);
    $('ov-down-speed').textContent = fmtSpeed(ov.download_speed);
    $('ov-total-up').textContent = fmtBytes(ov.total_uploaded);
    $('ov-total-down').textContent = fmtBytes(ov.total_downloaded);

    $('ov-disk-used').textContent = fmtBytes(ov.disk_used_bytes);
    $('ov-disk-limit').textContent = ov.disk_limit_bytes > 0 ? fmtBytes(ov.disk_limit_bytes) : '不限';
    $('ov-disk-policy').textContent = ov.disk_policy === 'stop' ? '只存不删' : '滚动淘汰(保护)';
    setProgressBar($('ov-disk-bar'), ov.disk_limit_bytes > 0 ? (ov.disk_used_bytes / ov.disk_limit_bytes) * 100 : 0);

    $('ov-peer-count').textContent = ov.peer_count;
    $('ov-seeding').textContent = ov.seeding_count;
    $('ov-downloading').textContent = ov.downloading_count;
    $('ov-torrents').textContent = ov.torrent_count;

    const m = ov.monthly || {};
    if (m.tripped) {
      $('nd-monthly-banner').classList.remove('hidden');
      $('nd-m-reason').textContent = m.tripped_reason || '达到月流量上限';
      $('nd-m-reset-date').textContent = fmtDate(m.next_reset);
    } else {
      $('nd-monthly-banner').classList.add('hidden');
    }

    $('ov-m-start').textContent = fmtDate(m.cycle_start);
    $('ov-m-reset').textContent = fmtDate(m.next_reset);
    $('ov-m-day').textContent = m.monthly_reset_day || 1;
    const badge = $('ov-m-badge');
    badge.textContent = m.tripped ? '已熔断停机' : '运行正常';
    badge.className = `badge ${m.tripped ? 'badge-danger' : 'badge-ok'}`;

    $('ov-m-up').textContent = fmtBytes(m.uploaded);
    $('ov-m-up-lim').textContent = m.upload_limit > 0 ? fmtBytes(m.upload_limit) : '不限';
    setProgressBar($('ov-m-up-bar'), m.upload_limit > 0 ? (m.uploaded / m.upload_limit) * 100 : 0, m.tripped);

    $('ov-m-down').textContent = fmtBytes(m.downloaded);
    $('ov-m-down-lim').textContent = m.download_limit > 0 ? fmtBytes(m.download_limit) : '不限';
    setProgressBar($('ov-m-down-bar'), m.download_limit > 0 ? (m.downloaded / m.download_limit) * 100 : 0, m.tripped);

    $('ov-m-total').textContent = fmtBytes(m.total);
    $('ov-m-total-lim').textContent = m.total_limit > 0 ? fmtBytes(m.total_limit) : '不限';
    setProgressBar($('ov-m-total-bar'), m.total_limit > 0 ? (m.total / m.total_limit) * 100 : 0, m.tripped);

    const trkBtn = $('ov-sync-trackers');
    if (ov.global_pt_mode) {
      $('ov-tracker-count').textContent = '0';
      $('ov-tracker-meta').textContent = '全局 PT 模式已启用（已禁用公共 Tracker 与 DHT/PEX）';
      trkBtn.disabled = true;
    } else {
      $('ov-tracker-count').textContent = ov.tracker_count || 0;
      $('ov-tracker-meta').textContent = ov.tracker_last_error
        ? `上次同步 ${fmtTime(ov.tracker_last_sync)} · 错误: ${ov.tracker_last_error}`
        : `上次同步 ${fmtTime(ov.tracker_last_sync)}`;
      trkBtn.disabled = false;
    }

    $('ov-uptime').textContent = fmtDuration(ov.uptime_sec);
    const modeLabel = ov.backend_mode === 'external' ? '外接 RPC' : '本机托管';
    if (ov.backend_online !== false) {
      $('nd-backend-banner').classList.add('hidden');
      $('ov-backend-meta').textContent = `Transmission ${ov.backend_version || ''} (${modeLabel})`.trim();
    } else {
      $('nd-backend-banner').classList.remove('hidden');
      $('nd-backend-msg').textContent = ov.backend_error || '无法连接 Transmission RPC';
      $('ov-backend-meta').textContent = `Transmission 离线 (${modeLabel})`;
    }
    const trSub = $('tr-status-sub');
    if (trSub) {
      trSub.textContent = ov.backend_online !== false
        ? `远端已连接 Transmission ${ov.backend_version || ''}（${modeLabel}）· 支持托管本机 daemon 或外接已有 RPC。`
        : `远端未连接 Transmission（${modeLabel}）：${ov.backend_error || '等待连接'}`;
    }
    $('ov-rss-meta').textContent = ov.rss_last_error
      ? `上次拉取 ${fmtTime(ov.rss_last_sync)} · 提示: ${ov.rss_last_error}`
      : `上次拉取 ${fmtTime(ov.rss_last_sync)}`;

    renderSpeedChart(ov.speed_history || []);
  }

  function renderSpeedChart(points) {
    const svg = $('speed-chart');
    const W = 800, H = 170, padX = 8, padY = 14;
    const innerH = H - padY * 2, innerW = W - padX * 2;
    let maxVal = 1024;
    for (const p of points) {
      if (p.up > maxVal) maxVal = p.up;
      if (p.down > maxVal) maxVal = p.down;
    }
    $('chart-peak').textContent = fmtSpeed(maxVal);

    const cs = getComputedStyle(document.documentElement);
    const gridColor = cs.getPropertyValue('--chart-grid').trim();
    const upColor = cs.getPropertyValue('--up').trim();
    const downColor = cs.getPropertyValue('--down').trim();

    let lines = '';
    for (let i = 0; i <= 3; i++) {
      const y = padY + (innerH * i) / 3;
      lines += `<line x1="0" y1="${y.toFixed(1)}" x2="${W}" y2="${y.toFixed(1)}" stroke="${gridColor}" stroke-width="1" />`;
    }
    if (points.length >= 2) {
      const step = innerW / (points.length - 1);
      const buildPath = (key) => points.map((p, idx) => {
        const x = padX + idx * step;
        const y = padY + innerH - (Math.min(p[key], maxVal) / maxVal) * innerH;
        return `${idx === 0 ? 'M' : 'L'}${x.toFixed(1)},${y.toFixed(1)}`;
      }).join(' ');
      lines += `<path d="${buildPath('down')}" fill="none" stroke="${downColor}" stroke-width="2" />`;
      lines += `<path d="${buildPath('up')}" fill="none" stroke="${upColor}" stroke-width="2" />`;
    }
    svg.innerHTML = lines;
  }

  function statusBadge(status) {
    const map = {
      seeding: ['做种中', 'badge-ok'],
      downloading: ['下载中', 'badge-info'],
      metadata: ['获取元数据', 'badge-warn'],
      paused: ['已暂停', ''],
      monthly_limit: ['月流量熔断', 'badge-danger'],
    };
    const [label, cls] = map[status] || [status, ''];
    return `<span class="badge ${cls}">${label}</span>`;
  }

  function protectTag(t) {
    if (t.status !== 'seeding') return '';
    if (t.protected) {
      const map = { min_seed_time: '保种时长保护', protected_ratio: '分享率保护' };
      return `<span class="badge">${map[t.protect_reason] || '保护中'}</span>`;
    }
    return `<span class="badge badge-warn">可淘汰</span>`;
  }

  function getFilteredTorrents() {
    const q = $('torrent-search').value.trim().toLowerCase();
    const stFilter = $('torrent-status-filter').value;
    return (latestTorrents || []).filter((t) => {
      if (stFilter && t.status !== stFilter) return false;
      if (q && !t.name.toLowerCase().includes(q) && !t.info_hash.toLowerCase().includes(q)) return false;
      return true;
    });
  }

  function syncTorrentSelectionUI(filtered) {
    const list = filtered || getFilteredTorrents();
    const selAll = $('torrents-select-all');
    const bar = $('torrent-batch-bar');
    const cntEl = $('torrent-selected-count');

    const totalSel = selectedHashes.size;
    if (cntEl) cntEl.textContent = totalSel;
    if (bar) bar.classList.toggle('hidden', totalSel === 0);

    if (selAll) {
      if (list.length === 0) {
        selAll.checked = false;
        selAll.indeterminate = false;
        selAll.disabled = true;
      } else {
        let checkedInView = 0;
        for (const t of list) {
          if (selectedHashes.has(t.info_hash)) checkedInView++;
        }
        selAll.disabled = false;
        selAll.checked = checkedInView === list.length;
        selAll.indeterminate = checkedInView > 0 && checkedInView < list.length;
      }
    }
  }

  function renderTorrents() {
    const existing = new Set((latestTorrents || []).map((t) => t.info_hash));
    for (const h of Array.from(selectedHashes)) {
      if (!existing.has(h)) selectedHashes.delete(h);
    }
    if (lastCheckedHash && !existing.has(lastCheckedHash)) {
      lastCheckedHash = null;
    }

    const filtered = getFilteredTorrents();
    const tbody = $('torrents-tbody');
    if (filtered.length === 0) {
      tbody.innerHTML = `<tr><td colspan="10" class="empty-cell">暂无匹配的种子任务</td></tr>`;
      syncTorrentSelectionUI(filtered);
      return;
    }
    tbody.innerHTML = filtered.map((t) => {
      const pct = ((t.progress || 0) * 100).toFixed(1);
      const isSelected = selectedHashes.has(t.info_hash);
      const toggleBtn = t.paused
        ? `<button class="btn btn-xs" data-act="resume" data-hash="${esc(t.info_hash)}">恢复</button>`
        : `<button class="btn btn-xs" data-act="pause" data-hash="${esc(t.info_hash)}">暂停</button>`;
      return `
        <tr class="${isSelected ? 'row-selected' : ''}">
          <td class="col-check">
            <input type="checkbox" class="torrent-check" data-hash="${esc(t.info_hash)}" ${isSelected ? 'checked' : ''} aria-label="选择种子">
          </td>
          <td>
            <div class="torrent-name" title="${esc(t.name)}">${esc(t.name)}</div>
            <div class="torrent-sub">
              <span>${t.source === 'rss' ? '自动订阅' : '手动添加'}</span>
              ${t.private ? '<span class="badge badge-info">私有(PT)</span>' : ''}
              <span>${esc(t.info_hash.slice(0, 10))}</span>
              ${protectTag(t)}
            </div>
          </td>
          <td>${statusBadge(t.status)}</td>
          <td>${fmtBytes(t.total_size)} · ${pct}%</td>
          <td class="text-up">${fmtSpeed(t.upload_speed)}</td>
          <td class="text-down">${fmtSpeed(t.download_speed)}</td>
          <td>${fmtBytes(t.uploaded_bytes)} / ${fmtBytes(t.downloaded_bytes)}</td>
          <td>${(t.share_ratio || 0).toFixed(2)}</td>
          <td>${t.peer_count}</td>
          <td class="col-actions">
            <div class="row-actions">
              ${toggleBtn}
              <button class="btn btn-xs text-danger" data-act="delete" data-hash="${esc(t.info_hash)}">删除</button>
            </div>
          </td>
        </tr>`;
    }).join('');
    syncTorrentSelectionUI(filtered);
  }

  function renderPeers() {
    const sel = $('peer-torrent-filter');
    const prevVal = sel.value;
    const seen = new Map();
    for (const p of latestPeers) {
      if (!seen.has(p.torrent_hash)) seen.set(p.torrent_hash, p.torrent_name);
    }
    const opts = ['<option value="">全部种子</option>'];
    for (const [h, name] of seen.entries()) {
      opts.push(`<option value="${esc(h)}">${esc(name)}</option>`);
    }
    sel.innerHTML = opts.join('');
    if (seen.has(prevVal)) sel.value = prevVal;

    const tf = sel.value;
    const q = $('peer-search').value.trim().toLowerCase();
    const filtered = (latestPeers || []).filter((p) => {
      if (tf && p.torrent_hash !== tf) return false;
      if (q && !p.remote_addr.toLowerCase().includes(q) && !p.client.toLowerCase().includes(q) && !p.torrent_name.toLowerCase().includes(q)) return false;
      return true;
    });
    $('peers-total-count').textContent = filtered.length;
    const tbody = $('peers-tbody');
    if (filtered.length === 0) {
      tbody.innerHTML = `<tr><td colspan="8" class="empty-cell">当前没有活跃对接的 Peer</td></tr>`;
      return;
    }
    tbody.innerHTML = filtered.map((p) => {
      const proto = `${esc(p.network || 'TCP')}${p.encrypted ? ' <span class="badge badge-ok">加密</span>' : ''}`;
      const dir = p.incoming ? '<span class="badge">入站</span>' : '<span class="badge">出站</span>';
      const flagText = p.flags ? `<code>${esc(p.flags)}</code> ` : '';
      return `
      <tr>
        <td>${esc(p.remote_addr)}</td>
        <td>${esc(p.client)}</td>
        <td>${proto}</td>
        <td><div class="torrent-name" title="${esc(p.torrent_name)}">${esc(p.torrent_name)}</div></td>
        <td class="text-up">${fmtSpeed(p.upload_speed)}</td>
        <td class="text-down">${fmtSpeed(p.download_speed)}</td>
        <td>${flagText}${dir}</td>
        <td>${((p.progress || 0) * 100).toFixed(1)}%</td>
      </tr>`;
    }).join('');
  }

  // --- Node Settings ---

  async function loadNodeSettings() {
    if (!selectedNodeId) return;
    try {
      const [cfg, trk, tlsSt] = await Promise.all([
        api('GET', proxyPath('api/config')),
        api('GET', proxyPath('api/trackers')),
        api('GET', proxyPath('api/tls/status')).catch(() => null),
      ]);
      currentNodeConfig = cfg;
      fillSettingsForm(cfg);
      renderEffectiveTrackers(trk);
      renderTLSStatus(tlsSt);
    } catch (err) {
      showToast(err.message, true);
    }
  }

  function fillSettingsForm(cfg) {
    $('cfg-tr-mode').value = cfg.transmission_mode || 'managed';
    $('cfg-tr-bin').value = cfg.transmission_binary || 'transmission-daemon';
    $('cfg-tr-rpc-port').value = cfg.transmission_rpc_port || 0;
    $('cfg-tr-rpc-url').value = cfg.transmission_rpc_url || 'http://127.0.0.1:9091/transmission/rpc';
    $('cfg-tr-user').value = cfg.transmission_username || '';
    $('cfg-tr-pass').value = '';
    syncTRModeUI();

    $('cfg-up-limit').value = cfg.upload_limit_kb;
    $('cfg-down-limit').value = cfg.download_limit_kb;
    $('cfg-max-torrents').value = cfg.max_active_torrents;
    $('cfg-max-conns').value = cfg.max_conns_per_torrent;
    $('cfg-max-disk').value = cfg.max_disk_gb;
    $('cfg-disk-policy').value = cfg.disk_policy;
    $('cfg-max-size').value = cfg.max_torrent_size_gb;
    $('cfg-min-seed-hours').value = cfg.min_seed_hours;
    $('cfg-min-ratio').value = cfg.min_share_ratio;
    $('cfg-inactive-hours').value = cfg.inactive_hours;
    $('cfg-m-up').value = cfg.monthly_upload_limit_gb;
    $('cfg-m-down').value = cfg.monthly_download_limit_gb;
    $('cfg-m-total').value = cfg.monthly_total_limit_gb;
    $('cfg-m-day').value = cfg.monthly_reset_day;
    $('cfg-global-pt').checked = !!cfg.global_pt_mode;
    syncPTModeUI();
    $('cfg-custom-tracker-urls').value = (cfg.custom_tracker_urls || []).join('\n');
    $('cfg-manual-trackers').value = (cfg.manual_trackers || []).join('\n');
    $('cfg-tracker-hours').value = cfg.tracker_sync_hours;
    $('cfg-rss-enabled').checked = !!cfg.rss_enabled;
    $('cfg-rss-prioritize').checked = cfg.rss_prioritize_peers !== false;
    $('cfg-rss-interval').value = cfg.rss_interval_minutes;
    $('cfg-rss-max-add').value = cfg.rss_max_add_per_sync;
    $('cfg-rss-min-seeders').value = cfg.rss_min_seeders || 0;
    $('cfg-rss-min-leechers').value = cfg.rss_min_leechers || 0;
    $('cfg-rss-max-seeders').value = cfg.rss_max_seeders || 0;
    $('cfg-tls-enabled').checked = !!cfg.tls_enabled;
    $('cfg-tls-self-signed').checked = !!cfg.tls_auto_self_signed;
    $('cfg-tls-cert').value = cfg.tls_cert_file || '';
    $('cfg-tls-key').value = cfg.tls_key_file || '';
    $('cfg-tls-hosts').value = (cfg.tls_hosts || []).join(', ');
    syncTLSInputsUI();
    renderTrackerPresets();
    renderRSSFeeds();
  }

  function syncTRModeUI() {
    const ext = $('cfg-tr-mode').value === 'external';
    $('tr-field-bin').classList.toggle('hidden', ext);
    $('tr-field-port').classList.toggle('hidden', ext);
    $('tr-field-url').classList.toggle('hidden', !ext);
    $('tr-field-user').classList.toggle('hidden', !ext);
    $('tr-field-pass').classList.toggle('hidden', !ext);
  }

  function syncTLSInputsUI() {
    const selfSigned = $('cfg-tls-self-signed').checked;
    $('cfg-tls-cert').disabled = selfSigned;
    $('cfg-tls-key').disabled = selfSigned;
  }

  function renderTLSStatus(st) {
    const sub = $('tls-status-sub');
    const meta = $('tls-cert-meta');
    if (!st) return;
    let statusText = st.active ? '该节点当前以 HTTPS 运行' : '该节点当前以 HTTP 运行';
    if (st.restart_required) statusText += '（配置已变更，重启远端进程后生效）';
    sub.textContent = `${statusText} · 支持自定义 PEM 证书或 100 年自签名证书。`;
    if (st.cert) {
      const kind = st.cert.self_signed ? '100年自签名证书' : '自定义证书';
      meta.textContent = `${kind} · 有效期至 ${fmtDate(st.cert.not_after)} · SHA-256: ${st.cert.fingerprint}`;
    } else {
      meta.textContent = '远端尚未生成本地自签名证书';
    }
  }

  function renderTrackerPresets() {
    const presets = (currentNodeConfig && currentNodeConfig.tracker_presets) || [];
    $('tracker-presets-list').innerHTML = presets.map((p, idx) => `
      <label class="check-item">
        <input type="checkbox" data-preset-idx="${idx}" ${p.enabled ? 'checked' : ''}>
        <span>${esc(p.name)}</span>
      </label>`).join('');
  }

  function syncPTModeUI() {
    const on = $('cfg-global-pt').checked;
    $('tracker-config-body').classList.toggle('is-disabled', on);
    $('cfg-sync-trackers').disabled = on;
  }

  function renderRSSFeeds() {
    const feeds = (currentNodeConfig && currentNodeConfig.rss_feeds) || [];
    if (feeds.length === 0) {
      $('rss-feeds-list').innerHTML = `<div class="panel-sub">暂无订阅源</div>`;
      return;
    }
    $('rss-feeds-list').innerHTML = feeds.map((f, idx) => `
      <div class="feed-row">
        <label class="check-inline feed-info">
          <input type="checkbox" data-feed-idx="${idx}" ${f.enabled ? 'checked' : ''}>
          <div class="feed-info">
            <div>
              ${esc(f.name)}
              ${f.builtin ? '<span class="badge">内置</span>' : ''}
              ${f.is_pt ? '<span class="badge badge-warn">PT 源</span>' : ''}
              ${f.cookie ? '<span class="badge badge-info">已设 Cookie</span>' : ''}
              ${f.user_agent ? '<span class="badge">自定义 UA</span>' : ''}
            </div>
            <div class="feed-url">${esc(f.url)}</div>
          </div>
        </label>
        <div class="feed-controls">
          <label class="check-inline" title="勾选后该源拉取的种子禁止注入公共 Tracker">
            <input type="checkbox" data-feed-pt-idx="${idx}" ${f.is_pt ? 'checked' : ''}>
            <span>PT</span>
          </label>
          ${f.builtin ? '' : `<button type="button" class="btn btn-xs text-danger" data-del-feed="${idx}">移除</button>`}
        </div>
      </div>`).join('');
  }

  function renderEffectiveTrackers(trk) {
    const list = (trk && trk.trackers) || [];
    $('cfg-effective-tracker-count').textContent = list.length;
    $('cfg-effective-trackers').textContent = list.length ? list.join('\n') : '(暂无已缓存的 Tracker)';
  }

  function splitLines(val) {
    return val.split(/\r?\n/).map((s) => s.trim()).filter(Boolean);
  }

  async function saveNodeSettings(e) {
    e.preventDefault();
    if (!selectedNodeId || !currentNodeConfig) return;
    const presets = (currentNodeConfig.tracker_presets || []).map((p, idx) => {
      const cb = document.querySelector(`input[data-preset-idx="${idx}"]`);
      return { ...p, enabled: cb ? cb.checked : p.enabled };
    });
    const feeds = (currentNodeConfig.rss_feeds || []).map((f, idx) => {
      const cb = document.querySelector(`input[data-feed-idx="${idx}"]`);
      const ptCb = document.querySelector(`input[data-feed-pt-idx="${idx}"]`);
      return {
        ...f,
        enabled: cb ? cb.checked : f.enabled,
        is_pt: ptCb ? ptCb.checked : !!f.is_pt,
      };
    });
    const payload = {
      ...currentNodeConfig,
      transmission_mode: $('cfg-tr-mode').value,
      transmission_binary: $('cfg-tr-bin').value.trim(),
      transmission_rpc_port: Number($('cfg-tr-rpc-port').value) || 0,
      transmission_rpc_url: $('cfg-tr-rpc-url').value.trim(),
      transmission_username: $('cfg-tr-user').value.trim(),
      transmission_password: $('cfg-tr-pass').value,
      upload_limit_kb: Number($('cfg-up-limit').value) || 0,
      download_limit_kb: Number($('cfg-down-limit').value) || 0,
      max_active_torrents: Number($('cfg-max-torrents').value) || 20,
      max_conns_per_torrent: Number($('cfg-max-conns').value) || 40,
      max_disk_gb: Number($('cfg-max-disk').value) || 0,
      disk_policy: $('cfg-disk-policy').value,
      max_torrent_size_gb: Number($('cfg-max-size').value) || 0,
      min_seed_hours: Number($('cfg-min-seed-hours').value) || 0,
      min_share_ratio: Number($('cfg-min-ratio').value) || 0,
      inactive_hours: Number($('cfg-inactive-hours').value) || 0,
      monthly_upload_limit_gb: Number($('cfg-m-up').value) || 0,
      monthly_download_limit_gb: Number($('cfg-m-down').value) || 0,
      monthly_total_limit_gb: Number($('cfg-m-total').value) || 0,
      monthly_reset_day: Number($('cfg-m-day').value) || 1,
      global_pt_mode: $('cfg-global-pt').checked,
      tracker_presets: presets,
      custom_tracker_urls: splitLines($('cfg-custom-tracker-urls').value),
      manual_trackers: splitLines($('cfg-manual-trackers').value),
      tracker_sync_hours: Number($('cfg-tracker-hours').value) || 24,
      rss_enabled: $('cfg-rss-enabled').checked,
      rss_prioritize_peers: $('cfg-rss-prioritize').checked,
      rss_interval_minutes: Number($('cfg-rss-interval').value) || 60,
      rss_max_add_per_sync: Number($('cfg-rss-max-add').value) || 3,
      rss_min_seeders: Number($('cfg-rss-min-seeders').value) || 0,
      rss_min_leechers: Number($('cfg-rss-min-leechers').value) || 0,
      rss_max_seeders: Number($('cfg-rss-max-seeders').value) || 0,
      rss_feeds: feeds,
      tls_enabled: $('cfg-tls-enabled').checked,
      tls_auto_self_signed: $('cfg-tls-self-signed').checked,
      tls_cert_file: $('cfg-tls-cert').value.trim(),
      tls_key_file: $('cfg-tls-key').value.trim(),
      tls_hosts: $('cfg-tls-hosts').value.split(/[,，\r\n]+/).map((s) => s.trim()).filter(Boolean),
    };
    try {
      currentNodeConfig = await api('PUT', proxyPath('api/config'), payload);
      fillSettingsForm(currentNodeConfig);
      const tlsSt = await api('GET', proxyPath('api/tls/status')).catch(() => null);
      renderTLSStatus(tlsSt);
      showToast(tlsSt && tlsSt.restart_required ? '配置已保存（HTTPS 变更需重启远端节点生效，并记得将节点地址改为 https://）' : '节点配置已保存并立即生效');
    } catch (err) {
      showToast(err.message, true);
    }
  }

  // --- Add / Edit Server Modal ---

  function openNodeModal(editId = '') {
    const resBox = $('node-test-result');
    resBox.classList.add('hidden');
    resBox.className = 'test-result hidden';
    if (editId) {
      const node = nodes.find((n) => n.id === editId);
      if (!node) return;
      $('modal-title').textContent = '编辑服务器';
      $('node-id').value = node.id;
      $('node-name').value = node.name;
      $('node-address').value = node.address;
      $('node-apikey').value = '';
      $('node-apikey').required = false;
      $('node-key-hint').textContent = `（留空保持原密钥 ${node.key_hint}）`;
      $('node-insecure').checked = !!node.insecure_skip_verify;
    } else {
      $('modal-title').textContent = '添加服务器';
      $('node-id').value = '';
      $('node-name').value = '';
      $('node-address').value = '';
      $('node-apikey').value = '';
      $('node-apikey').required = true;
      $('node-key-hint').textContent = '';
      $('node-insecure').checked = false;
    }
    $('node-modal').classList.remove('hidden');
    $('node-name').focus();
  }

  function closeNodeModal() {
    $('node-modal').classList.add('hidden');
  }

  async function deleteNodeById(id) {
    const node = nodes.find((n) => n.id === id);
    if (!confirm(`确认从管理端移除服务器「${node ? node.name : id}」？（不会停止远端 VPS 运行）`)) return;
    try {
      await api('DELETE', `/api/nodes/${id}`);
      showToast('已移除服务器');
      if (selectedNodeId === id) {
        selectCluster();
      } else {
        refreshCluster();
      }
    } catch (err) {
      showToast(err.message, true);
    }
  }

  // --- Event Bindings ---

  function bindEvents() {
    $('theme-toggle').addEventListener('click', () => {
      const cur = document.documentElement.getAttribute('data-theme');
      applyTheme(cur === 'dark' ? 'light' : 'dark');
      if (selectedNodeId) refreshSelectedNode();
    });

    $('nav-cluster').addEventListener('click', selectCluster);
    $('open-add-node').addEventListener('click', () => openNodeModal());
    $('cluster-add-btn').addEventListener('click', () => openNodeModal());
    $('guide-add-btn').addEventListener('click', () => openNodeModal());

    $('node-list').addEventListener('click', (e) => {
      const btn = e.target.closest('button[data-node-id]');
      if (btn) selectNode(btn.dataset.nodeId);
    });

    $('cluster-nodes-tbody').addEventListener('click', (e) => {
      const btn = e.target.closest('button[data-cl-act]');
      if (!btn) return;
      const act = btn.dataset.clAct;
      const id = btn.dataset.id;
      if (act === 'open') selectNode(id);
      else if (act === 'edit') openNodeModal(id);
      else if (act === 'del') deleteNodeById(id);
    });

    $('nd-edit-btn').addEventListener('click', () => selectedNodeId && openNodeModal(selectedNodeId));
    $('nd-del-btn').addEventListener('click', () => selectedNodeId && deleteNodeById(selectedNodeId));
    $('nd-retry-btn').addEventListener('click', refreshSelectedNode);

    $('node-tabs').addEventListener('click', (e) => {
      const btn = e.target.closest('.sub-tab');
      if (btn) switchSubTab(btn.dataset.tab);
    });

    // Modal events
    $('modal-close').addEventListener('click', closeNodeModal);
    $('modal-cancel').addEventListener('click', closeNodeModal);
    $('node-modal').addEventListener('click', (e) => {
      if (e.target === $('node-modal')) closeNodeModal();
    });

    $('node-test-btn').addEventListener('click', async () => {
      const btn = $('node-test-btn');
      const resBox = $('node-test-result');
      btn.disabled = true;
      resBox.className = 'test-result';
      resBox.textContent = '正在测试连接...';
      resBox.classList.remove('hidden');
      try {
        const res = await api('POST', '/api/nodes/test', {
          id: $('node-id').value,
          address: $('node-address').value,
          api_key: $('node-apikey').value,
          insecure_skip_verify: $('node-insecure').checked,
        });
        resBox.className = 'test-result ok';
        resBox.textContent = `连接成功（延迟 ${res.latency_ms} ms，模式：${res.mode || 'api'}）`;
      } catch (err) {
        resBox.className = 'test-result err';
        resBox.textContent = err.message;
      } finally {
        btn.disabled = false;
      }
    });

    $('node-form').addEventListener('submit', async (e) => {
      e.preventDefault();
      const id = $('node-id').value;
      const payload = {
        name: $('node-name').value.trim(),
        address: $('node-address').value.trim(),
        api_key: $('node-apikey').value.trim(),
        insecure_skip_verify: $('node-insecure').checked,
      };
      try {
        let saved;
        if (id) {
          saved = await api('PUT', `/api/nodes/${id}`, payload);
          showToast('服务器配置已更新');
        } else {
          saved = await api('POST', '/api/nodes', payload);
          showToast('已添加服务器');
        }
        closeNodeModal();
        await refreshCluster();
        if (saved && saved.id) selectNode(saved.id);
      } catch (err) {
        showToast(err.message, true);
      }
    });

    // Node actions
    const syncTrackers = async (btn) => {
      if (!selectedNodeId) return;
      btn.disabled = true;
      try {
        const res = await api('POST', proxyPath('api/trackers/sync'));
        showToast(`Tracker 同步完成，共生效 ${res.total_count} 条`);
        if (activeSubTab === 'settings') {
          renderEffectiveTrackers(await api('GET', proxyPath('api/trackers')));
        }
        refreshSelectedNode();
      } catch (err) { showToast(err.message, true); }
      finally { btn.disabled = false; }
    };

    const syncRSS = async (btn) => {
      if (!selectedNodeId) return;
      btn.disabled = true;
      try {
        const res = await api('POST', proxyPath('api/rss/sync'));
        const extra = res.errors && res.errors.length ? `（${res.errors[0]}）` : '';
        showToast(`订阅拉取完成：新增 ${res.added_count} 个，跳过 ${res.skipped_count} 个${extra}`);
        refreshSelectedNode();
      } catch (err) { showToast(err.message, true); }
      finally { btn.disabled = false; }
    };

    const resetMonthly = async () => {
      if (!selectedNodeId) return;
      if (!confirm('确认清零该节点当月流量计数并解除熔断？')) return;
      try {
        await api('POST', proxyPath('api/monthly/reset'));
        showToast('已重置当月流量计数');
        refreshSelectedNode();
      } catch (err) { showToast(err.message, true); }
    };

    $('ov-sync-trackers').addEventListener('click', (e) => syncTrackers(e.currentTarget));
    $('cfg-sync-trackers').addEventListener('click', (e) => syncTrackers(e.currentTarget));
    $('ov-sync-rss').addEventListener('click', (e) => syncRSS(e.currentTarget));
    $('torrents-sync-rss').addEventListener('click', (e) => syncRSS(e.currentTarget));
    $('cfg-sync-rss').addEventListener('click', (e) => syncRSS(e.currentTarget));
    $('nd-banner-reset-btn').addEventListener('click', resetMonthly);
    $('cfg-reset-monthly').addEventListener('click', resetMonthly);

    $('add-torrent-form').addEventListener('submit', async (e) => {
      e.preventDefault();
      if (!selectedNodeId) return;
      const val = $('add-target').value.trim();
      if (!val) return;
      try {
        await api('POST', proxyPath('api/torrents/add'), { target: val });
        $('add-target').value = '';
        showToast('已添加种子任务');
        refreshSelectedNode();
      } catch (err) { showToast(err.message, true); }
    });

    $('upload-torrent-file').addEventListener('change', async (e) => {
      const file = e.target.files[0];
      if (!file || !selectedNodeId) return;
      const fd = new FormData();
      fd.append('file', file);
      try {
        await api('POST', proxyPath('api/torrents/add'), fd);
        showToast(`已上传并添加：${file.name}`);
        refreshSelectedNode();
      } catch (err) { showToast(err.message, true); }
      finally { e.target.value = ''; }
    });

    $('torrent-search').addEventListener('input', renderTorrents);
    $('torrent-status-filter').addEventListener('change', renderTorrents);

    $('torrents-select-all').addEventListener('change', (e) => {
      const checked = e.currentTarget.checked;
      for (const t of getFilteredTorrents()) {
        if (checked) selectedHashes.add(t.info_hash);
        else selectedHashes.delete(t.info_hash);
      }
      renderTorrents();
    });

    $('torrent-clear-select').addEventListener('click', () => {
      selectedHashes.clear();
      lastCheckedHash = null;
      renderTorrents();
    });

    $('torrent-batch-delete').addEventListener('click', async (e) => {
      if (!selectedNodeId) return;
      const hashes = Array.from(selectedHashes);
      if (hashes.length === 0) return;
      if (!confirm(`确认删除选中的 ${hashes.length} 个种子任务及远端本地文件？`)) return;
      const btn = e.currentTarget;
      btn.disabled = true;
      try {
        let deleted = 0;
        try {
          const res = await api('POST', proxyPath('api/torrents/batch-delete'), { hashes, delete_files: true });
          deleted = typeof res.deleted === 'number' ? res.deleted : hashes.length;
        } catch (err) {
          if (err.status !== 404 && err.status !== 405) throw err;
          for (const h of hashes) {
            await api('DELETE', proxyPath(`api/torrents/${h}?delete_files=true`));
            deleted++;
          }
        }
        selectedHashes.clear();
        lastCheckedHash = null;
        showToast(`已删除 ${deleted} 个种子及本地文件`);
        refreshSelectedNode();
      } catch (err) { showToast(err.message, true); }
      finally { btn.disabled = false; }
    });

    $('torrents-tbody').addEventListener('click', async (e) => {
      const cb = e.target.closest('input.torrent-check');
      if (cb) {
        const hash = cb.dataset.hash;
        const checked = cb.checked;
        if (e.shiftKey && lastCheckedHash) {
          const filtered = getFilteredTorrents();
          const i1 = filtered.findIndex((t) => t.info_hash === lastCheckedHash);
          const i2 = filtered.findIndex((t) => t.info_hash === hash);
          if (i1 !== -1 && i2 !== -1) {
            const [start, end] = i1 < i2 ? [i1, i2] : [i2, i1];
            for (let i = start; i <= end; i++) {
              if (checked) selectedHashes.add(filtered[i].info_hash);
              else selectedHashes.delete(filtered[i].info_hash);
            }
          } else if (checked) {
            selectedHashes.add(hash);
          } else {
            selectedHashes.delete(hash);
          }
        } else if (checked) {
          selectedHashes.add(hash);
        } else {
          selectedHashes.delete(hash);
        }
        lastCheckedHash = hash;
        renderTorrents();
        return;
      }

      const btn = e.target.closest('button[data-act]');
      if (!btn || !selectedNodeId) return;
      const act = btn.dataset.act, hash = btn.dataset.hash;
      try {
        if (act === 'pause') {
          await api('POST', proxyPath(`api/torrents/${hash}/pause`));
          showToast('已暂停任务');
        } else if (act === 'resume') {
          await api('POST', proxyPath(`api/torrents/${hash}/resume`));
          showToast('已恢复任务');
        } else if (act === 'delete') {
          if (!confirm('确认删除该种子任务及远端本地文件？')) return;
          await api('DELETE', proxyPath(`api/torrents/${hash}?delete_files=true`));
          selectedHashes.delete(hash);
          showToast('已删除种子及本地文件');
        }
        refreshSelectedNode();
      } catch (err) { showToast(err.message, true); }
    });

    $('peer-torrent-filter').addEventListener('change', renderPeers);
    $('peer-search').addEventListener('input', renderPeers);

    $('cfg-tr-mode').addEventListener('change', syncTRModeUI);
    $('cfg-global-pt').addEventListener('change', syncPTModeUI);
    $('cfg-tls-self-signed').addEventListener('change', syncTLSInputsUI);
    $('cfg-regen-cert').addEventListener('click', async (e) => {
      if (!selectedNodeId) return;
      const btn = e.currentTarget;
      btn.disabled = true;
      try {
        await api('POST', proxyPath('api/tls/regenerate'));
        const tlsSt = await api('GET', proxyPath('api/tls/status')).catch(() => null);
        renderTLSStatus(tlsSt);
        showToast('已在远端生成新的 100 年自签名证书（重启远端节点后生效）');
      } catch (err) { showToast(err.message, true); }
      finally { btn.disabled = false; }
    });

    $('add-rss-btn').addEventListener('click', () => {
      if (!currentNodeConfig) return;
      const name = $('new-rss-name').value.trim();
      const url = $('new-rss-url').value.trim();
      const cookie = $('new-rss-cookie').value.trim();
      const userAgent = $('new-rss-ua').value.trim();
      const isPT = $('new-rss-is-pt').checked;
      if (!url) { showToast('请输入有效的订阅源地址', true); return; }
      currentNodeConfig.rss_feeds.push({
        id: `custom-${Date.now()}`,
        name: name || url,
        url,
        enabled: true,
        builtin: false,
        is_pt: isPT,
        cookie: cookie || undefined,
        user_agent: userAgent || undefined,
      });
      $('new-rss-name').value = '';
      $('new-rss-url').value = '';
      $('new-rss-cookie').value = '';
      $('new-rss-ua').value = '';
      $('new-rss-is-pt').checked = false;
      renderRSSFeeds();
      showToast('已添加到列表，请点击“保存节点配置”生效');
    });

    $('rss-feeds-list').addEventListener('click', (e) => {
      const btn = e.target.closest('button[data-del-feed]');
      if (!btn || !currentNodeConfig) return;
      currentNodeConfig.rss_feeds.splice(Number(btn.dataset.delFeed), 1);
      renderRSSFeeds();
    });

    $('settings-form').addEventListener('submit', saveNodeSettings);
  }

  async function boot() {
    initTheme();
    bindEvents();
    await refreshCluster();
    clusterTimer = setInterval(refreshCluster, 4000);
    pollTimer = setInterval(() => {
      if (selectedNodeId && activeSubTab !== 'settings') {
        refreshSelectedNode();
      }
    }, 2000);
  }

  boot();
})();
