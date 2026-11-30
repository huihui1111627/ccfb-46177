// 网络拓扑自动发现与核对 —— 前端（原生 JS + SVG，无外部依赖）
'use strict';

const SVGNS = 'http://www.w3.org/2000/svg';
const svg = document.getElementById('svg');
const tooltip = document.getElementById('tooltip');
let DATA = null;
let selected = null;

const KIND_LABEL = {
  'misplug': '插错口', 'missing-link': '设计链路缺失', 'one-sided': '单向观测',
  'conflict': '端口冲突', 'rogue-switch': '私接小交换机', 'transparent': '疑似透明设备',
  'speed-mismatch': '速率不一致', 'subnet-mismatch': '网段不一致', 'flap': '邻居反复老化',
  'silent-inferred': '沉默设备推断', 'silent-unlocated': '沉默设备无法定位', 'extra-link': '非设计连线',
};
const SEV_LABEL = { critical: '严重', warning: '警告', info: '提示' };

function el(tag, attrs = {}, text) {
  const n = document.createElementNS(SVGNS, tag);
  for (const k in attrs) n.setAttribute(k, attrs[k]);
  if (text != null) n.textContent = text;
  return n;
}
function fmtDur(ns) {
  if (ns == null) return '—';
  const ms = ns / 1e6;
  if (ms < 1000) return ms.toFixed(0) + 'ms';
  return (ms / 1000).toFixed(1) + 's';
}
function refStr(p) { return p ? `${p.Device} · ${p.Port}` : '—'; }

async function poll() {
  try {
    const r = await fetch('/api/topology');
    const data = await r.json();
    DATA = data;
    render();
  } catch (e) { /* 模拟器推进瞬间可能失败，下个周期重试 */ }
}

function render() {
  const t = DATA.topology;
  document.getElementById('simnow').textContent = DATA.simNow;
  document.getElementById('ndev').textContent = t.devices.length;
  document.getElementById('nlink').textContent = t.links.length;
  document.getElementById('nsent').textContent = DATA.stats.AnnounceSent;
  document.getElementById('ndrop').textContent = DATA.stats.AnnounceDropped;
  document.getElementById('issuebadge').textContent = t.issues.length;
  layout(t);
  renderIssues(t);
  renderDeviceList(t);
  if (selected) renderDeviceDetail(t, selected);
}

