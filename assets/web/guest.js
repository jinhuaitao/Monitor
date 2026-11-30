/* ============================================================
   Hub Monitor · 游客公开页逻辑（独立于控制台 app.js）
   数据源：/api/overview（汇总）与 /api/stats（节点快照，已脱敏）
   设计原则：只读、不缓存敏感字段、不显示任何 IP / MAC / 地址信息
   ============================================================ */
'use strict';

var G = window.GCFG || {};

/* ---------- 工具 ---------- */
function $(id) { return document.getElementById(id) }
function esc(t) {
  if (t === null || t === undefined) return '';
  return String(t).replace(/&/g, '&amp;').replace(/</g, '&lt;').replace(/>/g, '&gt;').replace(/"/g, '&quot;').replace(/'/g, '&#39;');
}
// 与控制台 app.js 的 one() 保持同一口径：一位小数，避免同指标两页显示不同
function one(v) { return (Math.round((Number(v) || 0) * 10) / 10).toFixed(1) }
function flag(cc) {
  if (!cc || cc.length !== 2) return '🏳️';
  return String.fromCodePoint.apply(null, cc.toUpperCase().split('').map(function (c) { return 127397 + c.charCodeAt() }));
}
function fmtBytes(b) {
  b = Number(b) || 0; if (!b) return '0 B';
  var i = Math.min(4, Math.floor(Math.log(b) / Math.log(1024)));
  return (b / Math.pow(1024, i)).toFixed(i ? 1 : 0) + ' ' + ['B', 'KB', 'MB', 'GB', 'TB'][i];
}
function fmtUptime(s) {
  s = Number(s) || 0;
  var d = Math.floor(s / 86400), h = Math.floor(s % 86400 / 3600), m = Math.floor(s % 3600 / 60);
  return d ? d + '天' + h + '小时' : h ? h + '小时' + m + '分' : m + '分';
}
// 健康分与后端 nodeHealthScore 同口径（详见 api_extra.go）
var ONLINE_WINDOW = 30;
function isOn(s) { return (Date.now() - new Date(s.last_update).getTime()) / 1000 < ONLINE_WINDOW }
function health(s) {
  if (!isOn(s)) return 0;
  var sc = 100;
  if (s.cpu_usage > 70) sc -= Math.min(30, s.cpu_usage - 70);
  if (s.mem_used_percent > 80) sc -= Math.min(25, (s.mem_used_percent - 80) * 1.25);
  if (s.disk_used_percent > 85) sc -= Math.min(15, s.disk_used_percent - 85);
  return Math.max(0, sc);
}
function hcolor(h) { return h >= 80 ? 'var(--success)' : h >= 60 ? 'var(--warning)' : 'var(--danger)' }
function metricColor(v) { return v >= 90 ? 'var(--danger)' : v >= 75 ? 'var(--warning)' : 'var(--success)' }
function ringSVG(h, hc, size) {
  var r = 15.5, c = (2 * Math.PI * r).toFixed(1), p = Math.max(0, Math.min(100, h));
  return '<svg class="nc-ring" width="' + size + '" height="' + size + '" viewBox="0 0 36 36"><circle cx="18" cy="18" r="' + r + '" fill="none" stroke="var(--surface-3)" stroke-width="3.2"/>' +
    '<circle cx="18" cy="18" r="' + r + '" fill="none" stroke="' + hc + '" stroke-width="3.2" stroke-linecap="round" stroke-dasharray="' + (p / 100 * c).toFixed(1) + ' ' + c + '" transform="rotate(-90 18 18)"/>' +
    '<text x="18" y="19.5" text-anchor="middle" font-size="10.5" font-weight="800" fill="' + hc + '" font-family="var(--mono)">' + h + '</text></svg>';
}

/* ---------- 主题与背景 ---------- */
function applyTheme(t) {
  document.documentElement.setAttribute('data-theme', t);
  localStorage.setItem('hm_theme', t);
}
// 与控制台 applyBackground 同逻辑：Bing 每日壁纸 / 自定义图片
function applyBackground() {
  var l = $('bg-layer'); if (!l) return;
  l.className = ''; l.style.backgroundImage = '';
  l.style.filter = 'blur(' + (Number(G.bgBlur) || 0) + 'px)';
  if (G.bgType === 'bing') { l.style.backgroundImage = 'url(/api/bing)'; l.classList.add('wallpaper') }
  else if (G.bgType === 'custom' && G.bgUrl) { l.style.backgroundImage = 'url(' + G.bgUrl + ')'; l.classList.add('wallpaper') }
}
(function initTheme() {
  var t = G.theme || localStorage.getItem('hm_theme') ||
    (window.matchMedia('(prefers-color-scheme: dark)').matches ? 'dark' : 'light');
  applyTheme(t);
  applyBackground();
  $('gTheme').onclick = function () {
    applyTheme(document.documentElement.getAttribute('data-theme') === 'dark' ? 'light' : 'dark');
  };
  $('gRefresh').onclick = function () { loadAll(); };
})();

/* ---------- KPI ---------- */
function renderKpi(d) {
  if (!d) return;
  var items = [
    { ic: '🖥️', c: 'var(--brand)', bg: 'var(--brand-soft)', label: '节点总数', val: d.total, unit: '台', foot: '在线率 ' + (d.online_pct || 0).toFixed(0) + '%' },
    { ic: '✅', c: 'var(--success)', bg: 'var(--success-soft)', label: '在线节点', val: d.online, unit: '台', foot: (d.offline || 0) + ' 离线' },
    { ic: '💚', c: d.health >= 80 ? 'var(--success)' : d.health >= 60 ? 'var(--warning)' : 'var(--danger)', bg: 'var(--success-soft)', label: '健康评分', val: d.health, unit: '/100', foot: d.health >= 80 ? '状态优秀' : d.health >= 60 ? '需要关注' : '存在风险' },
    { ic: '⚙️', c: 'var(--info)', bg: 'var(--info-soft)', label: '平均 CPU', val: one(d.avg_cpu), unit: '%', foot: '在线节点均值' },
    { ic: '🧠', c: 'var(--purple)', bg: 'var(--purple-soft)', label: '平均内存', val: one(d.avg_mem), unit: '%', foot: '在线节点均值' },
    { ic: '🌐', c: 'var(--cyan)', bg: 'var(--cyan-soft)', label: '实时带宽', val: fmtBytes((d.net_in || 0) + (d.net_out || 0)), unit: '/s', foot: '↓ ' + fmtBytes(d.net_in) + ' · ↑ ' + fmtBytes(d.net_out) }
  ];
  $('gKpi').innerHTML = items.map(function (k) {
    return '<div class="kpi"><div class="kpi-top"><span class="kpi-icon" style="background:' + k.bg + ';color:' + k.c + '">' + k.ic + '</span><span class="kpi-label">' + k.label + '</span></div>' +
      '<div class="kpi-val" style="color:' + k.c + '">' + k.val + '<span class="kpi-unit">' + k.unit + '</span></div>' +
      '<div class="kpi-foot"><span class="kpi-trend" style="color:var(--text-3)">' + k.foot + '</span></div></div>';
  }).join('');
}

/* ---------- 节点卡片（不含任何网络身份信息） ---------- */
function nodeCard(id, s) {
  var on = isOn(s), h = health(s), hc = hcolor(h);
  var bar = function (label, val, total) {
    var c = metricColor(val || 0);
    return '<div class="ncm"><div class="ncm-k">' + label + '<span class="ncm-v2" style="color:' + (on ? c : 'var(--text-3)') + '">' + (on ? one(val) + '<small>%</small>' : '—') + '</span></div>' +
      '<div class="ncm-bar"><i style="width:' + (on ? Math.min(100, val) : 0) + '%;background:' + (on ? c : 'var(--surface-3)') + '"></i></div>' +
      '<div class="ncm-cap">' + (on && total ? fmtBytes(total) : '&nbsp;') + '</div></div>';
  };
  var chips = '';
  if (s.group) chips += '<span class="badge neutral">' + esc(s.group) + '</span>';
  if (s.maintenance) chips += '<span class="badge warn">维护中</span>';
  return '<div class="node-card v2 ' + (on ? '' : 'off') + '" data-id="' + esc(id) + '" title="点击查看详情">' +
    '<div class="nc-head"><span class="sdot ' + (on ? 'on' : 'off') + '"></span>' +
    '<div class="nc-id"><div class="nc-name">' + flag(s.country_code) + ' ' + esc(s.name || id) + '</div>' +
    '<div class="nc-meta">' + esc(s.os || '等待接入') + '</div></div>' +
    '<div class="nc-ring-wrap" title="健康分 ' + h + ' / 100">' + ringSVG(on ? h : 0, on ? hc : 'var(--text-3)', 38) + '</div></div>' +
    '<div class="nc-metrics">' + bar('CPU', s.cpu_usage) + bar('内存', s.mem_used_percent, s.mem_total) + bar('磁盘', s.disk_used_percent, s.disk_total) + '</div>' +
    '<div class="nc-foot2"><div class="nc-f"><label>下载</label><b>' + fmtBytes(s.net_in_speed) + '/s</b></div>' +
    '<div class="nc-f"><label>上传</label><b>' + fmtBytes(s.net_out_speed) + '/s</b></div>' +
    '<div class="nc-f"><label>运行</label><b>' + (on ? fmtUptime(s.uptime) : '—') + '</b></div></div>' +
    (chips ? '<div class="nc-chips">' + chips + '</div>' : '') +
    '</div>';
}

function renderNodes(stats) {
  if (!G.guestNodes) return;
  gData = stats || {};
  var list = Object.keys(gData).map(function (id) { return { id: id, s: gData[id] } })
    .sort(function (a, b) { return health(b.s) - health(a.s) });
  var onCnt = list.filter(function (x) { return isOn(x.s) }).length;
  var sub = $('gNodeSub'); if (sub) sub.textContent = list.length + ' 台 · ' + onCnt + ' 在线';
  if (!list.length) {
    $('gNodes').innerHTML = '<div class="card"><div class="card-body"><div class="guest-empty"><div class="ic">🛰️</div><div class="t">暂无节点</div></div></div></div>';
    return;
  }
  $('gNodes').innerHTML = '<div class="node-grid">' + list.map(function (x) { return nodeCard(x.id, x.s) }).join('') + '</div>';
}

/* ---------- 节点详情抽屉 ----------
   安全边界：仅展示脱敏后的运行指标。
   IP / MAC / 网卡地址 / 主机名 / 磁盘分区路径 等网络与主机身份信息一律不显示，
   其中 IP/MAC/地址后端本就返回哨兵值或空串，前端也不渲染对应字段。 */
var gData = {};
var gDetailOpen = false;
var detailId = null;

function fmtTs(ts) {
  ts = Number(ts) || 0; if (!ts) return '—';
  var d = new Date(ts * 1000);
  return d.getFullYear() + '-' + String(d.getMonth() + 1).padStart(2, '0') + '-' + String(d.getDate()).padStart(2, '0') + ' ' + String(d.getHours()).padStart(2, '0') + ':' + String(d.getMinutes()).padStart(2, '0');
}
function fmtDate(t) {
  if (!t) return '—';
  var d = new Date(t); if (isNaN(d.getTime())) return '—';
  return d.getFullYear() + '-' + String(d.getMonth() + 1).padStart(2, '0') + '-' + String(d.getDate()).padStart(2, '0') + ' ' + String(d.getHours()).padStart(2, '0') + ':' + String(d.getMinutes()).padStart(2, '0');
}
function gdRow(k, v) {
  return '<div class="gd-row"><span class="k">' + k + '</span><span class="v">' + v + '</span></div>';
}
function gdBar(label, val, total, on) {
  var pct = on ? Math.min(100, Number(val) || 0) : 0;
  var col = on ? hcolor(100 - pct) : 'var(--text-3)';
  return '<div class="gd-bar"><div class="gd-bar-top"><span>' + label + '</span><b style="color:' + (on ? col : 'var(--text-3)') + '">' + (on ? one(val) + '%' : '—') + '</b></div>' +
    '<div class="ncm-bar"><i style="width:' + pct + '%"></i></div>' +
    '<div style="font-size:10.5px;color:var(--text-3);margin-top:3px">' + (on && total ? fmtBytes(total) : '') + '</div></div>';
}

function renderGuestDetail() {
  var s = gData[detailId];
  if (!s) { closeGuestDetail(); return; }
  var on = isOn(s), h = health(s);
  var hc = hcolor(h);
  $('gDetailTitle').innerHTML = flag(s.country_code) + ' ' + esc(s.name || detailId);
  var subs = [];
  if (s.os) subs.push(esc(s.os));
  if (s.arch) subs.push(esc(s.arch));
  subs.push(on ? '在线' : '离线');
  $('gDetailSub').textContent = subs.join(' · ');

  var rows = '';
  rows += gdRow('当前状态', '<span class="badge ' + (on ? 'ok' : 'err') + '">' + (on ? '在线' : '离线') + '</span>');
  rows += gdRow('健康评分', '<b style="color:' + hc + '">' + h + ' / 100</b>');
  if (s.version) rows += gdRow('Agent 版本', esc(s.version));
  if (s.cpu_model) rows += gdRow('CPU 型号', esc(s.cpu_model));
  if (s.cpu_cores) rows += gdRow('CPU 核心数', s.cpu_cores + ' 核');
  rows += gdRow('实时网速', '↓ ' + fmtBytes(s.net_in_speed) + '/s · ↑ ' + fmtBytes(s.net_out_speed) + '/s');
  if (s.net_total_in || s.net_total_out) rows += gdRow('累计流量', '↓ ' + fmtBytes(s.net_total_in) + ' · ↑ ' + fmtBytes(s.net_total_out));
  if (on && s.uptime) rows += gdRow('持续运行', fmtUptime(s.uptime));
  if (s.load1 !== undefined && (s.load1 || s.load5 || s.load15)) rows += gdRow('系统负载', one(s.load1) + ' / ' + one(s.load5) + ' / ' + one(s.load15));
  if (s.process_count) rows += gdRow('进程数', s.process_count);
  if (s.timezone) rows += gdRow('时区', esc(s.timezone));
  if (s.group) rows += gdRow('节点分组', '<span class="badge neutral">' + esc(s.group) + '</span>');
  if (s.maintenance) rows += gdRow('维护模式', '<span class="badge warn">维护中</span>');
  rows += gdRow('最后心跳', fmtDate(s.last_update));
  if (s.boot_time) rows += gdRow('本次开机', fmtTs(s.boot_time));

  $('gDetailBody').innerHTML =
    '<div style="margin-bottom:14px">' + gdBar('CPU 使用率', s.cpu_usage, 0, on) +
    gdBar('内存使用率', s.mem_used_percent, s.mem_total, on) +
    gdBar('磁盘使用率', s.disk_used_percent, s.disk_total, on) + '</div>' + rows;
}

function openGuestDetail(id) {
  if (!gData[id]) return;
  detailId = id;
  gDetailOpen = true;
  renderGuestDetail();
  $('gDetail').classList.add('open');
}
function closeGuestDetail() {
  gDetailOpen = false; detailId = null;
  $('gDetail').classList.remove('open');
}
// 卡片点击委托（节点列表每次重建 innerHTML，绑容器最稳）。
// 管理员关闭「游客可见节点页」后 #gNodes 不会渲染 —— 必须判空，
// 否则顶层 TypeError 会中断整个脚本，连汇总指标都不再加载。
var gNodesEl = $('gNodes');
if (gNodesEl) gNodesEl.addEventListener('click', function (e) {
  var card = e.target.closest('.node-card'); if (!card) return;
  openGuestDetail(card.getAttribute('data-id'));
});
$('gDetailClose').onclick = closeGuestDetail;
$('gDetailMask').onclick = closeGuestDetail;
document.addEventListener('keydown', function (e) { if (e.key === 'Escape' && gDetailOpen) closeGuestDetail() });

/* ---------- 数据加载 ---------- */
function loadAll() {
  fetch('/api/overview').then(function (r) { return r.json() }).then(renderKpi).catch(function () {});
  // 开关关闭时不请求节点快照：后端已按 GuestNodes 拒绝，前端也不必白白轮询
  if (!G.guestNodes) return;
  fetch('/api/stats').then(function (r) { return r.json() }).then(renderNodes).then(function () {
    // 抽屉打开期间数据自动刷新时，详情内容同步更新
    if (gDetailOpen) renderGuestDetail();
  }).catch(function () {});
}

loadAll();
setInterval(loadAll, 10000);
