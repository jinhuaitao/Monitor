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
function one(v) { return (Math.round(Number(v) || 0) ) }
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
    return '<div class="ncm"><div class="ncm-k"><i></i>' + label + '</div>' +
      '<div class="ncm-v" style="color:' + (on ? hc : 'var(--text-3)') + '">' + (on ? one(val) + '%' : '—') + '</div>' +
      '<div class="ncm-bar"><i style="width:' + (on ? Math.min(100, val) : 0) + '%"></i></div>' +
      '<div class="ncm-cap">' + (on && total ? fmtBytes(total) : '') + '</div></div>';
  };
  var chips = '';
  if (s.group) chips += '<span class="badge neutral">' + esc(s.group) + '</span>';
  if (s.maintenance) chips += '<span class="badge warn">维护中</span>';
  return '<div class="node-card ' + (on ? '' : 'off') + '">' +
    '<div class="nc-head"><span class="nc-health" style="--hv:' + h + ';--hc:' + hc + '" title="健康分 ' + h + '"><span>' + h + '</span></span>' +
    '<div class="nc-id"><div class="nc-name">' + flag(s.country_code) + ' ' + esc(s.name || id) + '</div>' +
    '<div class="nc-meta">' + esc(s.os || '等待接入') + '</div></div>' + chips +
    '<div style="flex:1"></div>' +
    '<span class="badge ' + (on ? 'ok' : 'err') + '">' + (on ? '在线' : '离线') + '</span></div>' +
    '<div class="nc-metrics">' + bar('CPU', s.cpu_usage) + bar('内存', s.mem_used_percent, s.mem_total) + bar('磁盘', s.disk_used_percent, s.disk_total) + '</div>' +
    '<div class="nc-foot"><span class="mono" style="font-size:11px;color:var(--text-3)">↑ ' + fmtBytes(s.net_out_speed) + '/s · ↓ ' + fmtBytes(s.net_in_speed) + '/s</span>' +
    '<span style="font-size:11px;color:var(--text-3)">运行 ' + (on ? fmtUptime(s.uptime) : '—') + '</span></div>' +
    '</div>';
}

function renderNodes(stats) {
  if (!G.guestNodes) return;
  var list = Object.keys(stats || {}).map(function (id) { return { id: id, s: stats[id] } })
    .sort(function (a, b) { return health(b.s) - health(a.s) });
  var onCnt = list.filter(function (x) { return isOn(x.s) }).length;
  var sub = $('gNodeSub'); if (sub) sub.textContent = list.length + ' 台 · ' + onCnt + ' 在线';
  if (!list.length) {
    $('gNodes').innerHTML = '<div class="card"><div class="card-body"><div class="guest-empty"><div class="ic">🛰️</div><div class="t">暂无节点</div></div></div></div>';
    return;
  }
  $('gNodes').innerHTML = '<div class="node-grid">' + list.map(function (x) { return nodeCard(x.id, x.s) }).join('') + '</div>';
}

/* ---------- 资源排行 ---------- */
function renderRank(stats) {
  if (!G.guestNodes) return;
  var list = Object.keys(stats || {}).map(function (id) { return stats[id] })
    .filter(function (s) { return isOn(s) });
  var rank = function (key, box, color) {
    var top = list.slice().sort(function (a, b) { return (b[key] || 0) - (a[key] || 0) }).slice(0, 5);
    $(box).innerHTML = top.length ? top.map(function (s) {
      var v = one(s[key] || 0);
      return '<div class="rank-item"><span class="rk-name">' + flag(s.country_code) + ' ' + esc(s.name || s.agent_id) + '</span>' +
        '<span class="rk-bar"><i style="width:' + Math.min(100, v) + '%;background:' + color + '"></i></span>' +
        '<span class="rk-val" style="color:' + color + '">' + v + '%</span></div>';
    }).join('') : '<div class="guest-empty" style="padding:16px"><div class="s">暂无在线节点</div></div>';
  };
  rank('cpu_usage', 'gRankCpu', 'var(--info)');
  rank('mem_used_percent', 'gRankMem', 'var(--purple)');
}

/* ---------- 数据加载 ---------- */
function loadAll() {
  fetch('/api/overview').then(function (r) { return r.json() }).then(renderKpi).catch(function () {});
  fetch('/api/stats').then(function (r) { return r.json() }).then(function (d) {
    renderNodes(d); renderRank(d);
  }).catch(function () {});
}

loadAll();
setInterval(loadAll, 10000);