// ---- 分层布局：按设备类型/站点分列，避免重叠 ----
function layout(t) {
  svg.innerHTML = '';
  const rank = { router: 0, switch: 1, server: 2, 'rogue-switch': 2, transparent: 1 };
  const lanes = [[], [], []];
  for (const d of t.devices) {
    const r = rank[d.type] ?? 1;
    lanes[r].push(d);
  }
  // 同层按站点+名字排序，结果稳定。
  lanes.forEach(lane => lane.sort((a, b) =>
    (a.site + a.name).localeCompare(b.site + b.name)));

  const COL_X = [120, 470, 860];
  const BOX_W = 168, BOX_H = 46, GAP_Y = 26;
  const pos = {};
  lanes.forEach((lane, li) => {
    lane.forEach((d, i) => {
      pos[d.name] = { x: COL_X[li], y: 40 + i * (BOX_H + GAP_Y), d };
    });
  });
  const maxRows = Math.max(...lanes.map(l => l.length));
  svg.setAttribute('width', COL_X[2] + BOX_W + 120);
  svg.setAttribute('height', 40 + maxRows * (BOX_H + GAP_Y) + 40);

  // 端口在设备框上的锚点：根据名字哈希落到框的左/右边，保证连线不都挤在中心。
  function anchor(name, portName, side) {
    const p = pos[name];
    if (!p) return { x: 0, y: 0 };
    const h = hashStr(portName);
    const y = p.y + 12 + (h % 5) * 7;
    return { x: p.x + (side === 'left' ? 0 : BOX_W), y };
  }

  // 先画连线。
  for (const l of t.links) {
    const aSide = sideFor(l.A.Device, l.B.Device, pos);
    const p1 = anchor(l.A.Device, l.A.Port, aSide.a);
    const p2 = anchor(l.B.Device, l.B.Port, aSide.b);
    const cls = 'link ' + (l.rogueCloud ? 'rogue' : l.status);
    const path = el('path', {
      d: `M${p1.x},${p1.y} C${(p1.x + p2.x) / 2},${p1.y} ${(p1.x + p2.x) / 2},${p2.y} ${p2.x},${p2.y}`,
      class: cls, 'data-link': l.id,
    });
    path.addEventListener('mouseenter', e => showLinkTip(e, l));
    path.addEventListener('mousemove', moveTip);
    path.addEventListener('mouseleave', hideTip);
    path.addEventListener('click', () => {
      selectDevice(l.A.Device);
    });
    svg.appendChild(path);
    // 端口小圆点。
    svg.appendChild(el('circle', { cx: p1.x, cy: p1.y, r: 2.6, class: 'portdot live' }));
    svg.appendChild(el('circle', { cx: p2.x, cy: p2.y, r: 2.6, class: 'portdot live' }));
  }

  // 再画设备框。
  for (const name in pos) {
    const { x, y, d } = pos[name];
    const g = el('g', { class: `device ${d.type}${d.silent ? ' silent' : ''}${selected === name ? ' selected' : ''}`, transform: `translate(${x},${y})` });
    g.appendChild(el('rect', { width: BOX_W, height: BOX_H }));
    g.appendChild(el('text', { x: 9, y: 17, class: 'nm' }, d.name));
    g.appendChild(el('text', { x: 9, y: 32, class: 'sub' },
      `${typeLabel(d.type)} · ${d.site}${d.silent ? ' · 不发宣告' : ''}`));
    const heard = d.lastHeard != null ? fmtDur(d.lastHeard) : '未收到';
    g.appendChild(el('text', { x: BOX_W - 9, y: 17, 'text-anchor': 'end', class: 'sub' }, 'last: ' + heard));
    g.addEventListener('click', () => selectDevice(name));
    svg.appendChild(g);
  }
}

function sideFor(nameA, nameB, pos) {
  const xa = pos[nameA]?.x ?? 0, xb = pos[nameB]?.x ?? 0;
  if (xa < xb) return { a: 'right', b: 'left' };
  if (xa > xb) return { a: 'left', b: 'right' };
  return { a: 'right', b: 'left' };
}
function hashStr(s) { let h = 0; for (let i = 0; i < s.length; i++) h = (h * 31 + s.charCodeAt(i)) | 0; return Math.abs(h); }
function typeLabel(t) {
  return { router: '路由器', switch: '交换机', server: '服务器', 'rogue-switch': '私接交换机', transparent: '透明设备' }[t] || t;
}

// ---- 告警面板 ----
function renderIssues(t) {
  const pane = document.getElementById('pane-issues');
  if (!t.issues.length) { pane.innerHTML = '<div class="empty">未发现与设计接线表不一致的问题</div>'; return; }
  pane.innerHTML = '';
  for (const is of t.issues) {
    const div = document.createElement('div');
    div.className = `issue ${is.severity}`;
    let fix = '';
    if (is.kind === 'misplug' && is.expected && is.actual) {
      fix = `<div class="fix">应插位置：${refStr(is.expected)}<br>当前实际：${refStr(is.actual)}</div>`;
    }
    div.innerHTML = `
      <div class="kind">${KIND_LABEL[is.kind] || is.kind} · ${SEV_LABEL[is.severity] || is.severity} · ${is.id}</div>
      <div class="msg">${is.message}</div>${fix}
      <div class="refs">${(is.refs || []).map(refStr).join('  ↔  ')}</div>`;
    pane.appendChild(div);
  }
}

// ---- 设备列表与详情 ----
function renderDeviceList(t) {
  const list = document.getElementById('devlist');
  list.innerHTML = '';
  const wrap = document.createElement('select');
  wrap.style.width = '100%';
  wrap.style.marginBottom = '10px';
  const opt0 = document.createElement('option');
  opt0.textContent = '选择设备查看端口…'; opt0.value = '';
  wrap.appendChild(opt0);
  for (const d of t.devices) {
    const o = document.createElement('option');
    o.value = d.name; o.textContent = `${d.name}（${typeLabel(d.type)}）`;
    wrap.appendChild(o);
  }
  wrap.value = selected || '';
  wrap.addEventListener('change', () => selectDevice(wrap.value || null));
  list.appendChild(wrap);
}

