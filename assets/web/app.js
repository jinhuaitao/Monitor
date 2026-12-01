/* ============================================================
   Hub Monitor Console · 前端逻辑
   ============================================================ */
'use strict';

/* ---------- 配置对象（由 index.html 内联脚本注入 window.CFG） ---------- */
var CFG=window.CFG||{};

var S={
  view:'dashboard',panel:'overview',
  nodes:{},overview:null,targets:[],groupInfos:[],alerts:[],events:[],diag:null,
  groups:[],group:'',search:'',status:'all',sort:'health',viewMode:'card',
  selected:new Set(),charts:{},trend:[],timers:{},lastAlertFetch:0,cmdItems:[],cmdIndex:0,
  history:{},range:60,historyMode:false
};

/* ---------- 工具 ---------- */
function $(id){return document.getElementById(id)}
function $$(sel,root){return Array.from((root||document).querySelectorAll(sel))}
function esc(t){if(t===null||t===undefined)return '';return String(t).replace(/&/g,'&amp;').replace(/</g,'&lt;').replace(/>/g,'&gt;').replace(/"/g,'&quot;').replace(/'/g,'&#39;')}
function fmtBytes(b){b=Number(b)||0;if(!b)return '0 B';var i=Math.min(4,Math.floor(Math.log(b)/Math.log(1024)));return (b/Math.pow(1024,i)).toFixed(i?1:0)+' '+['B','KB','MB','GB','TB'][i]}
function fmtUptime(s){s=Number(s)||0;var d=Math.floor(s/86400),h=Math.floor(s%86400/3600),m=Math.floor(s%3600/60);return d?d+'天'+h+'小时':h?h+'小时'+m+'分':m+'分'}
function fmtDur(s){s=Number(s)||0;var d=Math.floor(s/86400),h=Math.floor(s%86400/3600),m=Math.floor(s%3600/60);return d?d+' 天 '+h+' 小时':h?h+' 小时 '+m+' 分':m?m+' 分 '+Math.floor(s%60)+' 秒':s+' 秒'}
function flag(cc){if(!cc||cc.length!==2)return '🏳️';return String.fromCodePoint.apply(null,cc.toUpperCase().split('').map(function(c){return 127397+c.charCodeAt()}))}
// 在线窗口与后端 onlineWindow 保持一致；后端会在系统信息里下发实际值，
// 这里只是尚未取到时的保守默认值 —— 早期前后端分别写 25s/30s，
// 同一个节点会出现「后端说在线、前端说离线」的诡异现象。
var onlineWindowSec=30;
function online(s){return (Date.now()-new Date(s.last_update).getTime())/1000<onlineWindowSec}
function health(s){if(!online(s))return 0;var v=100,c=s.cpu_usage||0,m=s.mem_used_percent||0,d=s.disk_used_percent||0;if(c>70)v-=Math.min(30,c-70);if(m>80)v-=Math.min(25,(m-80)*1.25);if(d>85)v-=Math.min(15,d-85);return Math.max(0,Math.round(v))}
function hcolor(v){return v>=80?'var(--success)':v>=60?'var(--warning)':'var(--danger)'}
function one(v){return (Math.round((Number(v)||0)*10)/10).toFixed(1)}
function cap(total,pct){if(!total||total<=0)return '—';return fmtBytes(total*(pct||0)/100)+' / '+fmtBytes(total)}
function toast(msg,type){var t=$('toast');t.className='toast'+(type?' '+type:'');t.textContent=msg;t.classList.add('show');clearTimeout(t._t);t._t=setTimeout(function(){t.classList.remove('show')},2400)}
function post(url,data){var b=new URLSearchParams();for(var k in data){if(data[k]!==undefined&&data[k]!==null)b.append(k,data[k])}return fetch(url,{method:'POST',headers:{'Content-Type':'application/x-www-form-urlencoded'},body:b})}
function postJSON(url,obj){return fetch(url,{method:'POST',headers:{'Content-Type':'application/json'},body:JSON.stringify(obj)})}
function check(r){
  if(!r.ok)return r.text().then(function(t){
    var m=t;try{var j=JSON.parse(t);m=j.error||j.message||m}catch(e){}
    throw new Error(m||'请求失败');
  });
  return r
}
/* checkJSON / checkOK：
   check() 只返回 Response，直接读 r.count / r.deleted 得到 undefined。
   后端还有一批接口用 200 + {"error":...} 表示业务失败，checkOK 会把它转成异常。
   无响应体的 200 接口（如 token 同步）请继续用 check()。 */
function checkJSON(r){
  // check() 成功时返回 Response（不是 Promise），失败时返回 Promise；统一包一层
  return Promise.resolve(check(r)).then(function(x){return x.json().catch(function(){return {}})});
}
function checkOK(r){return checkJSON(r).then(function(d){if(d&&d.error)throw new Error(d.error);return d})}
/* 安装命令与后端 installCommand 同口径：公网地址必须 HTTPS；参数按 shell 单引号转义 */
function shEscape(v){return String(v===undefined||v===null?'':v).replace(/'/g,"'\\''")}
function publicHttpInsecure(u){
  try{
    var x=new URL(u);
    if(x.protocol==='https:')return false;
    if(x.protocol!=='http:')return true;
    var h=x.hostname.toLowerCase(),ip=/^\d+\.\d+\.\d+\.\d+$/.test(h)?h:'';
    if(h==='localhost'||h.endsWith('.local'))return false;
    if(ip){var p=ip.split('.').map(Number);if(p[0]===127||p[0]===10||(p[0]===192&&p[1]===168)||(p[0]===172&&p[1]>=16&&p[1]<=31))return false}
    return true;
  }catch(e){return true}
}
function installCmd(id,server,token){
  var s=(server||CFG.serverUrl||location.origin).replace(/\/$/,'');
  if(publicHttpInsecure(s)){toast('安装命令已阻止：公网地址必须使用 HTTPS（Agent 更新会以 root 替换程序）','err');return ''}
  return CFG.installTmpl.split('__SERVER__').join(shEscape(s)).split('__TOKEN__').join(shEscape(token||CFG.token)).split('__ID__').join(shEscape(id))
}
function copy(txt){if(navigator.clipboard&&window.isSecureContext){navigator.clipboard.writeText(txt).then(function(){toast('📋 已复制到剪贴板','ok')},function(){fallbackCopy(txt)})}else fallbackCopy(txt)}
/* 安装命令一律由服务端生成：
   新节点各自持有独立 Token，前端再用 CFG.token 拼命令会把它退回共享凭据，
   节点独立凭据就永远只是后端摆设。旧节点没有独立凭据时，后端会自动回退全局 Token。 */
function copyNodeCmd(id){
  fetch('/api/settings/node_install?id='+encodeURIComponent(id),{credentials:'same-origin'})
    .then(checkJSON)
    .then(function(d){if(d&&d.cmd)copy(d.cmd);else toast('获取安装命令失败','err')})
    .catch(function(e){toast(e&&e.message?e.message:'获取安装命令失败','err')});
}
/* 为历史节点启用独立凭据：会让仍在用全局 Token 的 Agent 立刻被拒绝，
   因此必须二次确认，并直接把新安装命令复制到剪贴板。 */
function enableNodeToken(id){
  askConfirm('启用独立凭据','该节点将改用自己的 Token 鉴权：现有 Agent 会立即被拒绝，必须用新命令重装才能恢复上报。',function(){
    post('/api/settings/node_token',{id:id}).then(checkJSON).then(function(d){
      if(d&&d.cmd)copy(d.cmd);
      toast('已启用独立凭据，请用新命令重装 Agent','ok');
    }).catch(function(e){toast(e&&e.message?e.message:'操作失败','err')});
  });
}
function fallbackCopy(txt){var t=document.createElement('textarea');t.value=txt;t.style.position='fixed';t.style.left='-9999px';document.body.appendChild(t);t.focus();t.select();try{document.execCommand('copy');toast('📋 已复制','ok')}catch(e){toast('复制失败','err')}document.body.removeChild(t)}
function statusBadge(on){return on?'<span class="badge ok"><i></i>在线</span>':'<span class="badge err"><i></i>离线</span>'}
function levelBadge(lv){var m={critical:'严重',warning:'警告',info:'恢复'};var k=(lv==='critical'||lv==='warning')?lv:'info';return '<span class="badge '+k+'"><i></i>'+m[lv]+'</span>'}
function kindName(k){return {offline:'离线',online:'恢复',cpu:'CPU',mem:'内存',disk:'磁盘',target:'目标不可达',load:'系统负载'}[k]||k||'—'}
function svgPath(d){return '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8">'+d+'</svg>'}

/* ---------- 主题 / 背景 ---------- */
/* 主题三态：light / dark / system（跟随操作系统）。
   THEME_MODE 是用户意图，实际渲染主题由其解析得出 */
var THEME_MODE='light';
function getThemeMode(){return THEME_MODE}
function applyTheme(t){document.documentElement.setAttribute('data-theme',t);var m=document.querySelector('meta[name="theme-color"]');if(m)m.setAttribute('content',t==='dark'?'#0b0d12':'#f7f8fa');renderThemeIcon();applyAccent((typeof AP!=='undefined'&&AP)?AP.accent:CFG.accent);applyBackground()}
function renderThemeIcon(){var b=$('themeBtn');if(!b)return;b.innerHTML=document.documentElement.getAttribute('data-theme')==='dark'
  ? svgPath('<circle cx="12" cy="12" r="4.5"/><path d="M12 2v2M12 20v2M4.2 4.2l1.4 1.4M18.4 18.4l1.4 1.4M2 12h2M20 12h2M4.2 19.8l1.4-1.4M18.4 5.6l1.4-1.4"/>')
  : svgPath('<path d="M21 12.8A9 9 0 1 1 11.2 3 7 7 0 0 0 21 12.8z"/>')}
function resolveSystemTheme(){applyTheme(window.matchMedia('(prefers-color-scheme: dark)').matches?'dark':'light')}
function setThemeMode(mode){
  THEME_MODE=mode;localStorage.setItem('hm_theme_mode',mode);
  if(mode==='system')resolveSystemTheme();else applyTheme(mode);
  apThemeBtns(mode);
  post('/api/settings/theme',{theme:mode}).catch(function(){});
}
function toggleTheme(){var t=document.documentElement.getAttribute('data-theme')==='dark'?'light':'dark';setThemeMode(t)}
function applyBackground(){var l=$('bg-layer');if(!l)return;l.className='';l.style.backgroundImage='';l.style.filter='blur('+CFG.bgBlur+'px)';
  if(CFG.bgType==='bing'){l.style.backgroundImage='url(/api/bing)';l.classList.add('wallpaper')}
  else if(CFG.bgType==='custom'&&CFG.bgUrl){l.style.backgroundImage='url('+CFG.bgUrl+')';l.classList.add('wallpaper')}}

/* ---------- 路由 ---------- */
var VIEW_NAMES={dashboard:'概览',nodes:'节点',analytics:'分析',alerts:'告警中心',events:'事件流',targets:'监控目标',sla:'可用性 SLA',diagnostics:'健康诊断',settings:'系统设置'};
function navigate(view,panel){
  if(!VIEW_NAMES[view])view='dashboard';
  // 访客白名单：未登录只可进入 概览/分析，节点页另受"游客可见节点页"开关控制
  if(!CFG.isAdmin){
    var guestOk=(view==='dashboard'||view==='analytics'||(view==='nodes'&&CFG.guestNodes));
    if(!guestOk)view='dashboard';
  }
  S.view=view;if(panel)S.panel=panel;
  $$('.view').forEach(function(v){v.classList.toggle('active',v.id==='view-'+view)});
  $$('.side-link[data-view]').forEach(function(b){b.classList.toggle('active',b.getAttribute('data-view')===view)});
  $('crumbCurrent').textContent=VIEW_NAMES[view];
  if(location.hash!=='#/'+view)history.pushState(null,'','#/'+view);
  loadView(view);
  $('content').scrollTop=0;
  if(window.innerWidth<900)$('sidebar').classList.remove('mobile-open');
}
function loadView(view){
  if(view==='dashboard'){renderKPIs();renderCharts();renderFocus()}
  if(view==='nodes'){renderNodes();refreshGroupTree()}
  if(view==='analytics'){renderAnalytics()}
  if(view==='targets'){loadTargetsFull()}
  if(view==='alerts'){loadAlerts(true);loadSilences()}
  if(view==='events'){loadEvents(true)}
  if(view==='sla'){loadSLA()}
  if(view==='diagnostics'){loadDiag(true)}
  if(view==='settings'){renderSettings();switchPanel(S.panel||'overview',true)}
}

/* ---------- 数据加载 ---------- */
function loadAll(){
  loadStats();loadOverview();
  if(CFG.isAdmin){loadTargets();loadGroups();loadAlerts();fetchGroupInfos();}
}
/* 后端 /api/settings/groups 会合并自定义空分组；侧栏树与下拉此前只从节点派生，
   导致「建了组却找不到」。这里统一数据源。 */
function fetchGroupInfos(){
  return fetch('/api/settings/groups').then(function(r){return r.json()}).then(syncGroupList).catch(function(){});
}
function syncGroupList(gs){
  S.groupInfos=gs||[];
  var names=S.groupInfos.map(function(g){return g.name});
  names.forEach(function(n){if(S.groups.indexOf(n)<0)S.groups.push(n)});
  S.groups.sort();
  if(S.view==='nodes')refreshGroupTree();
  applyGroupOptions();
}
function loadStats(){
  return fetch('/api/stats').then(function(r){return r.json()}).then(function(d){
    S.nodes=d||{};var ids=Object.keys(S.nodes);
    $('navNodeCount').textContent=ids.length;
    if(S.view==='nodes'){
      // 分组树依赖节点数据：loadGroups 必须在节点数据就位后重算，
      // 否则启动时节点列表还是空的，分组树永远只有「全部节点 0」
      loadGroups();renderNodes();refreshGroupTree();
    }
    if(S.view==='dashboard')renderFocus();
    if(S.view==='analytics')renderAnalytics();
    updateDetailIfOpen(ids);
  }).catch(function(){$('sideStatus').innerHTML='<span class="badge err"><i></i> 连接中断</span>'});
}
function loadOverview(){
  return fetch('/api/overview').then(function(r){return r.json()}).then(function(d){
    S.overview=d;
    S.trend.push({t:Date.now(),cpu:d.avg_cpu||0,mem:d.avg_mem||0,disk:d.avg_disk||0});
    if(S.trend.length>60)S.trend.shift();
    if(S.view==='dashboard'){renderKPIs();renderCharts()}
    $('navAlertCount').style.display=(d.critical_24h||d.alerts_24h)?'':'none';
    $('navAlertCount').textContent=d.critical_24h||d.alerts_24h;
  }).catch(function(){});
}
function loadTargets(){return fetch('/api/settings/get_global_targets').then(function(r){return r.json()}).then(function(d){S.targets=d||[];if(S.view==='nodes')renderNodes()}).catch(function(){})}
function loadGroups(){
  var set={};Object.keys(S.nodes).forEach(function(id){var g=S.nodes[id].group||'';if(g)set[g]=1});
  S.groups=Object.keys(set).sort();return Promise.resolve();
}
function loadAlerts(force){
  if(!CFG.isAdmin)return Promise.resolve();
  if(!force&&Date.now()-S.lastAlertFetch<20000)return Promise.resolve();
  S.lastAlertFetch=Date.now();
  return fetch('/api/settings/alert/history?limit=100').then(function(r){return r.json()}).then(function(d){
    S.alerts=d.items||[];
    if(S.view==='alerts')renderAlertsView();
  }).catch(function(){});
}
function loadEvents(force){
  if(!CFG.isAdmin)return Promise.resolve();
  return fetch('/api/settings/events?limit=120').then(function(r){return r.json()}).then(function(d){
    S.events=d.items||[];renderEvents();
  }).catch(function(){});
}
// 渲染诊断结果：蓝/黄/红三态汇总 + 逐项建议
function renderDiag(){
  var d=S.diag;if(!d)return;
  $('diagTime').textContent='检测于 '+(d.checked_at||'—');
  $('diagSummary').innerHTML=[['ok','正常',d.ok],['warn','警告',d.warn],['error','异常',d.error]].map(function(x){
    var c=x[0]==='ok'?'var(--success)':x[0]==='warn'?'var(--warning)':'var(--danger)';
    return '<div class="diag-chip"><div class="k">'+x[1]+'</div><div class="v" style="color:'+c+'">'+(x[2]||0)+'</div></div>';
  }).join('');
  var items=d.items||[];
  $('diagList').innerHTML=items.length?items.map(function(it){
    var st=it.status==='ok'?'ok':it.status==='warn'?'warn':'err';
    var ic={ok:'✓',warn:'!',err:'×'}[st];
    return '<div class="diag-item"><span class="diag-ic '+st+'">'+ic+'</span><div class="diag-body">'+
      '<div class="diag-name">'+esc(it.name)+'</div>'+
      '<div class="diag-msg">'+esc(it.message)+'</div>'+
      (it.hint?'<div class="diag-hint">💡 '+esc(it.hint)+'</div>':'')+'</div></div>';
  }).join(''):'<div class="empty"><div class="t">暂无诊断结果</div></div>';
}

function loadDiag(force){
  if(!CFG.isAdmin)return;
  if(S.diag&&!force){renderDiag();return}
  $('diagList').innerHTML='<div class="empty"><div class="t">正在检测…</div></div>';
  fetch('/api/settings/diagnostics').then(function(r){return r.json()}).then(function(d){
    S.diag=d;renderDiag();
  }).catch(function(e){$('diagList').innerHTML='<div class="empty"><div class="t">诊断失败</div><div class="s">'+esc(e.message)+'</div></div>'});
}

/* ---------- 概览渲染 ---------- */
function sparkline(data,color){
  if(!data||data.length<2)return '';
  var w=76,h=22,min=Math.min.apply(null,data),max=Math.max.apply(null,data),span=max-min||1;
  var pts=data.map(function(v,i){return (i/(data.length-1)*w).toFixed(1)+','+(h-2-((v-min)/span)*(h-4)).toFixed(1)}).join(' ');
  return '<svg viewBox="0 0 '+w+' '+h+'" preserveAspectRatio="none"><polyline points="'+pts+'" fill="none" stroke="'+color+'" stroke-width="1.6" stroke-linejoin="round" stroke-linecap="round"/></svg>';
}
function renderKPIs(){
  var d=S.overview;if(!d)return;
  var cpuHist=S.trend.map(function(x){return x.cpu}),memHist=S.trend.map(function(x){return x.mem});
  var items=[
    {ic:'🖥️',c:'var(--brand)',bg:'var(--brand-soft)',label:'节点总数',val:d.total,unit:'台',foot:'在线率 '+(d.online_pct||0).toFixed(0)+'%',spark:null},
    {ic:'✅',c:'var(--success)',bg:'var(--success-soft)',label:'在线节点',val:d.online,unit:'台',foot:(d.offline||0)+' 离线 · '+(d.pending||0)+' 待接入',spark:null},
    {ic:'💚',c:(d.health>=80?'var(--success)':d.health>=60?'var(--warning)':'var(--danger)'),bg:'var(--success-soft)',label:'健康评分',val:d.health,unit:'/100',foot:d.health>=80?'状态优秀':d.health>=60?'需要关注':'存在风险',spark:null},
    {ic:'⚙️',c:'var(--info)',bg:'var(--info-soft)',label:'平均 CPU',val:one(d.avg_cpu),unit:'%',foot:'在线节点均值',spark:sparkline(cpuHist,'var(--info)')},
    {ic:'🧠',c:'var(--purple)',bg:'var(--purple-soft)',label:'平均内存',val:one(d.avg_mem),unit:'%',foot:'在线节点均值',spark:sparkline(memHist,'var(--purple)')},
    {ic:'🌐',c:'var(--cyan)',bg:'var(--cyan-soft)',label:'实时带宽',val:fmtBytes((d.net_in||0)+(d.net_out||0)),unit:'/s',foot:'↓ '+fmtBytes(d.net_in)+' ↑ '+fmtBytes(d.net_out),spark:null}
  ];
  $('kpiGrid').innerHTML=items.map(function(k){
    return '<div class="kpi"><div class="kpi-top"><span class="kpi-icon" style="background:'+k.bg+';color:'+k.c+'">'+k.ic+'</span><span class="kpi-label">'+k.label+'</span></div>'+
      '<div class="kpi-val" style="color:'+k.c+'">'+k.val+'<span class="kpi-unit">'+k.unit+'</span></div>'+
      '<div class="kpi-foot"><span class="kpi-trend" style="color:var(--text-3)">'+k.foot+'</span>'+(k.spark?'<span class="kpi-spark">'+k.spark+'</span>':'')+'</div></div>';
  }).join('');
}
function chartOpt(dark,max){
  var txt=dark?'#98a2b3':'#667085',grid=dark?'rgba(255,255,255,.07)':'rgba(16,24,40,.07)';
  return {responsive:true,maintainAspectRatio:false,animation:false,interaction:{intersect:false,mode:'index'},
    plugins:{legend:{display:true,labels:{color:txt,boxWidth:8,padding:12,usePointStyle:true,pointStyle:'circle',font:{size:11}}}},
    scales:{x:{grid:{display:false},ticks:{color:txt,maxTicksLimit:6,font:{size:10}}},
      y:{grid:{color:grid,borderDash:[4,4]},ticks:{color:txt,font:{size:10}},beginAtZero:true,max:max||undefined}}};
}
function renderCharts(){
  if(S.trend.length<2)return;
  var dark=document.documentElement.getAttribute('data-theme')==='dark';
  // 选了历史时间范围后，5 秒轮询不得再用内存趋势覆盖真实历史图
  if(!S.historyMode){
    $('trendUpdated').textContent='更新于 '+new Date().toLocaleTimeString();
    var labels=S.trend.map(function(p){return new Date(p.t).toLocaleTimeString()});
    var mk=function(label,key,color){return {label:label,data:S.trend.map(function(p){return p[key]}),borderColor:color,borderWidth:2,pointRadius:0,pointHoverRadius:3,tension:.35,fill:false}};
    if(S.charts.res)S.charts.res.destroy();
    S.charts.res=new Chart($('chartResources').getContext('2d'),{type:'line',data:{labels:labels,datasets:[mk('CPU %','cpu','#2563eb'),mk('内存 %','mem','#7c3aed'),mk('磁盘 %','disk','#d97706')]},options:chartOpt(dark,100)});
  }
  var ids=Object.keys(S.nodes),healthy=0,warn=0,crit=0,off=0;
  ids.forEach(function(id){var s=S.nodes[id],h=health(s);if(!online(s))off++;else if(h>=80)healthy++;else if(h>=60)warn++;else crit++});
  if(S.charts.health)S.charts.health.destroy();
  S.charts.health=new Chart($('chartHealth').getContext('2d'),{type:'doughnut',data:{labels:['健康','需关注','高风险','离线'],datasets:[{data:[healthy,warn,crit,off],backgroundColor:['#059669','#f59e0b','#dc2626','#98a2b3'],borderWidth:0,hoverOffset:4}]},options:{responsive:true,maintainAspectRatio:false,cutout:'68%',plugins:{legend:{position:'bottom',labels:{color:dark?'#98a2b3':'#667085',boxWidth:8,padding:10,usePointStyle:true,pointStyle:'circle',font:{size:11}}}}}});
}
function renderFocus(){
  var ids=Object.keys(S.nodes).sort(function(a,b){return health(S.nodes[b])-health(S.nodes[a])}).slice(0,6);
  if(!ids.length){$('focusNodes').innerHTML='<div class="empty"><div class="ic">🛰️</div><div class="t">暂无节点</div><div class="s">到「系统设置 → 接入节点」获取安装命令</div></div>';return}
  $('focusNodes').innerHTML='<div class="node-grid compact">'+ids.map(function(id){return nodeCardHTML(id,S.nodes[id])}).join('')+'</div>';
}

/* ---------- 节点卡片 / 表格 ---------- */
function nodeCardHTML(id,s){
  var on=online(s),h=health(s),hc=hcolor(h);
  var chips='';if(s.group)chips+='<span class="badge neutral">'+esc(s.group)+'</span>';
  if(s.maintenance)chips+='<span class="badge warn">维护中</span>';if(s.alert_muted)chips+='<span class="badge neutral">静音</span>';
  var m=function(k,label,val,total){
    return '<div class="ncm" data-metric="'+k+'"><div class="ncm-k"><i></i>'+label+'</div>'+
      '<div class="ncm-v" style="color:'+(on?hc:'var(--text-3)')+'">'+(on?one(val)+'%':'—')+'</div>'+
      '<div class="ncm-bar"><i style="width:'+(on?Math.min(100,val):0)+'%"></i></div>'+
      '<div class="ncm-cap">'+(on&&total?cap(total,val):'')+'</div></div>';
  };
  return '<div class="node-card '+(on?'':h<60?'warning':'off')+'" data-id="'+esc(id)+'">'+
    '<div class="nc-head"><span class="nc-health" style="--hv:'+h+';--hc:'+hc+'" title="健康分 '+h+'"><span>'+h+'</span></span>'+
      '<div class="nc-id"><div class="nc-name" onclick="openDetail(\''+escJs(id)+'\')">'+flag(s.country_code)+' '+esc(s.name||id)+'</div>'+
      '<div class="nc-meta">'+esc((s.os||'等待接入')+(s.ip&&s.ip!=='Hidden'?' · '+s.ip:''))+'</div></div>'+
      statusBadge(on)+'</div>'+
    '<div class="nc-metrics">'+m('cpu','CPU',s.cpu_usage,0)+m('mem','内存',s.mem_used_percent,s.mem_total)+m('disk','磁盘',s.disk_used_percent,s.disk_total)+'</div>'+
    '<div class="nc-foot">'+
      '<span class="nc-f">↓ <b>'+fmtBytes(s.net_in_speed)+'</b>/s</span>'+
      '<span class="nc-f">↑ <b>'+fmtBytes(s.net_out_speed)+'</b>/s</span>'+
      '<span class="nc-f">⏱ <b>'+fmtUptime(s.uptime)+'</b></span>'+
      '<span class="nc-f" title="'+esc(pingTooltip(s)).replace(/\n/g,'&#10;')+'">📶 <b>'+pingVal(s)+'</b></span>'+
    '</div>'+(chips?'<div style="margin-top:9px;display:flex;gap:5px;flex-wrap:wrap">'+chips+'</div>':'')+'</div>';
}
/* 卡片上默认展示延迟最低的目标；全部不可达时才显示「不可达」 */
function pingVal(s){
  var results=s.ping_results||{},vals=[];
  Object.keys(results).forEach(function(k){var v=Number(results[k]);if(!isNaN(v)&&v>=0)vals.push(v)});
  if(!vals.length)return Object.keys(results).length?'<span style="color:var(--danger)">不可达</span>':'—';
  return Math.min.apply(null,vals)+'ms';
}
/* 悬停 📶 时展示该节点全部监控目标的结果，按延迟从低到高排序 */
function pingTooltip(s){
  var results=s.ping_results||{};
  var targets=S.targets.length?S.targets:Object.keys(results).map(function(t){return {target:t,type:t.indexOf(':')>=0?'tcp':'icmp'}});
  if(!targets.length)return '暂无监控目标';
  var rows=targets.map(function(t){
    var v=results[t.target];
    return {t:t,v:v,rank:v===undefined?2:v<0?1:0};
  }).sort(function(a,b){return a.rank-b.rank||(a.v<0||a.v===undefined?0:a.v-b.v)});
  var lines=['监控目标 · '+targets.length+' 个（按延迟排序）'];
  rows.forEach(function(r){
    var v=r.v,txt=v===undefined?'无数据':v<0?'不可达':v+' ms';
    lines.push('• '+(r.t.alias||r.t.target)+' ['+(r.t.type||'icmp').toUpperCase()+'] '+txt);
  });
  return lines.join('\n');
}
function visibleIds(){
  var q=S.search.toLowerCase().trim();
  return Object.keys(S.nodes).filter(function(id){
    var s=S.nodes[id],on=online(s),h=health(s);
    if(S.group&&(s.group||'')!==S.group)return false;
    if(S.status==='online'&&!on)return false;
    if(S.status==='offline'&&on)return false;
    if(S.status==='warning'&&(on&&h>=80))return false;
    if(q){var hay=[id,s.name,s.ip,s.os,s.arch,s.version,s.group].join(' ').toLowerCase();if(hay.indexOf(q)<0)return false}
    return true;
  });
}
function sortedIds(){
  var ids=visibleIds();
  return ids.sort(function(a,b){var x=S.nodes[a],y=S.nodes[b];
    switch(S.sort){
      case 'name':return (x.name||x.agent_id).localeCompare(y.name||y.agent_id);
      case 'cpu':return (y.cpu_usage||0)-(x.cpu_usage||0);
      case 'mem':return (y.mem_used_percent||0)-(x.mem_used_percent||0);
      case 'disk':return (y.disk_used_percent||0)-(x.disk_used_percent||0);
      case 'new':return (y.install_time||0)-(x.install_time||0);
      default:return health(y)-health(x);
    }
  });
}
function renderNodes(){
  var ids=sortedIds(),box=$('nodeContainer');
  $('nodePageDesc').textContent=Object.keys(S.nodes).length+' 台节点 · '+ids.length+' 台符合当前筛选';
  if(!ids.length){box.innerHTML='<div class="card"><div class="empty"><div class="ic">🔍</div><div class="t">没有匹配的节点</div><div class="s">试试调整搜索词或筛选条件</div></div></div>';return}
  if(S.viewMode==='table'){box.innerHTML=tableHTML(ids)}
  else{box.innerHTML='<div class="node-grid '+(S.viewMode==='compact'?'compact':'')+'">'+ids.map(function(id){return nodeCardHTML(id,S.nodes[id])}).join('')+'</div>'}
  if(CFG.isAdmin)updateBulkBar();
}
function tableHTML(ids){
  var rows=ids.map(function(id){
    var s=S.nodes[id],on=online(s),h=health(s),hc=hcolor(h);
    var cb=CFG.isAdmin?'<input type="checkbox" class="t-check" data-id="'+esc(id)+'"'+(S.selected.has(id)?' checked':'')+'>':'';
    return '<tr>'+cb+
      '<td class="name" onclick="openDetail(\''+escJs(id)+'\')" style="cursor:pointer">'+flag(s.country_code)+' '+esc(s.name||id)+'<div class="card-sub" style="font-family:var(--mono);font-size:10px">'+esc(id)+'</div></td>'+
      '<td>'+statusBadge(on)+'</td>'+
      '<td><span class="badge '+(h>=80?'ok':h>=60?'warn':'err')+'">'+h+'</span></td>'+
      '<td class="mono">'+one(s.cpu_usage)+'<span class="mini-bar" style="--hc:'+hcolor(h)+'"><i style="width:'+Math.min(100,s.cpu_usage||0)+'%"></i></span></td>'+
      '<td class="mono">'+one(s.mem_used_percent)+'</td>'+
      '<td class="mono">'+one(s.disk_used_percent)+'</td>'+
      '<td class="mono">'+fmtBytes(s.net_in_speed)+' / '+fmtBytes(s.net_out_speed)+'</td>'+
      '<td class="mono">'+fmtUptime(s.uptime)+'</td>'+
      '<td>'+(s.group?'<span class="badge neutral">'+esc(s.group)+'</span>':'—')+'</td></tr>';
  }).join('');
  return '<div class="table-wrap"><table class="data"><thead><tr>'+(CFG.isAdmin?'<th></th>':'')+
    '<th>节点</th><th>状态</th><th>健康</th><th>CPU</th><th>内存</th><th>磁盘</th><th>↓ / ↑</th><th>运行</th><th>分组</th></tr></thead><tbody>'+rows+'</tbody></table></div>';
}
function refreshGroupTree(){
  // 左侧分组树已移除；节点页下拉筛选仍需要这里的选项与页头按钮同步
  var box=$('sidebarGroups');
  if(box){
    // 每个分组显示「在线/总数」，一眼看出哪些组里有节点掉线
    var stat=function(pred){var t=0,on=0;Object.keys(S.nodes).forEach(function(id){var s=S.nodes[id];if(pred(s)){t++;if(online(s))on++}});return {t:t,on:on}};
    var all=stat(function(){return true});
    var html='<div class="side-tree-item'+(S.group?'':' active')+'" data-group="">全部节点<span class="side-tree-count">'+all.on+'/'+all.t+'</span></div>';
    S.groups.forEach(function(g){
      var n=stat(function(s){return (s.group||'')===g});
      html+='<div class="side-tree-item'+(S.group===g?' active':'')+'" data-group="'+esc(g)+'"><span class="side-tree-dot" style="background:var(--brand)"></span>'+esc(g)+'<span class="side-tree-count">'+n.on+'/'+n.t+'</span></div>';
    });
    box.innerHTML=html;
  }
  var gs=$('nodeGroupFilter');if(gs){var h='<option value="">全部分组</option>'+S.groups.map(function(g){return '<option value="'+esc(g)+'"'+(S.group===g?' selected':'')+'>'+esc(g)+'</option>'}).join('');if(gs.dataset.h!==h){gs.dataset.h=h;gs.innerHTML=h}}
  updateNodePageAction();
}
/* 分组视图下，节点页页头按钮由「添加节点」切换为「新建分组」；切回「全部节点」时恢复 */
function updateNodePageAction(){
  var btn=$('nodePageAction');if(!btn)return;
  if(S.group){
    btn.textContent='＋ 新建分组';
    btn.removeAttribute('data-goto');btn.removeAttribute('data-panel');
    btn.onclick=newGroupDialog;
  }else{
    btn.textContent='＋ 添加节点';
    btn.setAttribute('data-goto','settings');btn.setAttribute('data-panel','install');
    btn.onclick=null;
  }
}
/* 分组视图下的「新建分组」弹窗：复用 groups/create 接口，创建后自动选中新分组 */
function newGroupDialog(){
  askConfirm('新建分组','<div class="field"><label>分组名称</label><input class="input" id="ngName" maxlength="32" placeholder="例如：生产环境 / 内网测试"></div>',function(){
    var name=$('ngName').value.trim();
    if(!name){toast('请填写分组名称','warn');return false}
    post('/api/settings/groups/create',{name:name}).then(check).then(function(){
      toast('分组「'+name+'」已创建','ok');
      S.group=name; // 创建后自动选中新分组，方便马上分配节点
      loadStats();panelLoaded.nodes=0;renderGroupMgr();refreshGroupTree();
    }).catch(function(e){toast(e.message||'创建失败','err')});
  },true,'创建');
  var inp=$('ngName');if(inp)setTimeout(function(){inp.focus()},50);
}
function updateBulkBar(){
  var bar=$('bulkBar');if(!bar)return;
  bar.style.display=S.viewMode==='table'?'':'none';
  $('bulkCount').textContent='已选 '+S.selected.size;
}


/* ---------- 节点详情抽屉 ---------- */
var detailId=null,detailCharts={};
/* 详情抽屉的概览键值：轮询刷新时复用，避免整块重建导致图表 canvas 丢失 */
function detailKV(s){
  var on=online(s),h=health(s);
  var loadTxt=s.load1!==undefined?one(s.load1)+' / '+one(s.load5)+' / '+one(s.load15):'—';
  return [
    ['状态',statusBadge(on)+' <span class="badge '+(h>=80?'ok':h>=60?'warn':'err')+'">健康 '+h+'</span>'],
    ['主机名',esc(s.hostname||'—')],
    ['操作系统',esc(s.os||'—')+(s.os_release?' <span class="card-sub">'+esc(s.os_release)+'</span>':'')],
    ['内核版本',esc(s.kernel||'—')],
    ['IP 地址',(s.ip&&s.ip!=='Hidden')?esc(s.ip):'—'],
    ['CPU',esc(s.cpu_model||'—')+(s.cpu_cores?' <span class="card-sub">'+s.cpu_cores+' 核</span>':'')],
    ['系统负载',loadTxt+' <span class="card-sub">1m / 5m / 15m</span>'],
    ['进程数',s.process_count!==undefined?String(s.process_count)+' 个':'—'],
    ['内存',cap(s.mem_total,s.mem_used_percent)],
    ['根分区',cap(s.disk_total,s.disk_used_percent)],
    ['运行时长',fmtUptime(s.uptime)],
    ['Agent 运行',s.agent_up_sec!==undefined?fmtUptime(s.agent_up_sec):'—'],
    ['时区',esc(s.timezone||'—')],
    ['总流量','↓ '+fmtBytes(s.net_total_in)+' · ↑ '+fmtBytes(s.net_total_out)],
    ['最后心跳',new Date(s.last_update).toLocaleString()],
    ['节点分组',s.group?esc(s.group):'—']
  ];
}
function openDetail(id){
  var s=S.nodes[id];if(!s)return;detailId=id;
  $('detailTitle').textContent=flag(s.country_code)+' '+(s.name||id);
  $('detailSub').textContent=id+' · '+(s.arch||'?')+' · '+(s.version||'—');
  var kv=detailKV(s);
  var html='<div class="kv">'+kv.map(function(r){return '<div class="k">'+r[0]+'</div><div class="v">'+r[1]+'</div>'}).join('')+'</div>';
  // 磁盘分区
  if((s.partitions||[]).length){
    html+='<div class="divider"></div><div class="section-title">💽 磁盘分区</div><div class="table-wrap"><table class="data"><thead><tr><th>挂载点</th><th>设备</th><th>类型</th><th>总量</th><th>已用</th><th>使用率</th></tr></thead><tbody>';
    html+=s.partitions.map(function(p){
      var c=p.used_pct>=90?'var(--danger)':p.used_pct>=75?'var(--warning)':'var(--success)';
      return '<tr><td class="name">'+esc(p.mount_point)+'</td><td class="mono">'+esc(p.device||'—')+'</td><td class="mono">'+esc(p.fs_type||'—')+'</td>'+
        '<td class="mono">'+fmtBytes(p.total)+'</td><td class="mono">'+fmtBytes(p.used)+'</td>'+
        '<td class="mono" style="color:'+c+';font-weight:700">'+one(p.used_pct)+'%</td></tr>';
    }).join('');
    html+='</tbody></table></div>';
  }
  // 网卡
  if((s.interfaces||[]).length){
    html+='<div class="divider"></div><div class="section-title">🌐 网络接口</div><div class="table-wrap"><table class="data"><thead><tr><th>接口</th><th>MAC</th><th>地址</th><th>累计接收</th><th>累计发送</th></tr></thead><tbody>';
    html+=s.interfaces.map(function(n){
      return '<tr><td class="name">'+esc(n.name)+'</td><td class="mono">'+esc(n.mac||'—')+'</td>'+
        '<td class="mono" style="word-break:break-all">'+((n.addresses||[]).length?(n.addresses||[]).map(esc).join('<br>'):'—')+'</td>'+
        '<td class="mono">'+fmtBytes(n.bytes_recv)+'</td><td class="mono">'+fmtBytes(n.bytes_sent)+'</td></tr>';
    }).join('');
    html+='</tbody></table></div>';
  }
  // TCP 连接
  if(s.tcp_stats&&Object.keys(s.tcp_stats).length){
    html+='<div class="divider"></div><div class="section-title">🔌 TCP 连接状态</div><div class="row">';
    html+=Object.keys(s.tcp_stats).sort(function(a,b){return s.tcp_stats[b]-s.tcp_stats[a]}).map(function(k){
      return '<span class="badge neutral">'+esc(k)+' <b style="margin-left:5px">'+s.tcp_stats[k]+'</b></span>';
    }).join('');
    html+='</div>';
  }
  // 全部监控目标的当前延迟：早期只显示 ping_results 的第一个键，
  // 配置了多个目标时其余目标根本看不到，且失败样本(-1)会显示成负数
  html+='<div class="divider"></div><div class="section-title">🎯 监控目标延迟 <span class="card-sub" id="detailTargetCount"></span></div>';
  html+='<div class="card"><div class="card-body" style="padding:6px 14px" id="detailTargets"></div></div>';
  html+='<div class="divider"></div><div class="section-title">历史趋势</div>';
  html+='<div class="card"><div class="card-body"><div class="chart-box sm"><canvas id="dChartCpu"></canvas></div></div></div>';
  html+='<div class="card" style="margin-top:10px"><div class="card-head"><h3 class="card-title">延迟趋势 <span class="card-sub">按目标分线</span></h3></div><div class="card-body"><div class="chart-box sm"><canvas id="dChartPing"></canvas></div></div></div>';
  html+='<div class="card" style="margin-top:10px"><div class="card-head"><h3 class="card-title">系统负载 <span class="card-sub">1 分钟均值</span></h3></div><div class="card-body"><div class="chart-box sm"><canvas id="dChartLoad"></canvas></div></div></div>';
  html+='<div class="card" style="margin-top:10px"><div class="card-head"><h3 class="card-title">进程数</h3></div><div class="card-body"><div class="chart-box sm"><canvas id="dChartProcs"></canvas></div></div></div>';
  if(CFG.isAdmin){
    html+='<div class="divider"></div><div class="section-title">管理操作</div><div class="card"><div class="card-body">'+
      '<div class="field-row"><div class="field-row-main">维护模式<small>期间不触发任何告警</small></div><div class="field-row-ctl"><label class="switch"><input type="checkbox" id="dMaint" '+(s.maintenance?'checked':'')+' onchange="toggleMeta(\''+esc(id)+'\',\'maintenance\',this.checked)"><span class="track"></span></label></div></div>'+
      '<div class="field-row"><div class="field-row-main">静音告警<small>节点仍正常显示与统计</small></div><div class="field-row-ctl"><label class="switch"><input type="checkbox" id="dMute" '+(s.alert_muted?'checked':'')+' onchange="toggleMeta(\''+esc(id)+'\',\'alert_muted\',this.checked)"><span class="track"></span></label></div></div>'+
      '<div class="field-row"><div class="field-row-main">安装命令<small>自动识别 amd64 / arm64</small></div><div class="field-row-ctl" style="display:flex;gap:6px"><button class="btn btn-sm" onclick="copyNodeCmd(\''+escJs(id)+'\')">📋 复制</button><button class="btn btn-sm" onclick="enableNodeToken(\''+escJs(id)+'\')" title="为该节点生成独立 Token（需用新命令重装）">独立凭据</button></div></div>'+
      '</div></div>';
  }
  $('detailBody').innerHTML=html;
  $('detailDrawer').classList.add('open');
  renderDetailTargets(id);
  loadDetailCharts(id);
}
// 渲染该节点对所有监控目标的当前探测结果
function renderDetailTargets(id){
  var s=S.nodes[id],box=$('detailTargets');if(!s||!box)return;
  var results=s.ping_results||{};
  var targets=S.targets.length?S.targets:Object.keys(results).map(function(t){return {target:t,alias:'',type:t.indexOf(':')>=0?'tcp':'icmp'}});
  $('detailTargetCount').textContent=targets.length+' 个目标';
  if(!targets.length){box.innerHTML='<div class="empty" style="padding:20px"><div class="t">暂无监控目标</div></div>';return}
  box.innerHTML=targets.map(function(t){
    var v=results[t.target];
    var state,color,txt;
    if(v===undefined){state='无数据';color='var(--text-3)';txt='—'}
    else if(v<0){state='不可达';color='var(--danger)';txt='失败'}
    else{state='正常';color='var(--success)';txt=v+' ms'}
    return '<div class="field-row"><div class="field-row-main"><b>'+esc(t.alias||t.target)+'</b> <span class="badge '+(t.enabled===false?'neutral':'brand')+'">'+esc((t.type||'').toUpperCase())+'</span>'+
      '<small class="mono">'+esc(t.target)+'</small></div>'+
      '<div class="field-row-ctl"><span class="badge" style="color:'+color+';background:transparent"><i style="background:'+color+'"></i>'+state+'</span><b style="font-family:var(--mono);color:'+color+';min-width:58px;text-align:right">'+txt+'</b></div></div>';
  }).join('');
}

function closeDetail(){$('detailDrawer').classList.remove('open');detailId=null;Object.keys(detailCharts).forEach(function(k){detailCharts[k].destroy()});detailCharts={}}
function updateDetailIfOpen(ids){
  if(!detailId)return;
  if(ids.indexOf(detailId)<0){closeDetail();return}
  // 增量刷新概览键值：此前抽屉开着时数值会停在打开瞬间的快照
  var vals=$$('#detailBody .kv .v');
  detailKV(S.nodes[detailId]).forEach(function(r,i){if(vals[i])vals[i].innerHTML=r[1]});
  renderDetailTargets(detailId);
}
function loadDetailCharts(id){
  Object.keys(detailCharts).forEach(function(k){detailCharts[k].destroy()});detailCharts={};
  fetch('/api/history/full?id='+encodeURIComponent(id)).then(function(r){return r.json()}).then(function(d){
    var dark=document.documentElement.getAttribute('data-theme')==='dark';
    // 历史接口实际按时间升序返回；旧代码 reverse 后时间轴反向（最新在左），
    // 这里统一按时间戳排序，不再依赖接口顺序
    var byTime=function(a,b){return new Date(a.time)-new Date(b.time)};
    var prep=function(list){var r=(list||[]).slice().sort(byTime);return {l:r.map(function(x){return new Date(x.time).toLocaleTimeString()}),v:r.map(function(x){return x.val})}};
    var cpu=prep(d.cpu);
    detailCharts.cpu=new Chart($('dChartCpu').getContext('2d'),{type:'line',data:{labels:cpu.l,datasets:[{label:'CPU %',data:cpu.v,borderColor:'#2563eb',borderWidth:2,pointRadius:0,tension:.35,fill:true,backgroundColor:'rgba(37,99,235,.08)'}]},options:chartOpt(dark,100)});
    // 延迟趋势：统一时间轴 + 有限向前填充。
    // 各目标的探测时间戳不完全一致，若只按原始时间点对齐，
    // 悬停任一时刻时其余目标多为 null，tooltip 只能显示一两条；
    // 对 90s 内（约 3 个探测轮次）的最近样本向前填充后，
    // 鼠标移到任意位置都能看到所有监控目标在该时刻的结果。
    var pings=(d.ping||[]).slice().sort(byTime);
    var byTarget={};
    pings.forEach(function(x){
      var k=x.target||'默认目标';
      if(!byTarget[k])byTarget[k]=[];
      byTarget[k].push({t:new Date(x.time).getTime(),v:x.val});
    });
    var times=[];
    Object.keys(byTarget).forEach(function(k){byTarget[k].forEach(function(p){if(times.indexOf(p.t)<0)times.push(p.t)})});
    times.sort(function(a,b){return a-b});
    var GAP=90*1000;
    var palette=['#059669','#2563eb','#d97706','#7c3aed','#dc2626','#0891b2','#ec4899'];
    var ds=Object.keys(byTarget).sort().map(function(k,i){
      var alias=k;
      for(var j=0;j<S.targets.length;j++){if(S.targets[j].target===k&&S.targets[j].alias){alias=S.targets[j].alias;break}}
      var arr=byTarget[k],data=[],cur=null;
      for(var p=0,q=0;p<times.length;p++){
        var t=times[p];
        while(q<arr.length&&arr[q].t<=t){cur=arr[q];q++}
        data.push(cur&&(t-cur.t)<=GAP?cur.v:null);
      }
      return {label:alias,data:data,
        borderColor:palette[i%palette.length],borderWidth:2,pointRadius:0,pointHoverRadius:3,spanGaps:true,tension:.35};
    });
    var pingOpt=chartOpt(dark);
    pingOpt.plugins.tooltip={callbacks:{
      title:function(items){return items.length?items[0].label:''},
      label:function(ctx){
        var v=ctx.parsed.y;
        if(v===null||v===undefined)return null;
        return (ctx.dataset.label||'')+': '+(v<0?'不可达':v+' ms');
      }
    }};
    detailCharts.ping=new Chart($('dChartPing').getContext('2d'),{type:'line',
      data:{labels:times.map(function(t){return new Date(t).toLocaleTimeString()}),datasets:ds},
      options:pingOpt});
    // 系统负载与进程数
    var mkSimple=function(list,color,label){
      var r=(list||[]).slice();
      return {labels:r.map(function(x){return new Date(x.time).toLocaleTimeString()}),
        datasets:[{label:label,data:r.map(function(x){return x.val}),borderColor:color,borderWidth:2,pointRadius:0,tension:.35,fill:true,backgroundColor:color+'18'}]};
    };
    detailCharts.load=new Chart($('dChartLoad').getContext('2d'),{type:'line',data:mkSimple(d.load,'#7c3aed','Load1'),options:chartOpt(dark)});
    detailCharts.procs=new Chart($('dChartProcs').getContext('2d'),{type:'line',data:mkSimple(d.procs,'#0891b2','进程数'),options:chartOpt(dark)});
  }).catch(function(){});
}
function toggleMeta(id,key,val){
  // 一次请求即可：早期版本先发了一个只有 id 的空请求（后端 400），再发真正的请求
  post('/api/settings/node_meta',{id:id,[key]:val?1:0}).then(check).then(function(){
    if(S.nodes[id])S.nodes[id][key]=val;
    toast('已'+(val?'开启':'关闭'),'ok');
    renderNodes();
    if(detailId===id){panelLoaded.nodes=0;if(S.view==='settings')renderSettingsNodes()}
  }).catch(function(){toast('操作失败','err')});
}

/* ---------- 分析页 ---------- */
function renderAnalytics(){
  var sel=$('analyticsNode');
  if(sel&&!sel.dataset.ready){sel.innerHTML='<option value="">全部节点（均值）</option>'+Object.keys(S.nodes).map(function(id){return '<option value="'+esc(id)+'">'+esc(S.nodes[id].name||id)+'</option>'}).join('');sel.dataset.ready='1'}
  var id=sel?sel.value:'';
  if(!id){loadOverviewHistory();loadSLA(true);return}
  fetch('/api/history/full?id='+encodeURIComponent(id)).then(function(r){return r.json()}).then(function(d){
    var dark=document.documentElement.getAttribute('data-theme')==='dark';
    // 与详情抽屉一致：按时间升序排序，不依赖接口返回顺序
    var byTime=function(a,b){return new Date(a.time)-new Date(b.time)};
    var prep=function(l){var r=(l||[]).slice().sort(byTime);return {l:r.map(function(x){return new Date(x.time).toLocaleTimeString()}),v:r.map(function(x){return x.val})}};
    [['chartCpu',d.cpu,'#2563eb','CPU %'],['chartMem',d.mem,'#7c3aed','内存 %'],['chartDisk',d.disk,'#d97706','磁盘 %']].forEach(function(c){
      var p=prep(c[1]);if(S.charts[c[0]])S.charts[c[0]].destroy();
      S.charts[c[0]]=new Chart($(c[0]).getContext('2d'),{type:'line',data:{labels:p.l,datasets:[{label:c[3],data:p.v,borderColor:c[2],borderWidth:2,pointRadius:0,tension:.35,fill:true,backgroundColor:c[2]+'18'}]},options:chartOpt(dark,100)});
    });
    var ps=(d.ping||[]).slice().sort(byTime);
    if(S.charts.chartPing)S.charts.chartPing.destroy();
    S.charts.chartPing=new Chart($('chartPing').getContext('2d'),{type:'line',data:{labels:ps.map(function(x){return new Date(x.time).toLocaleTimeString()}),datasets:[{label:'延迟 ms',data:ps.map(function(x){return x.val}),borderColor:'#059669',borderWidth:2,pointRadius:0,tension:.35}]},options:chartOpt(dark)});
  }).catch(function(){});
}
/* ---------- 告警中心 ---------- */
function renderAlertsView(){
  var a=S.alerts;
  var c24=(S.overview&&S.overview.critical_24h)||0;
  $('alertStats').innerHTML=[
    ['24h 告警总数',a.length,'var(--brand)'],['严重告警',c24,'var(--danger)'],
    ['涉及节点',new Set(a.map(function(x){return x.agent_id})).size,'var(--warning)']
  ].map(function(x){return '<div class="stat"><div class="k">'+x[0]+'</div><div class="v" style="color:'+x[2]+'">'+x[1]+'</div></div>'}).join('');
  // 活跃告警：最近 24h 内非恢复类且级别为 warning/critical 的记录（去重：节点+类型取最新）
  var seen={},active=[];
  a.forEach(function(x){
    if(x.level==='info')return;
    var k=(x.agent_id||'')+'|'+(x.kind||'');
    if(seen[k])return;seen[k]=1;active.push(x);
  });
  $('activeAlerts').innerHTML=active.length?active.slice(0,12).map(function(x){
    return '<div class="field-row"><div class="field-row-main"><div style="font-weight:600">'+levelBadge(x.level)+' <b>'+kindName(x.kind)+'</b> · '+esc(x.node_name||x.agent_id)+'</div>'+
      '<small>'+esc((x.message||'').replace(/\n/g,' · '))+'</small></div>'+
      '<div class="field-row-ctl"><span class="card-sub">'+esc((x.created_at||'').replace('T',' ').slice(0,16))+'</span>'+
      (CFG.isAdmin?'<button class="btn btn-xs" onclick="ackAlert(\''+escJs(x.agent_id)+'\',\''+escJs(x.kind)+'\')">确认</button>':'')+'</div></div>';
  }).join(''):'<div class="empty"><div class="ic">✅</div><div class="t">暂无活跃告警</div></div>';
  var kind=$('alertKindFilter').value;
  var rows=a.filter(function(x){return !kind||kind==='all'||x.kind===kind}).slice(0,80);
  $('alertHistoryBody').innerHTML=rows.length?rows.map(function(x){
    return '<tr><td class="mono">'+esc((x.created_at||'').replace('T',' ').slice(0,19))+'</td><td>'+esc(x.node_name||x.agent_id)+'</td><td>'+kindName(x.kind)+'</td><td>'+levelBadge(x.level)+'</td><td>'+esc((x.message||'').replace(/\n/g,' · '))+'</td></tr>';
  }).join(''):'<tr><td colspan="5" class="empty">暂无告警记录</td></tr>';
}
function ackAlert(id,kind){
  postJSON('/api/settings/alerts/ack-bulk',{ids:[id],kind:kind}).then(checkOK).then(function(r){toast('已确认 '+r.count+' 条告警','ok');loadAlerts(true)}).catch(function(e){toast(e.message||'操作失败','err')});
}

/* ---------- 临时静默 ---------- */
function loadSilences(){
  if(!CFG.isAdmin)return;
  fetch('/api/settings/silences').then(function(r){return r.json()}).then(function(d){
    var items=(d.items||[]).filter(function(x){return x.active});
    $('silenceList').innerHTML=items.length?items.map(function(x){
      var left=Math.max(0,Math.floor((new Date(x.expires_at).getTime()-Date.now())/60000));
      return '<div class="field-row"><div class="field-row-main"><b>🔇 '+(x.kind?esc(x.kind.toUpperCase()):'全部告警')+'</b> '+
        (x.agent_id?'<span class="badge neutral">'+esc(S.nodes[x.agent_id]?S.nodes[x.agent_id].name:x.agent_id)+'</span>':'<span class="badge neutral">全部节点</span>')+
        '<small>'+esc(x.reason||'无说明')+'</small></div>'+
        '<div class="field-row-ctl"><span class="badge warn">剩 '+left+' 分钟</span><button class="btn btn-xs" onclick="delSilence('+x.id+')">解除</button></div></div>';
    }).join(''):'<div class="ap-sub">暂无生效的静默规则</div>';
  }).catch(function(){});
}
function delSilence(id){postJSON('/api/settings/silences/delete',{id:id}).then(check).then(function(){toast('已解除静默','ok');loadSilences()}).catch(function(){})}
function openSilenceDialog(){
  var nodes='<option value="">全部节点</option>'+Object.keys(S.nodes).map(function(id){return '<option value="'+esc(id)+'">'+esc(S.nodes[id].name||id)+'</option>'}).join('');
  var body='<div class="field"><label>节点</label><select class="input" id="silNode">'+nodes+'</select></div>'+
    '<div class="field"><label>告警类型</label><select class="input" id="silKind"><option value="">全部类型</option><option value="offline">离线</option><option value="cpu">CPU</option><option value="mem">内存</option><option value="disk">磁盘</option><option value="target">目标不可达</option></select></div>'+
    '<div class="field"><label>静默时长（分钟）</label><input class="input" id="silMin" type="number" value="30" min="1" max="10080"></div>'+
    '<div class="field"><label>原因</label><input class="input" id="silReason" placeholder="例如 正在排查网络抖动"></div>';
  askConfirm('临时静默告警',body,function(){
    var m=+$('silMin').value;
    if(!m||m<1||m>10080){toast('时长需在 1~10080 分钟','warn');return false}
    postJSON('/api/settings/silences',{agent_id:$('silNode').value,kind:$('silKind').value,minutes:m,reason:$('silReason').value.trim()})
      .then(check).then(function(){toast('已静默 '+m+' 分钟','ok');loadSilences()}).catch(function(e){toast(e.message,'err')});
  },true,'静默');
}

/* ---------- 事件流 ---------- */
function renderEvents(){
  if(!S.events.length){$('eventTimeline').innerHTML='<div class="empty"><div class="ic">📋</div><div class="t">暂无事件</div></div>';return}
  $('eventTimeline').innerHTML=S.events.map(function(e){
    var c=e.level==='critical'?'var(--danger)':e.level==='warning'?'var(--warning)':e.level==='success'?'var(--success)':'var(--info)';
    return '<div class="tl-item"><span class="tl-dot" style="color:'+c+';background:'+c+'"></span><div class="tl-body">'+
      '<div class="tl-head"><span class="tl-title">'+esc(e.title)+'</span><span class="badge '+(e.kind==='alert'?'warn':e.kind==='audit'?'brand':'neutral')+'">'+({alert:'告警',audit:'操作',node:'节点'}[e.kind]||e.kind)+'</span><span class="tl-time">'+esc(e.created_at)+'</span></div>'+
      '<div class="tl-detail">'+esc(e.detail||'')+'</div><div class="tl-actor">'+esc(e.actor||'系统')+'</div></div></div>';
  }).join('');
}

/* ============================================================
   监控目标工作区
   ============================================================ */
var TARGET_TEMPLATES=[
  {target:'8.8.8.8:53',alias:'Google DNS',group:'公网 DNS'},
  {target:'1.1.1.1:53',alias:'Cloudflare DNS',group:'公网 DNS'},
  {target:'223.5.5.5:53',alias:'阿里 DNS',group:'公网 DNS'},
  {target:'119.29.29.29:53',alias:'腾讯 DNS',group:'公网 DNS'},
  {target:'114.114.114.114',alias:'114 DNS',group:'公网 DNS'},
  {target:'baidu.com:443',alias:'百度 TCP',group:'常用站点'},
  {target:'github.com:443',alias:'GitHub TCP',group:'常用站点'},
  {target:'https://www.baidu.com',alias:'百度 HTTPS',group:'网站监控'},
  {target:'https://github.com',alias:'GitHub HTTPS',group:'网站监控'}
];
// 地址 → 探测类型自动识别（与后端 normalizePingTarget 口径一致）
function guessTargetType(addr){
  addr=String(addr||'').trim();
  if(/^https:\/\//i.test(addr))return 'https';
  if(/^http:\/\//i.test(addr))return 'http';
  return addr.indexOf(':')>=0?'tcp':'icmp';
}
var TARGET_TYPE_META={icmp:['ICMP','var(--success)','Ping 探测 · 无需端口'],tcp:['TCP','var(--info)','端口连通探测'],http:['HTTP','#8b5cf6','网页状态码探测'],https:['HTTPS','#8b5cf6','加密网页状态码探测']};
function targetTypeBadge(t,plain){
  var x=TARGET_TYPE_META[t]||[t||'?','var(--text-3)',''];
  if(plain)return '<span style="color:'+x[1]+';font-weight:700">'+x[0]+'</span>';
  return '<span class="badge neutral" style="color:'+x[1]+'" title="'+x[2]+'">● '+x[0]+'</span>';
}
var targetState={search:'',group:'',filter:'all',health:[],detail:null,hours:24};

function loadTargetsFull(){
  if(CFG.isAdmin)fetch('/api/settings/agent_interval').then(function(r){return r.json()}).then(function(d){
    $('cfgHeartbeat').value=d.heartbeat_sec||5;$('cfgPing').value=d.ping_sec||20;
  }).catch(function(){});
  loadTargets().then(function(){return fetch('/api/targets/health').then(function(r){return r.json()})}).then(function(d){
    targetState.health=d.items||[];
    var badge=$('navTargetCount');if(badge){badge.style.display=S.targets.length?'':'none';badge.textContent=S.targets.length}
    renderTargetStats();renderTargetGroups();renderTargetsTable();
  }).catch(function(){});
}
function renderTargetStats(){
  var hs=targetState.health,ok=0,bad=0,dis=0;
  hs.forEach(function(h){if(!h.enabled)dis++;else if(h.nodes_down>0||h.success_rate<95)bad++;else ok++});
  var rates=hs.filter(function(h){return h.samples>0}).map(function(h){return h.success_rate});
  var avg=rates.length?rates.reduce(function(a,b){return a+b},0)/rates.length:0;
  $('targetStats').innerHTML=[
    ['目标总数',S.targets.length,'var(--brand)','下发至全部 Agent'],
    ['健康目标',ok,'var(--success)','全部节点可达'],
    ['异常目标',bad,'var(--danger)','存在丢包或不可达'],
    ['平均成功率',one(avg)+'%','var(--info)',rates.length+' 个目标有采样'],
    ['已停用',dis,'var(--text-3)','不参与探测']
  ].map(function(x){return '<div class="stat"><div class="k">'+x[0]+'</div><div class="v" style="color:'+x[2]+'">'+x[1]+'</div><div class="s">'+x[3]+'</div></div>'}).join('');
}
function renderTargetGroups(){
  var set={};S.targets.forEach(function(t){if(t.group)set[t.group]=1});
  var sel=$('targetGroup'),cur=targetState.group;
  var h='<option value="">全部分组</option>'+Object.keys(set).sort().map(function(g){return '<option value="'+esc(g)+'"'+(cur===g?' selected':'')+'>'+esc(g)+'</option>'}).join('');
  if(sel.dataset.h!==h){sel.dataset.h=h;sel.innerHTML=h}
}
function visibleTargets(){
  var q=targetState.search.toLowerCase().trim();
  return targetState.health.filter(function(h){
    if(targetState.group&&(h.group||'')!==targetState.group)return false;
    if(targetState.filter==='disabled'&&h.enabled)return false;
    if(targetState.filter==='healthy'&&(!h.enabled||h.nodes_down>0||h.success_rate<95))return false;
    if(targetState.filter==='degraded'&&(!h.enabled||(h.nodes_down===0&&h.success_rate>=95)))return false;
    if(q&&[h.target,h.alias,h.group,h.type].join(' ').toLowerCase().indexOf(q)<0)return false;
    return true;
  });
}
var targetSel=new Set();
function updateTargetPick(cb){
  var v=cb.getAttribute('value');
  if(cb.checked)targetSel.add(v);else targetSel.delete(v);
  var bar=$('targetBulkBar');
  if(bar){bar.style.display=targetSel.size?'':'none';if(targetSel.size)$('targetBulkInfo').textContent='已选 '+targetSel.size+' 个目标'}
  var all=$('targetSelectAll');
  if(all)all.checked=visibleTargets().length>0&&hs_every_selected();
}
function hs_every_selected(){return visibleTargets().every(function(h){return targetSel.has(h.target)})}
function selectAllTargets(on){
  targetSel.clear();
  if(on)visibleTargets().forEach(function(h){targetSel.add(h.target)});
  renderTargetsTable();
  var bar=$('targetBulkBar');
  if(bar){bar.style.display=targetSel.size?'':'none';if(targetSel.size)$('targetBulkInfo').textContent='已选 '+targetSel.size+' 个目标'}
}
function runTargetBulk(action){
  var targets=Array.from(targetSel);if(!targets.length)return;
  var apply=function(fn,msg){
    var n=0;S.targets.forEach(function(t){if(targets.indexOf(t.target)>=0){fn(t);n++}});
    if(!n){toast('没有匹配的目标','warn');return}
    saveTargets().then(function(){targetSel.clear();$('targetBulkBar').style.display='none';toast(msg.replace('{n}',n),'ok')})
      .catch(function(e){toast('操作失败: '+e.message,'err')});
  };
  if(action==='enable')apply(function(t){t.enabled=true},'已启用 {n} 个目标');
  else if(action==='disable')apply(function(t){t.enabled=false},'已停用 {n} 个目标');
  else if(action==='delete')askConfirm('批量删除目标','将删除选中的 '+targets.length+' 个监控目标，所有 Agent 停止探测，历史记录保留。',function(){
    S.targets=S.targets.filter(function(t){return targets.indexOf(t.target)<0});
    saveTargets().then(function(){targetSel.clear();$('targetBulkBar').style.display='none';toast('已删除 '+targets.length+' 个目标','ok')})
      .catch(function(e){toast('删除失败: '+e.message,'err')});
  });
}
function renderTargetsTable(){
  var hs=visibleTargets();
  if(!hs.length){$('targetBody').innerHTML='<tr><td colspan="9" class="empty"><div class="ic">🎯</div><div class="t">没有匹配的目标</div><div class="s">点击「新建目标」或从模板快速添加</div></td></tr>';return}
  $('targetBody').innerHTML=hs.map(function(h){
    var healthy=h.enabled&&h.nodes_down===0&&h.success_rate>=95;
    var st=h.enabled?(healthy?'<span class="badge ok"><i></i>可达</span>':'<span class="badge warn"><i></i>异常</span>'):'<span class="badge neutral">已停用</span>';
    var nodes=h.nodes_up+h.nodes_down+h.no_data;
    var rate=h.samples?one(h.success_rate)+'%':'—';
    var rc=h.samples?(h.success_rate>=95?'var(--success)':h.success_rate>=80?'var(--warning)':'var(--danger)'):'var(--text-3)';
    return '<tr'+(targetSel.has(h.target)?' style="background:var(--brand-soft)"':'')+'>'+
      '<td><input type="checkbox" class="target-pick t-check" value="'+esc(h.target)+'"'+(targetSel.has(h.target)?' checked':'')+' onchange="updateTargetPick(this)"></td>'+
      '<td class="name"><div style="cursor:pointer" onclick="showTargetDetail(\''+escJs(h.target)+'\')">'+esc(h.alias||h.target)+'</div><div class="card-sub mono" style="font-size:10px">'+esc(h.target)+'</div></td>'+
      '<td>'+targetTypeBadge(h.type)+'</td>'+
      '<td>'+(h.group?'<span class="badge brand">'+esc(h.group)+'</span>':'—')+'</td>'+
      '<td>'+st+' <span class="card-sub">'+h.nodes_up+'/'+nodes+'</span>'+(h.nodes_down?'<span class="card-sub" style="color:var(--danger)"> '+h.nodes_down+' 不可达</span>':'')+'</td>'+
      '<td class="mono" style="color:'+rc+';font-weight:700">'+rate+'</td>'+
      '<td class="mono">'+(h.avg_delay?one(h.avg_delay)+' / '+one(h.p95_delay)+' ms':'—')+'</td>'+
      '<td class="mono">'+h.samples+'</td>'+
      '<td><div style="display:flex;gap:5px;flex-wrap:wrap">'+
        '<label class="switch" title="启用/停用"><input type="checkbox" '+(h.enabled?'checked':'')+' onchange="toggleTarget(\''+escJs(h.target)+'\',this.checked)"><span class="track" style="width:30px;height:17px"><i style="top:2px;left:2px;width:11px;height:11px"></i></span></label>'+
        '<button class="btn btn-xs" onclick="editTarget(\''+escJs(h.target)+'\')">编辑</button>'+
        '<button class="btn btn-xs" onclick="showTargetDetail(\''+escJs(h.target)+'\')">趋势</button>'+
        '<button class="btn btn-xs btn-danger" onclick="deleteTarget(\''+escJs(h.target)+'\')">删除</button>'+
      '</div></td></tr>';
  }).join('');
}
/* JS 字符串字面量（位于 HTML 属性内）专用转义：
   & 必须最先替换，否则 &#39; 会在 HTML 属性解码后变成引号形成 XSS；
   双引号输出为 \&quot; —— HTML 解码后是 \" ，JS 里仍是转义引号。 */
function escJs(v){
  return String(v).replace(/&/g,'&amp;').replace(/\\/g,'\\\\').replace(/'/g,"\\'")
    .replace(/"/g,'\\&quot;').replace(/\r/g,'\\r').replace(/\n/g,'\\n');
}

function toggleTarget(target,on){
  var t=S.targets.filter(function(x){return x.target===target})[0];if(!t)return;
  t.enabled=on;saveTargets().then(function(){toast(on?'目标已启用':'目标已停用','ok')}).catch(function(e){toast('保存失败: '+e.message,'err')});
}
function deleteTarget(target){
  askConfirm('删除监控目标','删除后所有 Agent 将不再探测该目标，历史记录保留。',function(){
    S.targets=S.targets.filter(function(x){return x.target!==target});
    saveTargets().then(function(){toast('已删除','ok')}).catch(function(e){toast('删除失败: '+e.message,'err')});
  });
}
function editTarget(target){
  var t=S.targets.filter(function(x){return x.target===target})[0];if(!t)return;
  openTargetDialog(t);
}
function readTargetForm(){
  return {target:$('tAddr').value.trim(),alias:$('tAlias').value.trim(),group:$('tGroup').value.trim(),
    timeout:Math.min(30,Math.max(1,+$('tTimeout').value||2)),enabled:$('tEnabled').checked,
    type:guessTargetType($('tAddr').value),expect:Math.min(599,Math.max(0,+$('tExpect').value||0)),insecure:$('tInsecure').checked};
}
function refreshTargetTypePreview(){
  var addr=$('tAddr').value.trim(),ty=guessTargetType(addr),meta=TARGET_TYPE_META[ty]||['?','var(--text-3)',''];
  var b=$('tTypeBadge');if(!b)return;
  b.innerHTML='<span style="color:'+meta[1]+';font-weight:700">● '+meta[0]+'</span><span class="card-sub">'+(addr?meta[2]:'输入地址后自动识别探测类型')+'</span>';
  var http=$('tHttpOpts');if(http)http.style.display=(ty==='http'||ty==='https')?'':'none';
}
// 对话框内直接探测：用当前表单值调面板端测试接口
function testTargetDraft(){
  var f=readTargetForm();
  if(!f.target){$('tTestResult').innerHTML='<span style="color:var(--warning)">请先填写目标地址</span>';return}
  $('tTestResult').textContent='探测中…';
  postJSON('/api/settings/targets/test',{target:f.target,type:f.type,alias:f.alias,group:f.group,timeout:Math.min(10,Math.max(1,f.timeout)),expect:f.expect,insecure:f.insecure,enabled:true})
    .then(checkOK).then(function(d){
      if(d.ok)$('tTestResult').innerHTML='<span style="color:var(--success);font-weight:700">✓ 可达 · '+one(d.delay_ms)+' ms</span><span class="card-sub">'+esc(d.detail||'')+'</span>';
      else $('tTestResult').innerHTML='<span style="color:var(--danger);font-weight:700">✕ 不可达</span><span class="card-sub">'+esc(d.detail||'')+'</span>';
    }).catch(function(e){$('tTestResult').innerHTML='<span style="color:var(--danger)">'+esc(e.message||'测试请求失败')+'</span>'});
}
function openTargetDialog(existing){
  var t=existing||{target:'',alias:'',group:'',timeout:2,enabled:true,expect:0,insecure:false};
  var tmpl='<div style="max-height:132px;overflow:auto;border:1px solid var(--border);border-radius:8px;margin-top:8px">'+
    TARGET_TEMPLATES.map(function(x,i){return '<div class="cmd-item" onclick="applyTemplate('+i+')"><span class="ic">'+(guessTargetType(x.target)==='icmp'?'🟢':guessTargetType(x.target)==='tcp'?'🔵':'🟣')+'</span><span class="t">'+esc(x.alias)+' <span class="card-sub">'+esc(x.target)+'</span></span></div>'}).join('')+'</div>';
  var body='<div class="field"><label>目标地址</label><input class="input" id="tAddr" value="'+esc(t.target)+'" oninput="refreshTargetTypePreview()" placeholder="8.8.8.8 · 1.1.1.1:53 · https://example.com"><div class="field-hint" id="tTypeBadge" style="display:flex;align-items:center;gap:8px"></div></div>'+
    '<div class="field"><label>别名 <span class="card-sub">可选，便于在图表与列表中识别</span></label><input class="input" id="tAlias" value="'+esc(t.alias||'')+'" placeholder="例如 阿里 DNS"></div>'+
    '<div class="field"><label>分组 <span class="card-sub">可选，输入时自动补全已有分组</span></label><input class="input" id="tGroup" value="'+esc(t.group||'')+'" list="targetGroupList" placeholder="例如 公网 DNS"><datalist id="targetGroupList">'+S.targets.filter(function(x){return x.group}).map(function(x){return '<option value="'+esc(x.group)+'">'}).join('')+'</datalist></div>'+
    '<div class="field-row"><div class="field-row-main">超时时间<small>单次探测的最长等待（1~30 秒）</small></div><div class="field-row-ctl"><input class="input" id="tTimeout" type="number" min="1" max="30" value="'+(t.timeout||2)+'" oninput="refreshTargetTypePreview()" style="width:80px"><span class="field-unit">秒</span></div></div>'+
    '<div id="tHttpOpts" style="display:none">'+
    '<div class="field-row"><div class="field-row-main">期望状态码<small>0 = 接受任意 2xx / 3xx</small></div><div class="field-row-ctl"><input class="input" id="tExpect" type="number" min="0" max="599" value="'+(t.expect||0)+'" style="width:80px"><span class="field-unit">HTTP</span></div></div>'+
    '<div class="field-row"><div class="field-row-main">跳过 TLS 证书校验<small>自签名证书的内部站点需要开启</small></div><div class="field-row-ctl"><label class="switch"><input type="checkbox" id="tInsecure" '+(t.insecure?'checked':'')+'><span class="track"></span></label></div></div>'+
    '</div>'+
    '<div class="field-row"><div class="field-row-main">启用探测<small>停用后所有 Agent 不再探测该目标，历史保留</small></div><div class="field-row-ctl"><label class="switch"><input type="checkbox" id="tEnabled" '+(t.enabled?'checked':'')+'><span class="track"></span></label></div></div>'+
    '<div class="field"><label>连通性测试 <span class="card-sub">由面板直接探测一次，Agent 实际结果可能略有差异</span></label>'+
    '<div style="display:flex;gap:8px;align-items:center"><button type="button" class="btn btn-sm" onclick="testTargetDraft()">⚡ 测试</button><span id="tTestResult" class="card-sub" style="flex:1"></span></div></div>'+
    '<div class="section-title">常用模板</div>'+tmpl;
  askConfirm(existing?'编辑监控目标':'新建监控目标',body,function(){
    var f=readTargetForm();
    if(!f.target){toast('请填写目标地址','warn');return false}
    var dup=S.targets.filter(function(x){return x.target===f.target&&x.target!==t.target})[0];
    if(dup){toast('该目标已存在（'+(dup.alias||dup.target)+'）','warn');return false}
    // 编辑保留原启用状态由对话框开关决定，不再强制 true（修复编辑误启用 bug）
    if(existing){var i=S.targets.indexOf(existing);S.targets[i]=f}else{S.targets.push(f)}
    saveTargets().then(function(){toast('目标已保存','ok')}).catch(function(e){toast('保存失败: '+e.message,'err')});
  },true,existing?'保存':'添加');
  refreshTargetTypePreview();
}
function applyTemplate(i){
  var x=TARGET_TEMPLATES[i];$('tAddr').value=x.target;$('tAlias').value=x.alias;$('tGroup').value=x.group;
  var ty=guessTargetType(x.target);
  var ex=$('tExpect');if(ex)ex.value=0;
  var ins=$('tInsecure');if(ins)ins.checked=false;
  refreshTargetTypePreview();
}

function showTargetDetail(target){
  targetState.detail=target;targetState.hours=24;
  $('targetDetailCard').style.display='';
  var h=targetState.health.filter(function(x){return x.target===target})[0]||{};
  $('targetDetailTitle').textContent='📈 '+(h.alias||target);
  var box=$('targetDetailStats');
  if(box)box.innerHTML=[
    ['探测类型',(TARGET_TYPE_META[h.type]||[h.type||'—'])[0],'var(--brand)'],
    ['节点覆盖',h.nodes_up+'/'+(h.nodes_up+h.nodes_down+h.no_data),'var(--info)'],
    ['成功率(24h)',h.samples?one(h.success_rate)+'%':'—',h.samples&&h.success_rate<95?'var(--danger)':'var(--success)'],
    ['平均延迟',h.avg_delay?one(h.avg_delay)+' ms':'—','var(--text)'],
    ['P95 延迟',h.p95_delay?one(h.p95_delay)+' ms':'—','var(--text)'],
    ['采样数',h.samples||0,'var(--text-3)']
  ].map(function(x){return '<div class="stat"><div class="k">'+x[0]+'</div><div class="v" style="color:'+x[2]+'">'+x[1]+'</div></div>'}).join('');
  $$('#targetRange button').forEach(function(b){b.classList.toggle('on',b.getAttribute('data-h')==='24')});
  loadTargetHistory();
}
function loadTargetHistory(){
  if(!targetState.detail)return;
  fetch('/api/settings/targets/history?target='+encodeURIComponent(targetState.detail)+'&hours='+targetState.hours).then(function(r){return r.json()}).then(function(d){
    var items=d.items||[];
    var dark=document.documentElement.getAttribute('data-theme')==='dark';
    var labels=items.map(function(x){return x.time});
    if(!items.length){toast('该时间范围内暂无采样','warn');return}
    var opt=chartOpt(dark);opt.scales.y.max=undefined;
    ['chartTargetDelay','chartTargetRate'].forEach(function(id){if(S.charts[id])S.charts[id].destroy()});
    S.charts.chartTargetDelay=new Chart($('chartTargetDelay').getContext('2d'),{type:'line',data:{labels:labels,datasets:[
      {label:'平均',data:items.map(function(x){return x.avg}),borderColor:'#2563eb',borderWidth:2,pointRadius:0,tension:.35},
      {label:'P95',data:items.map(function(x){return x.p95}),borderColor:'#d97706',borderWidth:2,pointRadius:0,tension:.35}
    ]},options:opt});
    var opt2=chartOpt(dark,100);
    S.charts.chartTargetRate=new Chart($('chartTargetRate').getContext('2d'),{type:'line',data:{labels:labels,datasets:[
      {label:'成功率 %',data:items.map(function(x){return x.rate}),borderColor:'#059669',borderWidth:2,pointRadius:0,tension:.35,fill:true,backgroundColor:'rgba(5,150,105,.08)'}
    ]},options:opt2});
  }).catch(function(){});
}
function saveIntervals(){
  var hb=+$('cfgHeartbeat').value,pg=+$('cfgPing').value;
  post('/api/settings/agent_interval',{heartbeat_sec:hb,ping_sec:pg}).then(check)
    .then(function(){toast('采集频率已保存，下个心跳生效','ok')}).catch(function(e){toast(e.message,'err')});
}
function exportTargets(){
  var rows=[['目标','别名','类型','分组','超时','启用']].concat(S.targets.map(function(t){return [t.target,t.alias||'',t.type||'',t.group||'',t.timeout||2,t.enabled?'是':'否']}));
  var csv='\uFEFF'+rows.map(function(r){return r.map(function(c){return '"'+String(c).replace(/"/g,'""')+'"'}).join(',')}).join('\n');
  var a=document.createElement('a');a.href=URL.createObjectURL(new Blob([csv],{type:'text/csv;charset=utf-8'}));a.download='monitor-targets.csv';a.click();URL.revokeObjectURL(a.href);
  toast('已导出','ok');
}
/* 支持引号包裹与转义双引号的 CSV 单行解析（手写 split(',') 会在含逗号的别名上错位） */
function parseCSVLine(line){
  var out=[],cur='',quoted=false;
  for(var i=0;i<line.length;i++){
    var ch=line[i];
    if(quoted){
      if(ch==='"'){if(line[i+1]==='"'){cur+='"';i++}else quoted=false}
      else cur+=ch;
    }else if(ch==='"')quoted=true;
    else if(ch===','){out.push(cur.trim());cur=''}
    else cur+=ch;
  }
  out.push(cur.trim());return out;
}
function importTargets(){
  var inp=document.createElement('input');inp.type='file';inp.accept='.csv,.txt';
  inp.onchange=function(){
    var f=inp.files[0];if(!f)return;
    var r=new FileReader();r.onload=function(){
      var lines=String(r.result).replace(/^\uFEFF/,'').split(/\r?\n/).filter(Boolean);
      var added=0;
      lines.forEach(function(line,i){
        var parts=parseCSVLine(line);
        var addr=i===0&&parts[0]==='目标'?null:parts[0];
        if(!addr||S.targets.some(function(t){return t.target===addr}))return;
        // 保留导出文件中的类型与启用状态；缺失/非法时用 guessTargetType 兜底
        var typ=parts[2]||guessTargetType(addr);
        if(['icmp','tcp','http','https'].indexOf(typ)<0)typ=guessTargetType(addr);
        S.targets.push({target:addr,alias:parts[1]||'',group:parts[3]||'',
          timeout:Math.min(30,Math.max(1,+parts[4]||2)),
          enabled:parts[5]?parts[5]!=='否':true,type:typ});added++;
      });
      if(added){saveTargets().then(function(){toast('导入 '+added+' 个目标','ok')}).catch(function(e){toast('导入失败: '+e.message,'err')})}else toast('没有新增目标','warn');
    };r.readAsText(f);
  };inp.click();
}

/* ---------- 真实历史聚合 ---------- */
function loadOverviewHistory(){
  var sel=$('rangeSelect'),m=sel?+sel.value:60;
  fetch('/api/history/overview?minutes='+m).then(function(r){return r.json()}).then(function(d){
    var items=d.items||[];
    if(!items.length){toast('该时间范围内暂无历史数据','warn');return}
    var dark=document.documentElement.getAttribute('data-theme')==='dark';
    var labels=items.map(function(x){return x.time});
    var mk=function(label,key,color,fill){return {label:label,data:items.map(function(x){return x[key]}),borderColor:color,borderWidth:2,pointRadius:0,pointHoverRadius:3,tension:.35,fill:!!fill,backgroundColor:color+'18'}};
    if(S.charts.res)S.charts.res.destroy();
    S.charts.res=new Chart($('chartResources').getContext('2d'),{type:'line',data:{labels:labels,datasets:[mk('CPU %','cpu','#2563eb'),mk('内存 %','mem','#7c3aed'),mk('磁盘 %','disk','#d97706')]},options:chartOpt(dark,100)});
    $('trendUpdated').textContent=items.length+' 个采样点 · 来自数据库';
    // 分析页三张图也用真实历史
    [['chartCpu','cpu','#2563eb','CPU %'],['chartMem','mem','#7c3aed','内存 %'],['chartDisk','disk','#d97706','磁盘 %']].forEach(function(c){
      if(S.charts[c[0]])S.charts[c[0]].destroy();
      S.charts[c[0]]=new Chart($(c[0]).getContext('2d'),{type:'line',data:{labels:labels,datasets:[mk(c[3],c[1],c[2],true)]},options:chartOpt(dark,100)});
    });
    if(S.charts.chartPing)S.charts.chartPing.destroy();
    S.charts.chartPing=new Chart($('chartPing').getContext('2d'),{type:'line',data:{labels:labels,datasets:[mk('延迟 ms','ping','#059669',true)]},options:chartOpt(dark)});
  }).catch(function(){});
}

/* ---------- SLA ---------- */
/* 方格图展开状态缓存：loadSLA 每次重建表格，刷新/切页后需原样恢复 */
var slaState={};
function loadSLA(inAnalytics){
  // 重建前先把展开状态、时间范围与已加载的方格 HTML 存下来
  $$('.sla-grid-tr').forEach(function(tr){
    var id=tr.id.replace(/^slaGrid-/,'');
    var box=$('slaGridBody-'+id);
    slaState[id]={open:tr.style.display!=='none',hours:+tr.dataset.hours||24,html:box?box.innerHTML:'',legend:($('slaLegend-'+id)||{}).textContent||''};
  });
  fetch('/api/sla').then(function(r){return r.json()}).then(function(d){
    var h24=d.h24||{},h168=d.h168||{},h720=d.h720||{};
    var cards=[
      ['最近 24 小时',h24.overall||0,'var(--success)'],['最近 7 天',h168.overall||0,'var(--info)'],['最近 30 天',h720.overall||0,'var(--purple)']
    ];
    var html=cards.map(function(x){return '<div class="stat"><div class="k">'+x[0]+'</div><div class="v" style="color:'+x[2]+'">'+one(x[1])+'%</div><div class="s"><span style="display:inline-block;width:60px;height:4px;background:var(--surface-3);border-radius:99px;vertical-align:middle"><i style="display:block;height:100%;width:'+Math.min(100,x[1])+'%;background:'+x[2]+';border-radius:99px"></i></span></div></div>'}).join('');
    $('slaStats').innerHTML=html;
    var a=$('analyticsSla');if(a){a.style.display='';a.innerHTML=html}
    var ns=(h24.nodes||[]).slice().sort(function(x,y){return x.sla-y.sla});
    // 每个节点行后跟一条隐藏的方格图行：点击节点展开
    $('slaBody').innerHTML=ns.length?ns.map(function(n){
      var v=one(n.sla),c=v>=99?'var(--success)':v>=95?'var(--warning)':'var(--danger)';
      var id=esc(n.agent_id);
      return '<tr class="sla-node-row" data-agent="'+id+'" title="点击查看在线状态明细" onclick="slaToggle(\''+escJs(n.agent_id)+'\')">'+
        '<td class="name">'+esc(n.name||n.agent_id)+'<span class="sla-caret" id="slaCaret-'+id+'">▸</span></td>'+
        '<td class="mono" style="color:'+c+';font-weight:700">'+v+'%</td><td class="mono">'+one((h168.nodes||[]).filter(function(x){return x.agent_id===n.agent_id})[0]?.sla||0)+'%</td><td class="mono">'+one((h720.nodes||[]).filter(function(x){return x.agent_id===n.agent_id})[0]?.sla||0)+'%</td><td class="mono">'+(n.samples||0)+'</td></tr>'+
        '<tr class="sla-grid-tr" id="slaGrid-'+id+'" style="display:none"><td colspan="5"><div class="sla-grid-wrap">'+
          '<div class="sla-grid-head"><div class="seg sla-seg">'+
            '<button data-h="24" class="on" onclick="event.stopPropagation();slaGridHours(\''+escJs(n.agent_id)+'\',24)">24 小时</button>'+
            '<button data-h="168" onclick="event.stopPropagation();slaGridHours(\''+escJs(n.agent_id)+'\',168)">7 天</button>'+
            '<button data-h="720" onclick="event.stopPropagation();slaGridHours(\''+escJs(n.agent_id)+'\',720)">30 天</button>'+
          '</div><span style="flex:1"></span><span class="sla-legend" id="slaLegend-'+id+'"></span></div>'+
          '<div class="sla-grid" id="slaGridBody-'+id+'"></div>'+
        '</div></td></tr>';
    }).join(''):'<tr><td colspan="5" class="empty">暂无采样数据（每分钟采样一次，运行一段时间后可见）</td></tr>';
    // 恢复此前展开的方格图（沿用缓存 HTML，不再重复请求）
    Object.keys(slaState).forEach(function(id){
      var st=slaState[id],tr=$('slaGrid-'+id);
      if(!st.open||!tr)return;
      tr.style.display='';tr.dataset.loaded='1';tr.dataset.hours=st.hours;
      var caret=$('slaCaret-'+id);if(caret)caret.textContent='▾';
      var box=$('slaGridBody-'+id);if(box)box.innerHTML=st.html||'<span class="card-sub">加载中…</span>';
      var legend=$('slaLegend-'+id);if(legend)legend.textContent=st.legend;
      $$('.sla-seg button',tr).forEach(function(b){b.classList.toggle('on',+b.getAttribute('data-h')===st.hours)});
    });
  }).catch(function(){});
}
/* 点击节点行：展开 / 收起在线状态方格图（首次展开才加载数据） */
function slaToggle(id){
  var tr=$('slaGrid-'+id);if(!tr)return;
  var open=tr.style.display!=='none';
  tr.style.display=open?'none':'';
  var caret=$('slaCaret-'+id);if(caret)caret.textContent=open?'▸':'▾';
  if(!slaState[id])slaState[id]={open:false,hours:24,html:'',legend:''};
  slaState[id].open=!open;
  if(!open&&!tr.dataset.loaded){tr.dataset.loaded='1';loadSlaGrid(id)}
}
/* 切换方格图时间范围：24h / 7d / 30d */
function slaGridHours(id,h){
  var tr=$('slaGrid-'+id);if(!tr)return;
  // esc() 是 HTML 转义，不能当 CSS 选择器用（agent_id 含 # . : 空格时会抛异常）
  $$('.sla-seg button',tr).forEach(function(b){b.classList.toggle('on',+b.getAttribute('data-h')===h)});
  loadSlaGrid(id,h);
}
function loadSlaGrid(id,h){
  var tr=$('slaGrid-'+id);if(!tr)return;
  if(!h)h=+tr.dataset.hours||24;
  tr.dataset.hours=h;
  var box=$('slaGridBody-'+id),legend=$('slaLegend-'+id);
  if(box)box.innerHTML='<span class="card-sub">加载中…</span>';
  fetch('/api/sla/uptime?agent_id='+encodeURIComponent(id)+'&hours='+h).then(function(r){return r.json()}).then(function(d){
    var txt='每格 '+(d.bucket_minutes||0)+' 分钟 · 🟩 正常 🟥 异常 ⬜ 无数据';
    if(legend)legend.textContent=txt;
    var content=(d.buckets||[]).map(function(b){
      var cls=b.state==='up'?'up-cell':b.state==='down'?'down-cell':'nodata-cell';
      var tip=b.time+' 起 '+(d.bucket_minutes||0)+' 分钟'+(b.state==='nodata'?' · 无采样数据':' · 可用率 '+b.ratio+'%（'+b.online+'/'+b.total+' 采样）');
      return '<span class="'+cls+'" title="'+esc(tip)+'"></span>';
    }).join('')||'<span class="card-sub">暂无采样数据</span>';
    if(box)box.innerHTML=content;
    if(!slaState[id])slaState[id]={open:true,hours:h,html:'',legend:''};
    slaState[id].html=content;slaState[id].legend=txt;slaState[id].hours=h;
  }).catch(function(){if(box)box.innerHTML='<span class="card-sub">加载失败</span>'});
}

/* ---------- 命令面板 ---------- */
function openCmd(){
  $('cmdOverlay').classList.add('open');$('cmdInput').value='';S.cmdIndex=0;renderCmd('');setTimeout(function(){$('cmdInput').focus()},30);
}
function closeCmd(){$('cmdOverlay').classList.remove('open')}
function renderCmd(q){
  q=q.toLowerCase().trim();var items=[];
  var cmds=[
    {g:'导航',ic:'📊',t:'前往概览',act:function(){navigate('dashboard')}},
    // 访客只保留白名单入口；管理员可看全部导航
    (CFG.isAdmin||CFG.guestNodes)?{g:'导航',ic:'🖥️',t:'前往节点管理',act:function(){navigate('nodes')}}:null,
    {g:'导航',ic:'📈',t:'前往性能分析',act:function(){navigate('analytics')}},
    CFG.isAdmin?{g:'导航',ic:'🚨',t:'前往告警中心',act:function(){navigate('alerts')}}:null,
    CFG.isAdmin?{g:'导航',ic:'🕘',t:'前往事件流',act:function(){navigate('events')}}:null,
    CFG.isAdmin?{g:'导航',ic:'🩺',t:'前往健康诊断',act:function(){navigate('diagnostics')}}:null,
    CFG.isAdmin?{g:'导航',ic:'⚙️',t:'前往系统设置',act:function(){navigate('settings')}}:null,
    {g:'操作',ic:'🔄',t:'立即刷新数据',act:function(){loadStats();loadOverview()}},
    {g:'操作',ic:'🌓',t:'切换明暗主题',act:toggleTheme},
    CFG.isAdmin?{g:'操作',ic:'🩺',t:'运行健康诊断',act:function(){navigate('diagnostics');loadDiag(true)}}:null
  ];
  cmds.forEach(function(c){if(!c)return;if(!q||c.t.toLowerCase().indexOf(q)>=0)items.push(c)});
  if(CFG.isAdmin||CFG.guestNodes)Object.keys(S.nodes).forEach(function(id){
    var s=S.nodes[id],hay=(s.name||'')+' '+id+' '+(CFG.isAdmin?(s.ip||''):'')+' '+(s.group||'');
    if(!q||hay.toLowerCase().indexOf(q)>=0)items.push({g:'节点',ic:flag(s.country_code),t:(s.name||id),sub:id+(s.group?' · '+s.group:''),act:function(){navigate('nodes');setTimeout(function(){openDetail(id)},100)}});
  });
  S.cmdItems=items.slice(0,30);S.cmdIndex=0;
  var html='',lastG='';
  S.cmdItems.forEach(function(it,i){
    if(it.g!==lastG){html+='<div class="cmd-group">'+it.g+'</div>';lastG=it.g}
    html+='<div class="cmd-item'+(i===S.cmdIndex?' sel':'')+'" data-i="'+i+'"><span class="ic">'+it.ic+'</span><span class="t">'+esc(it.t)+'</span>'+(it.sub?'<span class="sub">'+esc(it.sub)+'</span>':'')+'</div>';
  });
  $('cmdResults').innerHTML=html||'<div class="cmd-group">无匹配结果</div>';
}
function runCmd(i){var it=S.cmdItems[i];if(!it)return;closeCmd();it.act()}
function cmdMove(d){if(!S.cmdItems.length)return;S.cmdIndex=(S.cmdIndex+d+S.cmdItems.length)%S.cmdItems.length;$$('.cmd-item').forEach(function(el,i){el.classList.toggle('sel',i===S.cmdIndex)});var sel=$('.cmd-item.sel');if(sel)sel.scrollIntoView({block:'nearest'})}

/* ---------- 确认框 ---------- */
var confirmCb=null;
function askConfirm(title,text,cb,html,okText){
  $('confirmTitle').textContent=title;
  if(html)$('confirmText').innerHTML=text;else $('confirmText').textContent=text;
  confirmCb=cb;
  $('confirmOk').textContent=okText||'确定';
  $('confirmOverlay').classList.add('open');
}
function closeConfirm(){
  $('confirmOverlay').classList.remove('open');confirmCb=null;
  $('confirmOk').textContent='确定';
}


/* ============================================================
   系统设置：所有面板由 JS 渲染，按需加载
   ============================================================ */
var PANEL_NAMES={overview:'运行概览',nodes:'节点管理',targets:'监控目标',alert:'告警设置',update:'版本更新',install:'接入节点',data:'数据管理',appearance:'外观设置',account:'账号安全',audit:'操作日志'};
var panelLoaded={};
function goPanel(p){navigate('settings',p)}
function renderSettings(){
  var nav=$('settingsNav');
  if(!nav.dataset.ready){nav.addEventListener('click',function(e){var b=e.target.closest('button[data-panel]');if(!b)return;switchPanel(b.getAttribute('data-panel'))});nav.dataset.ready='1'}
  var box=$('settingsPanels');
  if(box.dataset.ready)return;
  box.innerHTML=[
    panelHTML('overview','📊 运行概览','面板与节点整体健康度','<div class="stat-row" id="sysStats"></div><div class="section-title">面板运行环境 <button class="btn btn-xs" onclick="loadSystemInfo()">刷新</button></div><div class="kv" id="sysKv"></div>'),
    panelHTML('nodes','🖥️ 节点管理','重命名 / 分组 / 静音 / 维护 / 删除','<div class="stat-row" id="nmStats"></div><div class="toolbar"><div class="search-field"><svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><circle cx="11" cy="11" r="7"/><path d="M20 20l-4-4"/></svg><input type="text" id="nmSearch" placeholder="搜索节点 / ID / IP / 分组…" autocomplete="new-password" spellcheck="false"></div><div class="seg" id="nmFilter"><button class="on" data-f="all">全部</button><button data-f="online">在线</button><button data-f="offline">离线</button><button data-f="maintenance">维护中</button></div></div><div class="card"><div class="card-body"><div class="field-row"><div class="field-row-main">游客可见节点页<small>退出登录后是否显示"节点"导航与节点列表；IP 地址始终对游客脱敏，与该开关无关</small></div><div class="field-row-ctl"><label class="switch"><input type="checkbox" id="guestNodesToggle" onchange="saveGuestNodes(this.checked)"><span class="track"></span></label></div></div></div></div><div class="section-title" style="margin-top:16px">🗂️ 分组管理 <span class="card-sub">重命名会同步到组内所有节点，删除分组会把节点移出</span></div><div class="card"><div class="card-body" style="padding:6px 14px" id="groupMgrBody"></div></div><datalist id="groupList"></datalist><div class="hint-box">点击「编辑」修改名称与分组；分组列下拉直接选择，下拉末尾选「＋ 新建分组…」可就地建组并分配。删除节点后，仍在线的 Agent 会收到停止指令并自动清理自身。</div><div class="table-wrap"><table class="data"><thead><tr><th>节点</th><th>状态</th><th>IP 地址</th><th>分组</th><th>标记</th><th style="min-width:300px">操作</th></tr></thead><tbody id="settingsNodeBody"></tbody></table></div>'),
    panelHTML('alert','🔔 告警设置','规则决定何时报，通道决定报到哪',alertPanelHTML()),
    panelHTML('update','🔄 版本更新','面板自更新与客户端批量更新',updatePanelHTML()),
    panelHTML('install','➕ 接入节点','面板地址 / Token / 安装命令',installPanelHTML()),
    panelHTML('data','🗄️ 数据管理','保留策略 / 导出 / 备份',dataPanelHTML()),
    panelHTML('appearance','🎨 外观设置','主题背景与卡片样式',appearancePanelHTML()),
    panelHTML('account','🔐 账号安全','密码 / 用户名 / 登录保护',accountPanelHTML()),
    panelHTML('audit','📜 操作日志','谁、什么时候、改了什么',auditPanelHTML())
  ].join('');
  box.dataset.ready='1';
}
function panelHTML(id,title,desc,body){return '<div class="settings-panel" id="panel-'+id+'"><div class="page-head" style="margin-bottom:14px"><div><h2 style="margin:0;font-size:15px;font-weight:800">'+title+'</h2><p class="page-desc">'+desc+'</p></div></div>'+body+'</div>'}
function switchPanel(p,force){
  S.panel=p;
  $$('.settings-panel').forEach(function(el){el.classList.toggle('on',el.id==='panel-'+p)});
  $$('#settingsNav button').forEach(function(b){b.classList.toggle('on',b.getAttribute('data-panel')===p)});
  if(!force&&location.hash!=='#/settings')history.pushState(null,'','#/settings');
  loadPanel(p,force);
}
function loadPanel(p,force){
  if(!force&&panelLoaded[p])return;
  panelLoaded[p]=1;
  if(p==='overview')loadSystemInfo();
  if(p==='nodes'){renderSettingsNodes();renderGroupMgr()}
  if(p==='alert'){loadAlertRules();loadAlertHistory()}
  if(p==='update'){checkUpdate(true);loadUpdateInfo()}
  if(p==='install')refreshInstallInfo();
  if(p==='data')loadDataStats();
  if(p==='appearance')syncAppearance();
  if(p==='account')loadSecurity();
  if(p==='audit')loadAudit(1);
}

/* ---------- 运行概览 ---------- */
function loadSystemInfo(){
  fetch('/api/settings/system/info').then(function(r){return r.json()}).then(function(d){
    $('sysStats').innerHTML=[['节点总数',d.node_total,'var(--brand)','在线 '+(d.node_online||0)],
      ['待更新',d.node_pending,'var(--warning)','已下发指令'],
      ['面板运行',fmtDur(d.uptime_sec),'var(--info)','启动于 '+(d.started_at||'').replace('T',' ').slice(0,16)],
      ['内存占用',fmtBytes(d.mem_alloc),'var(--purple)','GC '+d.num_gc+' · '+d.goroutines+' 协程'],
      ['数据库',fmtBytes(d.db_size),'var(--success)',(d.history_rows||0).toLocaleString()+' 条历史'],
      ['告警记录',d.alert_rows,'var(--danger)','保留 '+(d.alert_keep_days||30)+' 天']]
      .map(function(x){return '<div class="stat"><div class="k">'+x[0]+'</div><div class="v" style="color:'+x[2]+'">'+x[1]+'</div><div class="s">'+x[3]+'</div></div>'}).join('');
    var kv=[['CPU 型号',esc(d.cpu_model||'—')+' <span class="card-sub">'+(d.cpu_cores||0)+' 核</span>'],['内存容量',fmtBytes(d.mem_total)],['磁盘容量',fmtBytes(d.disk_total)+' <span class="card-sub">'+esc(d.disk_path||'')+'</span>'],
      ['主机名',esc(d.hostname||'—')],['系统版本',esc(d.os_name||'—')],['内核',esc(d.kernel||'—')],
      ['版本 / 提交',esc(d.version||'dev')+' / '+esc(d.commit||'—')],['构建时间',esc(d.build_time||'—')],
      ['Go 版本',esc(d.go_version||'')],['运行平台',esc(d.platform||'')],['数据库路径',esc(d.db_path||'')],
      ['监控历史',(d.history_rows||0).toLocaleString()+' 条（保留 '+(d.history_keep||24)+'h）'],
      ['操作日志',(d.audit_rows||0).toLocaleString()+' 条（保留 '+(d.audit_keep_days||90)+'d）'],
      ['管理员账号',d.admin_count||0],['已删除节点',d.node_denied||0]];
    $('sysKv').innerHTML=kv.map(function(r){return '<div class="k">'+r[0]+'</div><div class="v">'+r[1]+'</div>'}).join('');
    if(d.online_window>0){onlineWindowSec=d.online_window;if(S.view==='nodes')renderNodes()}
  }).catch(function(){});
}

/* ---------- 节点管理 ---------- */
/* 分组管理：创建 / 统计 / 重命名 / 删除（后端 /api/settings/groups 系列接口） */
function renderGroupMgr(){
  var box=$('groupMgrBody');if(!box)return;
  fetch('/api/settings/groups').then(function(r){return r.json()}).then(function(gs){
    syncGroupList(gs);
    // datalist 自动补全：批量操作共用
    var dl=$('groupList');if(dl)dl.innerHTML=gs.map(function(g){return '<option value="'+esc(g.name)+'">'}).join('');
    if(!box.dataset.ready){
      box.dataset.ready='1';
      box.innerHTML='<div class="field-row" style="border-bottom:1px solid var(--border);padding-bottom:10px;margin-bottom:4px">'+
        '<div class="field-row-main"><b>创建分组</b><small>空分组会保留在列表中，可先建组再分配节点</small></div>'+
        '<div class="field-row-ctl"><input class="input" id="newGroupName" style="width:130px;height:28px" maxlength="32" placeholder="新分组名称" onkeydown="if(event.key===\'Enter\')createGroup()">'+
        '<button class="btn btn-xs btn-primary" onclick="createGroup()">＋ 添加</button></div></div>'+
        '<div id="groupListBody"></div>';
    }
    var lb=$('groupListBody');if(!lb)return;
    lb.innerHTML=gs.length?gs.map(function(g){
      var cnt=g.count+' 个节点 · '+g.online+' 在线'+(g.count===0?' · 空分组':'');
      return '<div class="field-row"><div class="field-row-main"><b>'+esc(g.name)+'</b>'+
        '<small>'+cnt+'</small></div>'+
        '<div class="field-row-ctl">'+
        '<button class="btn btn-xs" onclick="renameGroup(\''+escJs(g.name)+'\')">重命名</button>'+
        '<button class="btn btn-xs btn-danger" onclick="deleteGroup(\''+escJs(g.name)+'\')">删除分组</button>'+
        '</div></div>';
    }).join(''):'<div class="empty" style="padding:14px"><div class="t">暂无分组</div><div class="s">在上方创建，或在节点列表 / 批量操作中填写分组</div></div>';
    applyGroupOptions();
  }).catch(function(){box.innerHTML='<div class="empty" style="padding:14px"><div class="t">加载失败</div></div>'});
}
function createGroup(){
  var inp=$('newGroupName');if(!inp)return;
  var name=inp.value.trim();
  if(!name){toast('请填写分组名称','warn');return}
  post('/api/settings/groups/create',{name:name}).then(check).then(function(){
    toast('分组「'+name+'」已创建','ok');inp.value='';
    panelLoaded.nodes=0;loadStats().then(function(){renderGroupMgr();renderSettingsNodes()});
  }).catch(function(e){toast(e.message||'创建失败','err')});
}
/* 分组下拉选项：节点表格行内 select 与编辑对话框共用；withNew 时末尾附「＋ 新建分组…」 */
function groupOptions(cur,withNew){
  var names=S.groupInfos.map(function(g){return g.name});
  if(cur&&names.indexOf(cur)<0)names.push(cur);
  names.sort();
  return '<option value=""'+(cur?'':' selected')+'>未分组</option>'+
    names.map(function(g){return '<option value="'+esc(g)+'"'+(cur===g?' selected':'')+'>'+esc(g)+'</option>'}).join('')+
    (withNew?'<option value="__new__">＋ 新建分组…</option>':'');
}
/* 分组列表变化后，就地刷新表格里所有分组下拉（保留当前选中值） */
function applyGroupOptions(){
  Object.keys(S.nodes).forEach(function(id){
    var sel=$('pg-'+id);if(!sel)return;
    var cur=S.nodes[id].group||'';
    sel.innerHTML=groupOptions(cur,true);
  });
}
function renameGroup(old){
  var nv=prompt('将分组「'+old+'」重命名为：',old);if(nv===null)return;
  nv=nv.trim();if(!nv||nv===old){toast('名称未变化','warn');return}
  post('/api/settings/groups/rename',{old:old,new:nv}).then(checkOK).then(function(r){
    toast('已重命名，影响 '+r.count+' 个节点','ok');
    if(S.group===old)S.group=nv;
    panelLoaded.nodes=0;loadStats().then(function(){renderSettingsNodes();renderGroupMgr()});
  }).catch(function(e){toast(e.message||'重命名失败','err')});
}
function deleteGroup(name){
  askConfirm('删除分组','将分组「'+name+'」解散：组内节点不会被删除，只会移出分组。',function(){
    post('/api/settings/groups/delete',{name:name}).then(checkOK).then(function(r){
      toast('已解散分组，移出 '+r.count+' 个节点','ok');
      if(S.group===name)S.group='';
      panelLoaded.nodes=0;loadStats().then(function(){renderSettingsNodes();renderGroupMgr()});
    }).catch(function(e){toast(e.message||'操作失败','err')});
  });
}
function renderSettingsNodes(){
  // 设置面板是按需注入的；批量操作等场景在未打开设置页时也会调用这里
  if(!$('settingsNodeBody'))return;
  var gt=$('guestNodesToggle');if(gt)gt.checked=!!CFG.guestNodes;
  bindNmControls();
  renderNmStats();
  var ids=Object.keys(S.nodes).sort(function(a,b){return (S.nodes[b].install_time||0)-(S.nodes[a].install_time||0)}).filter(nmMatches);
  $('settingsNodeBody').innerHTML=ids.length?ids.map(function(id){
    var s=S.nodes[id],on=online(s);
    var seen=on?'刚刚':'最后心跳 '+relSeen(s);
    return '<tr><td class="name">'+osIcon(s.os)+' '+esc(s.name||id)+'<div class="card-sub" style="font-family:var(--mono);font-size:10px">'+esc(id)+' · '+esc(s.os||'?')+' '+esc(s.arch||'?')+(s.version?' · v'+esc(s.version):'')+'</div></td>'+
      '<td>'+statusBadge(on)+'<div class="card-sub" style="font-size:10px">'+seen+'</div></td>'+
      '<td class="mono" style="font-size:11px">'+esc(s.ip||'—')+'</td>'+
      '<td><select class="select select-sm" id="pg-'+esc(id)+'" style="height:28px;min-width:110px" onchange="quickGroup(\''+escJs(id)+'\',this.value)">'+groupOptions(s.group||'')+'</select></td>'+
      '<td>'+(s.maintenance?'<span class="badge warn">维护</span> ':'')+(s.alert_muted?'<span class="badge neutral">静音</span>':'')+((!s.maintenance&&!s.alert_muted)?'<span class="card-sub">—</span>':'')+'</td>'+
      '<td><div style="display:flex;gap:5px;flex-wrap:wrap">'+
        '<button class="btn btn-xs" onclick="editNodeDialog(\''+escJs(id)+'\')">编辑</button>'+
        '<button class="btn btn-xs'+(s.maintenance?' btn-warning':'')+'" onclick="toggleMeta(\''+escJs(id)+'\',\'maintenance\','+(!s.maintenance)+')">'+(s.maintenance?'解除维护':'维护')+'</button>'+
        '<button class="btn btn-xs'+(s.alert_muted?' btn-warning':'')+'" onclick="toggleMeta(\''+escJs(id)+'\',\'alert_muted\','+(!s.alert_muted)+')">'+(s.alert_muted?'取消静音':'静音')+'</button>'+
        '<button class="btn btn-xs" onclick="copyNodeCmd(\''+escJs(id)+'\')" title="复制安装命令">安装命令</button>'+
        '<button class="btn btn-xs btn-danger" onclick="delNode(\''+escJs(id)+'\')">删除</button>'+
      '</div></td></tr>';
  }).join(''):'<tr><td colspan="6" class="empty"><div class="ic">🖥️</div><div class="t">'+(Object.keys(S.nodes).length?'没有匹配的节点':'暂无节点')+'</div><div class="s">'+(Object.keys(S.nodes).length?'调整搜索或筛选条件':'前往「接入节点」获取安装命令')+'</div></td></tr>';
}
/* 节点管理：搜索 / 状态筛选 / 统计（绑定一次，渲染按需刷新） */
var nmState={search:'',filter:'all'};
function bindNmControls(){
  var si=$('nmSearch');
  if(si&&!si.dataset.ready){si.dataset.ready='1';si.oninput=function(){nmState.search=this.value;renderSettingsNodes()}}
  var sf=$('nmFilter');
  if(sf&&!sf.dataset.ready){sf.dataset.ready='1';sf.addEventListener('click',function(e){
    var b=e.target.closest('button[data-f]');if(!b)return;
    $$('#nmFilter button').forEach(function(x){x.classList.remove('on')});b.classList.add('on');
    nmState.filter=b.getAttribute('data-f');renderSettingsNodes();
  })}
}
function nmMatches(id){
  var s=S.nodes[id];
  if(nmState.filter==='online'&&!online(s))return false;
  if(nmState.filter==='offline'&&online(s))return false;
  if(nmState.filter==='maintenance'&&!s.maintenance)return false;
  var q=nmState.search.toLowerCase().trim();
  if(q&&[(s.name||''),id,(s.ip||''),(s.group||''),(s.os||'')].join(' ').toLowerCase().indexOf(q)<0)return false;
  return true;
}
function renderNmStats(){
  var box=$('nmStats');if(!box)return;
  var ids=Object.keys(S.nodes),on=0,mt=0,mu=0;
  ids.forEach(function(id){var s=S.nodes[id];if(online(s))on++;if(s.maintenance)mt++;if(s.alert_muted)mu++});
  box.innerHTML=[
    ['节点总数',ids.length,'var(--brand)','安装 Agent 后自动注册'],
    ['在线',on,'var(--success)','心跳正常'],
    ['离线',ids.length-on,'var(--danger)',ids.length-on?'超过在线判定窗口':'全部正常'],
    ['维护中',mt,'var(--warning)',mt?'告警被抑制':'无计划维护'],
    ['告警静音',mu,'var(--text-3)',mu?'手动静音中':'全部正常推送']
  ].map(function(x){return '<div class="stat"><div class="k">'+x[0]+'</div><div class="v" style="color:'+x[2]+'">'+x[1]+'</div><div class="s">'+x[3]+'</div></div>'}).join('');
}
function osIcon(os){
  var o=String(os||'').toLowerCase();
  if(o.indexOf('win')>=0)return '🪟';
  if(o.indexOf('darwin')>=0||o.indexOf('mac')>=0)return '🍎';
  if(o.indexOf('android')>=0)return '🤖';
  if(o.indexOf('bsd')>=0)return '😈';
  return '🐧';
}
function relSeen(s){
  var sec=(Date.now()-new Date(s.last_update).getTime())/1000;if(sec<0)sec=0;
  if(sec<60)return Math.floor(sec)+' 秒前';
  if(sec<3600)return Math.floor(sec/60)+' 分钟前';
  if(sec<86400)return Math.floor(sec/3600)+' 小时前';
  return Math.floor(sec/86400)+' 天前';
}
/* 行内快捷改分组：失焦 / 回车即保存；选「＋ 新建分组…」时先建组再分配 */
function quickGroup(id,g){
  var s=S.nodes[id];if(!s)return;
  if(g==='__new__'){
    var sel=$('pg-'+id);if(sel)sel.value=s.group||'';
    openGroupCreateForNode(id,s);return;
  }
  g=(g||'').trim();
  if((s.group||'')===g)return;
  post('/api/settings/update_node',{id:id,name:s.name||'',group:g,sort:s.sort_order||0}).then(check).then(function(){
    toast(g?'分组已设为「'+g+'」':'已移出分组','ok');
    // 等新节点数据到位再渲染，否则表格下拉用的是旧 S.nodes，显示会滞后
    panelLoaded.nodes=0;loadStats().then(function(){renderSettingsNodes();renderGroupMgr()});
  }).catch(function(e){toast('保存失败: '+e.message,'err')});
}
/* 行内下拉触发的「新建分组并分配」：建组成功后立即把节点分过去 */
function openGroupCreateForNode(id,s){
  askConfirm('新建分组并分配','<div class="field"><label>分组名称</label><input class="input" id="ngName" maxlength="32" placeholder="例如：生产环境"></div>',function(){
    var name=$('ngName').value.trim();
    if(!name){toast('请填写分组名称','warn');return false}
    post('/api/settings/groups/create',{name:name}).then(check).then(function(){
      return post('/api/settings/update_node',{id:id,name:s.name||'',group:name,sort:s.sort_order||0}).then(check);
    }).then(function(){
      toast('分组「'+name+'」已创建并分配','ok');
      panelLoaded.nodes=0;loadStats().then(function(){renderSettingsNodes();renderGroupMgr()});
    }).catch(function(e){toast(e.message||'创建失败','err')});
  },true,'创建并分配');
  setTimeout(function(){var i=$('ngName');if(i)i.focus()},50);
}
/* 编辑节点对话框：名称 + 分组统一编辑（替代 prompt） */
function editNodeDialog(id){
  var s=S.nodes[id];if(!s)return;
  var body='<div class="field"><label>节点名称</label><input class="input" id="neName" value="'+esc(s.name||'')+'" maxlength="64"></div>'+
    '<div class="field"><label>分组 <span class="card-sub">下拉选择，或点「＋ 新建」就地创建</span></label>'+
    '<div style="display:flex;gap:6px;align-items:center"><select class="select" id="neGroup" style="flex:1">'+groupOptions(s.group||'')+'</select>'+
    '<button class="btn btn-xs" type="button" onclick="neGroupNew()">＋ 新建</button></div>'+
    '<div id="neGroupNewBar" style="display:none;gap:6px;margin-top:8px"></div></div>'+
    '<div class="field-row"><div class="field-row-main">节点 ID<small>Agent 标识，不可修改</small></div><div class="field-row-ctl"><code style="font-family:var(--mono);font-size:11px;color:var(--text-2)">'+esc(id)+'</code></div></div>';
  askConfirm('编辑节点'+(s.name?' — '+s.name:''),body,function(){
    var name=$('neName').value.trim();
    if(!name){toast('名称不能为空','warn');return false}
    var grp=$('neGroup').value;
    if(grp==='__new__')grp=s.group||'';
    post('/api/settings/update_node',{id:id,name:name,group:grp,sort:s.sort_order||0}).then(check).then(function(){
      toast('已保存','ok');panelLoaded.nodes=0;loadStats().then(function(){renderSettingsNodes();renderGroupMgr()});
    }).catch(function(e){toast('保存失败: '+e.message,'err')});
  },true,'保存');
}
/* 编辑对话框内新建分组：就地展开输入框，创建后自动选中新分组（不关闭编辑框） */
function neGroupNew(){
  var sel=$('neGroup');if(!sel)return;
  sel.style.display='none';
  var bar=$('neGroupNewBar');
  bar.style.display='flex';
  bar.innerHTML='<input class="input" id="neGroupName" maxlength="32" placeholder="新分组名称，回车创建" style="flex:1">'+
    '<button class="btn btn-xs btn-primary" type="button" onclick="neGroupCreate()">创建</button>'+
    '<button class="btn btn-xs" type="button" onclick="neGroupCancel()">取消</button>';
  var inp=$('neGroupName');
  inp.addEventListener('keydown',function(e){if(e.key==='Enter'){e.preventDefault();neGroupCreate()}});
  inp.focus();
}
function neGroupCancel(){
  var bar=$('neGroupNewBar');if(bar){bar.style.display='none';bar.innerHTML=''}
  var sel=$('neGroup');if(sel)sel.style.display='';
}
function neGroupCreate(){
  var inp=$('neGroupName');if(!inp)return;
  var name=inp.value.trim();
  if(!name){toast('请填写分组名称','warn');return}
  post('/api/settings/groups/create',{name:name}).then(check).then(function(){
    toast('分组「'+name+'」已创建','ok');
    neGroupCancel();
    var sel=$('neGroup');
    if(sel)sel.innerHTML=groupOptions(name);
    renderGroupMgr();
  }).catch(function(e){toast(e.message||'创建失败','err')});
}
function delNode(id){
  askConfirm('删除节点','删除后，仍在线的 Agent 会收到停止指令并执行自毁。此操作不可撤销。',function(){
    post('/api/settings/delete',{id:id}).then(check).then(function(){toast('已删除','ok');panelLoaded.nodes=0;loadStats().then(renderSettingsNodes)}).catch(function(){});
  });
}

/* ---------- 监控目标 ---------- */
// 保存目标配置：后端返回 200 即算成功。
// 早期这里调用了设置面板里的 renderTargets()，而那个面板已被移除 ——
// 元素不存在导致 TypeError 被 catch 捕获，明明保存成功却提示「保存失败」。
function saveTargets(){
  return postJSON('/api/settings/save_global_targets',S.targets).then(check).then(function(){
    if(S.view==='targets')loadTargetsFull();
    return true;
  });
}

/* ---------- 告警设置面板 HTML ---------- */
function alertPanelHTML(){return ''+
'<div class="section-title">告警规则 <button class="btn btn-xs btn-primary" onclick="saveRules()">保存规则</button></div>'+
'<div class="card"><div class="card-body">'+
'<div class="field-row"><div class="field-row-main">启用告警引擎<small>总开关，关闭后不再产生通知与记录</small></div><div class="field-row-ctl"><label class="switch"><input type="checkbox" id="rEnabled"><span class="track"></span></label></div></div>'+
'<div class="field-row"><div class="field-row-main">节点离线告警<small>失联超过判定时长即告警，恢复时推送通知</small></div><div class="field-row-ctl"><label class="switch"><input type="checkbox" id="rOffline"><span class="track"></span></label><input class="input" id="rOfflineSec" type="number" min="15"><span class="field-unit">秒</span></div></div>'+
'<div class="field-row"><div class="field-row-main">重复提醒间隔<small>0 = 仅在状态变化时通知一次</small></div><div class="field-row-ctl"><input class="input" id="rCooldown" type="number" min="0"><span class="field-unit">分钟</span></div></div>'+
'<div class="field-row"><div class="field-row-main">监控目标不可达告警<small>基于真实探测的连续失败次数，恢复时自动通知</small></div><div class="field-row-ctl"><label class="switch"><input type="checkbox" id="rTargetDown"><span class="track"></span></label><input class="input" id="rTargetFails" type="number" min="1" max="20"><span class="field-unit">次</span></div></div>'+
'</div></div>'+
'<div class="section-title" style="margin-top:16px">资源阈值 <span class="card-sub">填 0 关闭该项</span></div>'+
'<div class="card"><div class="card-body">'+
'<div class="field-row"><div class="field-row-main">CPU 使用率</div><div class="field-row-ctl"><input class="input" id="rCpu" type="number" min="0" max="100"><span class="field-unit">%</span></div></div>'+
'<div class="field-row"><div class="field-row-main">内存使用率</div><div class="field-row-ctl"><input class="input" id="rMem" type="number" min="0" max="100"><span class="field-unit">%</span></div></div>'+
'<div class="field-row"><div class="field-row-main">磁盘使用率</div><div class="field-row-ctl"><input class="input" id="rDisk" type="number" min="0" max="100"><span class="field-unit">%</span></div></div>'+
'<div class="field-row"><div class="field-row-main">系统负载<small>按每核负载比计算，填 0 关闭</small></div><div class="field-row-ctl"><input class="input" id="rLoad" type="number" min="0" max="100" step="0.1"><span class="field-unit">/核</span></div></div>'+
'<div class="field-row"><div class="field-row-main">告警历史保留</div><div class="field-row-ctl"><input class="input" id="rKeep" type="number" min="1"><span class="field-unit">天</span></div></div>'+
'</div></div>'+
'<div class="section-title" style="margin-top:16px">通知通道 <button class="btn btn-xs" onclick="saveChannels()">保存</button> <button class="btn btn-xs btn-success" onclick="testChannel()">发送测试</button></div>'+
'<div class="card"><div class="card-body">'+
'<div class="field"><label class="field-label">Telegram Bot Token</label><input class="input" id="chTgToken" placeholder="123456:ABC…"></div>'+
'<div class="field"><label class="field-label">Telegram Chat ID</label><input class="input" id="chTgChat" placeholder="-100123456789"></div>'+
'</div></div>'+
'<div class="card" style="margin-top:10px"><div class="card-body">'+
'<div class="field"><label class="field-label">Webhook 地址</label><input class="input" id="chWhUrl" placeholder="https://oapi.dingtalk.com/robot/send?…"></div>'+
'<div class="field"><label class="field-label">Webhook 格式</label><select class="input" id="chWhFmt"><option value="generic">通用</option><option value="dingtalk">钉钉</option><option value="feishu">飞书</option><option value="discord">Discord</option><option value="slack">Slack</option></select><div class="field-hint">各平台 JSON 结构不同：钉钉要 text.content，飞书要 content.text，Slack 只认 text。</div></div>'+
'</div></div>'+
'<div class="section-title" style="margin-top:16px">告警历史 <button class="btn btn-xs" onclick="clearAlertHistory()">清理 30 天前</button></div>'+
'<div class="table-wrap"><table class="data"><thead><tr><th>时间</th><th>节点</th><th>类型</th><th>级别</th><th>内容</th></tr></thead><tbody id="settingsAlertBody"></tbody></table></div>';
}
function loadAlertRules(){
  fetch('/api/settings/alert/rules').then(function(r){return r.json()}).then(function(d){
    $('rEnabled').checked=!!d.enabled;$('rOffline').checked=!!d.offline;$('rOfflineSec').value=d.offline_sec||30;
    $('rCooldown').value=d.cooldown_min||0;$('rTargetDown').checked=!!d.target_down;$('rTargetFails').value=d.target_fails||3;$('rCpu').value=d.cpu||0;$('rMem').value=d.mem||0;$('rDisk').value=d.disk||0;$('rLoad').value=d.load||0;$('rKeep').value=d.keep_days||30;
    $('chTgToken').value=CFG.tgToken;$('chTgChat').value=CFG.tgChat;$('chWhUrl').value=CFG.webhookUrl;$('chWhFmt').value=CFG.webhookFormat||'generic';
  }).catch(function(){});
}
function saveRules(){
  post('/api/settings/alert/rules',{enabled:$('rEnabled').checked?1:0,offline:$('rOffline').checked?1:0,
    offline_sec:$('rOfflineSec').value,cooldown_min:$('rCooldown').value,target_down:$('rTargetDown').checked?1:0,target_fails:$('rTargetFails').value,cpu:$('rCpu').value,mem:$('rMem').value,
    disk:$('rDisk').value,load:$('rLoad').value,keep_days:$('rKeep').value}).then(check).then(function(){toast('规则已保存','ok');panelLoaded.alert=0;loadPanel('alert',true)}).catch(function(e){toast(e.message,'err')});
}
function saveChannels(){
  post('/api/settings/alert',{token:$('chTgToken').value,chat:$('chTgChat').value,webhook:$('chWhUrl').value,format:$('chWhFmt').value}).then(check).then(function(){toast('通道已保存','ok')}).catch(function(e){toast(e.message,'err')});
}
function testChannel(){fetch('/api/settings/test_alert',{method:'POST'}).then(check).then(function(){toast('测试消息已发送','ok')}).catch(function(e){toast(e.message,'err')})}
function loadAlertHistory(){
  fetch('/api/settings/alert/history?limit=100').then(function(r){return r.json()}).then(function(d){
    var b=$('settingsAlertBody');if(!b)return;
    b.innerHTML=(d.items||[]).length?d.items.slice(0,50).map(function(x){
      return '<tr><td class="mono">'+esc((x.created_at||'').replace('T',' ').slice(0,19))+'</td><td>'+esc(x.node_name||x.agent_id)+'</td><td>'+kindName(x.kind)+'</td><td>'+levelBadge(x.level)+'</td><td>'+esc((x.message||'').replace(/\n/g,' · '))+'</td></tr>';
    }).join(''):'<tr><td colspan="5" class="empty">暂无告警记录</td></tr>';
  }).catch(function(){});
}
function clearAlertHistory(){askConfirm('清理告警历史','删除 30 天前的告警记录？此操作不可撤销。',function(){post('/api/settings/alert/history/clear',{days:30}).then(checkOK).then(function(r){toast('已清理 '+r.deleted+' 条','ok');loadAlertHistory();loadAlerts(true)}).catch(function(e){toast(e.message||'清理失败','err')})})}

/* ---------- 游客可见节点开关 ---------- */
function saveGuestNodes(on){
  post('/api/settings/guest_nodes',{enabled:on?'1':'0'}).then(check).then(function(){
    CFG.guestNodes=on;
    var nb=document.querySelector('.side-link[data-view="nodes"]');
    var gt=document.getElementById('groupsTitle'),sg=$('sidebarGroups');
    if(nb)nb.style.display=on?'':'none';
    if(gt)gt.style.display=on?'':'none';
    if(sg)sg.style.display=on?'':'none';
    if(!on&&S.view==='nodes')navigate('dashboard');
    toast(on?'已开启：退出登录后仍可见节点页':'已关闭：退出登录后仅显示概览与分析','ok');
  }).catch(function(e){toast(e.message||'保存失败','err');loadPanel('nodes',true)})
}

/* ---------- 版本更新面板 ---------- */
function updatePanelHTML(){return ''+
'<div class="card"><div class="card-body">'+
'<div class="field-row"><div class="field-row-main">当前面板版本<small>当前构建版本</small></div><div class="field-row-ctl"><span class="badge brand" id="curVersionBadge" title="当前构建版本">v'+esc(CFG.version||'dev')+'</span><button class="btn btn-xs" onclick="checkUpdate()">检查更新</button><button class="btn btn-xs btn-primary" id="btnUpdateServer" disabled onclick="updateServer()">更新面板</button></div></div>'+
'<div id="updateMsg" class="field-hint" style="display:none"></div>'+
'</div></div>'+
'<div class="section-title" style="margin-top:16px">客户端 (Agent) <span class="card-sub">已缓存 <span id="agentBundle">未同步</span> · 后台每 6 小时自动检查同步</span></div>'+
'<div class="field-hint" id="agentSyncStatus">后台同步状态加载中…</div>'+
'<div class="toolbar"><button class="btn btn-sm btn-primary" onclick="pushAll()">🚀 全部节点更新</button></div>'+
'<div id="agentUpdateList"></div>'+
'<div class="section-title" style="margin-top:16px">更新源 <span class="card-sub">节点收到更新后会以 root 替换自身</span></div>'+
'<div class="hint-box warn">请只填写完全信任的仓库 —— 换个地址等价于把执行通道交给对方。</div>'+
'<div class="card"><div class="card-body">'+
'<div class="field"><label class="field-label">GitHub 仓库 (owner/repo)</label><input class="input" id="upRepo" placeholder="jinhuaitao/Monitor"></div>'+
'<div class="field"><label class="field-label">下载加速镜像</label><select class="input" id="upProxy"><option value="">直连 github.com</option><option value="https://ghfast.top/">ghfast.top</option><option value="https://gh-proxy.com/">gh-proxy.com</option><option value="https://ghproxy.net/">ghproxy.net</option><option value="https://gh.llkk.cc/">gh.llkk.cc</option></select></div>'+
'<div class="field"><label class="field-label">更新后重启命令（可选）</label><input class="input" id="upCmd" placeholder="留空自动检测"></div>'+
'<button class="btn btn-primary btn-sm" onclick="saveUpdateSource()">保存设置</button>'+
'</div></div>';
}
function checkUpdate(silent){
  var m0=$('updateMsg');if(m0){m0.style.display='block';m0.textContent='正在检查更新…'}
  fetch('/api/settings/update/check'+(silent?'':'?force=1')).then(function(r){return r.json()}).then(function(d){
    var m=$('updateMsg');if(!m)return;
    if(d.error){m.style.display='block';m.textContent='检查失败：'+d.error;if(!silent)toast(d.error,'err');return}
    var has=!!d.has_update;
    m.style.display='block';m.textContent=has?('发现新版本 '+d.latest+'（当前 v'+d.current+'）'):('当前已是最新版本 v'+d.current);
    // 徽章显示「可安装的版本」：有新版本时显示新版本号，悬停仍能看到当前版本
    var badge=$('curVersionBadge');
    if(badge){badge.textContent='v'+(has?d.latest:d.current);badge.title=has?('当前版本 v'+d.current+'，可更新至 '+d.latest):'当前构建版本'}
    var b=$('btnUpdateServer');
    if(b){
      b.disabled=!has;
      b.classList.toggle('btn-success',has);
      b.classList.toggle('btn-primary',!has);
    }
    if(d.notes&&has)m.textContent+='\n'+d.notes;
  }).catch(function(e){if(!silent)toast(e.message||'检查更新失败','err')});
}
/* 轮询更新任务状态：失败要报错，成功才刷新/重启，不再 12 秒盲等 */
function pollUpdate(cb){
  var n=0,t=setInterval(function(){
    fetch('/api/settings/update/status').then(function(r){return r.json()}).then(function(d){
      var m=$('updateMsg');
      if(m&&d.stage)m.textContent=d.stage+(d.percent?' · '+d.percent+'%':'')+(d.message?' · '+d.message:'');
      if(d.done){
        clearInterval(t);
        if(cb)cb(d);
      }
    }).catch(function(){clearInterval(t);if(cb)cb({error:'状态查询失败'})});
    if(++n>300){clearInterval(t);if(cb)cb({error:'更新超时'})}
  },1000);
}
function updateServer(){
  askConfirm('更新面板','面板将下载新版本并自动重启，期间服务短暂中断（约 5-10 秒）。',function(){
    fetch('/api/settings/update/server',{method:'POST'}).then(checkOK).then(function(){
      toast('更新已开始','ok');
      var m=$('updateMsg');if(m){m.style.display='block';m.textContent='正在准备…'}
      pollUpdate(function(d){
        if(d.error){toast(d.error,'err');if(m)m.textContent='更新失败：'+d.error;return}
        toast('更新完成','ok');
        if((d.message||'').indexOf('重启')>=0)setTimeout(function(){location.reload()},2500);
        else{checkUpdate(true);loadUpdateInfo()}
      });
    }).catch(function(e){toast(e.message||'更新启动失败','err')})
  })
}
function pushAll(){askConfirm('全部节点更新','节点会自动替换程序并重启，监控将短暂中断。',function(){post('/api/settings/update/agent_push',{id:'all'}).then(checkOK).then(function(r){toast('已下发 '+r.count+' 个节点','ok');loadStats()}).catch(function(e){toast(e.message||'下发失败','err')})})}
function loadUpdateInfo(){
  fetch('/api/settings/update/info').then(function(r){return r.json()}).then(function(d){
    var b=$('agentBundle');if(b)b.textContent=d.bundle?('v'+d.bundle+((d.archs||[]).length?' · '+d.archs.join('/'):'')):'未同步';
    var ss=$('agentSyncStatus');
    if(ss){
      var t=d.sync_last_at?new Date(d.sync_last_at).toLocaleString():'尚未执行';
      ss.textContent=d.sync_error?('⚠️ 上次自动同步失败：'+d.sync_error+' · 将在约 6 小时后重试')
        :(d.sync_result?('✅ 上次自动同步：'+d.sync_result+'（'+t+'） · 下次检查约 '+(d.sync_next_at?new Date(d.sync_next_at).toLocaleString():'6 小时后'))
        :'后台同步将在启动后约 2 分钟执行，之后每 6 小时检查一次');
    }
    $('upRepo').value=d.repo||'';$('upProxy').value=d.proxy||'';$('upCmd').value=d.cmd||'';
    var ids=Object.keys(S.nodes);
    $('agentUpdateList').innerHTML=ids.length?ids.map(function(id){
      var s=S.nodes[id],v=s.version||'未知';
      var badge=!d.bundle?'<span class="badge neutral">未同步</span>':s.pending_update?'<span class="badge brand">更新中</span>':v===d.bundle?'<span class="badge ok">最新</span>':'<span class="badge warn">可更新</span>';
      return '<div class="field-row"><div class="field-row-main"><b>'+esc(s.name||id)+'</b> <span class="card-sub mono">'+esc(v)+' · '+esc(s.arch||'?')+'</span></div><div class="field-row-ctl">'+badge+'<button class="btn btn-xs" onclick="pushNode(\''+escJs(id)+'\')">更新</button></div></div>';
    }).join(''):'<div class="empty"><div class="t">暂无节点</div></div>';
  }).catch(function(){});
}
function pushNode(id){post('/api/settings/update/agent_push',{id:id}).then(checkOK).then(function(r){toast('已下发 '+r.count+' 个节点','ok');loadStats()}).catch(function(e){toast(e.message||'下发失败','err')})}
function saveUpdateSource(){post('/api/settings/update/source',{repo:$('upRepo').value.trim(),proxy:$('upProxy').value,cmd:$('upCmd').value.trim()}).then(check).then(function(){toast('更新源已保存','ok')}).catch(function(e){toast(e.message,'err')})}

/* ---------- 接入节点面板 ---------- */
function installPanelHTML(){return ''+
'<div class="card"><div class="card-body">'+
'<div class="field"><label class="field-label">面板公网地址（Agent 连接此地址）</label><div class="toolbar" style="margin:0"><input class="input" id="setUrl" style="flex:1" placeholder="https://monitor.example.com"><button class="btn btn-sm" onclick="saveServerUrl()">保存</button></div><div class="field-hint">公网必须使用 HTTPS —— 客户端更新会以 root 替换程序；仅本机 / 内网地址允许 HTTP。</div></div>'+
'<div class="field"><label class="field-label">通信 Token</label><div class="toolbar" style="margin:0"><input class="input" id="setToken" style="flex:1"><button class="btn btn-sm" onclick="saveToken()">保存并更新</button></div><div class="field-hint">修改 Token 会使所有已安装 Agent 立即掉线。</div></div>'+
'</div></div>'+
'<div class="section-title" style="margin-top:16px">创建新节点</div>'+
'<div class="card"><div class="card-body">'+
'<div class="field"><label class="field-label">节点名称</label><div class="toolbar" style="margin:0"><input class="input" id="newNodeName" style="flex:1" placeholder="例如 香港-阿里云-01"><button class="btn btn-primary btn-sm" onclick="createNode()">生成并复制命令</button></div></div>'+
'<div class="field-hint">命令内置 uname -m 探测，自动下载 amd64 / arm64 二进制，适配 Systemd 与 OpenRC。</div>'+
'<div id="installArchHint" class="field-hint"></div>'+
'</div></div>';
}
function refreshInstallInfo(){
  $('setUrl').value=CFG.serverUrl||'';$('setToken').value=CFG.token||'';
  fetch('/api/settings/update/info').then(function(r){return r.json()}).then(function(d){
    var a=(d.archs||[]);$('installArchHint').innerHTML=a.length?('📦 已缓存客户端: <b>'+a.join(' / ')+'</b>'):'⚠️ 尚未缓存客户端二进制，arm64 节点安装可能失败。后台会在启动后约 2 分钟自动同步。';
  }).catch(function(){});
}
function saveServerUrl(){var u=$('setUrl').value;post('/api/settings/url',{url:u}).then(check).then(function(){CFG.serverUrl=u;toast('面板地址已保存','ok')}).catch(function(){})}
function saveToken(){var t=$('setToken').value;askConfirm('修改通信 Token','所有已安装的 Agent 将立即断开连接，必须用新 Token 重新配置全部节点。',function(){post('/api/settings/token',{token:t}).then(check).then(function(){CFG.token=t;toast('Token 已更新','ok')}).catch(function(e){toast(e.message,'err')})})}
function createNode(){
  var n=$('newNodeName').value.trim();if(!n){toast('请填写节点名称','warn');return}
  post('/api/settings/create_node',{name:n}).then(check).then(function(r){return r.json()}).then(function(d){
    if(d.status!=='ok'){toast('创建失败','err');return}
    copy(d.cmd||installCmd(d.id));$('newNodeName').value='';toast('节点已创建，命令已复制','ok');loadStats();panelLoaded.nodes=0;
  }).catch(function(){toast('创建失败','err')});
}

/* ---------- 数据管理面板 ---------- */
function dataPanelHTML(){return ''+
'<div class="section-title">存储概览 <button class="btn btn-xs" onclick="loadDataStats(true)">🔄 刷新</button></div>'+
'<div class="stat-row" id="dataStats"></div>'+
'<div class="field-hint" id="dataRangeHint" style="margin-top:8px"></div>'+
'<div class="section-title" style="margin-top:18px">🗓️ 自动清理策略 <span class="card-sub">后台每小时执行，保留期内的数据不会被删除</span></div>'+
'<div class="card"><div class="card-body">'+
'<div class="field-row"><div class="field-row-main">监控历史保留<small>CPU / 内存 / 磁盘 / 网络 / 延迟采样点（1 ~ 8760 小时）</small></div><div class="field-row-ctl"><input class="input" id="keepH" type="number" min="1" max="8760" oninput="dataDirty()"><span class="field-unit">小时</span></div></div>'+
'<div class="field-row"><div class="field-row-main">操作日志保留<small>谁、什么时候、改了什么（1 ~ 3650 天）</small></div><div class="field-row-ctl"><input class="input" id="keepA" type="number" min="1" max="3650" oninput="dataDirty()"><span class="field-unit">天</span></div></div>'+
'<div class="field-row"><div class="field-row-main">告警历史保留<small>告警触发 / 恢复记录（1 ~ 3650 天）</small></div><div class="field-row-ctl"><input class="input" id="keepAl" type="number" min="1" max="3650" oninput="dataDirty()"><span class="field-unit">天</span></div></div>'+
'<div class="field-row"><div class="field-row-main">SLA 采样保留<small>在线状态采样，至少 30 天（30 天可用率所需）</small></div><div class="field-row-ctl"><input class="input" id="keepS" type="number" min="30" max="3650" oninput="dataDirty()"><span class="field-unit">天</span></div></div>'+
'</div><div class="card-foot"><span class="card-sub" id="retentionHint">—</span><span style="flex:1"></span>'+
'<button class="btn btn-sm" onclick="loadDataStats()">撤销修改</button><button class="btn btn-sm" id="retentionSave" onclick="saveRetention()">保存策略</button></div></div>'+
'<div class="section-title" style="margin-top:18px">📤 导出数据 <span class="card-sub">CSV 可直接用 Excel 打开；JSON 便于程序处理</span></div>'+
'<div class="card"><div class="card-body" style="padding:6px 14px" id="exportRows"></div></div>'+
'<div class="section-title" style="margin-top:18px">💾 数据库备份 <span class="card-sub">在线快照 + 回读校验，备份过程不影响服务</span></div>'+
'<div class="card"><div class="card-body"><div class="field-row"><div class="field-row-main">完整数据库备份<small id="backupHint">包含节点、监控历史、告警与操作日志；校验通过后才提供下载</small></div><div class="field-row-ctl"><button class="btn btn-sm btn-primary" id="backupBtn" onclick="backupDB()">⬇ 生成备份</button></div></div></div></div>'+
'<div class="section-title" style="margin-top:18px;color:var(--danger)">⚠️ 手动清理 <span class="card-sub" style="color:var(--danger)">立即生效、不可撤销；建议先备份</span></div>'+
'<div class="card"><div class="card-body" style="padding:6px 14px" id="cleanupRows"></div></div>';
}
/* 下载接口统一走 fetch：能拿到真实文件名、能识别 500 错误，不再盲目跳转 */
function downloadFile(url,fallbackName,onDone,onFail){
  fetch(url).then(function(r){
    if(!r.ok)return r.text().then(function(t){throw new Error(t||'下载失败')});
    var m=(r.headers.get('Content-Disposition')||'').match(/filename="?([^";]+)"?/i);
    return r.blob().then(function(b){
      var u=URL.createObjectURL(b),a=document.createElement('a');
      a.href=u;a.download=m?m[1]:fallbackName;document.body.appendChild(a);a.click();a.remove();
      setTimeout(function(){URL.revokeObjectURL(u)},60000);
      if(onDone)onDone(b.size);
    });
  }).catch(function(e){toast(e.message||'下载失败','err');if(onFail)onFail(e)});
}
function dataDirty(){
  var b=$('retentionSave'),h=$('retentionHint');if(!b||!S.dataRetention)return;
  var d=S.dataRetention;
  var changed=+($('keepH').value)!==d.history_keep||+($('keepA').value)!==d.audit_keep_days||
    +($('keepAl').value)!==d.alert_keep_days||+($('keepS').value)!==d.status_keep_days;
  b.classList.toggle('btn-primary',changed);
  b.textContent=changed?'保存策略 *':'保存策略';
  if(h)h.textContent=changed?'有未保存的修改':'所有策略已是最新';
}
function loadDataStats(showToast){
  fetch('/api/settings/data/stats').then(function(r){return r.json()}).then(function(d){
    S.dataStats=d;
    $('dataStats').innerHTML=[
      ['数据库体积',fmtBytes(d.db_size),'var(--brand)',esc(d.db_path||'')],
      ['监控历史',(d.history_rows||0).toLocaleString(),'var(--info)',d.oldest?('最早 '+d.oldest.slice(0,10)):'暂无数据'],
      ['操作日志',(d.audit_rows||0).toLocaleString(),'var(--purple)','自动保留 '+(d.audit_keep_days||90)+' 天'],
      ['告警历史',(d.alert_rows||0).toLocaleString(),'var(--danger)','自动保留 '+(d.alert_keep_days||30)+' 天'],
      ['SLA 采样',(d.status_rows||0).toLocaleString(),'var(--success)','自动保留 '+(d.status_keep_days||90)+' 天']
    ].map(function(x){return '<div class="stat"><div class="k">'+x[0]+'</div><div class="v" style="color:'+x[2]+'">'+x[1]+'</div><div class="s">'+x[3]+'</div></div>'}).join('');
    var types=(d.by_type||[]).map(function(x){return x.type+' '+(+x.count).toLocaleString()}).join(' · ');
    $('dataRangeHint').textContent='监控历史范围：'+(d.oldest||'—')+' → '+(d.newest||'—')+(types?'　|　采样类型：'+types:'');
    S.dataRetention={history_keep:d.history_keep||24,audit_keep_days:d.audit_keep_days||90,alert_keep_days:d.alert_keep_days||30,status_keep_days:d.status_keep_days||90};
    $('keepH').value=S.dataRetention.history_keep;$('keepA').value=S.dataRetention.audit_keep_days;
    $('keepAl').value=S.dataRetention.alert_keep_days;$('keepS').value=S.dataRetention.status_keep_days;
    dataDirty();
    // 导出区：每个数据集都有 CSV / JSON 两种格式，并显示当前条数
    $('exportRows').innerHTML=[['history','监控历史','CPU / 内存 / 磁盘 / 网络 / 延迟'],['audit','操作日志','审计追溯记录（带筛选的导出在「操作日志」页）'],['alert','告警历史','告警触发与恢复']].map(function(x){
      var key=x[0]==='history'?'history_rows':x[0]==='audit'?'audit_rows':'alert_rows';
      return '<div class="field-row"><div class="field-row-main">'+x[1]+'<small>'+((d[key]||0).toLocaleString())+' 条 · '+x[2]+'</small></div><div class="field-row-ctl"><button class="btn btn-xs" onclick="exportD(\''+x[0]+'\',\'csv\')">CSV</button><button class="btn btn-xs" onclick="exportD(\''+x[0]+'\',\'json\')">JSON</button></div></div>';
    }).join('');
    // 手动清理区：显示预计删除条数（与后端清理条件同口径）
    var pv=d.cleanup_preview||{};
    var rows=[
      ['expired','按策略清理监控历史','删除超过保留期（'+(d.history_keep||24)+' 小时）的采样点','expired',''],
      ['alerts','清空告警历史','只删告警记录，不影响监控历史与操作日志','alerts',''],
      ['all','清空全部监控历史','删除全部历史采样点，不可撤销','all','btn-danger']
    ];
    $('cleanupRows').innerHTML=rows.map(function(r){
      return '<div class="field-row"><div class="field-row-main">'+r[1]+'<small>'+r[2]+' · 预计删除 <b>'+((pv[r[3]]||0).toLocaleString())+'</b> 条</small></div><div class="field-row-ctl"><button class="btn btn-xs '+r[4]+'" onclick="cleanup(\''+r[0]+'\')">执行清理</button></div></div>';
    }).join('');
    if(showToast)toast('数据概览已刷新','ok');
  }).catch(function(e){if(showToast)toast(e.message||'刷新失败','err')});
}
function saveRetention(){
  var vals={history_hours:+$('keepH').value,audit_days:+$('keepA').value,alert_days:+$('keepAl').value,status_days:+$('keepS').value};
  if(!(vals.history_hours>=1&&vals.history_hours<=8760&&vals.audit_days>=1&&vals.audit_days<=3650&&vals.alert_days>=1&&vals.alert_days<=3650&&vals.status_days>=30&&vals.status_days<=3650)){
    toast('请按提示范围填写保留时长','warn');return
  }
  post('/api/settings/data/retention',vals).then(checkOK).then(function(){toast('保留策略已保存','ok');loadDataStats()}).catch(function(e){toast(e.message||'保存失败','err')});
}
function exportD(t,f){downloadFile('/api/settings/data/export?type='+t+'&format='+f,('monitor-'+t+'.'+f))}
function backupDB(){
  var b=$('backupBtn'),hint=$('backupHint');if(b)b.disabled=true;
  if(hint)hint.textContent='正在生成在线快照并回读校验，请稍候…';
  downloadFile('/api/settings/data/backup','monitor-backup.db',function(size){
    if(b)b.disabled=false;
    if(hint)hint.textContent='✅ 备份已生成并通过完整性校验（'+fmtBytes(size)+'）。请妥善保存下载的文件。';
    toast('备份已生成','ok');loadDataStats();
  },function(e){
    if(b)b.disabled=false;
    if(hint)hint.textContent='❌ 备份失败：'+(e.message||'未知错误');
  });
}
function cleanup(mode){
  var pv=(S.dataStats||{}).cleanup_preview||{};
  var n={expired:'按策略清理监控历史',all:'清空全部监控历史',alerts:'清空告警历史'}[mode];
  var cnt=(pv[mode]||0).toLocaleString();
  askConfirm(n,'确认执行「'+n+'」？预计删除 <b>'+cnt+'</b> 条记录，实际数量以执行结果为准。<br>此操作不可撤销，建议先备份数据库。',function(){
    post('/api/settings/data/cleanup',{mode:mode}).then(checkOK).then(function(r){toast('已删除 '+r.deleted+' 条','ok');loadDataStats()}).catch(function(e){toast(e.message||'清理失败','err')});
  },true);
}

/* ---------- 外观设置面板 ---------- */
/* 强调色色板：明/暗两套派生变量（与 app.css Design Tokens 同源） */
var ACCENTS={
  indigo:{n:'靛蓝',light:['#4f46e5','#4338ca','#eef2ff','#c7d2fe'],dark:['#6366f1','#818cf8','#1e2233','#3730a3']},
  blue:{n:'蓝',light:['#2563eb','#1d4ed8','#eff6ff','#bfdbfe'],dark:['#60a5fa','#93c5fd','#0c1f3d','#1e3a8a']},
  green:{n:'翠绿',light:['#059669','#047857','#ecfdf5','#a7f3d0'],dark:['#34d399','#6ee7b7','#052e24','#065f46']},
  orange:{n:'橙',light:['#ea580c','#c2410c','#fff7ed','#fed7aa'],dark:['#fb923c','#fdba74','#2d1505','#7c2d12']},
  rose:{n:'玫红',light:['#e11d48','#be123c','#fff1f2','#fecdd3'],dark:['#fb7185','#fda4af','#2d0a10','#881337']},
  purple:{n:'紫',light:['#7c3aed','#6d28d9','#f5f3ff','#ddd6fe'],dark:['#a78bfa','#c4b5fd','#21143d','#4c1d95']},
  cyan:{n:'青',light:['#0891b2','#0e7490','#ecfeff','#a5f3fc'],dark:['#22d3ee','#67e8f9','#083344','#155e75']}
};
function applyAccent(key){
  var a=ACCENTS[key];var root=document.documentElement;
  if(!a){['--brand','--brand-hover','--brand-soft','--brand-border'].forEach(function(v){root.style.removeProperty(v)});return}
  var set=root.getAttribute('data-theme')==='dark'?a.dark:a.light;
  var names=['--brand','--brand-hover','--brand-soft','--brand-border'];
  names.forEach(function(n,i){root.style.setProperty(n,set[i])});
}
/* 外观变量统一应用：透明度 / 圆角 / 壁纸遮罩 / 强调色 */
function applyAppearanceVars(){
  var root=document.documentElement;
  // AP 在页面加载初期是 null（外观面板打开后才初始化），typeof null 是 'object'，
  // 旧写法 typeof AP!=='undefined' 恒为真，直接读 AP.opacity 会在 null 上抛错，
  // 导致 init 中断、后续所有事件绑定（导航/分组树/筛选）全部失效。
  var ap=(typeof AP!=='undefined'&&AP)?AP:{};
  var op=ap.opacity!==undefined?ap.opacity:(CFG.opacity||1);
  var rd=ap.radius!==undefined?ap.radius:(CFG.radius||12);
  var vl=ap.veil!==undefined?ap.veil:(CFG.veil||0);
  root.style.setProperty('--card-op',op);
  root.style.setProperty('--r-lg',rd+'px');
  root.style.setProperty('--r-xl',(rd+4)+'px');
  if(vl>0){root.style.setProperty('--wallpaper-veil',vl);root.style.setProperty('--wallpaper-veil-dark',Math.min(1,vl+0.06))}
  else{root.style.removeProperty('--wallpaper-veil');root.style.removeProperty('--wallpaper-veil-dark')}
  applyAccent(ap.accent||CFG.accent);
}
/* 运行时外观状态（面板实时预览用；保存后写回 CFG） */
var AP=null;
function appearancePanelHTML(){return ''+
'<div class="card"><div class="card-body">'+
'<div class="field"><label class="field-label">主题模式</label><div style="display:flex;gap:6px">'+
'<button class="btn btn-sm" id="apThLight" onclick="setThemeMode(\'light\')">☀️ 明亮</button>'+
'<button class="btn btn-sm" id="apThDark" onclick="setThemeMode(\'dark\')">🌙 暗黑</button>'+
'<button class="btn btn-sm" id="apThSystem" onclick="setThemeMode(\'system\')">🖥️ 跟随系统</button></div></div>'+
'<div class="field"><label class="field-label">强调色 <span style="font-weight:400;color:var(--text-3)">按钮 / 高亮 / 图表主色调</span></label><div id="apSwatches" style="display:flex;gap:8px;flex-wrap:wrap"></div></div>'+
'</div></div>'+
'<div class="card" style="margin-top:10px"><div class="card-body">'+
'<div class="field"><label class="field-label">背景模式</label><select class="input" id="apBgType" onchange="toggleBgCustom();apLive()"><option value="default">默认（纯色）</option><option value="bing">Bing 每日壁纸</option><option value="custom">自定义图片 URL</option></select></div>'+
'<div class="field" id="apBgCustom" style="display:none"><label class="field-label">图片链接</label><input class="input" id="apBgUrl" placeholder="https://…" oninput="apLive()"></div>'+
'<div class="field"><label class="field-label">背景模糊度 · <span id="apBlurV">0</span>px</label><input type="range" id="apBlur" min="0" max="20" style="width:100%" oninput="$(\'apBlurV\').textContent=this.value;apLive()"></div>'+
'<div class="field" id="apVeilRow"><label class="field-label">壁纸遮罩浓度 · <span id="apVeilV">默认</span> <span style="font-weight:400;color:var(--text-3)">越低壁纸越鲜艳，越高文字越清晰</span></label><input type="range" id="apVeil" min="0" max="0.95" step="0.05" style="width:100%" oninput="apLive()"></div>'+
'</div></div>'+
'<div class="card" style="margin-top:10px"><div class="card-body">'+
'<div class="field"><label class="field-label">卡片不透明度 · <span id="apOpV">1</span> <span style="font-weight:400;color:var(--text-3)">配合壁纸可呈现通透毛玻璃效果</span></label><input type="range" id="apOp" min="0.1" max="1" step="0.05" style="width:100%" oninput="$(\'apOpV\').textContent=this.value;apLive()"></div>'+
'<div class="field"><label class="field-label">卡片圆角 · <span id="apRdV">12</span>px</label><input type="range" id="apRd" min="4" max="24" step="1" style="width:100%" oninput="$(\'apRdV\').textContent=this.value;apLive()"></div>'+
'</div></div>'+
'<div class="field-hint" style="margin-top:10px">所有调整均实时预览，点击「保存」后才对其他浏览器会话生效。</div>'+
'<div style="display:flex;gap:8px;margin-top:8px">'+
'<button class="btn btn-primary btn-sm" onclick="saveAppearance()">保存并应用</button>'+
'<button class="btn btn-sm" onclick="resetAppearance()">恢复默认</button></div>';
}
function apThemeBtns(mode){['apThLight','apThDark','apThSystem'].forEach(function(id){var b=$(id);if(b)b.classList.toggle('btn-primary',id==='apTh'+(mode==='light'?'Light':mode==='dark'?'Dark':'System'))})}
function apRenderSwatches(){
  var box=$('apSwatches');if(!box)return;var cur=AP.accent||'';
  var html='<span class="ap-sw'+(cur?'':' on')+'" data-k="" title="跟随主题默认" style="background:linear-gradient(135deg,#4f46e5,#6366f1)"></span>';
  Object.keys(ACCENTS).forEach(function(k){html+='<span class="ap-sw'+(cur===k?' on':'')+'" data-k="'+k+'" title="'+ACCENTS[k].n+'" style="background:'+ACCENTS[k].light[0]+'"></span>'});
  box.innerHTML=html;
  box.onclick=function(e){var s=e.target.closest('.ap-sw');if(!s)return;AP.accent=s.getAttribute('data-k')||'';apRenderSwatches();apLive()};
}
function syncAppearance(){
  AP={bgType:CFG.bgType||'default',bgUrl:CFG.bgUrl||'',blur:CFG.bgBlur||0,
      veil:CFG.veil||0,opacity:CFG.opacity||1,radius:CFG.radius||12,accent:CFG.accent||''};
  $('apBgType').value=AP.bgType;$('apBgUrl').value=AP.bgUrl;$('apBlur').value=AP.blur;$('apBlurV').textContent=AP.blur;
  $('apVeil').value=AP.veil;apVeilLabel();
  $('apOp').value=AP.opacity;$('apOpV').textContent=AP.opacity;
  $('apRd').value=AP.radius;$('apRdV').textContent=AP.radius;
  apRenderSwatches();apThemeBtns(getThemeMode());toggleBgCustom();
}
function apVeilLabel(){$('apVeilV').textContent=+$('apVeil').value===0?'默认':$('apVeil').value}
/* 实时预览：读取面板输入立即应用（未持久化） */
function apLive(){
  if(!AP)return;
  AP.bgType=$('apBgType').value;AP.bgUrl=$('apBgUrl').value.trim();AP.blur=+$('apBlur').value;
  AP.veil=+$('apVeil').value;apVeilLabel();
  AP.opacity=+$('apOp').value;AP.radius=+$('apRd').value;
  CFG.bgType=AP.bgType;CFG.bgUrl=AP.bgUrl;CFG.bgBlur=AP.blur;
  applyBackground();applyAppearanceVars();
}
function toggleBgCustom(){$('apBgCustom').style.display=$('apBgType').value==='custom'?'':'none';$('apVeilRow').style.display=$('apBgType').value==='default'?'none':''}
function saveAppearance(){
  post('/api/settings/appearance',{type:AP.bgType,url:AP.bgUrl,blur:AP.blur,opacity:AP.opacity,padding:CFG.padding,
    accent:AP.accent,radius:AP.radius,veil:AP.veil}).then(check).then(function(){
    CFG.bgType=AP.bgType;CFG.bgUrl=AP.bgUrl;CFG.bgBlur=AP.blur;CFG.opacity=AP.opacity;CFG.accent=AP.accent;CFG.radius=AP.radius;CFG.veil=AP.veil;
    applyBackground();applyAppearanceVars();toast('外观已保存','ok')}).catch(function(){});
}
function resetAppearance(){
  askConfirm('恢复默认外观','将重置主题、强调色、背景与卡片样式为默认值，确认继续？',function(){
    post('/api/settings/appearance',{type:'default',url:'',blur:0,opacity:1,padding:CFG.padding,accent:'',radius:12,veil:0})
      .then(check).then(function(){
        CFG.bgType='default';CFG.bgUrl='';CFG.bgBlur=0;CFG.opacity=1;CFG.accent='';CFG.radius=12;CFG.veil=0;
        syncAppearance();applyBackground();applyAppearanceVars();toast('已恢复默认外观','ok')}).catch(function(){})
  });
}

/* ---------- 账号安全面板 ---------- */
function accountPanelHTML(){return ''+
'<div class="section-title">修改密码</div>'+
'<div class="card"><div class="card-body">'+
'<div class="field"><label class="field-label">当前密码</label><input class="input" type="password" id="pwdOld" autocomplete="current-password"></div>'+
'<div class="field"><label class="field-label">新密码</label><input class="input" type="password" id="pwdNew" autocomplete="new-password" oninput="strength(this.value)"><div style="height:4px;background:var(--surface-3);border-radius:99px;margin-top:6px;overflow:hidden"><i id="pwdBar" style="display:block;height:100%;width:0;transition:.2s"></i></div><div class="field-hint" id="pwdTip">至少 8 位，包含大写/小写/数字/符号中至少两类</div></div>'+
'<div class="field"><label class="field-label">确认新密码</label><input class="input" type="password" id="pwdConfirm" autocomplete="new-password"></div>'+
'<button class="btn btn-primary btn-sm" onclick="changePwd()">更新密码</button>'+
'</div></div>'+
'<div class="section-title" style="margin-top:16px">管理员账号</div>'+
'<div class="card"><div class="card-body">'+
'<div class="field"><label class="field-label">用户名</label><input class="input" id="acctName" value="'+esc(CFG.adminName||'')+'"></div>'+
'<div class="field"><label class="field-label">当前密码（确认身份）</label><input class="input" type="password" id="acctPwd"></div>'+
'<button class="btn btn-sm" onclick="changeName()">更新用户名</button>'+
'</div></div>'+
'<div class="section-title" style="margin-top:16px">登录保护 <button class="btn btn-xs" onclick="loadSecurity()">刷新</button></div>'+
'<div class="hint-box" id="secHint"></div>'+
'<button class="btn btn-sm" style="margin-bottom:12px" onclick="unlockAll()">解除全部登录锁定</button>'+
'<div class="table-wrap"><table class="data"><thead><tr><th>来源 IP</th><th>失败次数</th><th>状态</th><th>首次失败</th><th></th></tr></thead><tbody id="secBody"></tbody></table></div>';
}
function strength(v){var s=0;if(v.length>=8)s++;if(v.length>=12)s++;if(/[a-z]/.test(v)&&/[A-Z]/.test(v))s++;if(/\d/.test(v))s++;if(/[^A-Za-z0-9]/.test(v))s++;var c=['var(--danger)','var(--warning)','var(--info)','var(--success)','var(--success)'],l=['太短','偏弱','一般','较强','很强'];$('pwdBar').style.width=Math.min(100,s*20)+'%';$('pwdBar').style.background=c[Math.max(0,s-1)];$('pwdTip').textContent=v?'强度：'+l[Math.max(0,s-1)]:'至少 8 位，包含大写/小写/数字/符号中至少两类'}
function changePwd(){
  var o=$('pwdOld').value,n=$('pwdNew').value,c=$('pwdConfirm').value;
  if(!o||!n){toast('请填写完整','warn');return}if(n!==c){toast('两次输入不一致','warn');return}
  post('/api/settings/account/password',{old:o,new:n,confirm:c}).then(check).then(function(){toast('密码已更新，请重新登录','ok');setTimeout(function(){location.href='/login'},1200)}).catch(function(e){toast(e.message,'err')});
}
function changeName(){var u=$('acctName').value.trim(),p=$('acctPwd').value;if(!u||!p){toast('请填写用户名与当前密码','warn');return}post('/api/settings/account/username',{username:u,password:p}).then(check).then(function(){CFG.adminName=u;toast('用户名已更新','ok')}).catch(function(e){toast(e.message,'err')})}
function loadSecurity(){
  fetch('/api/settings/account/security').then(function(r){return r.json()}).then(function(d){
    $('secHint').innerHTML='同一来源连续失败 <b>'+d.max_fails+' 次</b>后锁定 <b>'+d.lock_minutes+' 分钟</b>，计数在 <b>'+d.window_minutes+' 分钟</b>内有效。按真实 TCP 来源计数，不采信 X-Forwarded-For；不按用户名锁定（避免被用作 DoS）。密码哈希 bcrypt cost '+d.bcrypt_cost+'。';
    $('secBody').innerHTML=(d.entries||[]).length?d.entries.map(function(e){
      return '<tr><td class="mono">'+esc(e.ip)+'</td><td>'+e.fails+'</td><td>'+(e.locked?'<span class="badge err">锁定 '+e.left_sec+'s</span>':'<span class="badge warn">计数中</span>')+'</td><td class="mono">'+esc(e.first_at)+'</td><td><button class="btn btn-xs" onclick="unlock(\''+escJs(e.ip)+'\')">解除</button></td></tr>';
    }).join(''):'<tr><td colspan="5" class="empty">没有失败记录</td></tr>';
  }).catch(function(){});
}
function unlock(ip){post('/api/settings/account/unlock',{ip:ip}).then(check).then(function(){toast('已解除','ok');loadSecurity()}).catch(function(){})}
function unlockAll(){askConfirm('解除全部锁定','清空全部登录失败计数与锁定？',function(){post('/api/settings/account/unlock',{ip:''}).then(check).then(function(){toast('已解除','ok');loadSecurity()}).catch(function(){})})}

/* ---------- 操作日志面板 ---------- */
function auditPanelHTML(){return ''+
'<div class="stat-row" id="auditStats"></div>'+
'<div class="toolbar">'+
  '<div class="search-field"><svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><circle cx="11" cy="11" r="7"/><path d="M20 20l-4-4"/></svg><input type="text" id="auditQ" placeholder="搜索操作者 / 对象 / 详情 / IP…" autocomplete="new-password" spellcheck="false"></div>'+
  '<select class="select select-sm" id="auditAction"><option value="all">全部动作</option></select>'+
  '<select class="select select-sm" id="auditStatus"><option value="all">全部结果</option><option value="ok">仅成功</option><option value="fail">仅失败</option></select>'+
  '<input class="input" type="date" id="auditFrom" style="width:132px;height:28px" title="开始日期"><span class="card-sub">至</span><input class="input" type="date" id="auditTo" style="width:132px;height:28px" title="结束日期">'+
  '<button class="btn btn-sm" onclick="resetAuditFilters()">重置</button>'+
  '<span style="flex:1"></span>'+
  '<button class="btn btn-sm" onclick="exportAuditCsv()">导出 CSV</button>'+
  '<button class="btn btn-sm btn-danger" onclick="clearAuditAll()">全部清空</button>'+
'</div>'+
'<div class="table-wrap"><table class="data"><thead><tr><th>时间</th><th>操作者</th><th>来源 IP</th><th>动作</th><th>详情</th></tr></thead><tbody id="auditBody"></tbody></table></div>'+
'<div class="toolbar" style="margin-top:12px">'+
  '<span class="card-sub" id="auditInfo">—</span><span style="flex:1"></span>'+
  '<select class="select select-sm" id="auditSize"><option value="30">30 条/页</option><option value="50">50 条/页</option><option value="100">100 条/页</option></select>'+
  '<button class="btn btn-xs" id="auditPrev">上一页</button>'+
  '<input class="input" id="auditJump" type="number" min="1" style="width:64px;height:26px" title="输入页码，回车跳转">'+
  '<button class="btn btn-xs" id="auditNext">下一页</button>'+
'</div>';
}
/* 筛选控件只需绑定一次（面板 HTML 只注入一次） */
var auditDebounce=null;
function bindAuditControls(){
  var q=$('auditQ');
  if(q&&!q.dataset.ready){
    q.dataset.ready='1';
    // 实时搜索：停止输入 300ms 后自动查询，回车立即查
    q.addEventListener('input',function(){clearTimeout(auditDebounce);auditDebounce=setTimeout(function(){loadAudit(1)},300)});
    q.addEventListener('keydown',function(e){if(e.key==='Enter'){e.preventDefault();clearTimeout(auditDebounce);loadAudit(1)}});
  }
  [['auditStatus'],['auditAction'],['auditFrom'],['auditTo'],['auditSize']].forEach(function(p){
    var el=$(p[0]);if(el&&!el.dataset.ready){el.dataset.ready='1';el.onchange=function(){loadAudit(1)}}
  });
  var jp=$('auditJump');
  if(jp&&!jp.dataset.ready){jp.dataset.ready='1';jp.addEventListener('keydown',function(e){if(e.key==='Enter'){e.preventDefault();loadAudit(parseInt(this.value,10)||1)}})}
}
var auditPage=1;
function loadAudit(page){
  bindAuditControls();
  if(page<1)page=1;auditPage=page;
  var sz=parseInt(($('auditSize')||{}).value,10)||30;
  var params='page='+page+'&size='+sz+
    '&q='+encodeURIComponent(($('auditQ').value||'').trim())+
    '&action='+encodeURIComponent($('auditAction').value)+
    '&status='+encodeURIComponent($('auditStatus').value)+
    '&from='+encodeURIComponent($('auditFrom').value||'')+
    '&to='+encodeURIComponent($('auditTo').value||'');
  fetch('/api/settings/audit?'+params).then(function(r){return r.json()}).then(function(d){
    // 概览统计：与筛选同口径
    var st=$('auditStats');
    if(st)st.innerHTML=[
      ['今日操作',d.today||0,'var(--brand)','今天 0 点起'],
      ['记录总数',(d.total||0).toLocaleString(),'var(--info)','当前筛选口径'],
      ['失败操作',d.failed||0,(d.failed||0)>0?'var(--danger)':'var(--text-3)','含登录失败'],
      ['动作类型',(d.actions||[]).length,'var(--purple)','去重统计']
    ].map(function(x){return '<div class="stat"><div class="k">'+x[0]+'</div><div class="v" style="color:'+x[2]+'">'+x[1]+'</div><div class="s">'+x[3]+'</div></div>'}).join('');
    // 明细行：超长详情截断悬停看全文
    $('auditBody').innerHTML=(d.items||[]).length?d.items.map(function(x){
      var raw=x.detail||x.target||'';
      var det=esc(raw.length>80?raw.slice(0,80)+'…':raw);
      if(raw.length>80)det='<span title="'+esc(raw)+'" style="cursor:help">'+det+'</span>';
      return '<tr><td class="mono" style="white-space:nowrap">'+esc((x.created_at||'').replace('T',' ').slice(0,19))+'</td><td>'+esc(x.username||'—')+'</td><td class="mono">'+esc(x.ip||'—')+'</td><td>'+auditBadge(x.action)+'</td><td>'+det+(x.success?'':' <span class="badge err">失败</span>')+'</td></tr>';
    }).join(''):'<tr><td colspan="5" class="empty"><div class="ic">📜</div><div class="t">没有匹配的记录</div><div class="s">调整筛选条件，或点击「重置」清空</div></td></tr>';
    var pages=Math.max(1,Math.ceil((d.total||0)/sz));
    $('auditInfo').textContent='共 '+(d.total||0)+' 条 · 第 '+page+' / '+pages+' 页';
    $('auditPrev').disabled=page<=1;$('auditNext').disabled=page>=pages;
    $('auditJump').value=page;$('auditJump').max=pages;
    var sel=$('auditAction'),cur=sel.value;
    sel.innerHTML='<option value="all">全部动作</option>'+(d.actions||[]).map(function(x){return '<option value="'+esc(x)+'">'+esc(auditName(x))+'</option>'}).join('');sel.value=cur||'all';
    $('auditPrev').onclick=function(){loadAudit(page-1)};$('auditNext').onclick=function(){loadAudit(page+1)};
  }).catch(function(){});
}
function auditName(a){var m={login:'登录',login_blocked:'登录限流',logout:'退出',setup:'初始化',password_change:'修改密码',username_change:'修改用户名',node_create:'新建节点',node_update:'更新节点',node_delete:'删除节点',node_batch:'批量操作',node_meta:'节点标记',token_change:'修改 Token',update_source:'修改更新源',agent_push:'下发更新',data_cleanup:'清理数据',data_export:'导出数据',db_backup:'备份数据库',audit_clear:'清理日志',unlock:'解除锁定',unlock_all:'解除全部锁定'};return m[a]||a||'—'}
/* 动作分类配色：删除/清理=红，修改/下发=橙，创建/备份/导出=绿，登录/初始化=蓝 */
function auditBadge(a){
  var cls='neutral';
  if(/delete|cleanup|clear|blocked/.test(a))cls='err';
  else if(/update|batch|change|push|rename|unlock/.test(a))cls='warn';
  else if(/create|backup|export/.test(a))cls='ok';
  else if(/login|logout|setup/.test(a))cls='brand';
  return '<span class="badge '+cls+'">'+esc(auditName(a))+'</span>';
}
/* 重置全部筛选条件 */
function resetAuditFilters(){
  $('auditQ').value='';$('auditAction').value='all';$('auditStatus').value='all';
  $('auditFrom').value='';$('auditTo').value='';
  loadAudit(1);
}
/* 导出当前筛选结果：后端导出与列表共用同一套筛选参数，搜什么导什么 */
function exportAuditCsv(){
  var p='type=audit&format=csv&q='+encodeURIComponent(($('auditQ').value||'').trim())+
    '&action='+encodeURIComponent($('auditAction').value)+
    '&status='+encodeURIComponent($('auditStatus').value)+
    '&from='+encodeURIComponent($('auditFrom').value||'')+
    '&to='+encodeURIComponent($('auditTo').value||'');
  window.location.href='/api/settings/data/export?'+p;
  toast('导出已开始','ok');
}
function clearAuditAll(){
  askConfirm('全部清空操作日志','将删除<b>全部</b>操作记录，包括登录、修改、删除等所有审计追溯信息，此操作不可恢复。',function(){
    post('/api/settings/audit/clear',{all:1}).then(checkOK).then(function(r){
      toast('已清空全部 '+r.deleted+' 条操作记录','ok');loadAudit(1);
      loadSystemInfo();
    }).catch(function(e){toast(e.message||'清空失败','err')});
  },true); // 文案含 <b>，启用 HTML 渲染
}

/* ---------- 批量操作 ---------- */
/* 全选框在 nodeContainer 之外，容器事件委托捕获不到，必须在 init 里显式绑定一次。
   行内 .t-check 已由 nodeContainer 的 change 委托处理，这里不重复绑定。 */
function updateBulkSelection(){
  var all=$('bulkSelectAll');if(!all||all.dataset.ready)return;
  all.dataset.ready='1';
  all.onchange=function(){
    var ids=sortedIds(); // 只作用于当前筛选/排序后的可见节点
    ids.forEach(function(id){if(all.checked)S.selected.add(id);else S.selected.delete(id)});
    updateBulkBar();renderNodes();
  };
}
function runBulk(){
  var a=$('bulkAction').value;if(!a){toast('请选择操作','warn');return}
  var ids=Array.from(S.selected);if(!ids.length){toast('请先勾选节点','warn');return}
  var val=($('bulkValue').value||'').trim();
  if(a==='group'&&!val){toast('请填写分组名称','warn');return}
  var go=function(){postJSON('/api/settings/nodes/batch',{action:a,ids:ids,value:val}).then(checkOK).then(function(r){toast('已执行，影响 '+r.count+' 个节点','ok');S.selected.clear();panelLoaded.nodes=0;loadStats().then(function(){renderNodes();renderSettingsNodes();renderGroupMgr()})}).catch(function(e){toast(e.message||'执行失败','err')})};
  if(a==='delete')askConfirm('删除节点','确认删除选中的 '+ids.length+' 个节点？仍在线者会收到停止指令。',go);
  else if(a==='update')askConfirm('下发更新','向 '+ids.length+' 个节点下发更新指令？节点会自动重启。',go);
  else go();
}

/* ============================================================
   初始化
   ============================================================ */
(function init(){
  // 搜索框防浏览器密码管理器自动填充：初始只读，用户真正点击/按键才解锁。
  // 仅靠 autocomplete=off / 去 name 属性无效（Chrome/Safari 会按 placeholder 猜成登录字段）。
  ['nodeSearch','targetSearch','cmdInput'].forEach(function(id){
    var el=$(id);if(!el)return;
    el.value='';el.setAttribute('readonly','readonly');
    // 浏览器可能在加载后任意时刻填充；用户交互前持续清空，交互后立即停止
    var ticks=0,t=setInterval(function(){
      if(!el.hasAttribute('readonly')||++ticks>150){clearInterval(t);return}
      el.value='';
    },200);
    var unlock=function(){el.value='';el.removeAttribute('readonly');clearInterval(t)};
    el.addEventListener('pointerdown',unlock,{once:true});
    el.addEventListener('keydown',unlock,{once:true});
  });
  // 主题三态：服务端配置 > 本地存储 > 跟随系统（默认）
  var mode=CFG.theme||localStorage.getItem('hm_theme_mode')||'system';
  THEME_MODE=(mode==='light'||mode==='dark')?mode:'system';
  if(THEME_MODE==='system')resolveSystemTheme();else applyTheme(THEME_MODE);
  // 系统主题变化时，处于「跟随系统」模式的会话自动切换
  try{window.matchMedia('(prefers-color-scheme: dark)').addEventListener('change',function(){
    if(THEME_MODE==='system')resolveSystemTheme()})}catch(e){}
  // 启动时应用持久化的外观变量（透明度/圆角/遮罩/强调色）
  applyAppearanceVars();
  // 界面绑定收进独立函数并容错。
  // 曾经踩过的坑：升级后浏览器仍持有旧 app.js（固定 URL + max-age 缓存），
  // 旧脚本去绑定一个已被删除的元素，初始化当场抛 TypeError，
  // 于是后面所有数据加载、定时轮询全被跳过 —— 页面一片空白，刷新也没用。
  // 现在即使某个元素对不上，也只丢一个按钮，不会连带白屏。
  function bindUI(){
  // 侧边栏导航
  $('sidebar').addEventListener('click',function(e){
    var b=e.target.closest('.side-link[data-view]');if(!b)return;
    navigate(b.getAttribute('data-view'));
  });
  // 左侧分组树已移除；节点页「分组」下拉框负责筛选（见 nodeGroupFilter 的 change 事件）
  // 顶栏
  $('menuBtn').onclick=function(){
    if(window.innerWidth<900)$('sidebar').classList.toggle('mobile-open');
    else $('sidebar').classList.toggle('collapsed');
  };
  $('themeBtn').onclick=toggleTheme;
  $('refreshBtn').onclick=function(){loadStats();loadOverview();if(S.view==='alerts')loadAlerts(true);if(S.view==='events')loadEvents(true);toast('已刷新','ok')};
  // 顶栏搜索框已移除；命令面板仍可通过 ⌘K / Ctrl+K 唤起（见下方全局键盘监听）
  // 通用 data-goto / data-panel
  document.addEventListener('click',function(e){
    var g=e.target.closest('[data-goto]');if(g){navigate(g.getAttribute('data-goto'),g.getAttribute('data-panel'));return}
  });
  // 节点筛选
  $('nodeSearch').addEventListener('input',function(){S.search=this.value;renderNodes()});
  $('nodeStatusFilter').addEventListener('click',function(e){var b=e.target.closest('button[data-f]');if(!b)return;S.status=b.getAttribute('data-f');$$('#nodeStatusFilter button').forEach(function(x){x.classList.toggle('on',x===b)});renderNodes()});
  $('nodeGroupFilter').addEventListener('change',function(){S.group=this.value;refreshGroupTree();renderNodes()});
  $('nodeSort').addEventListener('change',function(){S.sort=this.value;renderNodes()});
  $('nodeViewMode').addEventListener('click',function(e){var b=e.target.closest('button[data-m]');if(!b)return;S.viewMode=b.getAttribute('data-m');$$('#nodeViewMode button').forEach(function(x){x.classList.toggle('on',x===b)});renderNodes()});
  // 节点容器交互
  $('nodeContainer').addEventListener('change',function(e){
    if(e.target.classList.contains('t-check')){var id=e.target.getAttribute('data-id');if(e.target.checked)S.selected.add(id);else S.selected.delete(id);updateBulkBar()}
  });
  $('bulkAction').addEventListener('change',function(){$('bulkValue').style.display=this.value==='group'?'':'none'});
  $('bulkRun').onclick=runBulk;
  updateBulkSelection(); // 全选框位于 nodeContainer 之外，容器委托覆盖不到
  // 告警
  $('alertKindFilter').addEventListener('change',renderAlertsView);
  var ack=$('ackAllBtn');if(ack)ack.onclick=function(){askConfirm('确认全部告警','清除所有节点的告警状态？故障仍存在时会在下一轮重新告警。',function(){postJSON('/api/settings/alerts/ack-bulk',{all:true}).then(checkOK).then(function(r){toast('已确认 '+r.count+' 条','ok');loadAlerts(true)}).catch(function(e){toast(e.message||'操作失败','err')})})};
  // 事件 / 诊断
  $('eventsRefresh').onclick=function(){loadEvents(true);toast('已刷新','ok')};
  $('diagRefresh').onclick=function(){loadDiag(true)};
  $('slaRefresh').onclick=function(){loadSLA()};
  $('targetSearch').addEventListener('input',function(){targetState.search=this.value;renderTargetsTable()});
  $('targetGroup').addEventListener('change',function(){targetState.group=this.value;renderTargetsTable()});
  $('targetFilter').addEventListener('click',function(e){var b=e.target.closest('button[data-f]');if(!b)return;targetState.filter=b.getAttribute('data-f');$$('#targetFilter button').forEach(function(x){x.classList.toggle('on',x===b)});renderTargetsTable()});
  $('targetRange').addEventListener('click',function(e){var b=e.target.closest('button[data-h]');if(!b)return;targetState.hours=+b.getAttribute('data-h');$$('#targetRange button').forEach(function(x){x.classList.toggle('on',x===b)});loadTargetHistory()});
  $('targetExport').onclick=exportTargets;$('targetImportBtn').onclick=importTargets;
  // 时间范围选择：概览与分析都走数据库历史聚合（S.trend 只有约 5 分钟内存数据）
  $('rangeSelect').addEventListener('change',function(){S.range=+this.value||60;S.historyMode=true;loadOverviewHistory()});
  // 分析
  $('analyticsNode').addEventListener('change',renderAnalytics);
  // 命令面板
  $('cmdInput').addEventListener('input',function(){renderCmd(this.value)});
  $('cmdInput').addEventListener('keydown',function(e){
    if(e.key==='ArrowDown'){e.preventDefault();cmdMove(1)}else if(e.key==='ArrowUp'){e.preventDefault();cmdMove(-1)}
    else if(e.key==='Enter'){e.preventDefault();runCmd(S.cmdIndex)}
  });
  $('cmdOverlay').addEventListener('click',function(e){if(e.target===this)closeCmd()});
  $('cmdResults').addEventListener('click',function(e){var it=e.target.closest('.cmd-item');if(it)runCmd(+it.getAttribute('data-i'))});
  // 确认框按钮
  $('confirmOk').onclick=function(){var cb=confirmCb;if(cb&&cb()===false)return;closeConfirm()};
  }
  try{bindUI()}catch(err){console.error('[Hub Monitor] 界面事件绑定失败（多半是前端资源版本不一致，请强制刷新）',err)}
  // 全局键盘
  document.addEventListener('keydown',function(e){
    if((e.metaKey||e.ctrlKey)&&e.key.toLowerCase()==='k'){e.preventDefault();openCmd();return}
    if(e.key==='Escape'){closeCmd();closeDetail();closeConfirm();if(window.innerWidth<900)$('sidebar').classList.remove('mobile-open')}
  });
  // history 路由
  window.addEventListener('popstate',function(){var v=(location.hash||'#/dashboard').replace('#/','');navigate(v)});
  // 访客导航白名单：未登录用户只显示 概览 / 节点 / 分析。
  // "节点"额外受设置里的"游客可见节点页"开关控制；数据层 IP/MAC 脱敏
  // 由后端 /api/stats 保证，与这里的界面隐藏相互独立。
  if(!CFG.isAdmin){
    $$('.side-link[data-view]').forEach(function(b){
      var v=b.getAttribute('data-view');
      if(v!=='dashboard'&&v!=='analytics'&&(v!=='nodes'||!CFG.guestNodes))b.style.display='none';
    });
    var ot=document.getElementById('opsTitle');if(ot)ot.style.display='none';
    var st=document.getElementById('sysTitle');if(st)st.style.display='none';
    if(!CFG.guestNodes){
      var gt=document.getElementById('groupsTitle');if(gt)gt.style.display='none';
      var sg=$('sidebarGroups');if(sg)sg.style.display='none';
    }
  }
  // 启动
  var initial=(location.hash||'#/dashboard').replace('#/','');navigate(initial);
  loadAll();
  setInterval(function(){loadStats();loadOverview();if(S.view==='analytics')renderAnalytics()},5000);
  setInterval(function(){if(S.view==='alerts')loadAlerts()},30000);
  setInterval(function(){if(S.view==='events')loadEvents()},60000);
  // PWA
  if('serviceWorker' in navigator&&(location.protocol==='https:'||['localhost','127.0.0.1'].indexOf(location.hostname)>=0)){
    window.addEventListener('load',function(){navigator.serviceWorker.register('/sw.js',{scope:'/'}).catch(function(){})});
  }
})();