function selectDevice(name) {
  selected = name;
  if (DATA) { render(); }
  document.querySelector('.tab[data-pane="devices"]').click();
}

function renderDeviceDetail(t, name) {
  const d = t.devices.find(x => x.name === name);
  const box = document.getElementById('devdetail');
  if (!d) { box.innerHTML = '<div class="empty">未找到该设备</div>'; return; }
  const heard = d.lastHeard != null ? fmtDur(d.lastHeard) : '从未收到宣告';
  let rows = '';
  for (const p of d.ports) {
    const nb = p.neighbor ? refStr(p.neighbor) : (p.wired ? '（历史有连线）' : '空闲');
    const lh = p.lastHeard != null ? fmtDur(p.lastHeard) : '—';
    rows += `<tr>
      <td>${p.name}</td>
      <td>${p.speedMbps}M</td>
      <td style="color:var(--dim)">${p.subnet}</td>
      <td><span class="pill ${p.neighbor ? 'live' : 'idle'}">${p.neighbor ? '已连' : (p.wired ? '老化' : '空闲')}</span></td>
      <td>${nb}</td><td>${lh}</td></tr>`;
  }
  box.innerHTML = `
    <div class="devdetail">
      <h3>${d.name}</h3>
      <div class="meta">${typeLabel(d.type)} · 站点 ${d.site} · ${d.silent ? '不发宣告（沉默设备）' : '正常发宣告'} ·
        最后一次被观测到宣告：<b>${heard}</b></div>
      <table class="ports">
        <thead><tr><th>端口</th><th>速率</th><th>网段</th><th>状态</th><th>对端</th><th>最后收宣告</th></tr></thead>
        <tbody>${rows}</tbody>
      </table>
    </div>`;
}

// ---- 连线悬浮提示 ----
function showLinkTip(e, l) {
  const speed = [l.speedA, l.speedB].filter(Boolean).join(' / ') + ' Mbps';
  const sub = [l.subnetA, l.subnetB].filter(Boolean).join(' ↔ ');
  const statusTxt = { confirmed: '确认', stale: '老化中', 'one-sided': '单向', conflict: '冲突', inferred: 'MAC推断', rogue: '私接云' }[l.status] || l.status;
  tooltip.innerHTML = `<b>${refStr(l.A)}</b><br>↔ <b>${refStr(l.B)}</b><br>
    状态：${statusTxt}${l.rogueCloud ? '（私接云）' : ''}<br>速率：${speed}<br>网段：${sub}<br>
    A 最后收宣告：${fmtDur(l.lastSeenA)}<br>B 最后收宣告：${fmtDur(l.lastSeenB)}<br>中位 RTT：${fmtDur(l.medianRtt)}`;
  tooltip.style.display = 'block';
  moveTip(e);
}
function moveTip(e) {
  tooltip.style.left = (e.clientX + 14) + 'px';
  tooltip.style.top = (e.clientY + 14) + 'px';
}
function hideTip() { tooltip.style.display = 'none'; }

// ---- 控制 ----
document.querySelectorAll('.tab').forEach(tab => tab.addEventListener('click', () => {
  document.querySelectorAll('.tab').forEach(x => x.classList.remove('active'));
  document.querySelectorAll('.pane').forEach(x => x.classList.remove('active'));
  tab.classList.add('active');
  document.getElementById('pane-' + tab.dataset.pane).classList.add('active');
}));
document.getElementById('loss').addEventListener('change', async e => {
  await fetch('/api/control', {
    method: 'POST', headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ action: 'set-loss', loss: parseFloat(e.target.value) }),
  });
});
document.getElementById('reset').addEventListener('click', async () => {
  await fetch('/api/control', {
    method: 'POST', headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ action: 'reset' }),
  });
  selected = null;
});

poll();
setInterval(poll, 2000);
