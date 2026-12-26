'use strict';
/* Loomy2API 控制台前端。
 *
 * 结构、组件与交互语义完整复刻蓝本 workbuddy2api-panel（账号池 / 用量 / 积分构成 /
 * 模型 / 配置 / 日志六视图 + trange 时间控件 + SVG 用量图 + 模型锁池 + 积分账本 +
 * 请求记录 + 错误汇总 + 备注 + 主题三态），数据端点全部接 Loomy 真实上游：
 *   - 账号运维：登录 / 签到（first-login 幂等）/ 余额 / 暂停选号 / 解冻 / 禁用 / 移除；
 *   - 积分口径：每日赠送（登录后刷新 5000、次日周期到期）+ 长期积分（不到期），
 *     扣费顺序（活动/兑换码 → 长期）由上游执行，面板只做拆分镜像；
 *   - 蓝本专有功能（OAuth 浏览器登录、成长任务、旅行、活跃上报、开学季券码）
 *     在 Loomy 抓包核对后确认上游无对应端点，不搬空壳。
 *
 * 蓝本的踩坑注释一并移植并保留出处（TDZ、CSP、SVG title、innerHTML 转义等）。 */

/* ── 状态 ─────────────────────────────────────────────────────────── */
const LS_KEY = 'loomy2api.key', LS_THEME = 'loomy2api.theme';
/* 账号备注的来源是后端（overview 每行的 remark 字段），这里只放内存索引。 */
let remarksCache = null;
let theme = localStorage.getItem(LS_THEME) || 'auto';   // auto | light | dark
let view = 'accounts';
let overviewData = null, cfgLoaded = null;
let logPin = true;
let refTimer = null;
let smsMsgID = '';
/* 视图级筛选状态（模块级声明放文件顶部，避开顶层 go() 早于声明执行的 TDZ）。 */
let mdAll = [];
let mdFilter = { q: '', cap: '', effort: '', promo: '', sort: 'default' };
let usDim = 'account', usCreditDim = 'account', usSort = 'total';
let usageData = null;
let reqFilter = { q: '', outcome: '', retried: '' };
let reqEntries = [];

const $ = id => document.getElementById(id);

/* ── 主题 ─────────────────────────────────────────────────────────── */
/* 三态翻转（跟随系统 → 浅色 → 深色），点击总是切到下一个明确态。 */
function effTheme() {
  return theme === 'auto' ? (matchMedia('(prefers-color-scheme: light)').matches ? 'light' : 'dark') : theme;
}
function applyTheme() {
  const eff = effTheme();
  document.documentElement.dataset.theme = eff;
  $('icoTheme').innerHTML = eff === 'light'
    ? '<circle cx="8" cy="8" r="3"/><path d="M8 1v2M8 13v2M1 8h2M13 8h2M3.2 3.2l1.4 1.4M11.4 11.4l1.4 1.4M12.8 3.2l-1.4 1.4M4.6 11.4l-1.4 1.4"/>'
    : '<path d="M13.2 9.6A5.6 5.6 0 0 1 6.4 2.8a5.6 5.6 0 1 0 6.8 6.8z"/>';
  $('btnTheme').title = '当前：' + ({ auto: '跟随系统', light: '浅色', dark: '深色' }[theme]) + '（点击切换）';
}
$('btnTheme').onclick = () => {
  theme = theme === 'auto' ? 'light' : theme === 'light' ? 'dark' : 'auto';
  localStorage.setItem(LS_THEME, theme);
  applyTheme();
};
applyTheme();

/* ── 手机抽屉导航（≤760px；桌面按钮隐藏、类名无副作用） ─────────────── */
const navEl = document.querySelector('.nav'), navScrim = $('navScrim'), btnNav = $('btnNav');
function navSet(open) {
  if (!navEl || !navScrim) return;
  navEl.classList.toggle('open', open);
  navScrim.classList.toggle('on', open);
  document.body.classList.toggle('nav-open', open);
  if (btnNav) btnNav.setAttribute('aria-expanded', String(open));
}
if (btnNav && navScrim) {
  btnNav.onclick = () => navSet(!navEl.classList.contains('open'));
  navScrim.onclick = () => navSet(false);
}
addEventListener('keydown', e => { if (e.key === 'Escape') navSet(false); });

/* ── 请求 ─────────────────────────────────────────────────────────── */
async function api(path, opts = {}) {
  const h = Object.assign({}, opts.headers || {});
  const k = localStorage.getItem(LS_KEY);
  if (k) h['Authorization'] = 'Bearer ' + k;
  if (opts.body) h['Content-Type'] = 'application/json';
  const r = await fetch('/panel/api/' + path, Object.assign({}, opts, { headers: h }));
  // status 挂到错误上：调用方靠它区分「可重试的抖动」与「重试无意义的终态」。
  if (r.status === 401) { openKey(); const e = new Error('密钥无效或未填写'); e.status = 401; throw e; }
  const d = await r.json().catch(() => ({}));
  if (!r.ok) { const e = new Error(d.error || ('HTTP ' + r.status)); e.status = r.status; throw e; }
  return d;
}
function toast(msg, cls) {
  const el = document.createElement('div');
  el.className = 'tst ' + (cls || '');
  el.textContent = msg;
  $('toasts').appendChild(el);
  setTimeout(() => el.remove(), 3600);
}
// esc 文本/属性双安全转义。不能只用 div.innerHTML（它转义 <>& 但不转义引号），
// 否则字符串拼进 HTML 属性（如 title="uid: ..."）时引号可闭合属性并注入事件处理器。
// 显式替换 5 个字符：& < > " '（& 必须最先，避免二次转义）。
function esc(s) {
  return String(s == null ? '' : s)
    .replace(/&/g, '&amp;')
    .replace(/</g, '&lt;')
    .replace(/>/g, '&gt;')
    .replace(/"/g, '&quot;')
    .replace(/'/g, '&#39;');
}
/* ── 分页（所有长列表共用）───────────────────────────────────────────
   台账数据本来就在内存里，分页不是为了少取，是为了别把几百行一次塞进 DOM：
   136 个账号 = 1300+ 个单元格，一次重渲染会明显卡顿，页面也会长得难用。
   状态按 key 分开存，每页条数记 localStorage；筛选条件变化时回到第 1 页。 */
const PG = {};
const PG_TOTAL = {};
const PG_RENDER = {};
const PG_SIZES = [10, 20, 50, 100, 200];
const PG_DEFAULT = 20;
const LAST = {};          // 各列表最近一次的数据（换页时重渲染用）

function pgState(key, total) {
  let st = PG[key];
  if (!st) {
    let size = PG_DEFAULT;
    try {
      const saved = Number(localStorage.getItem('pg.size.' + key));
      if (PG_SIZES.indexOf(saved) >= 0) size = saved;
    } catch (e) { /* 隐私模式忽略 */ }
    st = PG[key] = { page: 0, size: size, sig: null };
  }
  const pages = Math.max(1, Math.ceil(total / st.size));
  if (st.page > pages - 1) st.page = pages - 1;
  if (st.page < 0) st.page = 0;
  return st;
}

// pgSig 筛选条件变了就翻回第一页：否则「第 5 页」在结果只剩 2 条时会显示空表。
function pgSig(key, sig) {
  const st = PG[key];
  if (!st) { pgState(key, 0); }
  const s = PG[key];
  if (s.sig !== sig) { s.sig = sig; s.page = 0; }
}

// pgApply 切片 + 记总数 + 挂分页条；返回当前页该渲染的行。
function pgApply(tbId, key, list) {
  const st = pgState(key, list.length);
  PG_TOTAL[key] = list.length;
  const start = st.page * st.size;
  pgFoot(tbId, key, list.length, st);
  return list.slice(start, start + st.size);
}

function pgBtn(key, d, label, dis, on) {
  return '<button class="pg-btn' + (on ? ' on' : '') + '" data-pg="' + key + '" data-d="' + d + '"' +
    (dis ? ' disabled' : '') + '>' + label + '</button>';
}

// pgHtml 分页条内容。
//
// 「每页条数」选择器**无条件**渲染，只有页码按钮在单页时省掉：它自己是唯一能改回
// 条数的地方，一旦跟着分页条一起消失就是死局 —— 实测踩过：选 200 条/页 + 166 个
// 账号 = 单页，分页条没了，切不回来。
function pgHtml(key, total, st) {
  const pages = Math.max(1, Math.ceil(total / st.size));
  const cur = st.page;
  let nav = '';
  if (pages > 1) {
    const nums = [];
    if (pages <= 7) {
      for (let i = 0; i < pages; i++) nums.push(i);
    } else {
      const keep = {};
      [0, pages - 1, cur - 1, cur, cur + 1].forEach(i => { if (i >= 0 && i < pages) keep[i] = 1; });
      const arr = Object.keys(keep).map(Number).sort((a, b) => a - b);
      for (let i = 0; i < arr.length; i++) {
        if (i && arr[i] - arr[i - 1] > 1) nums.push(-1);
        nums.push(arr[i]);
      }
    }
    nav = pgBtn(key, 'prev', '‹ 上一页', cur === 0) +
      nums.map(i => i < 0 ? '<span class="pg-gap">…</span>' : pgBtn(key, i, String(i + 1), false, i === cur)).join('') +
      pgBtn(key, 'next', '下一页 ›', cur >= pages - 1);
  }
  const sizeOpts = PG_SIZES.map(n =>
    '<option value="' + n + '"' + (n === st.size ? ' selected' : '') + '>' + n + ' 条/页</option>').join('');
  return '<div class="pg">' + nav +
    '<span class="pg-info">共 ' + total + ' 条' +
    (pages > 1 ? ' · 第 ' + (cur + 1) + '/' + pages + ' 页' : '') + '</span>' +
    '<select class="pg-size" data-pgsize="' + key + '">' + sizeOpts + '</select>' +
    '</div>';
}

// pgFoot 在表格下方挂/更新分页条；**只有列表为空时**才移除。
//
// 早先的「一页装得下就移除」看着省地方，实际是个死局：每页条数的选择器就在这条
// 上，选了 200 条/页 + 166 个账号 = 单页，分页条消失 → 再也切不回 20 条/页。
// 所以单页时只省掉页码按钮（见 pgHtml），保留「共 N 条 + 每页条数」。
//
// 分页条**不能**放进 <tfoot>：账号表这类宽表在 .tbl-wrap 里横向滚动
// （实测表 1236px / 容器 927px），tfoot 会跟着表格一起被滚出右边界，等于没有。
// 所以挂在滚动容器之外的一个 div 上，宽度跟随容器，任何滚动位置都看得见。
function pgFoot(tbId, key, total, st) {
  const tb = $(tbId);
  if (!tb) return;
  const table = tb.closest('table');
  if (!table) {
    // 非表格容器（积分构成的卡片网格）：分页条直接挂在容器后面。
    const id = 'pg-' + key;
    let bar = document.getElementById(id);
    if (total === 0) {
      if (bar && bar.parentElement) bar.parentElement.removeChild(bar);
      return;
    }
    if (!bar) {
      bar = document.createElement('div');
      bar.id = id;
      bar.className = 'pgf';
      bar.setAttribute('data-pgkey', key);
      tb.parentElement.insertBefore(bar, tb.nextSibling);
    }
    bar.innerHTML = pgHtml(key, total, st);
    return;
  }
  // 找到最近的横向滚动容器（.tbl-wrap）；有就挂到它外面。
  let host = table;
  const wrap = table.parentElement;
  if (wrap && getComputedStyle(wrap).overflowX === 'auto') host = wrap;

  const id = 'pg-' + key;
  let bar = document.getElementById(id);
  if (total === 0) {
    if (bar && bar.parentElement) bar.parentElement.removeChild(bar);
    return;
  }
  if (!bar) {
    bar = document.createElement('div');
    bar.id = id;
    bar.className = 'pgf';
    bar.setAttribute('data-pgkey', key);
    host.parentElement.insertBefore(bar, host.nextSibling);
  }
  bar.innerHTML = pgHtml(key, total, st);
}

// 事件委托：换页 / 改每页条数。重渲染会换掉 innerHTML，委托式监听不会丢。
document.addEventListener('click', ev => {
  const b = ev.target.closest('button[data-pg]');
  if (!b || b.disabled) return;
  const key = b.dataset.pg, d = b.dataset.d, st = PG[key];
  if (!st) return;
  const pages = Math.max(1, Math.ceil((PG_TOTAL[key] || 0) / st.size));
  // data-d：'prev' / 'next' / 目标页索引。之前正数一律当"下一页"，点页码只前进一页。
  st.page = d === 'prev' ? Math.max(0, st.page - 1)
    : d === 'next' ? Math.min(pages - 1, st.page + 1)
    : Math.max(0, Math.min(pages - 1, Number(d) || 0));
  if (PG_RENDER[key]) PG_RENDER[key]();
});
document.addEventListener('change', ev => {
  const s = ev.target.closest('select[data-pgsize]');
  if (!s) return;
  const key = s.dataset.pgsize, st = PG[key];
  if (!st) return;
  st.size = Number(s.value) || PG_DEFAULT;
  st.page = 0;
  try { localStorage.setItem('pg.size.' + key, String(st.size)); } catch (e) {}
  if (PG_RENDER[key]) PG_RENDER[key]();
});

function ago(iso) {
  if (!iso) return '—';
  const t = new Date(iso).getTime();
  if (isNaN(t)) return '—';
  const sec = Math.max(0, (Date.now() - t) / 1000);
  if (sec < 60) return '刚刚';
  if (sec < 3600) return Math.floor(sec / 60) + ' 分钟前';
  if (sec < 86400) return Math.floor(sec / 3600) + ' 小时前';
  return Math.floor(sec / 86400) + ' 天前';
}
function dur(sec) {
  sec = Math.max(0, Math.round(Number(sec || 0)));
  if (!sec) return '0s';
  const d = Math.floor(sec / 86400), h = Math.floor(sec % 86400 / 3600), m = Math.floor(sec % 3600 / 60);
  return (d ? d + 'd' : '') + (h ? h + 'h' : '') + (!d ? m + 'm' : '');
}

/* ── 时间范围控件（用量 / 请求记录共用）────────────────────────────────
   为什么区间一律由前端算好再发：
     - 「今天」必须是**浏览器本地时区**的 00:00 起。服务端时区未必与浏览器一致
       （容器常挂 TZ=Asia/Shanghai，而浏览器可能在任何时区），让服务端算"今天"
       会在跨时区时切错日子。
     - 「自定义」本来就是用户挑的具体时刻，没有任何服务端推导空间。
   滚动预设（近 N 小时/天）则保留 hours 参数：服务端整点对齐的滚动窗口与旧
   行为逐位一致，前端自己减 N 小时会多算/少算一个边界桶。 */
const TRANGE_PRESETS = [
  ['today', '今天'],
  ['24', '近 24 小时'],
  ['72', '近 3 天'],
  ['168', '近 7 天'],
  ['720', '近 30 天'],
  ['0', '全部历史'],
  ['custom', '自定义…'],
];
const TRANGE_DEFAULT = '72';
const trangeStates = new Map(); // hostId → { preset, from: Date|null, to: Date|null }

function dtLocalValue(d) {
  const p = n => String(n).padStart(2, '0');
  return d.getFullYear() + '-' + p(d.getMonth() + 1) + '-' + p(d.getDate()) + 'T' +
    p(d.getHours()) + ':' + p(d.getMinutes());
}
function dtLocalParse(s) {
  if (!s) return null;
  const d = new Date(s);
  return isNaN(d.getTime()) ? null : d;
}
function trangeMidnight() {
  const d = new Date();
  d.setHours(0, 0, 0, 0);
  return d;
}
function trangeState(id) {
  if (!trangeStates.has(id)) {
    trangeStates.set(id, { preset: TRANGE_DEFAULT, from: trangeMidnight(), to: new Date() });
  }
  return trangeStates.get(id);
}
// trangeRender 画出控件骨架（幂等：重复调用会保留当前状态）。
function trangeRender(id) {
  const host = $(id);
  if (!host) return;
  const st = trangeState(id);
  const custom = st.preset === 'custom';
  host.innerHTML =
    '<select aria-label="时间范围">' +
    TRANGE_PRESETS.map(([v, label]) =>
      '<option value="' + v + '"' + (v === st.preset ? ' selected' : '') + '>' + esc(label) + '</option>').join('') +
    '</select>' +
    '<span class="tr-custom"' + (custom ? '' : ' hidden') + '>' +
    '<input type="datetime-local" class="tr-from" value="' + esc(st.from ? dtLocalValue(st.from) : '') + '" aria-label="起始时间">' +
    '<span class="tr-sep">→</span>' +
    '<input type="datetime-local" class="tr-to" value="' + esc(st.to ? dtLocalValue(st.to) : '') + '" aria-label="结束时间">' +
    '</span>';
  const preset = host.querySelector('select');
  if (preset) preset.onchange = () => {
    st.preset = preset.value;
    // 从别的预设切到自定义时，把区间重置为"今天 00:00 → 现在"，
    // 免得用户上次留下的半年区间被无声沿用。
    if (st.preset === 'custom' && (!st.from || !st.to)) { st.from = trangeMidnight(); st.to = new Date(); }
    trangeRender(id);
    trangeEmit(id);
  };
  const fromEl = host.querySelector('.tr-from');
  const toEl = host.querySelector('.tr-to');
  const readCustom = () => {
    st.from = dtLocalParse(fromEl.value);
    st.to = dtLocalParse(toEl.value);
    // 起止颠倒就地标红（不静默纠正：用户可能正输到一半）。
    const bad = st.from && st.to && st.from > st.to;
    fromEl.classList.toggle('tr-bad', !!bad);
    toEl.classList.toggle('tr-bad', !!bad);
    if (bad) return;
    trangeEmit(id);
  };
  if (fromEl) fromEl.onchange = readCustom;
  if (toEl) toEl.onchange = readCustom;
}
const trangeHandlers = new Map();
// trangeBind 渲染控件并登记变化回调。**不**在绑定时触发回调：各视图的首次加载
// 由 go() 统一驱动，这里再触发一次会让打开页面时打两遍接口。
function trangeBind(id, onChange, preset) {
  trangeHandlers.set(id, onChange);
  if (preset) trangeState(id).preset = preset;
  trangeRender(id);
}
function trangeEmit(id) {
  const fn = trangeHandlers.get(id);
  if (fn) fn();
}
// trangeQuery 把当前选择翻译成查询参数。
//   rolling=true  → 滚动预设发 hours（服务端整点对齐），今天/自定义发 from/to
//   rolling=false → 一律发 from/to（线性日志，前端算区间更直观）。
// 「全部历史」：**用量**必须显式发 hours=0 —— 后端「不给参数」的默认是短窗口，
// 空查询会让「全部历史」静默变成 24h（蓝本 issue #121 的同族坑）。
function trangeQuery(id, rolling) {
  const st = trangeState(id);
  const q = new URLSearchParams();
  const sec = d => Math.floor(d.getTime() / 1000);
  if (st.preset === 'custom') {
    if (st.from) q.set('from', sec(st.from));
    if (st.to) q.set('to', sec(st.to));
    return q;
  }
  if (st.preset === 'today') {
    q.set('from', sec(trangeMidnight()));
    return q;
  }
  if (st.preset === '0') {
    if (rolling) q.set('hours', '0');
    return q;
  }
  if (rolling) { q.set('hours', st.preset); return q; }
  q.set('from', sec(new Date(Date.now() - Number(st.preset) * 3600 * 1000)));
  return q;
}
// trangeLabel 人读口径，用于「用量总览」右上角这类需要回显区间的位置。
function trangeLabel(id) {
  const st = trangeState(id);
  const found = TRANGE_PRESETS.find(p => p[0] === st.preset);
  if (st.preset !== 'custom') return found ? found[1] : '';
  if (!st.from && !st.to) return '自定义';
  const f = d => d ? (d.getMonth() + 1) + '-' + String(d.getDate()).padStart(2, '0') + ' ' +
    String(d.getHours()).padStart(2, '0') + ':' + String(d.getMinutes()).padStart(2, '0') : '…';
  return f(st.from) + ' → ' + f(st.to);
}

/* ── 列排序 ────────────────────────────────────────────────────────
   点表头切换 升序/降序；只有「账号池」和「请求记录」开了表头排序 ——
   用量/模型目录本来就有自己的排序下拉，再叠一套表头排序只是噪音。 */
const SORT = {};
// DESC_FIRST 首次点击按降序排的列（其余按升序）。
const DESC_FIRST = new Set(['credit', 'ok', 'inflight', 'usage', 'last',
  'latency', 'tokens', 'points']);

function sortState(key, defField, defDir) {
  if (!SORT[key]) SORT[key] = { field: defField, dir: defDir };
  return SORT[key];
}

// sortApply 按当前排序状态返回新数组（不改原数组）。
function sortApply(key, rows, getters, defField, defDir) {
  const st = sortState(key, defField, defDir);
  const g = getters[st.field] || getters[defField];
  const out = rows.slice();
  out.sort((a, b) => {
    const va = g(a), vb = g(b);
    if (va === vb) return 0;
    return (va < vb ? -1 : 1) * st.dir;
  });
  return out;
}

// sortMark 把 ▲/▼ 标在当前排序列上（表头由 render 后统一刷新）。
function sortMark(tbId, key) {
  const tb = $(tbId);
  const table = tb && tb.closest('table');
  const st = SORT[key];
  if (!table || !st) return;
  table.querySelectorAll('th[data-sort]').forEach(th => {
    const on = th.dataset.sort === st.field;
    th.classList.toggle('sorted', on);
    if (on) th.dataset.dir = st.dir > 0 ? 'asc' : 'desc';
    else th.removeAttribute('data-dir');
  });
}

// 表头点击：同列再点切方向，换列则从升序开始，并翻回第一页。
document.addEventListener('click', ev => {
  const th = ev.target.closest('th[data-sort]');
  if (!th) return;
  const table = th.closest('table');
  const key = table && table.dataset.sortkey;
  if (!key) return;
  const st = sortState(key, th.dataset.sort, 1);
  const field = th.dataset.sort;
  if (st.field === field) {
    st.dir = -st.dir;   // 同一列再点：翻转方向
  } else {
    // 数值列首次点击从大到小（积分/耗时/Token 这些「最大的最该先看」）；
    // 到期要的是「最快过期的先看」，状态要的是「可用的先看」，都用升序。
    st.field = field;
    st.dir = DESC_FIRST.has(field) ? -1 : 1;
  }
  if (PG[key]) PG[key].page = 0;
  if (PG_RENDER[key]) PG_RENDER[key]();
});

/* ── 账号池：状态筛选 + 到期信息（原「积分到期提醒」表并入这里）── */
let accFilter = 'all';

// accDue 每日赠送积分的到期信息；没有每日余额返回 null。
function accDue(a) {
  const bal = Number(a && a.daily_balance || 0);
  if (!bal || !a.daily_cycle_date) return null;
  const cyc = new Date(a.daily_cycle_date + 'T00:00:00');
  if (isNaN(cyc.getTime())) return null;
  const exp = new Date(cyc.getTime() + 86400000);
  const days = Math.max(0, Math.ceil((exp.getTime() - Date.now()) / 86400000));
  return { days: days, remain: bal, quota: Number(a.daily_quota || 0), exp: exp,
           checked: !!a.checkin_done };
}

// accRank 状态排序权重：可用 < 冷却 < 暂停 < 禁用。
function accRank(a) {
  if (a && a.disabled) return 3;
  if (a && a.paused) return 2;
  const cool = Math.max(Number(a && a.cooldown_seconds_left || 0), Number(a && a.breaker_seconds_left || 0));
  if (cool > 0) return 1;
  return a && a.session_valid ? 0 : 1;
}

function accMatch(a, f) {
  if (!f || f === 'all') return true;
  if (f === 'due') return !!accDue(a);
  if (f === 'disabled') return !!a.disabled;
  if (f === 'paused') return !!a.paused && !a.disabled;
  if (f === 'fallback') return Number(a.model_mismatches || 0) > 0;
  if (f === 'ok') return accRank(a) === 0;
  if (f === 'cool') return accRank(a) === 1 && !a.disabled && !a.paused;
  return true;
}

const ACC_GET = {
  name: a => String(a.name || '').toLowerCase(),
  status: a => accRank(a),
  credit: a => Number(a.available || 0),
  ok: a => Number(a.success_count || 0),
  inflight: a => Number(a.inflight || 0),
  fallback: a => Number(a.model_mismatches || 0),
  usage: a => Number((a.token_usage || {}).total_tokens || 0),
  due: a => { const d = accDue(a); return d ? d.days : 9999; },
  last: a => Number(a.last_success || 0),
};

const REQ_GET = {
  time: e => Number(e && e.t || 0),
  status: e => Number(e && e.status || 0),
  attempts: e => Number(e && e.attempts || 0),
  latency: e => Number(e && e.latency_ms || 0),
  tokens: e => Number(e && e.prompt || 0) + Number(e && e.completion || 0),
  points: e => Number(e && e.points || 0),
};

/* ── 数字格式 ─────────────────────────────────────────────────────── */
function fmtTok(n) {
  n = Number(n || 0);
  if (n >= 1e9) return (n / 1e9).toFixed(2) + 'B';
  if (n >= 1e6) return (n / 1e6).toFixed(2) + 'M';
  if (n >= 1e3) return (n / 1e3).toFixed(1) + 'k';
  return String(n);
}
function fmtRate(v) {
  const n = Number(v || 0);
  if (!n || !Number.isFinite(n)) return '—';
  return (n >= 100 ? Math.round(n) : n.toFixed(1)) + ' tok/s';
}
function fmtMs(ms) {
  ms = Number(ms || 0);
  if (!ms) return '—';
  if (ms >= 1000) return (ms / 1000).toFixed(2) + 's';
  return Math.round(ms) + 'ms';
}
function trimFixed(s) {
  if (!String(s).includes('.')) return String(s);
  return String(s).replace(/0+$/, '').replace(/\.$/, '');
}
function fmtPoints(n) {
  const v = Number(n || 0);
  if (!Number.isFinite(v)) return '—';
  return v.toLocaleString('zh-CN');
}
function fmtLocalDateTime(ms) {
  if (!ms) return '—';
  return new Date(ms).toLocaleString('zh-CN', { hour12: false });
}

/* ── 密钥门 ───────────────────────────────────────────────────────── */
function openKey() { $('keyVeil').classList.add('on'); setTimeout(() => $('keyInput').focus(), 60); }
$('btnKey').onclick = async () => {
  const v = $('keyInput').value.trim();
  if (!v) return;
  localStorage.setItem(LS_KEY, v);
  try {
    await api('overview');
    $('keyErr').hidden = true;
    $('keyVeil').classList.remove('on');
    start();
  } catch (e) { $('keyErr').hidden = false; }
};
$('keyInput').addEventListener('keydown', e => { if (e.key === 'Enter') $('btnKey').click(); });

// 登出：api_key 是唯一凭据（服务端只做 Bearer 比对，无会话无 cookie 可失效），
// 所以"登出"= 清掉本机保存的密钥并重载——重载把内存里的定时器与已渲染数据一并清空，
// 无密钥时 start() 的首次请求 401 会自动弹回密钥门（data-lock="1"，不可绕过）。
$('btnLogout').onclick = () => {
  if (!confirm('登出将清空本机保存的密钥，需要重新输入才能进入面板。确认登出？')) return;
  localStorage.removeItem(LS_KEY);
  location.reload();
};

/* ── 路由 ─────────────────────────────────────────────────────────── */
const TITLES = { accounts: '账号池', usage: '用量', packages: '积分构成', invites: '邀请码', models: '模型与档位', proxy: '代理池', config: '配置', logs: '运行日志' };
function go(v) {
  navSet(false);
  view = v;
  document.querySelectorAll('.view').forEach(s => s.hidden = s.id !== 'view-' + v);
  document.querySelectorAll('.nav a').forEach(a => a.classList.toggle('on', a.dataset.view === v));
  $('ttl').textContent = TITLES[v];
  if (v === 'models' && !$('mdBody').children.length) loadModels();
  if (v === 'config') loadConfig();
  if (v === 'logs') loadLogs();
  if (v === 'usage') loadUsage();
  if (v === 'packages') loadPackages();
  if (v === 'invites') loadInvites();
  if (v === 'proxy') loadProxy();
}
document.querySelectorAll('.nav a').forEach(a => a.onclick = e => { e.preventDefault(); go(a.dataset.view); history.replaceState(null, '', '#' + a.dataset.view); });
/* 首次进入延到本轮脚本求值之后再 go()。
   go() 会同步触发视图数据加载，而这些函数读到的模块级变量在文件后半段才初始化——
   直接深链 #usage / #packages 打开页面时会踩 TDZ（"Cannot access 'x' before
   initialization"），表现为该页永远显示"读取失败"，点导航进去却正常（蓝本实证坑）。 */
setTimeout(() => {
  const hash = (location.hash || '#accounts').slice(1);
  go(hash in TITLES ? hash : 'accounts');
}, 0);

/* ── 账号池 ───────────────────────────────────────────────────────── */
function accountStatus(s, now) {
  if (s.disabled) return { cls: 'off', tag: '<span class="tag bad">已禁用</span>' };
  // 暂停选号：与禁用同属「不可选」，但照常签到/刷额度保号。
  if (s.paused) return { cls: 'off', tag: '<span class="tag warn">已暂停选号</span>' };
  // 登录态存疑：上游刚回过 401，正在复核（复核也 401 才判死）。
  // 排在冷却前面：它现在不接单的原因是凭证可疑，不是被限流。
  if (s.session_suspect) {
    const tip = '上游刚返回 401，正在复核登录态（复核也 401 才判为失效）\n已在池外，不参与选号';
    return { cls: 'cool', tag: '<span class="tag warn" title="' + esc(tip) + '">登录态复核中'
      + (s.session_suspect_left ? ' · ' + dur(s.session_suspect_left) : '') + '</span>' };
  }
  const cool = Math.max(Number(s.cooldown_seconds_left || 0), Number(s.breaker_seconds_left || 0));
  if (cool > 0) {
    const bl = Number(s.breaker_seconds_left || 0);
    const kind = bl >= Number(s.cooldown_seconds_left || 0) && bl > 0 ? '熔断'
      : (s.cooldown_kind === 'hard' ? '额度冷却' : '限流冷却');
    return { cls: 'cool', tag: '<span class="tag warn">' + kind + ' · ' + dur(cool) + '</span>' };
  }
  // session_valid = 手里还有凭证（上游拒绝后才清空）。本地「到期」不是判据：
  // 上游不返回过期时间，本地到期日是按客户端申请值编的估计值。
  if (!s.session_valid) return { cls: 'off', tag: '<span class="tag bad">登录态失效</span>' };
  return { cls: '', tag: '<span class="tag ok">可用</span>' };
}

// ageCell 役龄展示：一律报「已服役 N 天」（事实）而不是「剩余 N 天」（估计值）。
// 超过客户端申请的 14 天只标黄提示，不代表不可用 —— 上游照常服务，死活看 401。
function ageCell(s) {
  const age = s.session_age_days;
  if (age == null) return '';
  const txt = ' · 已服役 ' + Number(age).toFixed(1) + 'd';
  let tip = '该凭证已服役 ' + Number(age).toFixed(1) + ' 天';
  if (s.observed_lifetime_days != null) {
    tip += '\n同类凭证实测寿命：' + Number(s.observed_lifetime_days).toFixed(1) + ' 天';
  }
  if (s.session_stale) {
    tip += '\n已超过客户端申请的 14 天（那是申请值、不是上游下发的到期时间）'
      + '\n仍在上游正常使用：凭证死活以上游 401 为准';
    return '<span class="stale-age" title="' + esc(tip) + '">' + txt + '</span>';
  }
  return '<span title="' + esc(tip) + '">' + txt + '</span>';
}

// modelLocksHtml 账号行内的模型级限流小框（数据是 account.model_cooldowns =
// {model: {seconds_left, reason}}）。
function modelLocksHtml(cooldowns, now) {
  const entries = Object.entries(cooldowns || {}).filter(([, v]) => v && Number(v.seconds_left) > 0);
  if (!entries.length) return '';
  return '<div class="rate-limits">' + entries.map(([model, v]) => {
    const until = now + Number(v.seconds_left) * 1000;
    const isBusy = !!(v.busy);
    const title = model + (isBusy ? '\n上游繁忙 429 退避（该号 × 该模型）' : '\n模型级限流') +
      (v.busy_streak ? '\n连续繁忙 × ' + v.busy_streak + '（递增阶梯，下次命中升档）' : '') +
      (v.reason ? '\n原因：' + v.reason : '') +
      '\n预计恢复：' + fmtLocalDateTime(until) + '（剩余 ' + dur(v.seconds_left) + '）';
    return '<div class="rate-limit' + (isBusy ? ' model-unavailable' : '') + '" title="' + esc(title) + '"><b>' + esc(model) +
      '</b><span>' + esc('剩余 ' + dur(v.seconds_left)) + '</span></div>';
  }).join('') + '</div>';
}

function renderAccounts(list) {
  const tb = $('accBody');
  LAST.acc = list;
  const visible = list.filter(a => accMatch(a, accFilter));
  const pageRows = pgApply('accBody', 'acc', sortApply('acc', visible, ACC_GET, 'name', 1));
  sortMark('accBody', 'acc');
  if (!list.length) {
    tb.innerHTML = '<tr><td colspan="11"><div class="empty"><div class="big">账号池是空的</div>点击右上角「添加账号」，用手机号 + 密码或验证码登录一个 Loomy 账号</div></td></tr>';
    return;
  }
  if (!visible.length) {
    tb.innerHTML = '<tr><td colspan="11"><div class="empty">当前筛选没有匹配的账号</div></td></tr>';
    return;
  }
  const now = Date.now();
  // 有可用余额 → 进度条按自身 剩余/池内最高；未知 → 空条。
  const maxCred = Math.max(1, ...list.map(s => Number(s.available || 0)));
  tb.innerHTML = pageRows.map(s => {
    const st = accountStatus(s, now);
    const err = s.last_error ? '<div class="hint" style="font-size:11.5px;color:var(--ink-3);margin-top:3px">' + esc(s.last_error) + '</div>' : '';
    // 上次测活摘要（内存态）：挂在状态列下面，点「测活」可重跑并看完整响应。
    const lp = s.last_probe;
    const lpTip = lp ? '上次测活：' + probeVerdictText(lp.verdict) + '\n模型：' + (lp.model || '—') +
      '\n结果：' + (lp.summary || '—') + '\n耗时：' + fmtMs(lp.latency_ms) + ' · 消耗 ' + fmtPoints(lp.points) + ' 分' : '';
    const lpLine = lp ? '<div class="hint" style="font-size:11.5px;color:var(--ink-3);margin-top:3px" title="' + esc(lpTip) + '">测活 ' +
      esc(probeVerdictText(lp.verdict)) + ' · ' + ago(new Date(lp.at * 1000).toISOString()) + '</div>' : '';
    const locks = modelLocksHtml(s.model_cooldowns, now);
    // 模型一致性质量：mm = 回包 model 被静默换掉的次数，mc = 已核对次数。
    const mm = Number(s.model_mismatches || 0);
    const mc = Number(s.model_checks || 0);
    const mrate = Number(s.model_mismatch_rate || 0);
    const served = Object.entries(s.model_mismatch_served || {})
      .sort((a, b) => b[1] - a[1]).slice(0, 6)
      .map(([m, n]) => m + '×' + n).join('\n');
    const mmTip = mm
      ? '回包 model ≠ 请求 model：' + mm + ' 次 / 已核对 ' + mc + ' 次（' +
        Math.round(mrate * 100) + '%）' +
        (s.model_mismatch_last ? '\n最近：' + ago(new Date(s.model_mismatch_last * 1000).toISOString()) : '') +
        (served ? '\n实际执行：\n' + served : '') +
        '\n严格一致性开启时，这些请求会被丢弃并换号；此处计数用于识别低质量账号'
      : (mc ? '已核对 ' + mc + ' 次，暂未发现模型回落' : '尚无模型核对样本');
    const mmCell = mm
      ? '<span class="tag ' + (mrate >= 0.3 && mm >= 5 ? 'bad' : 'warn') + '" title="' + esc(mmTip) + '">' +
        mm + ' / ' + mc + ' · ' + Math.round(mrate * 100) + '%</span>'
      : '<span class="muted" title="' + esc(mmTip) + '">—</span>';
    const avail = Number(s.available || 0);
    const pct = Math.min(100, Math.round(avail / maxCred * 100));
    // 额度口径 tooltip（抓包核对过的三分法）：每日登录后刷新 5000，扣费先活动后长期。
    let credTip = '可用 ' + fmtPoints(avail);
    if (s.permanent != null) credTip += '\n长期积分：' + fmtPoints(s.permanent);
    if (s.daily_balance != null) credTip += '\n每日剩余：' + fmtPoints(s.daily_balance) +
      (s.daily_quota ? ' / ' + fmtPoints(s.daily_quota) : '');
    if (s.daily_cycle_date) credTip += '\n每日周期：' + s.daily_cycle_date + (s.checkin_done ? '（已签到）' : '（未签到）');
    credTip += '\n更新于：' + (s.quota_updated_at ? ago(new Date(s.quota_updated_at * 1000).toISOString()) : '未刷新');
    const tu = s.token_usage || {};
    const req = tu.request_count || 0;
    const latency = fmtMs(tu.last_latency_ms);
    const rate = fmtRate(tu.last_tokens_per_second);
    // 参考面板「用量」是累计口径（台账全历史），不是某个时间窗。
    const usageTitle = '累计：' + req + ' 次 / ' + fmtTok(tu.total_tokens) + ' tok / 均延迟 ' + latency +
      (rate === '—' ? '' : ' / ' + rate);
    const age = ageCell(s);
    // 每日赠送积分的到期信息（原独立「积分到期提醒」表并入此列）
    const due = accDue(s);
    let dueCell = '<span class="muted">—</span>';
    let dueTip = '没有每日赠送余额（长期积分不到期）';
    if (due) {
      const dTxt = due.days === 0 ? '今天' : due.days === 1 ? '明天' : due.days + ' 天';
      dueCell = fmtPoints(due.remain) + '<div class="' + (due.days === 0 ? 'due-now' : 'due-in') + '">' + dTxt + '</div>';
      dueTip = '该日到期 ' + fmtPoints(due.remain) + ' · 距到期 ' + due.days + ' 天' +
        (due.quota ? ' · 每日额度 ' + fmtPoints(due.quota) : '') +
        (due.checked ? ' · 今日已签到' : ' · 今日未签到') +
        '\n日均需耗 ' + fmtPoints(Math.ceil(due.remain / Math.max(1, due.days))) +
        '\n上游按失效时刻先后优先扣减（FEFO）';
    }
    return '<tr class="' + st.cls + '" title="' + esc('账号 ' + s.name + (s.userid ? '\nuserid: ' + s.userid : '')) + '">' +
      '<td class="mark" aria-hidden="true"><i></i></td>' +
      '<td class="who"><div class="nm">' + remarkName(s.name, esc(s.name || '未命名')) + '</div>' +
      '<div class="id">' + esc(s.loginid || (s.userid ? 'uid ' + s.userid : '—')) +
      age + '</div></td>' +
      '<td>' + st.tag + err + lpLine + locks + '</td>' +
      '<td class="cred" title="' + esc(credTip) + '"><div class="n">' + fmtPoints(avail) +
      (s.permanent != null && s.daily_balance != null
        ? '<div class="id" style="font-size:11px">长期 ' + fmtPoints(s.permanent) + ' · 每日 ' + fmtPoints(s.daily_balance) + '</div>' : '') +
      '</div><div class="bar"><i style="width:' + pct + '%"></i></div></td>' +
      '<td class="num">' + (s.success_count || 0) + ' <span style="color:var(--ink-3)">/</span> <span style="color:var(--bad)">' + (s.err_total || 0) + '</span></td>' +
      '<td class="num">' + (s.inflight || 0) + '</td>' +
      '<td class="num">' + mmCell + '</td>' +
      '<td class="num usage-cell" title="' + esc(usageTitle) + '"><span class="usage-line" aria-label="' + esc(usageTitle) + '">' +
        '<span class="usage-item usage-count"><b>' + req + '</b><em>次</em></span>' +
        '<span class="usage-item usage-total"><b>' + fmtTok(tu.total_tokens) + '</b><em>tok</em></span>' +
        '<span class="usage-item usage-latency"><b>' + latency + '</b></span>' +
        '<span class="usage-item usage-rate"><b>' + rate + '</b></span>' +
      '</span></td>' +
      '<td class="num" title="' + esc(dueTip) + '">' + dueCell + '</td>' +
      '<td class="num" style="color:var(--ink-3)">' + ago(s.last_success ? new Date(s.last_success * 1000).toISOString() : '') + '</td>' +
      '<td class="acts">' +
        '<button class="xs ghost" data-a="checkin" data-u="' + esc(s.name) + '"' + (s.checkin_done ? ' title="今日已签到；点击可重新签到并刷新余额"' : '') + '>' + (s.checkin_done ? '已签' : '签到') + '</button>' +
        '<button class="xs ghost" data-a="balance" data-u="' + esc(s.name) + '">余额</button>' +
        '<button class="xs ghost" data-a="probe" data-u="' + esc(s.name) + '" title="用该账号自己的 session 发一次真实请求，验证模型是否可用（会扣积分）">测活</button>' +
        (s.has_password ? '<button class="xs ghost" data-a="login" data-u="' + esc(s.name) + '">登录</button>' : '') +
        (s.disabled || s.in_cooldown || s.in_breaker
          ? '<button class="xs primary" data-a="revive" data-u="' + esc(s.name) + '">解冻</button>'
          : (s.paused
            ? '<button class="xs primary" data-a="resume" data-u="' + esc(s.name) + '">恢复选号</button>'
            : '<button class="xs ghost" data-a="pause" data-u="' + esc(s.name) + '" title="退出选号，但照常签到 / 刷新余额">暂停选号</button>')) +
        (s.disabled ? '' : '<button class="xs ghost" data-a="disable" data-u="' + esc(s.name) + '">禁用</button>') +
        '<button class="xs ghost danger" data-a="remove" data-u="' + esc(s.name) + '">移除</button>' +
      '</td></tr>';
  }).join('');
}

// 模型锁池：账号池回答「哪些号不能用」，这张表回答「哪些模型不能用、还要锁多久」。
// 数据来自 /overview 的 model_locks（pool.ModelLockView，Loomy 单域版），无锁时为 null。
const ML_STATE = { locked: ['bad', '全池锁定'], starved: ['warn', '此刻无号'], busy: ['warn', '上游繁忙'], partial: ['ok', '部分限流'] };
function renderModelLocks(rows) {
  const tb = $('mlBody');
  const list = Array.isArray(rows) ? rows : [];
  LAST.ml = list;
  const pageRows = pgApply('mlBody', 'ml', list);
  if (!list.length) {
    tb.innerHTML = '<tr><td colspan="7" style="color:var(--ink-3)">没有模型处于锁定/限流</td></tr>';
    $('mlNote').textContent = '';
    return;
  }
  const now = Date.now();
  tb.innerHTML = pageRows.map(r => {
    const [cls, label] = ML_STATE[r.state] || ['mute', r.state];
    return '<tr><td class="num">' + esc(r.model) + '</td>' +
      '<td><span class="tag ' + cls + '">' + esc(label) + '</span></td>' +
      '<td class="num">' + (r.servable || 0) + ' / ' + (r.total || 0) + '</td>' +
      '<td class="num" title="' + esc(r.busy ? '其中 ' + r.busy + ' 个是上游繁忙 429 冷却（瞬时负载，会自愈）' : '') + '">' + (r.locked || 0) + (r.busy ? ' <span class="muted">(繁忙 ' + r.busy + ')</span>' : '') + '</td>' +
      '<td class="num">' + esc(r.unlock_at ? fmtLocalDateTime(r.unlock_at * 1000) + '（' + dur((r.unlock_at * 1000 - now) / 1000) + '）' : '—') + '</td>' +
      '<td class="num">' + esc(r.fully_unlock_at ? fmtLocalDateTime(r.fully_unlock_at * 1000) : '—') + '</td>' +
      '<td class="clip" title="' + esc(r.reason || '') + '">' + esc(r.reason || '—') + '</td></tr>';
  }).join('');
  $('mlNote').textContent = list.length + ' 个模型受限';
}

// renderDeadModels 已下架模型（上游 404 台账）。与「模型锁池」互补：
// 锁池是限流（等一会儿会好），这里是模型本身没了（换号、等冷却都不会好）。
function renderDeadModels(rows) {
  const tb = $('dmBody');
  const list = Array.isArray(rows) ? rows : [];
  LAST.dm = list;
  const pageRows = pgApply('dmBody', 'dm', list);
  if (!list.length) {
    tb.innerHTML = '<tr><td colspan="6" style="color:var(--ink-3)">没有模型被判失效</td></tr>';
    $('dmNote').textContent = '';
    return;
  }
  const now = Date.now();
  tb.innerHTML = pageRows.map(r => {
    const left = (Number(r.until) * 1000 - now) / 1000;
    return '<tr><td class="num">' + esc(r.model) + '</td>' +
      '<td class="num">' + (r.hits || 0) + '</td>' +
      '<td class="clip" title="' + esc(r.reason || '') + '">' + esc(r.reason || '—') + '</td>' +
      '<td class="num">' + esc(r.seen_at ? fmtLocalDateTime(r.seen_at * 1000) : '—') + '</td>' +
      '<td class="num">' + esc(r.until ? fmtLocalDateTime(r.until * 1000) + '（' + dur(left) + '）' : '—') + '</td>' +
      '<td><button class="xs" data-dm="' + esc(r.model) + '">解除</button></td></tr>';
  }).join('');
  $('dmNote').textContent = list.length + ' 个模型不可用';
  tb.querySelectorAll('button[data-dm]').forEach(btn => {
    btn.onclick = async () => {
      btn.disabled = true;
      try {
        await api('dead_models/' + encodeURIComponent(btn.getAttribute('data-dm')) + '/clear', { method: 'POST' });
        toast('已解除 ' + btn.getAttribute('data-dm'), 'ok');
      } catch (e) { toast(e.message, 'err'); }
      finally { loadOverview(true); }
    };
  });
}

// renderExpiry 积分到期提醒（参考面板同区块）：Loomy 只有「每日赠送」会随周期失效，
// 长期积分不到期。到期日 = daily_cycle_date 的次日 00:00；同一天的多个账号合并成一行。
function renderExpiry(accounts) {
  // 原独立表格已并入账号池（「到期」列 + 「有到期积分」筛选），这里只保留一行汇总：
  // 同一批数据不再渲染两遍（136 个账号时那是 133 行重复）。
  const rows = [];
  for (const a of (accounts || [])) {
    const d = accDue(a);
    if (d) rows.push({ days: d.days, remain: d.remain, exp: d.exp });
  }
  const note = $('expNote');
  if (!note) return;
  if (!rows.length) { note.textContent = ''; return; }
  rows.sort((x, y) => x.exp - y.exp);
  const total = rows.reduce((n, r) => n + r.remain, 0);
  const soon = rows.filter(r => r.days <= 1).length;
  note.textContent = rows.length + ' 个账号有每日余额 · 合计 ' + fmtPoints(total) +
    (soon ? ' · ' + soon + ' 个 1 天内到期' : '');
}
async function loadOverview(quiet) {
  try {
    const d = await api('overview');
    overviewData = d;
    // 备注索引跟着 overview 重建：它是后端下发字段的派生视图，不是本地真值。
    remarksCache = null;
    $('sTotal').textContent = d.total;
    $('sHealthy').textContent = d.healthy;
    $('sCooling').textContent = d.cooling;
    $('sDisabled').textContent = d.disabled;
    // 暂停选号单列（蓝本 issue #125）：它只关选号、照常保号，与禁用是两种状态。
    $('sPaused').textContent = d.paused == null ? '-' : d.paused;
    const availSum = (d.accounts || []).reduce((a, s) => a + (Number(s.available) || 0), 0);
    $('sCredits').textContent = fmtPoints(availSum);
    // 每日赠送口径（选号策略的验收指标）：剩余多少今天会作废、以及今天有多少分
    // 是从永久积分扣的。后者应恒为 0。
    const dailyLeft = Number(d.daily_left || 0);
    const usable = d.daily_usable_accounts == null ? '-' : d.daily_usable_accounts;
    const dl = $('sDailyLeft');
    dl.textContent = fmtPoints(dailyLeft);
    dl.parentElement.title = '今天还剩 ' + fmtPoints(dailyLeft) + ' 每日赠送额度（'
      + usable + '/' + d.total + ' 个号还有赠送；自然日清零，用不完就作废）';
    const burned = Number(d.perm_burned_today || 0);
    const pb = $('sPermBurned');
    pb.textContent = fmtPoints(burned);
    pb.parentElement.className = 'stat ' + (burned > 0 ? 'bad' : 'good');
    pb.parentElement.title = burned > 0
      ? '今天有 ' + fmtPoints(burned) + ' 分从永久积分扣除：说明有请求落在「当天赠送已用尽」的号上'
      : '今天所有消耗都走了每日赠送额度，永久积分没被动过';
    $('sSticky').textContent = d.sticky_sessions == null ? '-' : d.sticky_sessions;
    $('navSub').textContent = 'v' + d.version;
    $('navVer').textContent = 'v' + d.version;
    renderExpiry(d.accounts);
    $('navState').textContent = d.healthy > 0 ? '服务正常' : (d.total ? '无可用账号' : '待添加账号');
    const p = $('navPulse');
    p.className = 'pulse' + (d.healthy > 0 ? '' : (d.total ? ' warn' : ' bad'));
    const up = Math.floor(d.uptime_sec || 0);
    $('subMeta').textContent = '运行 ' + (up >= 86400 ? Math.floor(up / 86400) + ' 天 ' : '') + Math.floor(up % 86400 / 3600) + ' 时 ' + Math.floor(up % 3600 / 60) + ' 分';
    $('accNote').textContent = d.total ? d.total + ' 个账号' : '';
    renderAccounts(d.accounts || []);
    renderModelLocks(d.model_locks);
    renderDeadModels(d.dead_models);
  } catch (e) { if (!quiet) toast(e.message, 'err'); throw e; }
}

$('accBody').addEventListener('click', async ev => {
  const b = ev.target.closest('button[data-a]');
  if (!b) return;
  const u = b.dataset.u, a = b.dataset.a;
  // 测活走弹窗：不在这里禁用按钮 / 刷新概览，避免把长请求挂在行内。
  if (a === 'probe') { openProbe(u); return; }
  if (a === 'remove' && !confirm('移除账号将删除池状态与 auths/ 下的凭证文件，且不可恢复。确认移除？')) return;
  if (a === 'disable' && !confirm('禁用后该账号不再参与选号，也停止签到/刷额度（需手动启用）。若只是想临时让位、仍要保号，请改用「暂停选号」。确认禁用？')) return;
  b.disabled = true;
  try {
    if (a === 'checkin') {
      const r = await api('accounts/' + encodeURIComponent(u) + '/checkin', { method: 'POST' });
      const c = r.checkin || {};
      toast(c.already_processed
        ? '本周期已签到（每日 ' + fmtPoints((c.daily_quota || 0) - (c.daily_consumed || 0)) + '/' + fmtPoints(c.daily_quota) + '，可用 ' + fmtPoints(c.current_balance) + '）'
        : '签到完成：已领每日 ' + fmtPoints(c.daily_quota) + '（可用 ' + fmtPoints(c.current_balance) + '）', 'ok');
    } else if (a === 'balance') {
      const r = await api('accounts/' + encodeURIComponent(u) + '/balance', { method: 'POST' });
      const acc = r.account || {};
      toast('余额已更新：' + fmtPoints(acc.available) + (acc.permanent != null ? '（长期 ' + fmtPoints(acc.permanent) + ' · 每日 ' + fmtPoints(acc.daily_balance) + '）' : ''), 'ok');
    } else if (a === 'login') {
      await api('accounts/' + encodeURIComponent(u) + '/login', { method: 'POST' });
      toast(u + ' 登录成功（登录成功后已自动签到）', 'ok');
    } else if (a === 'revive') {
      await api('accounts/' + encodeURIComponent(u) + '/revive', { method: 'POST' });
      toast('已解冻', 'ok');
    } else if (a === 'disable') {
      await api('accounts/' + encodeURIComponent(u) + '/disable', { method: 'POST' });
      toast('已禁用', 'ok');
    } else if (a === 'pause') {
      await api('accounts/' + encodeURIComponent(u) + '/pause', { method: 'POST' });
      toast('已暂停选号（签到 / 刷额度照常）', 'ok');
    } else if (a === 'resume') {
      await api('accounts/' + encodeURIComponent(u) + '/resume', { method: 'POST' });
      toast('已恢复选号', 'ok');
    } else if (a === 'remove') {
      await api('accounts/' + encodeURIComponent(u) + '/remove', { method: 'POST' });
      toast('已移除', 'ok');
    }
  } catch (e) { toast(e.message, 'err'); }
  finally {
    b.disabled = false;
    invalidatePackages();
    loadOverview(true);
  }
});

/* ── 测活：单账号 × 指定模型 ─────────────────────────────────────────
   后端用被点账号自己的 session 直连上游（不经过选号器），所以结果回答的是
   「这个模型在这个号下可用吗」，而不是「池里有没有号能用」。
   判定与响应展示都在弹窗里：正文 / 思考 / 视觉图 / usage / 原始响应。 */
let probeAcc = '', probeModels = null, probeSeq = 0;

const PROBE_LEVEL = { ok: ['ok', '通过'], warn: ['warn', '告警'], fail: ['bad', '失败'] };
const PROBE_VERDICT = { ok: ['ok', '可用'], warn: ['warn', '部分可用'], fail: ['bad', '不可用'] };

function probeVerdictText(v) {
  return ({ ok: '可用', warn: '有告警', fail: '不可用' })[v] || '未判定';
}

function probeModelLabel(m) {
  const caps = (m.capabilities || []).filter(c => c === 'vision' || c === 'reasoning');
  const bits = [m.name || m.id];
  if (caps.length) bits.push('[' + caps.join('/') + ']');
  if (m.multiplier != null) bits.push('x' + m.multiplier);
  return bits.join(' ');
}

function probeModelInfo(id) {
  const key = String(id || '').toLowerCase();
  return (probeModels || []).find(m => String(m.id).toLowerCase() === key) || null;
}

async function loadProbeModels() {
  if (probeModels) return probeModels;
  const d = await api('models');
  // 图像生成模型不能走 /chat/completions，不进测活候选；用户仍可手填目录外模型。
  probeModels = (d.models || []).filter(m => (m.type || 'chat') !== 'image');
  $('probeModelList').innerHTML = probeModels.map(m =>
    '<option value="' + esc(m.id) + '" label="' + esc(probeModelLabel(m)) + '"></option>').join('');
  return probeModels;
}

function probeDefaultModel() {
  const saved = localStorage.getItem('loomy2api.probeModel');
  if (saved) return saved;
  const def = ((overviewData && overviewData.default_model) || '').replace(/^imodel\//, '');
  const hit = probeModels.find(m => String(m.id).toLowerCase() === def.toLowerCase());
  return hit ? hit.id : (probeModels.length ? probeModels[0].id : '');
}

function refreshProbeHint() {
  const model = $('probeModel').value.trim();
  const mode = $('probeMode').value;
  const m = probeModelInfo(model);
  const bits = [];
  if (!m) {
    bits.push('模型不在当前上游目录中：仍可测，但 strict 校验开启时上游可能直接 404');
  } else {
    const caps = m.capabilities || [];
    bits.push('能力：' + (caps.length ? caps.join(' / ') : '未标注') +
      (m.multiplier != null ? ' · 倍率 x' + m.multiplier : ''));
    if ((mode === 'vision' || mode === 'both') && caps.indexOf('vision') < 0) {
      bits.push('该模型目录未标注 vision，视觉测活可能失败（这本身也是有价值的结论）');
    }
  }
  if ($('probeNoThink').checked) {
    const tiers = (m && m.reasoning_efforts) || [];
    bits.push(tiers.indexOf('none') >= 0 ? '已选择关闭思考（reasoning_effort=none）'
      : '该模型目录未提供 none 档位，将走上游默认思考');
  }
  bits.push(mode === 'both' ? '将发 2 次真实请求，消耗两次积分' : '将发 1 次真实请求，消耗积分');
  $('probeHint').textContent = bits.join('；');
}

function openProbe(name) {
  probeAcc = name;
  probeSeq++; // 作废上一个账号尚未返回的结果，避免写进新弹窗
  $('btnProbeRun').disabled = false; // 上一个在途请求的 finally 不再负责这个按钮
  $('probeAcc').textContent = name;
  $('probeResult').innerHTML = '';
  $('probePrompt').value = '';
  $('probeImageUrl').value = '';
  $('probeNoThink').checked = true;
  $('probeVeil').classList.add('on');
  loadProbeModels().then(() => {
    if (!$('probeModel').value.trim()) $('probeModel').value = probeDefaultModel();
    refreshProbeHint();
  }).catch(e => {
    $('probeHint').textContent = '模型目录读取失败：' + e.message + '（仍可手填模型 ID）';
  });
}

function renderProbeResult(r) {
  const vb = PROBE_VERDICT[r.verdict] || PROBE_VERDICT.fail;
  const checks = r.checks || [];
  let h = '<div class="probe-sum"><span class="tag ' + vb[0] + '">' + vb[1] + '</span>' +
    '<b>' + esc(r.summary || '') + '</b>' +
    '<span class="note">' + checks.length + ' 项 · 总耗时 ' + fmtMs(r.latency_ms) +
    (r.reasoning_effort ? ' · 思考档位 ' + esc(r.reasoning_effort) : '') +
    ' · 消耗 ' + fmtPoints(r.points) + ' 分</span></div>';
  if (r.image) {
    const isData = String(r.image).startsWith('data:');
    h += '<div class="probe-img">' +
      (isData
        ? '<img alt="视觉测活图" src="' + esc(r.image) + '">'
        : '<a href="' + esc(r.image) + '" target="_blank" rel="noopener noreferrer">打开测活图片</a>') +
      '<span>' + (isData
        ? '视觉测活用的内置图（从左到右：橙三角 / 紫圆 / 棕方块）。'
        : '本次使用自定义图片 URL。') +
      '<br>下方「实际」即模型对这张图的回答。</span></div>';
  }
  for (const c of checks) {
    const lv = PROBE_LEVEL[c.level] || PROBE_LEVEL.fail;
    const usage = c.usage || {};
    const tok = [];
    if (usage.prompt_tokens != null) tok.push('prompt ' + usage.prompt_tokens);
    if (usage.completion_tokens != null) tok.push('completion ' + usage.completion_tokens);
    const rd = (usage.completion_tokens_details || {}).reasoning_tokens;
    if (rd != null) tok.push('thinking ' + rd);
    h += '<div class="probe-check">' +
      '<h4><span class="tag ' + lv[0] + '">' + lv[1] + '</span>' +
      (c.kind === 'vision' ? '视觉测活' : '文本测活') +
      '<span class="note">HTTP ' + (c.http_status || '—') + ' · ' + fmtMs(c.latency_ms) +
      ' · ' + fmtPoints(c.points) + ' 分</span></h4>' +
      '<div class="probe-kv">' +
        '<span class="k">结论</span><span class="v">' + esc(c.summary || '') + '</span>' +
        (c.expected ? '<span class="k">期望</span><span class="v">' + esc(c.expected) + '</span>' : '') +
        (c.observed ? '<span class="k">实际</span><span class="v">' + esc(c.observed) + '</span>' : '') +
        (c.upstream_model ? '<span class="k">执行模型</span><span class="v">' + esc(c.upstream_model) + '</span>' : '') +
        (c.finish_reason ? '<span class="k">finish</span><span class="v">' + esc(c.finish_reason) + '</span>' : '') +
        (tok.length ? '<span class="k">usage</span><span class="v">' + esc(tok.join(' · ')) + '</span>' : '') +
        (c.request_id ? '<span class="k">请求 ID</span><span class="v">' + esc(c.request_id) + '</span>' : '') +
      '</div>' +
      ((c.notes && c.notes.length) ? '<div class="probe-notes">' + c.notes.map(n => esc(n)).join('<br>') + '</div>' : '') +
      (c.content ? '<div class="probe-pre">' + esc(c.content) + '</div>' : '') +
      (c.reasoning ? '<details><summary>思考过程（' + c.reasoning.length + ' 字）</summary><div class="probe-pre">' +
        esc(c.reasoning) + '</div></details>' : '') +
      (c.error ? '<details><summary>错误详情</summary><div class="probe-pre">' + esc(c.error) + '</div></details>' : '') +
      (c.raw ? '<details><summary>原始响应</summary><div class="probe-pre">' + esc(c.raw) + '</div></details>' : '') +
      '</div>';
  }
  $('probeResult').innerHTML = h;
}

async function runProbe() {
  const model = $('probeModel').value.trim();
  if (!model) { toast('请填写模型 ID', 'err'); return; }
  const seq = ++probeSeq;
  const acc = probeAcc;
  const mode = $('probeMode').value;
  const body = { model, mode };
  const custom = $('probePrompt').value.trim();
  if (custom && mode !== 'vision') body.prompt = custom;
  const imageUrl = $('probeImageUrl').value.trim();
  if (imageUrl && (mode === 'vision' || mode === 'both')) body.image_url = imageUrl;
  // 只有目录明确声明支持 none 时才发，避免把「关思考」变成一个 400。
  const m = probeModelInfo(model);
  if ($('probeNoThink').checked && m && (m.reasoning_efforts || []).indexOf('none') >= 0) {
    body.reasoning_effort = 'none';
  }

  const btn = $('btnProbeRun');
  btn.disabled = true;
  $('probeResult').innerHTML = '<div class="probe-run"><span class="dots"></span>正在请求上游（推理模型可能要几十秒）…</div>';
  try {
    localStorage.setItem('loomy2api.probeModel', model);
    const r = await api('accounts/' + encodeURIComponent(acc) + '/probe', {
      method: 'POST', body: JSON.stringify(body),
    });
    if (seq !== probeSeq) return; // 弹窗已切到别的账号
    renderProbeResult(r);
    // 测活会写台账（kind=probe）并可能改变账号冷却状态，顺手刷新账号池。
    loadOverview(true);
  } catch (e) {
    if (seq !== probeSeq) return;
    $('probeResult').innerHTML = '<div class="state err">测活失败：' + esc(e.message || '未知错误') + '</div>';
  } finally {
    if (seq === probeSeq) btn.disabled = false;
  }
}

$('probeModel').addEventListener('input', refreshProbeHint);
$('probeMode').addEventListener('change', refreshProbeHint);
$('probeNoThink').addEventListener('change', refreshProbeHint);
$('btnProbeClose').onclick = () => $('probeVeil').classList.remove('on');
$('btnProbeRun').onclick = runProbe;

$('btnCheckinAll').onclick = async () => {
  const btn = $('btnCheckinAll');
  btn.disabled = true;
  try {
    const d = await api('checkin_all', { method: 'POST' });
    const rs = d.results || [];
    const ok = rs.filter(r => r.ok).length;
    const granted = rs.filter(r => r.granted).length;
    toast('全部签到完成：成功 ' + ok + '/' + rs.length + (granted ? '，其中 ' + granted + ' 个新领额度' : '（均为本周期已领）'), 'ok');
  } catch (e) { toast(e.message, 'err'); }
  finally { btn.disabled = false; loadOverview(true); }
};
$('btnOnboardingAll').onclick = async () => {
  const btn = $('btnOnboardingAll');
  btn.disabled = true; btn.textContent = '领取中…';
  try {
    const d = await api('onboarding_all', { method: 'POST' });
    const rs = d.results || [];
    const fail = rs.filter(r => !r.ok);
    const pts = Number(d.points || 0);
    toast(pts > 0
      ? '新手任务：' + rs.length + ' 个账号共领 ' + fmtPoints(pts) + ' 积分'
      : '新手任务：无可领取（' + rs.length + ' 个账号均已完成）',
      pts > 0 ? 'ok' : 'ok');
    if (fail.length) toast('其中 ' + fail.length + ' 个失败 — ' + fail[0].error, 'err');
  } catch (e) { toast(e.message, 'err'); }
  finally { btn.disabled = false; btn.textContent = '领新手任务'; loadOverview(true); }
};
$('btnRefreshAll').onclick = async () => {
  const btn = $('btnRefreshAll');
  btn.disabled = true; btn.textContent = '刷新中…';
  try {
    const d = await api('balance_all', { method: 'POST' });
    const rs = d.results || [];
    toast('额度刷新完成：' + rs.filter(r => r.ok).length + '/' + rs.length, 'ok');
  } catch (e) { toast(e.message, 'err'); }
  finally { btn.disabled = false; btn.textContent = '全部刷新额度'; loadOverview(true); }
};
$('btnResetQuality').onclick = async () => {
  if (!confirm('清零全部账号的「模型回落」统计？\n模型冷却与熔断不受影响，会按到期时间自然解除。')) return;
  const btn = $('btnResetQuality');
  btn.disabled = true;
  try {
    const d = await api('quality/reset', { method: 'POST' });
    toast('已清零 ' + Number(d.accounts || 0) + ' 个账号的回落统计', 'ok');
  } catch (e) { toast(e.message, 'err'); }
  finally { btn.disabled = false; loadOverview(true); }
};

/* ── 模型 ─────────────────────────────────────────────────────────── */
function fmtK(n) { n = Number(n || 0); return n >= 1000 ? Math.round(n / 1000) + 'K' : String(n); }

async function loadModels(force) {
  const tb = $('mdBody');
  tb.innerHTML = '<tr><td colspan="7"><div class="empty">正在向上游查询…</div></td></tr>';
  try {
    const d = await api('models' + (force ? '?refresh=1' : ''));
    mdAll = d.models || [];
    if (!mdAll.length) {
      tb.innerHTML = '<tr><td colspan="7"><div class="empty">上游未返回模型（池内需要至少一个有效登录态）</div></td></tr>';
      $('mdCount').textContent = '';
      $('mdNote').textContent = '上游未返回模型';
      return;
    }
    $('mdNote').textContent = mdAll.length + ' 个模型';
    renderModels();
  } catch (e) {
    mdAll = [];
    tb.innerHTML = '<tr><td colspan="7"><div class="empty">' + esc(e.message) + '</div></td></tr>';
    $('mdCount').textContent = '';
  }
}

/* ── 模型筛选（按条件查询）───────────────────────────────────────────
   模型目录一次拉全，筛选与排序全部在前端完成：改条件零延迟，也不会因为调一次
   筛选就打一次上游。条件之间是 AND；每个条件为空即不参与判定。 */
function mdSearchText(m) {
  return [m.id, m.name, (m.capabilities || []).join(' '), (m.reasoning_efforts || []).join(' ')]
    .filter(Boolean).join(' ').toLowerCase();
}
function mdMatch(m, f) {
  f = f || mdFilter;
  if (f.q) {
    const text = mdSearchText(m);
    // 空格分词后逐个匹配：多关键词是 AND，便于"spark 视觉"这类组合查询。
    for (const kw of f.q.toLowerCase().split(/\s+/).filter(Boolean)) {
      if (!text.includes(kw)) return false;
    }
  }
  if (f.cap === 'tool' && !(m.capabilities || []).includes('function_calling') &&
      !(m.capabilities || []).includes('tool')) return false;
  // 端点维度：图像模型只能走 /v1/images/generations，对话端点会 400，
  // 所以「对话模型」筛选必须把图像模型排除掉，否则用户照列表选就会踩 400。
  if (f.cap === 'image' && !isImageModel(m)) return false;
  if (f.cap === 'chat' && isImageModel(m)) return false;
  if (f.cap === 'vision' && !(m.capabilities || []).includes('vision') &&
      !(m.capabilities || []).includes('image')) return false;
  if (f.cap === 'reasoning' && !(m.reasoning_efforts || []).length) return false;
  if (f.cap === 'default' && !m.is_default_model) return false;
  const effs = m.reasoning_efforts || [];
  if (f.effort === 'off' && !effs.includes('none')) return false;
  if (f.effort && f.effort !== 'off' && !effs.includes(f.effort)) return false;
  // 价格口径：限免 = is_free；打折 = 有倍率且 < 1（GLM x0.8 这类）；无倍率不算打折。
  if (f.promo === 'free' && !m.is_free) return false;
  if (f.promo === 'discount' && (m.is_free || !(Number(m.multiplier) > 0 && Number(m.multiplier) < 1))) return false;
  if (f.promo === 'promo' && !(m.is_free || (Number(m.multiplier) > 0 && Number(m.multiplier) < 1))) return false;
  return true;
}
function mdSortList(list, f) {
  f = f || mdFilter;
  const out = list.slice();
  const num = v => { const n = Number(v || 0); return Number.isFinite(n) ? n : 0; };
  if (f.sort === 'rate') out.sort((a, b) => (num(a.multiplier) || Infinity) - (num(b.multiplier) || Infinity));
  else if (f.sort === 'context') out.sort((a, b) => num(b.context_length) - num(a.context_length));
  else if (f.sort === 'output') out.sort((a, b) => num(b.max_output_tokens) - num(a.max_output_tokens));
  else if (f.sort === 'name') out.sort((a, b) => String(a.id || '').localeCompare(String(b.id || '')));
  return out;
}
/* mdBaseName 去掉展示名里的「(x2.0)」「(限时免费)」标注：倍率与限免各有独立列，
   名字里再重复一遍只会把行撑宽。上游没有结构化字段，只能在这里剥。 */
function mdBaseName(name) {
  return String(name || '')
    .replace(/[（(]\s*[xX×]\s*[0-9]+(?:\.[0-9]+)?\s*[）)]/g, '')
    .replace(/[（(]\s*限时免费\s*[）)]/g, '')
    .replace(/\s+/g, ' ')
    .trim();
}
/* isImageModel 上游 type=image 的模型只能走 /v1/images/generations：
   对话端点会被网关 400 拒绝（上游本身也只回 404），列表和筛选都按这个口径分。 */
function isImageModel(m) { return String(m.type || '').toLowerCase() === 'image'; }
function mdRowHtml(m) {
  const eff = (m.reasoning_efforts || []);
  const effs = eff.length ? eff.map(e => '<span class="tag warn">' + esc(e) + '</span>').join(' ')
    : '<span style="color:var(--ink-3);font-size:12.5px">不支持思考</span>';
  const caps = [];
  for (const c of (m.capabilities || [])) {
    caps.push('<span class="tag mute">' + esc(c) + '</span>');
  }
  const capHtml = caps.length ? '<div class="id" style="margin-top:2px">' + caps.join(' ') + '</div>' : '';
  // 倍率列：限免模型显示「限时免费」标签（上游倍率为 0，直接写 x0.0 反而看不出是优惠）。
  const rate = m.is_free
    ? '<span class="tag ok" title="上游标注限时免费，倍率 0">限免</span>'
    : (m.multiplier ? 'x' + Number(m.multiplier).toFixed(1) : '—');
  const defTag = m.is_default_model ? '<span class="tag ok" title="上游默认模型">默认</span>' : '';
  const typeTag = isImageModel(m)
    ? '<span class="tag mute" title="图像模型：只能 POST /v1/images/generations，对话端点会被拒绝">图像</span>'
    : '';
  const dflt = m.default_reasoning_effort
    ? '<span class="tag mute" title="上游默认思考档">' + esc(m.default_reasoning_effort) + '</span>'
    : '—';
  return '<tr><td class="mark" aria-hidden="true"><i></i></td>' +
    '<td class="who"><div class="nm"><span class="mid">' + esc(m.id) + '</span>' + defTag + typeTag + '</div>' +
    '<div class="id">' + esc(mdBaseName(m.name) || '') + '</div>' + capHtml + '</td>' +
    '<td class="num">' + rate + '</td>' +
    '<td>' + dflt + '</td>' +
    '<td class="efs" style="white-space:normal">' + effs + '</td>' +
    '<td class="num">' + (m.context_length ? fmtK(m.context_length) : '—') + '</td>' +
    '<td class="num">' + (m.max_output_tokens ? fmtK(m.max_output_tokens) : '—') + '</td></tr>';
}
function renderModels() {
  const tb = $('mdBody');
  const list = mdSortList(mdAll.filter(m => mdMatch(m)));
  pgSig('md', JSON.stringify(mdFilter));
  const pageRows = pgApply('mdBody', 'md', list);
  if (!list.length) {
    tb.innerHTML = '<tr><td colspan="7"><div class="empty">没有符合当前筛选条件的模型</div></td></tr>';
  } else {
    tb.innerHTML = pageRows.map(mdRowHtml).join('');
  }
  // 限免数单独报出来：这是「现在用哪个模型不花积分」的直接答案。
  const freeCount = mdAll.filter(m => m.is_free).length;
  const filtered = list.length !== mdAll.length;
  $('mdCount').textContent = !mdAll.length ? ''
    : (filtered ? '命中 ' + list.length + ' / ' + mdAll.length + ' 个模型'
    : mdAll.length + ' 个模型') + (freeCount ? ' · 限免 ' + freeCount : '');
  $('mdCount').className = filtered ? 'note src-off' : 'note';
}
function resetModelFilter() {
  mdFilter = { q: '', cap: '', effort: '', promo: '', sort: 'default' };
  $('mdQ').value = ''; $('mdCap').value = ''; $('mdEffort').value = '';
  $('mdPromo').value = ''; $('mdSort').value = 'default';
  renderModels();
}

// 筛选控件：输入框防抖 120ms（长列表逐字符重排不必每键一次），下拉即时。
let mdQTimer = null;
$('mdQ').oninput = () => {
  clearTimeout(mdQTimer);
  mdQTimer = setTimeout(() => { mdFilter.q = $('mdQ').value.trim(); renderModels(); }, 120);
};
for (const [id, key] of [['mdCap', 'cap'], ['mdEffort', 'effort'], ['mdPromo', 'promo'], ['mdSort', 'sort']]) {
  const el = $(id);
  if (!el) continue;
  el.onchange = () => { mdFilter[key] = el.value; renderModels(); };
}
$('mdReset').onclick = resetModelFilter;
$('btnModels').onclick = () => loadModels(true);

/* ── 日志（频道：全部/任务/对话/系统） ─────────────────────────────── */
let logCh = 'all';
$('logChips').addEventListener('click', ev => {
  const b = ev.target.closest('button[data-ch]');
  if (!b) return;
  logCh = b.dataset.ch;
  document.querySelectorAll('#logChips .chip').forEach(c => c.classList.toggle('on', c === b));
  loadLogs();
});
// logLevel 日志行的颜色级别。先抹掉「空赋值」字段再判：
// `error=""`（值为空 = 这一项没有错误）里带 error 字样，裸匹配会把成功的行
// 整行标红；非空赋值（`error="task failed"`）仍然照常标红。
function logLevel(text) {
  const t = String(text == null ? '' : text).replace(/\b[a-z_]+=(?:""|'')/gi, '');
  if (/error|失败|错误|⚠️/.test(t)) return ' e';
  if (/warn|冷却|熔断|限流/.test(t)) return ' w';
  return '';
}

async function loadLogs() {
  const box = $('logBox');
  const atEnd = box.scrollTop + box.clientHeight >= box.scrollHeight - 24;
  const limit = $('reqLimit').value || 100;
  // 时间范围由服务端过滤（不是前端筛已拉取的条目）：区间落在更早的时间段时，
  // 「最近 N 条」里根本不会有那些记录，必须让服务端按时间取。
  const rq = trangeQuery('reqRange', false);
  rq.set('limit', limit);

  const withTimeout = (p, ms, label) => Promise.race([
    p,
    new Promise((_, rej) => setTimeout(() => rej(new Error(label + ' 超时 ' + ms + 'ms')), ms)),
  ]);

  // 四块数据互不相干，**谁回来先渲染谁**。积分流水冷启动要全池打一遍上游（实测 5s），
  // 串在一起等它的结果是：请求记录/错误汇总明明 50ms 就拿到了，却要陪着等 5 秒，
  // 看起来就像这两张表没数据。
  renderLogBox(null, box, atEnd);  // 先占位，避免上一轮的旧内容误导
  await Promise.allSettled([
    withTimeout(api('logs'), 8000, '日志')
      .then(d => renderLogBox(d || { entries: [] }, box, atEnd))
      .catch(e => {
        console.error('loadLogs/logs 失败', e);
        renderLogBox({ entries: [], failed: true }, box, atEnd);
      }),
    withTimeout(api('requests?' + rq.toString()), 20000, '请求记录')
      .then(r => renderRequests((r && r.records) || []))
      .catch(e => {
        console.error('loadLogs/requests 失败', e);
        const note = $('reqNote');
        if (note) {
          note.textContent = '请求记录读取失败：' + (e && e.message || e) + '（点「刷新」重试）';
          note.className = 'note src-off';
        }
      }),
    withTimeout(api('error_summary'), 20000, '错误汇总')
      .then(v => renderErrorSummary(v))
      .catch(e => console.error('loadLogs/errors 失败', e)),
    withTimeout(api('credit_history?limit=' + creditLimitValue()), 20000, '积分流水')
      .then(v => renderCreditHistory(v))
      .catch(e => console.error('loadLogs/credit 失败', e)),
  ]);
}

// renderLogBox 渲染控制台日志区。d 为 null 时只清空（占位用）。
function renderLogBox(d, box, atEnd) {
  if (!box) return;
  if (!d) {
    // 每轮轮询都会先走一次占位；已经有内容时不要覆盖，否则每 5 秒闪一下「读取中…」。
    if (!box.textContent.trim()) box.innerHTML = '<span style="color:var(--ink-3)">读取中…</span>';
    return;
  }
  const entries = (d.entries || []).filter(e => logCh === 'all' || e.ch === logCh);
  box.innerHTML = entries.length
    ? entries.map(e => {
      const lvl = logLevel(e.text);
      const t = e.ts ? new Date(e.ts).toLocaleTimeString('zh-CN', { hour12: false }) : '';
      const ch = logCh === 'all' ? '<i class="lch c-' + esc(e.ch) + '">' + ({ task: '任务', chat: '对话', sys: '系统' }[e.ch] || e.ch) + '</i>' : '';
      return '<span class="ln' + lvl + '">' + ch + esc(t + ' ' + e.text) + '</span>';
    }).join('')
    : '<span style="color:var(--ink-3)">' + (d.failed ? '日志读取失败（见控制台）' : '暂无日志') + '</span>';
  if (logPin && atEnd) box.scrollTop = box.scrollHeight;
  const counts = {};
  for (const e of (d.entries || [])) counts[e.ch] = (counts[e.ch] || 0) + 1;
  const note = $('logNote');
  if (note) {
    note.textContent = logCh === 'all'
      ? '任务 ' + (counts.task || 0) + ' · 对话 ' + (counts.chat || 0) + ' · 系统 ' + (counts.sys || 0)
      : (logCh === 'task' ? '任务' : logCh === 'chat' ? '对话' : '系统') + ' ' + entries.length + ' 行';
  }
}// reqMatch 请求记录筛选：q 对 IP/UA/模型/账号/请求 ID 做空格分词的 AND 包含匹配，
// outcome 精确匹配。两者都在已拉取的条目上做（最多 2000 条），不发新请求。
function reqMatch(e, f) {
  f = f || reqFilter;
  const ok = Number(e && e.status || 0) >= 200 && Number(e && e.status || 0) < 300;
  if (f.outcome === 'ok' && !ok) return false;
  if (f.outcome === 'fail' && ok) return false;
  const att = Number(e && e.attempts || 0);
  if (f.retried === 'yes' && att < 2) return false;
  if (f.retried === 'no' && att >= 2) return false;
  if (f.q) {
    let trailText = '';
    if (Array.isArray(e && e.trail)) {
      trailText = e.trail.map(a => [a.account, a.kind, a.msg].filter(Boolean).join(' ')).join(' ');
    }
    const text = [e && e.ip, e && e.ua, e && e.model, e && e.served_model, e && e.account, e && e.rid, e && e.error, trailText]
      .filter(Boolean).join(' ').toLowerCase();
    for (const kw of f.q.toLowerCase().split(/\s+/).filter(Boolean)) {
      if (!text.includes(kw)) return false;
    }
  }
  return true;
}
function reqOutcomeTag(e) {
  const st = Number(e && e.status || 0);
  const ok = st >= 200 && st < 300;
  const label = ok ? '成功' : (st === 499 ? '调用方断开' : 'HTTP ' + (e && e.status || '—'));
  const cls = ok ? 'ok' : 'bad';
  return '<span class="tag ' + cls + '" title="' + esc(e && e.error || '') + '">' + esc(String(e && e.status || '—') + ' ' + label) + '</span>';
}
function requestLogText(e) {
  const when = e && e.t ? new Date(e.t * 1000).toLocaleTimeString('zh-CN', { hour12: false }) : '—';
  const ok = Number(e && e.status || 0) >= 200 && Number(e && e.status || 0) < 300;
  const tok = Number(e && e.prompt || 0) + Number(e && e.completion || 0);
  const served = e && e.served_model && e.model_mismatch ? '（实际 ' + e.served_model + '）' : '';
  return [when, (e && e.status || '—') + (ok ? ' 成功' : ' 失败'),
    (e && e.attempts > 1 ? '尝试 ' + e.attempts + ' 次' : ''), (e && e.model || '—') + served, e && e.account || '—',
    e && e.ip || '—', e && e.ua || '—', fmtMs(e && e.latency_ms), fmtTok(tok) + ' tok',
    e && e.points ? fmtPoints(e.points) + ' 积分' : '',
    e && e.wasted_points ? '白烧 ' + fmtPoints(e.wasted_points) + ' 积分（回落丢弃）' : '',
    e && e.ttfb_ms ? 'TTFB ' + fmtMs(e.ttfb_ms) : '',
    e && e.rid || '—'].filter(Boolean).join(' | ');
}

// 工具面：声明了却没调用 → 标黄。两个数缺一都判不出来，所以只在声明数有值时显示。
function reqToolCell(e) {
  const declared = Number(e && e.tools_declared || 0);
  if (!declared) return '<span class="muted">—</span>';
  const called = Number(e && e.tool_calls || 0);
  const text = esc(declared + ' / ' + called);
  return called ? text : '<span class="tag warn" title="声明了工具但一次没调用">' + text + '</span>';
}
function renderRequestTable() {
  const list = sortApply('req', reqEntries.filter(e => reqMatch(e)), REQ_GET, 'time', -1);
  pgSig('req', JSON.stringify(reqFilter));
  const pageRows = pgApply('reqBody', 'req', list);
  sortMark('reqBody', 'req');
  const tb = $('reqBody');
  tb.innerHTML = pageRows.map(e => {
    const when = e && e.t ? new Date(e.t * 1000).toLocaleString('zh-CN', { hour12: false }) : '—';
    const ip = e && e.ip ? e.ip : '';
    const ua = e && e.ua ? e.ua : '';
    const rid = e && e.rid ? e.rid : '';
    return '<tr title="' + esc(requestLogText(e)) + '">' +
      '<td class="num">' + esc(when) + '</td>' +
      '<td>' + reqOutcomeTag(e) + '</td>' +
      '<td class="num">' + (Number(e && e.attempts || 0) > 1
        ? '<span class="tag warn" title="换号重试 ' + (e.attempts - 1) + ' 次">' + esc(String(e.attempts) + ' 次') + '</span>'
        : (e && e.attempts ? esc(String(e.attempts)) : '<span class="muted">—</span>')) + '</td>' +
      '<td>' + (e && e.model_mismatch
        ? esc(e.model || '—') + ' <span class="tag warn" title="上游回包 model ≠ 请求 model">→ ' + esc(e.served_model || '?') + '</span>'
        : esc(e && e.model || '—')) + '</td>' +
      '<td>' + esc(e && e.account || '—') + '</td>' +
      '<td class="num">' + reqToolCell(e) + '</td>' +
      '<td>' + (ip ? '<span class="clip ip" title="' + esc(ip) + '">' + esc(ip) + '</span>' : '<span class="muted">—</span>') + '</td>' +
      '<td>' + (ua ? '<span class="clip" title="' + esc(ua) + '">' + esc(ua) + '</span>' : '<span class="muted">—</span>') + '</td>' +
      '<td class="num">' + fmtMs(e && e.latency_ms) + '</td>' +
      '<td class="num">' + fmtTok(Number(e && e.prompt || 0) + Number(e && e.completion || 0)) + '</td>' +
      '<td class="num">' + (e && e.wasted_points
        ? '<span class="tag warn" title="被丢弃的回落响应，上游可能已扣积分">⚠ ' + fmtPoints(e.wasted_points) + '</span>'
        : (e && e.points ? fmtPoints(e.points) : '<span class="muted">—</span>')) + '</td>' +
      '<td>' + (rid ? '<span class="clip rid" title="' + esc(rid) + '">' + esc(rid) + '</span>' : '<span class="muted">—</span>') + '</td>' +
      '</tr>';
  }).join('') || '<tr><td colspan="12" class="empty">' +
      (reqEntries.length ? '没有符合当前筛选条件的请求记录' : '暂无请求记录') + '</td></tr>';

  const filtered = list.length !== reqEntries.length;
  const hasSource = reqEntries.some(e => e && (e.ip || e.ua));
  $('reqCount').textContent = !reqEntries.length ? ''
    : (filtered ? '命中 ' + list.length + ' / ' + reqEntries.length + ' 条' : reqEntries.length + ' 条') +
      (hasSource ? '' : ' · 来源未记录');
  $('reqCount').className = (filtered || !hasSource) ? 'note src-off' : 'note';
}
function renderRequests(records) {
  reqEntries = records || [];
  // reqStats：请求指标行（本页窗口内计算，避免再打一次聚合端点）。
  const rows = reqEntries;
  const okCount = rows.filter(e => Number(e.status || 0) >= 200 && Number(e.status || 0) < 300).length;
  const tokSum = rows.reduce((n, e) => n + Number(e.prompt || 0) + Number(e.completion || 0), 0);
  const latSum = rows.reduce((n, e) => n + Number(e.latency_ms || 0), 0);
  const ptsSum = rows.reduce((n, e) => n + Number(e.points || 0), 0);
  const rate = rows.length ? (okCount / rows.length * 100) : null;
  $('reqStats').innerHTML =
    usStat(fmtTok(rows.length), '请求') +
    usStat(rate == null ? '—' : rate.toFixed(1) + '%', '成功率') +
    usStat(fmtTok(tokSum), 'Token') +
    usStat(fmtPoints(ptsSum), '积分') +
    usStat(rows.length ? fmtMs(latSum / rows.length) : '—', '平均延迟') +
    usStat(String(rows.length - okCount), '失败');
  $('reqNote').textContent = '内存台账 · 最近 ' + rows.length + ' 条';
  renderRequestTable();
}

/* 错误汇总（后端 /panel/api/error_summary 已聚合+排序）：只渲染，不在这里再算。 */
function renderErrorSummary(d) {
  const rows = (d && d.errors) || [];
  LAST.err = d;
  const pageRows = pgApply('errBody', 'err', rows);
  $('errBody').innerHTML = pageRows.length ? pageRows.map(r => {
    const sev = r.status >= 500 ? 'lv-e' : r.status === 429 ? 'lv-w' : '';
    return '<tr class="' + sev + '">' +
      '<td>' + esc(r.account || '—') + '</td>' +
      '<td>' + esc(String(r.status || '—')) + '</td>' +
      '<td>' + esc(r.model || '—') + '</td>' +
      '<td class="num">' + (r.count || 0) + '</td>' +
      '<td>' + esc(r.last || '—') + '</td>' +
      '<td class="sample" title="' + esc(r.sample || '') + '">' + esc(r.sample || '') + '</td></tr>';
  }).join('') : '<tr><td colspan="6" style="color:var(--ink-3)">窗口内没有失败请求</td></tr>';
  $('errNote').textContent = d
    ? rows.length + ' 类 · 统计窗口 24h'
    : '—';
}

/* ── 积分历史（上游 points/records 流水账本，跨账号按时间混排）─────────
   纯格式化函数集中在此，便于前端测试按切片断言；变动列 +N / −N（U+2212）。 */
function creditTimeText(e) {
  if (!e || !e.time) return '—';
  const d = new Date(e.time);
  // 正常链路 time 由 Go 序列化成 RFC3339；这里挡的是手工改文件/换格式等脏数据。
  return isNaN(d.getTime()) ? '—' : d.toLocaleTimeString('zh-CN', { hour12: false });
}
function creditDeltaText(delta) {
  const d = Number(delta || 0);
  if (d > 0) return '+' + fmtPoints(d);
  if (d < 0) return '−' + fmtPoints(-d);
  return '0';
}
function creditDescText(e) {
  const bits = [e && e.desc, e && e.model, e && e.source].filter(Boolean);
  return (bits.length ? bits.join(' · ') : '') + ' | 余额 ' + fmtPoints(e && e.before) + ' → ' + fmtPoints(e && e.after);
}
function creditEntryText(e) {
  return creditTimeText(e) + ' | ' + (e && e.account || '—') + ' | ' + creditDeltaText(e && e.delta) +
    ' | ' + fmtPoints(e && e.after) + ' | ' + creditDescText(e);
}
function creditHistoryNote(entries) {
  entries = entries || [];
  if (!entries.length) return '暂无积分流水';
  let net = 0;
  for (const e of entries) net += Number(e && e.delta || 0);
  return entries.length + ' 条 · 净 ' + (net > 0 ? '+' : net < 0 ? '−' : '') + fmtPoints(Math.abs(net));
}
function renderCreditHistory(d) {
  const body = $('creditBody'), note = $('creditNote');
  if (!d) {
    // 早退也要清分页条：否则会留下「表里 1 行、分页条说 100 条」的错位。
    pgApply('creditBody', 'credit', []);
    note.textContent = '积分历史不可用';
    body.innerHTML = '<tr><td colspan="5" style="color:var(--ink-3)">积分历史不可用</td></tr>';
    return;
  }
  const entries = d.entries || [];
  LAST.credit = d;
  const pageRows = pgApply('creditBody', 'credit', entries);
  note.textContent = creditHistoryNote(entries);
  body.innerHTML = entries.length
    ? pageRows.map(e => '<tr title="' + esc(creditEntryText(e)) + '">' +
      '<td>' + esc(creditTimeText(e)) + '</td>' +
      '<td>' + esc(e.account || '—') + '</td>' +
      '<td class="num">' + esc(creditDeltaText(e.delta)) + '</td>' +
      '<td class="num">' + esc(fmtPoints(e.after)) + '</td>' +
      '<td class="clip" title="' + esc(creditDescText(e)) + '">' + esc(creditDescText(e)) + '</td>' +
      '</tr>').join('')
    : '<tr><td colspan="5" style="color:var(--ink-3)">暂无积分流水（新注册账号只有首登 5000，消耗后才有流水）</td></tr>';
}
function creditLimitValue() {
  const n = Number($('creditLimit').value);
  return n === 300 || n === 1000 ? n : 100;
}
async function loadCreditHistory() {
  let d = null;
  try { d = await api('credit_history?limit=' + creditLimitValue()); } catch (e) { d = null; }
  renderCreditHistory(d);
}

// 请求记录筛选控件。搜索框防抖 150ms。
let reqQTimer = null;
$('reqQ').oninput = () => {
  clearTimeout(reqQTimer);
  reqQTimer = setTimeout(() => { reqFilter.q = $('reqQ').value.trim(); renderRequestTable(); }, 150);
};
$('reqOutcome').onchange = () => {
  reqFilter.outcome = $('reqOutcome').value;
  renderRequestTable();
};
$('reqRetried').onchange = () => {
  reqFilter.retried = $('reqRetried').value;
  renderRequestTable();
};
$('reqLimit').onchange = loadLogs;
$('btnReqReload').onclick = loadLogs;
// 时间范围：默认「全部历史」——请求记录页的历史行为就是"取最近 N 条"，
// 加一个默认收窄的区间会让打开页面时看到的条数凭空变少。
trangeBind('reqRange', loadLogs, '0');
$('accFilter').onchange = () => { accFilter = $('accFilter').value; PG.acc.page = 0; renderAccounts(LAST.acc || []); };
$('creditLimit').onchange = loadCreditHistory;
$('btnCreditReload').onclick = loadCreditHistory;

$('btnLogPin').onclick = () => {
  logPin = !logPin;
  $('btnLogPin').textContent = '自动滚动：' + (logPin ? '开' : '关');
};

/* ── 配置 ─────────────────────────────────────────────────────────── */
/* CFG_MAP：面板字段 → config.json 键。Loomy 配置是扁平 JSON（蓝本是嵌套分组），
   直接键名映射；api_keys 走专用控件（脱敏值不下发，见下）。面板登录与 /v1/* 用同一把 key。 */
const CFG_MAP = {
  listen: 'listen', default_model: 'default_model', strategy: 'strategy',
  pick_top_n: 'pick_top_n', max_inflight_per_account: 'max_inflight_per_account',
  balance_floor: 'balance_floor',
  sticky_ttl_seconds: 'sticky_ttl_seconds', sticky_max_entries: 'sticky_max_entries',
  // identity_mode / sessions_from_client / log_client_info 已失效，不再出现在表单。
  quota_refresh_minutes: 'quota_refresh_minutes',
  session_renew_before_days: 'session_renew_before_days',
  session_probe_seconds: 'session_probe_seconds', session_drop_hits: 'session_drop_hits',
  daily_tail_points: 'daily_tail_points',
  new_account_invite_code: 'new_account_invite_code',
  keepalive_min_tokens: 'keepalive_min_tokens',
  keepalive_early_seconds: 'keepalive_early_seconds',
  soft_rate_base_seconds: 'soft_rate_base_seconds', soft_rate_max_seconds: 'soft_rate_max_seconds',
  cooldown_seconds: 'cooldown_seconds', not_found_cooldown_seconds: 'not_found_cooldown_seconds',
  breaker_threshold: 'breaker_threshold',
  breaker_cooldown_seconds: 'breaker_cooldown_seconds',
  breaker_cooldown_max_seconds: 'breaker_cooldown_max_seconds',
  busy_ladder: 'busy_ladder',
  busy_retries: 'busy_retries', busy_retry_delay_ms: 'busy_retry_delay_ms',
  busy_retry_budget_ms: 'busy_retry_budget_ms',
  pool_busy_throttle: 'pool_busy_throttle',
  pool_busy_throttle_max_concurrent: 'pool_busy_throttle_max_concurrent',
  pool_busy_throttle_min_concurrent: 'pool_busy_throttle_min_concurrent',
  pool_busy_throttle_min_samples: 'pool_busy_throttle_min_samples',
  pool_busy_throttle_window_seconds: 'pool_busy_throttle_window_seconds',
  pool_busy_throttle_low_ratio: 'pool_busy_throttle_low_ratio',
  pool_busy_throttle_high_ratio: 'pool_busy_throttle_high_ratio',
  timeout_seconds: 'timeout_seconds', max_retries: 'max_retries',
  model_mismatch_cooldown_seconds: 'model_mismatch_cooldown_seconds',
  model_mismatch_retries: 'model_mismatch_retries',
  model_mismatch_block_after: 'model_mismatch_block_after',
  model_mismatch_block_seconds: 'model_mismatch_block_seconds',
  quality_fallback_min: 'quality_fallback_min', quality_fallback_rate: 'quality_fallback_rate',
  strict_model_match: 'strict_model_match', auto_pause_low_quality: 'auto_pause_low_quality',
  usage_max_entries: 'usage_max_entries',
  upstream: 'upstream', account_base: 'account_base', account_appid: 'account_appid',
  access_key_id: 'access_key_id', access_key_secret: 'access_key_secret',
  loomy_version: 'loomy_version', proxy: 'proxy',
  x_loomy_client: 'x_loomy_client', x_loomy_kernel: 'x_loomy_kernel', x_loomy_device_id: 'x_loomy_device_id',
  auth_dir: 'auth_dir', state_file: 'state_file',
  strip_model_prefix: 'strip_model_prefix',
  log_requests: 'log_requests',
};
const NUM_FIELDS = ['pick_top_n', 'max_inflight_per_account', 'balance_floor', 'sticky_ttl_seconds',
  'sticky_max_entries', 'quota_refresh_minutes', 'session_renew_before_days',
  'session_probe_seconds', 'session_drop_hits', 'daily_tail_points', 'keepalive_min_tokens',
  'keepalive_early_seconds',
  'soft_rate_base_seconds', 'soft_rate_max_seconds', 'cooldown_seconds', 'not_found_cooldown_seconds',
  'breaker_threshold', 'breaker_cooldown_seconds', 'breaker_cooldown_max_seconds',
  'timeout_seconds', 'max_retries', 'usage_max_entries',
  'busy_retries', 'busy_retry_delay_ms', 'busy_retry_budget_ms',
  'pool_busy_throttle_max_concurrent', 'pool_busy_throttle_min_concurrent',
  'pool_busy_throttle_min_samples', 'pool_busy_throttle_window_seconds',
  'pool_busy_throttle_low_ratio', 'pool_busy_throttle_high_ratio',
  'model_mismatch_cooldown_seconds', 'model_mismatch_retries',
  'model_mismatch_block_after', 'model_mismatch_block_seconds',
  'quality_fallback_min', 'quality_fallback_rate'];
// 保存后本机密钥可能要换（追加了新 key）：collectConfig 里把控件值透传后端。
function isMasked(v) { return typeof v === 'string' && v.indexOf('已设置') >= 0; }

async function loadConfig() {
  try {
    const d = await api('config');
    cfgLoaded = d.config || {};
    $('cfgPath').textContent = d.path || '';
    const f = $('cfgForm');
    for (const [name, key] of Object.entries(CFG_MAP)) {
      const el = f.elements[name];
      if (!el) continue;
      const v = cfgLoaded[key];
      if (el.type === 'checkbox') el.checked = !!v;
      else el.value = v == null ? '' : v;
    }
    // API 密钥单独填：服务端已改成明文下发（参考面板同款），有「显示」按钮。
    const keys = Array.isArray(cfgLoaded.api_keys) ? cfgLoaded.api_keys : [];
    if ($('cfgKey')) $('cfgKey').value = keys[0] || '';
    $('cfgNote').textContent = '';
  } catch (e) { toast('读取配置失败：' + e.message, 'err'); }
}
function collectConfig() {
  const f = $('cfgForm'), out = {};
  for (const [name, key] of Object.entries(CFG_MAP)) {
    const el = f.elements[name];
    if (!el) continue;
    if (el.type === 'checkbox') { out[key] = el.checked; continue; }
    const raw = el.value.trim();
    if (raw === '' || isMasked(raw)) continue; // 空 / 脱敏值 = 不修改（防误清空，蓝本同款保护）
    if (NUM_FIELDS.includes(name)) {
      const n = Number(raw);
      if (Number.isFinite(n)) out[key] = n;
    } else out[key] = raw;
  }
  const key = ($('cfgKey') && $('cfgKey').value || '').trim();
  if (key) out.api_keys = key; // 服务端把单值转成数组；面板登录与 /v1 共用
  return out;
}
// 数值字段即时校验：非空必须是有限数（保存被拒不如就地标红）。
function markNumberFields() {
  const f = $('cfgForm');
  for (const name of NUM_FIELDS) {
    const el = f.elements[name];
    if (!el) continue;
    const v = el.value.trim();
    const bad = v !== '' && !Number.isFinite(Number(v));
    el.classList.toggle('invalid', bad);
    el.title = bad ? '必须是数字' : '';
  }
}
$('cfgForm').addEventListener('input', ev => {
  if (NUM_FIELDS.includes(ev.target.name)) markNumberFields();
});
$('btnCfgReload').onclick = loadConfig;
// 显示/隐藏 API 密钥（参考面板同款交互）
if ($('btnEye')) $('btnEye').onclick = () => {
  const el = $('cfgKey');
  const show = el.type === 'password';
  el.type = show ? 'text' : 'password';
  $('btnEye').textContent = show ? '隐藏' : '显示';
};
$('cfgForm').onsubmit = async ev => {
  ev.preventDefault();
  markNumberFields();
  const f = $('cfgForm');
  const firstBad = NUM_FIELDS.find(n => {
    const el = f.elements[n];
    return el && el.value.trim() !== '' && !Number.isFinite(Number(el.value));
  });
  if (firstBad) {
    f.elements[firstBad].focus();
    toast('「' + firstBad + '」必须是数字', 'err');
    return;
  }
  const btn = $('btnCfgSave');
  btn.disabled = true; btn.textContent = '保存中…';
  try {
    const patch = collectConfig();
    const r = await api('config', { method: 'POST', body: JSON.stringify(patch) });
    const fields = r.restart_required || [];
    toast(r.message || (fields.length ? '配置已保存，其中 ' + fields.length + ' 项需重启进程生效' : '配置已保存并立即生效'), 'ok');
    const k = ($('cfgKey') && $('cfgKey').value || '').trim();
    if (k) localStorage.setItem(LS_KEY, k); // 改密钥后本机继续持有凭据，不必重登
    await loadConfig();
    $('cfgNote').textContent = fields.length ? '需重启生效：' + fields.join('、') : '';
    loadOverview(true);
  } catch (e) { toast('保存失败：' + e.message, 'err'); }
  finally { btn.disabled = false; btn.textContent = '保存配置'; }
};

/* ── 添加账号（密码 / 短信验证码 / 导入 JSON）──────────────────────── */
function openAdd() {
  $('addVeil').classList.add('on');
  switchAddTab('password');
}
function switchAddTab(tab) {
  document.querySelectorAll('#addTabs .tab').forEach(b => b.classList.toggle('on', b.dataset.tab === tab));
  $('addTabPwd').hidden = tab !== 'password';
  $('addTabSms').hidden = tab !== 'sms';
  $('addTabImport').hidden = tab !== 'import';
  $('btnAddSave').hidden = tab !== 'password';
  $('btnSmsSend').hidden = tab !== 'sms';
  $('btnSmsLogin').hidden = tab !== 'sms';
  $('btnImportFile').hidden = tab !== 'import';
  ['addPwdDone', 'addPwdErr', 'addSmsDone', 'addSmsErr', 'addImportErr', 'addImportDone']
    .forEach(id => { $(id).hidden = true; });
}
document.querySelectorAll('#addTabs .tab').forEach(b => {
  b.onclick = () => switchAddTab(b.dataset.tab);
});
$('btnCloseAdd').onclick = () => $('addVeil').classList.remove('on');

$('btnAddSave').onclick = async () => {
  const f = $('addTabPwd');
  const body = {
    name: (f.querySelector('[name=addName]').value || '').trim(),
    loginid: (f.querySelector('[name=addLogin]').value || '').trim(),
    password: f.querySelector('[name=addPassword]').value || '',
    proxy: (f.querySelector('[name=addProxy]').value || '').trim(),
    login: f.querySelector('[name=addLoginNow]').checked,
  };
  if (!body.loginid || !body.password) { toast('需要手机号 + 密码（可先不勾选「立即登录」只存凭证）', 'err'); return; }
  const btn = $('btnAddSave'); btn.disabled = true;
  $('addPwdErr').hidden = true; $('addPwdDone').hidden = true;
  try {
    await api('accounts', { method: 'POST', body: JSON.stringify(body) });
    $('addPwdDone').hidden = false;
    $('addPwdDone').textContent = '已添加 ' + (body.name || body.loginid) + (body.login ? '（已登录 + 自动签到）' : '（凭证已入池）');
    f.querySelector('[name=addPassword]').value = '';
    invalidatePackages();
    setTimeout(() => { $('addVeil').classList.remove('on'); loadOverview(true); }, 1400);
  } catch (e) {
    $('addPwdErr').hidden = false;
    $('addPwdErr').textContent = e.message;
  } finally { btn.disabled = false; }
};

$('btnSmsSend').onclick = async () => {
  const f = $('addTabSms');
  const body = {
    name: (f.querySelector('[name=smsName]').value || '').trim(),
    phone: (f.querySelector('[name=smsPhone]').value || '').trim(),
  };
  if (!body.phone) { toast('需要手机号', 'err'); return; }
  const btn = $('btnSmsSend'); btn.disabled = true; btn.textContent = '发送中…';
  $('addSmsErr').hidden = true; $('addSmsDone').hidden = true;
  try {
    const r = await api('sms/send', { method: 'POST', body: JSON.stringify(body) });
    smsMsgID = r.msg_id || '';
    $('addSmsDone').hidden = false;
    $('addSmsDone').textContent = '验证码已发送到 ' + body.phone + '；收到后填码点「登录」';
  } catch (e) {
    $('addSmsErr').hidden = false;
    $('addSmsErr').textContent = '发送失败：' + e.message;
  } finally {
    btn.disabled = false; btn.textContent = '发送验证码';
  }
};
$('btnSmsLogin').onclick = async () => {
  const f = $('addTabSms');
  const body = {
    name: (f.querySelector('[name=smsName]').value || '').trim(),
    phone: (f.querySelector('[name=smsPhone]').value || '').trim(),
    code: (f.querySelector('[name=smsCode]').value || '').trim(),
    msg_id: smsMsgID,
  };
  if (!body.phone || !body.code) { toast('需要手机号与验证码', 'err'); return; }
  const btn = $('btnSmsLogin'); btn.disabled = true;
  $('addSmsErr').hidden = true; $('addSmsDone').hidden = true;
  try {
    const r = await api('sms/login', { method: 'POST', body: JSON.stringify(body) });
    $('addSmsDone').hidden = false;
    $('addSmsDone').textContent = '已登录并加入池：' + (r.account && r.account.name || body.name) + '（已自动签到）';
    invalidatePackages();
    setTimeout(() => { $('addVeil').classList.remove('on'); loadOverview(true); }, 1400);
  } catch (e) {
    $('addSmsErr').hidden = false;
    $('addSmsErr').textContent = '登录失败：' + e.message;
  } finally { btn.disabled = false; }
};

$('btnImportFile').onclick = async () => {
  const file = $('importFile').files[0];
  if (!file) { toast('先选择一个 JSON 文件', 'err'); return; }
  const btn = $('btnImportFile'); btn.disabled = true;
  $('addImportErr').hidden = true; $('addImportDone').hidden = true;
  try {
    const parsed = JSON.parse(await file.text());
    const arr = Array.isArray(parsed) ? parsed : [parsed];
    let ok = 0; const errs = [];
    for (const it of arr) {
      try {
        await api('accounts', { method: 'POST', body: JSON.stringify(it) });
        ok++;
      } catch (e) { errs.push((it && it.name || '?') + '：' + e.message); }
    }
    $('addImportDone').hidden = false;
    $('addImportDone').textContent = '导入完成：成功 ' + ok + ' 个' + (errs.length ? '，失败 ' + errs.length + ' 个' : '');
    if (errs.length) $('addImportErr').hidden = false, $('addImportErr').textContent = errs.join('；');
    invalidatePackages();
    loadOverview(true);
  } catch (e) {
    $('addImportErr').hidden = false;
    $('addImportErr').textContent = '导入失败：' + e.message;
  } finally { btn.disabled = false; }
};

/* ── 顶部动作 ─────────────────────────────────────────────────────── */
$('btnAdd').onclick = openAdd;
$('btnRefresh').onclick = async () => {
  const b = $('btnRefresh');
  b.disabled = true; b.title = '刷新中…';
  try {
    await api('balance_all', { method: 'POST' });
    await loadOverview(true);
    toast('额度已从上游刷新', 'ok');
  } catch (e) { toast('刷新失败：' + e.message, 'err'); await loadOverview(true); }
  finally { b.disabled = false; b.title = '刷新'; }
  if (view === 'logs') loadLogs();
};

/* ── 轮询 ─────────────────────────────────────────────────────────── */
function refreshVisible() {
  if (view === 'accounts') loadOverview(true);
  else if (view === 'logs') loadLogs();
}
function start() {
  loadOverview(true).catch(() => {});
  if (refTimer) clearInterval(refTimer);
  refTimer = setInterval(refreshVisible, 5000);
}
start();

/* ── 用量 ─────────────────────────────────────────────────────────── */
/* 图表用原生 SVG 手绘：面板是 go:embed 单文件、无构建步骤，引入图表库
   就得带上打包器，得不偿失。这里只需要堆叠柱状图，几十行足够。 */
function usStat(v, k, cls) {
  return '<div class="stat ' + (cls || '') + '"><div class="v">' + esc(v) +
         '</div><div class="k">' + esc(k) + '</div></div>';
}
/* usKpi 用量页的指标卡。比账号池的 .stat 多两样：语义色轨（cls）与副标题（sub）。 */
function usKpi(v, k, cls, sub, bar) {
  return '<div class="kpi ' + (cls || '') + '">' +
    '<div class="k">' + esc(k) + '</div>' +
    '<div class="v">' + esc(v) + '</div>' +
    (bar || '') +
    (sub ? '<div class="s">' + esc(sub) + '</div>' : '') +
    '</div>';
}
/* usMixBar prompt/completion 占比条。宽度按百分比而不是固定像素：表列宽随窗口变化，
   像素宽度在窄屏会溢出、宽屏又显得没信息。 */
function usMixBar(prompt, completion, total) {
  const t = Number(total || 0);
  if (!t) return '';
  const pp = Math.max(0, Math.min(100, Number(prompt || 0) / t * 100));
  const pc = Math.max(0, Math.min(100, Number(completion || 0) / t * 100));
  return '<span class="us-mix" title="prompt ' + pp.toFixed(1) + '% · completion ' + pc.toFixed(1) + '%">' +
    '<i class="p" style="width:' + pp.toFixed(2) + '%"></i>' +
    '<i class="c" style="width:' + pc.toFixed(2) + '%"></i>' +
    '</span>';
}
/* usPct 占比文案（0 值不显示 "0.0%"，直接 —，避免一行全是零）。 */
function usPct(part, total) {
  const t = Number(total || 0);
  if (!t) return '—';
  return (Number(part || 0) / t * 100).toFixed(1) + '%';
}

/* 归一化后端用量响应：/panel/api/usage 返回 {window, hourly}，蓝本渲染层要的是
   totals + by_* 数组 + series。在这里做一层适配，前端其余部分保持蓝本原样。 */
function normalizeUsage(d) {
  const w = d.window || {};
  const total = Number(w.prompt_tokens || 0) + Number(w.completion_tokens || 0);
  const byKey = (m) => Object.entries(m || {}).map(([key, b]) => ({
    key,
    requests: (b && b.requests) || 0, errors: (b && b.fail) || 0,
    prompt_tokens: (b && b.prompt_tokens) || 0, completion_tokens: (b && b.completion_tokens) || 0,
    total_tokens: ((b && b.prompt_tokens) || 0) + ((b && b.completion_tokens) || 0),
    points: (b && b.points) || 0, avg_latency_ms: (b && b.avg_latency_ms) || 0,
  }));
  return {
    totals: {
      requests: w.total || 0, errors: w.fail || 0,
      prompt_tokens: w.prompt_tokens || 0, completion_tokens: w.completion_tokens || 0,
      reasoning_tokens: w.reasoning_tokens || 0,
      total_tokens: total, points: w.points || 0,
      avg_latency_ms: w.avg_latency_ms || 0,
    },
    by_account: byKey(w.by_account),
    by_model: byKey(w.by_model),
    hourly: d.hourly || [],
    from: w.from, to: w.to,
    // 台账内存上限会把窗口截断（请求量大时「近 7 天」其实只有几小时）：
    // 把真实起点与上限一起带出来，别让上面那排统计假装覆盖了整个窗口。
    truncated: !!d.truncated,
    oldest: d.oldest || 0,
    maxEntries: d.max_entries || 0,
  };
}

function renderUsage(d) {
  usageData = d || {};
  const t = usageData.totals || {};
  const total = Number(t.total_tokens || 0);
  const pt = Number(t.prompt_tokens || 0);
  const ct = Number(t.completion_tokens || 0);
  const reqs = Number(t.requests || 0);
  const errs = Number(t.errors || 0);
  const okRate = reqs ? (reqs - errs) / reqs * 100 : null;
  // 构成条要的是合法 CSS 宽度，usPct 在无样本时返回 "—"，不能直接拼进 style。
  const pctW = (part) => total ? Math.max(0, Math.min(100, Number(part || 0) / total * 100)).toFixed(2) + '%' : '0%';
  // 卡片、明细表与时序图全部按所选窗口统计（切窗口数字随之变化）。
  $('usStats').innerHTML =
    usKpi(fmtTok(reqs), '请求数', 'c-accent',
      errs ? '其中失败 ' + errs + ' 次' : '全部成功') +
    usKpi(fmtTok(total), '总 token', 'c-accent',
      'prompt ' + usPct(pt, total) + ' · completion ' + usPct(ct, total),
      '<div class="kbar"><i style="width:' + pctW(pt) + ';background:var(--accent)"></i>' +
      '<i style="width:' + pctW(ct) + ';background:var(--ok)"></i></div>') +
    usKpi(fmtTok(pt), 'prompt', 'c-soft', '占比 ' + usPct(pt, total)) +
    usKpi(fmtTok(ct), 'completion', 'c-ok', '占比 ' + usPct(ct, total)) +
    usKpi(String(errs), '失败尝试', errs ? 'c-warn' : 'c-mute',
      okRate == null ? '—' : (errs ? '成功率 ' + okRate.toFixed(1) + '%' : '成功率 100%')) +
    usKpi(fmtPoints(t.points), '消耗积分', 'c-warn', t.reasoning_tokens ? '思考 ' + fmtTok(t.reasoning_tokens) + ' tok' : '上游观测计量') +
    usKpi(fmtMs(t.avg_latency_ms), '平均延迟', 'c-soft');

  const winLabel = trangeLabel('usRange');
  const rangeEcho = usageData.from
    ? new Date(usageData.from * 1000).toLocaleString('zh-CN', { hour12: false }).slice(0, 16) +
      ' → ' + (usageData.to ? new Date(usageData.to * 1000).toLocaleString('zh-CN', { hour12: false }).slice(0, 16) : '现在')
    : '';
  let note = ((rangeEcho || winLabel) + ' · ' + (usageData.hourly || []).length + ' 个分桶');
  if (usageData.truncated && usageData.oldest) {
    // 手拼月/日 时:分：toLocaleString 的切片在不同 locale 下会带上多余的冒号或补零差异。
    const dt = new Date(usageData.oldest * 1000);
    const p2 = n => String(n).padStart(2, '0');
    const since = (dt.getMonth() + 1) + '/' + dt.getDate() + ' ' + p2(dt.getHours()) + ':' + p2(dt.getMinutes());
    note += ' · 台账只覆盖 ' + since + ' 起，更早的没进内存（上限 ' + fmtTok(usageData.maxEntries) + ' 条，可调大 usage_max_entries）';
  }
  $('usNote').textContent = note;
  $('usNote').title = note; // 窄屏单行截断时靠悬停看全

  renderUsageDim();
  renderCreditDim();
  renderHourlyTable(usageData.hourly || []);
  renderUsageChart(usageData.hourly || []);
}

// renderHourlyTable 积分与 token 按小时（蓝本 usHourBody 表位的 Loomy 实现）。
function renderHourlyTable(hourly) {
  const rows = (hourly || []).filter(h => (h.requests || 0) > 0 || (h.tokens || 0) > 0);
  LAST.hour = hourly;
  const pageRows = pgApply('usHourBody', 'usHour', rows);
  const tb = $('usHourBody');
  tb.innerHTML = pageRows.length ? pageRows.map(h => {
    const tok = Number(h.tokens || 0);
    return '<tr>' +
      '<td class="num">' + esc(h.hour || '') + '</td>' +
      '<td class="num">' + fmtTok(h.requests || 0) + '</td>' +
      '<td class="num">' + fmtTok(h.prompt_tokens || 0) + '</td>' +
      '<td class="num">' + fmtTok(h.completion_tokens || 0) + '</td>' +
      '<td class="num">' + fmtTok(tok) + usMixBar(h.prompt_tokens, h.completion_tokens, tok) + '</td>' +
      '<td class="num">' + fmtPoints(h.points) + '</td>' +
      '</tr>';
  }).join('') : '<tr><td colspan="6" class="empty">该窗口暂无用量</td></tr>';
}

/* ── 用量明细：维度页签共用一张表 ──────────────────────────────────── */
const US_DIMS = {
  account: { key: 'by_account', title: '账号', withPerf: true, span: 9 },
  model: { key: 'by_model', title: '模型', withPerf: false, span: 8 },
};
function usSortRows(rows, sort) {
  const out = rows.slice();
  const num = v => { const n = Number(v || 0); return Number.isFinite(n) ? n : 0; };
  const val = a => sort === 'requests' ? num(a.requests)
    : sort === 'errors' ? num(a.errors)
    : sort === 'latency' ? num(a.avg_latency_ms)
    : sort === 'points' ? num(a.points)
    : num(a.total_tokens);
  out.sort((a, b) => val(b) - val(a));
  return out;
}
function usDimHead(dim) {
  const m = US_DIMS[dim] || US_DIMS.account;
  return '<tr><th class="mark" aria-hidden="true"></th><th>' + esc(m.title) + '</th>' +
    '<th class="num">请求</th><th class="num">失败</th>' +
    '<th class="num">Prompt</th><th class="num">Completion</th><th class="num">合计</th><th class="num">积分</th>' +
    (m.withPerf ? '<th class="num">均延迟</th>' : '') +
    '</tr>';
}
/* usTabsHtml 维度切换按钮（带条数徽标）。整段 innerHTML 重写而不是逐个改 class：
   容器的 click 监听是委托式的，换掉子节点不会丢事件，代码也更短。 */
function usTabsHtml(dims, active, counts) {
  return dims.map(([k, label]) => {
    const n = counts ? counts[k] : null;
    return '<button data-dim="' + k + '"' + (k === active ? ' class="on"' : '') + '>' +
      esc(label) + (n == null ? '' : '<span class="cnt">' + n + '</span>') + '</button>';
  }).join('');
}
const US_DIM_TABS = [['account', '按账号'], ['model', '按模型']];
function renderUsageDim() {
  const d = usageData || {};
  const m = US_DIMS[usDim] || US_DIMS.account;
  const rows = usSortRows(d[m.key] || [], usSort);
  pgSig('usDim', usDim + '|' + usSort);
  const pageRows = pgApply('usDimBody', 'usDim', rows);
  $('usDimTabs').innerHTML = usTabsHtml(US_DIM_TABS, usDim, {
    account: (d.by_account || []).length,
    model: (d.by_model || []).length,
  });
  $('usDimHead').innerHTML = usDimHead(usDim);
  $('usDimBody').innerHTML = pageRows.map(x =>
    '<tr><td class="mark" aria-hidden="true"></td>' +
    '<td>' + remarkName(x.key, esc(x.key || '—')) + '</td>' +
    '<td class="num">' + fmtTok(x.requests) + '</td>' +
    '<td class="num">' + (x.errors ? '<span style="color:var(--warn)">' + fmtTok(x.errors) + '</span>' : '—') + '</td>' +
    '<td class="num">' + fmtTok(x.prompt_tokens) + '</td>' +
    '<td class="num">' + fmtTok(x.completion_tokens) + '</td>' +
    '<td class="num">' + fmtTok(x.total_tokens) + usMixBar(x.prompt_tokens, x.completion_tokens, x.total_tokens) + '</td>' +
    '<td class="num">' + fmtPoints(x.points) + '</td>' +
    (m.withPerf ? '<td class="num">' + fmtMs(x.avg_latency_ms) + '</td>' : '') +
    '</tr>'
  ).join('') || '<tr><td colspan="' + m.span + '" class="empty">暂无数据</td></tr>';
  $('usDimNote').textContent = rows.length + ' 行 · 请求数含失败尝试';
}
$('usDimTabs').addEventListener('click', ev => {
  const b = ev.target.closest('button[data-dim]');
  if (!b) return;
  usDim = b.dataset.dim;
  renderUsageDim();
});
$('usSort').onchange = () => { usSort = $('usSort').value; renderUsageDim(); };

/* ── 积分扣除维度（按账号/按模型；数据同 usage 响应，Loomy 里 points 即积分）── */
function renderCreditDim() {
  const d = usageData || {};
  const dimKey = usCreditDim === 'model' ? 'by_model' : 'by_account';
  const rows = (d[dimKey] || []).filter(x => Number(x.points || 0) > 0);
  pgSig('usCredit', usCreditDim);
  const pageRows = pgApply('usCreditBody', 'usCredit', rows);
  const tokSum = rows.reduce((n, x) => n + Number(x.total_tokens || 0), 0);
  const ptSum = rows.reduce((n, x) => n + Number(x.points || 0), 0);
  $('usCreditStats').innerHTML =
    usKpi(fmtPoints(ptSum), '消耗积分', 'c-accent', '台账观测值') +
    usKpi(fmtTok(tokSum), '匹配 Token', 'c-mute', '与积分同时观测') +
    usKpi(tokSum ? trimFixed((ptSum / tokSum * 1e6).toFixed(2)) + ' / 1M' : '—', '平均积分 / 1M Token', 'c-ok', '越低越划算') +
    usKpi(String(rows.length), '有扣费口径', 'c-mute', usCreditDim === 'model' ? '个模型' : '个账号');
  $('usCreditHead').innerHTML = '<tr><th class="mark" aria-hidden="true"></th><th>' +
    (usCreditDim === 'model' ? '模型' : '账号') + '</th><th class="num">请求</th><th class="num">扣除积分</th><th class="num">Token</th><th class="num">积分 / 1M Token</th></tr>';
  $('usCreditBody').innerHTML = pageRows.map(x =>
    '<tr><td class="mark" aria-hidden="true"></td>' +
    '<td>' + remarkName(x.key, esc(x.key || '—')) + '</td>' +
    '<td class="num">' + fmtTok(x.requests) + '</td>' +
    '<td class="num">' + fmtPoints(x.points) + '</td>' +
    '<td class="num">' + fmtTok(x.total_tokens) + '</td>' +
    '<td class="num">' + (x.total_tokens ? trimFixed((x.points / x.total_tokens * 1e6).toFixed(2)) : '—') + '</td>' +
    '</tr>'
  ).join('') || '<tr><td colspan="6" class="empty">该窗口内没有积分消耗记录</td></tr>';
  $('usCreditTabs').innerHTML = usTabsHtml(US_DIM_TABS, usCreditDim, {
    account: (d.by_account || []).filter(x => Number(x.points || 0) > 0).length,
    model: (d.by_model || []).filter(x => Number(x.points || 0) > 0).length,
  });
}
$('usCreditTabs').addEventListener('click', ev => {
  const b = ev.target.closest('button[data-dim]');
  if (!b) return;
  usCreditDim = b.dataset.dim;
  renderCreditDim();
});

/* 图表点位：后端 hour 桶 {hour:"MM-DD HH:00", requests, prompt_tokens,
   completion_tokens, tokens, points}。 */
function parseHourPoint(s) {
  const text = String(s || '');
  let m = text.match(/^(\d{2})-(\d{2}) (\d{2}):00$/);
  const now = new Date();
  if (m) {
    // "MM-DD HH:00" → 当年本地时区；跨年窗口按"更早就是明年"修正（30 天窗口够用）。
    let d = new Date(Number(now.getFullYear()), Number(m[1]) - 1, Number(m[2]), Number(m[3]), 0, 0);
    if (d.getTime() > now.getTime() + 3600 * 1000) d = new Date(d.getFullYear() - 1, d.getMonth(), d.getDate(), d.getHours());
    return isNaN(d.getTime()) ? null : d.getTime();
  }
  m = text.match(/^(\d{2})-(\d{2})$/);
  if (m) {
    let d = new Date(Number(now.getFullYear()), Number(m[1]) - 1, Number(m[2]), 0, 0, 0);
    if (d.getTime() > now.getTime() + 86400 * 1000) d = new Date(d.getFullYear() - 1, d.getMonth(), d.getDate());
    return isNaN(d.getTime()) ? null : d.getTime();
  }
  return null;
}
// 跨日窗口用日期标签，纯日内窗口用小时标签。
function fmtTokTimeLabel(t, minute) {
  const d = new Date(t);
  return minute
    ? (d.getMonth() + 1) + '-' + String(d.getDate()).padStart(2, '0')
    : String(d.getHours()).padStart(2, '0') + ':00';
}

function renderUsageChart(hourly) {
  const host = $('usChart');

  // 丢掉时间解析不出来的点，而不是让 NaN 传染整张图。
  const pts = [];
  for (const h of hourly) {
    const t = parseHourPoint(h.hour);
    if (t == null) continue;
    const pt = Number(h.prompt_tokens || 0);
    const ct = Number(h.completion_tokens || 0);
    const tt = Number(h.tokens || 0) || (pt + ct);
    pts.push({ t, raw: h.hour, pt, ct, tt, pts: Number(h.points || 0), req: h.requests || 0 });
  }
  if (!pts.length) {
    host.innerHTML = '<div class="us-empty">暂无用量数据。发起一次对话后再刷新。</div>';
    $('usChartNote').textContent = '—';
    return;
  }

  const W = 1200, H = 200, PL = 58, PR = 14, PT = 18, PB = 30;
  const iw = W - PL - PR, ih = H - PT - PB;

  const t0 = pts[0].t;
  const t1 = pts[pts.length - 1].t;
  const span = Math.max(1, t1 - t0);

  const max = Math.max(1, ...pts.map(p => p.tt));
  const peak = pts.reduce((a, b) => (b.tt > a.tt ? b : a), pts[0]);
  const avg = pts.reduce((s, p) => s + p.tt, 0) / pts.length;
  $('usChartNote').textContent =
    pts.length + ' 个点 · 峰值 ' + fmtTok(peak.tt) + ' @ ' + peak.raw +
    ' · 均值 ' + fmtTok(avg);

  // 柱宽取「最小真实间隔」的 70%，并夹在合理区间内——窗口拉到 30 天时柱子会
  // 变细，但不会细到看不见。
  let minGap = Infinity;
  for (let i = 1; i < pts.length; i++) minGap = Math.min(minGap, pts[i].t - pts[i - 1].t);
  if (!isFinite(minGap) || minGap <= 0) minGap = span;
  const slot = iw * (minGap / span);
  const bw = Math.max(2, Math.min(30, slot * 0.7));

  // 首尾各让出半个柱宽：否则第一个点和最后一个点的柱子会各有一半跑到绘图区外。
  const xOf = t => PL + bw / 2 + (t - t0) / span * Math.max(1, iw - bw);
  const yOf = v => PT + ih - ih * (v / max);

  let out = '<svg viewBox="0 0 ' + W + ' ' + H + '" role="img" ' +
            'preserveAspectRatio="xMidYMid meet">';

  // 柱体渐变：顶部实、底部略透，堆叠时两段仍能一眼分清（纯色块并排会糊成一片）。
  // 注意 stop-color 必须走 style 而不是 presentation 属性——Blink/WebKit 不解析
  // 属性里的 var()，写成 stop-color="var(--accent)" 会整条渐变失效（柱子全透明）。
  out += '<defs>' +
    '<linearGradient id="usGradP" x1="0" y1="0" x2="0" y2="1">' +
    '<stop offset="0" style="stop-color:var(--accent);stop-opacity:1"/>' +
    '<stop offset="1" style="stop-color:var(--accent);stop-opacity:.6"/></linearGradient>' +
    '<linearGradient id="usGradC" x1="0" y1="0" x2="0" y2="1">' +
    '<stop offset="0" style="stop-color:var(--ok);stop-opacity:1"/>' +
    '<stop offset="1" style="stop-color:var(--ok);stop-opacity:.6"/></linearGradient>' +
    '</defs>';

  // y 轴网格 + 刻度
  for (let i = 0; i <= 4; i++) {
    const y = PT + ih - (ih * i / 4);
    out += '<line class="gl" x1="' + PL + '" y1="' + y.toFixed(1) + '" x2="' + (W - PR) +
           '" y2="' + y.toFixed(1) + '"/>';
    out += '<text class="tk" x="' + (PL - 6) + '" y="' + (y + 3.5).toFixed(1) +
           '" text-anchor="end">' + fmtTok(max * i / 4) + '</text>';
  }

  // 均值参考线：一眼看出"这根是不是异常高"，比只给刻度省心。
  if (avg > 0 && avg < max) {
    const y = yOf(avg);
    out += '<line class="avg" x1="' + PL + '" y1="' + y.toFixed(1) + '" x2="' + (W - PR) +
           '" y2="' + y.toFixed(1) + '"/>';
    out += '<text class="tk-avg" x="' + (PL + 5) + '" y="' + (y - 4).toFixed(1) +
           '" text-anchor="start">均值 ' + fmtTok(avg) + '</text>';
  }

  // 柱子。每根一个 <g>，<title> 作为它的**子元素**：
  //   - <title> 只有作为元素的子节点才是那个元素的悬停提示；挂在 <svg> 根下时浏览器
  //     把它当整图的说明，于是**所有柱子都显示最后一条数据**（蓝本 issue #128）。
  //   - 两个 rect（prompt/completion 堆叠）共用一个 <title>，悬停任一段都是同一份明细。
  // 类名用 usbar 而不是 bar：账号池的积分条是 .bar{height:3px}，而 SVG2 里
  // height 是 rect 的 CSS 几何属性，同名类会把每根柱子压成 3px 高（踩过）。
  const yBase = PT + ih;
  for (const p of pts) {
    const x = xOf(p.t) - bw / 2;
    const hTot = ih * (p.tt / max);
    const hP = p.tt ? hTot * (p.pt / p.tt) : 0;
    const hC = Math.max(p.tt && p.ct ? 1 : 0, hTot - hP);
    out += '<g><title>' + esc(p.raw) + '  ' + fmtTok(p.pt) + ' prompt / ' +
           fmtTok(p.ct) + ' completion / ' + p.req + ' 次 / ' + fmtPoints(p.pts) + ' 积分</title>';
    if (hP > 0) out += '<rect class="usbar" x="' + x.toFixed(2) + '" y="' + (yBase - hP).toFixed(2) +
      '" width="' + bw.toFixed(2) + '" height="' + hP.toFixed(2) +
      '" fill="url(#usGradP)"' + (hC > 0 ? '' : ' rx="1.5"') + '/>';
    if (hC > 0) out += '<rect class="usbar" x="' + x.toFixed(2) + '" y="' + (yBase - hP - hC).toFixed(2) +
      '" width="' + bw.toFixed(2) + '" height="' + hC.toFixed(2) +
      '" fill="url(#usGradC)" rx="1.5"/>';
    out += '</g>';
  }

  // 峰值标注：柱子够窄时文字压在柱顶，够宽时贴右侧避免和柱体重叠。
  {
    const px = xOf(peak.t);
    const py = yOf(peak.tt);
    const anchor = px > W - PR - 90 ? 'end' : 'middle';
    out += '<text class="tk-peak" x="' + Math.max(PL, Math.min(W - PR, px)).toFixed(1) +
           '" y="' + Math.max(10, py - 5).toFixed(1) + '" text-anchor="' + anchor + '">' +
           '峰值 ' + fmtTok(peak.tt) + '</text>';
  }

  // x 轴基线画在柱子之后，避免压在柱底
  out += '<line class="ax" x1="' + PL + '" y1="' + yBase + '" x2="' + (W - PR) +
         '" y2="' + yBase + '"/>';

  // x 轴刻度：按真实时间等距取 6 个位置，取该位置**最近的实际柱子**做标签，
  // 所以标签永远落在有数据的点上，不会指到空档里。
  const TICKS = Math.min(6, pts.length);
  const usedLabel = new Set();
  const multiDay = new Set(pts.map(p => new Date(p.t).getDate())).size > 1;
  for (let k = 0; k < TICKS; k++) {
    const target = t0 + span * (TICKS === 1 ? 0.5 : k / (TICKS - 1));
    let bi = 0, best = Infinity;
    for (let i = 0; i < pts.length; i++) {
      const d = Math.abs(pts[i].t - target);
      if (d < best) { best = d; bi = i; }
    }
    if (usedLabel.has(bi)) continue;
    usedLabel.add(bi);
    const p = pts[bi];
    const cx = xOf(p.t);
    const anchor = cx < PL + 14 ? 'start' : (cx > W - PR - 14 ? 'end' : 'middle');
    out += '<text class="tk" x="' + Math.max(PL, Math.min(W - PR, cx)).toFixed(1) +
           '" y="' + (PT + ih + 15) + '" text-anchor="' + anchor + '">' +
           esc(fmtTokTimeLabel(p.t, multiDay)) + '</text>';
  }

  // 跨天时补一条日期分隔线，让「日界」在长窗口里可见
  let prevDay = null;
  for (const p of pts) {
    const d = new Date(p.t).getDate();
    if (prevDay !== null && d !== prevDay) {
      const x = xOf(p.t).toFixed(1);
      out += '<line class="gl" x1="' + x + '" y1="' + PT + '" x2="' + x + '" y2="' +
             (PT + ih) + '" style="opacity:.45"/>';
    }
    prevDay = d;
  }

  out += '</svg>';
  host.innerHTML = out;
}

/* ── 邀请码 ───────────────────────────────────────────────────────── */
/* 上游只给三样：自己的码 + usedCount（first-login）、激活状态 + 已绑的码
   （GET /points/activation）、绑定（POST，一次性不可逆）。所以这一页的读部分
   全走本地快照，只有「扫描激活状态」才打上游，绑定必须先在页面上看得见状态。 */
let INV = null;

function invTag(a) {
  if (a.activated === null || a.activated === undefined) {
    return '<span class="tag mute" title="还没扫描过；绑定前必须先扫描，否则不会把它算进可绑名单">未查询</span>';
  }
  return a.activated
    ? '<span class="tag ok" title="已激活，绑定是一次性的，再绑无收益">已激活</span>'
    : '<span class="tag warn" title="未激活：可以绑定邀请码">未激活</span>';
}

// INV_FILTER / INV_GET：这一页的筛选与排序键。
// 排序键要和表头的 data-sort 一一对应（sortApply 用 getters[st.field] 取键）。
let invFilter = 'all';
const INV_RANK = { bindable: 0, unknown: 1, activated: 2 };
function invActRank(a) {
  if (a.activated === null || a.activated === undefined) return INV_RANK.unknown;
  return a.activated ? INV_RANK.activated : INV_RANK.bindable;
}
function invMatch(a, f) {
  const c = a.invite || {};
  const used = Number(c.used || 0), max = Number(c.max || 0);
  switch (f) {
    case 'bindable': return a.activated === false;
    case 'activated': return a.activated === true;
    case 'unknown': return a.activated === null || a.activated === undefined;
    case 'fresh': return !!c.code && used === 0;
    case 'full': return !!c.code && max > 0 && used >= max;
    default: return true;
  }
}
const INV_GET = {
  name: a => String(a.name || '').toLowerCase(),
  code: a => String((a.invite || {}).code || ''),
  used: a => Number((a.invite || {}).used || 0),
  status: a => String((a.invite || {}).status || ''),
  activated: a => invActRank(a),
  applied: a => String(a.applied_invite || ''),
};

function renderInvites(d) {
  INV = d || {};
  const sm = INV.summary || {};
  $('invCodes').textContent = fmtTok(sm.with_code || 0);
  $('invUsed').textContent = fmtTok(sm.used_total || 0);
  $('invSlots').textContent = fmtTok(sm.slots_left || 0);
  $('invActivated').textContent = fmtTok(sm.activated || 0);
  $('invUnactivated').textContent = fmtTok(sm.unactivated || 0);
  $('invUnknown').textContent = fmtTok(sm.unknown || 0);
  const note = '共 ' + (sm.accounts || 0) + ' 个号 · 每号 1 个码（上限 20）'
    + (INV.new_account_invite_code ? ' · 新号默认邀请码 ' + INV.new_account_invite_code : '');
  $('invNote').textContent = note;
  $('invNote').title = note;

  const all = INV.accounts || [];
  // 排序键 'used' 默认降序（用得多的先看），筛选条件变化时由 invFilter 的 onchange
  // 把页码归零；分页与排序都靠 PG_RENDER.inv 重新走一遍这个函数。
  const visible = all.filter(a => invMatch(a, invFilter));
  const rows = sortApply('inv', visible, INV_GET, 'used', -1);
  LAST.inv = rows;
  const page = pgApply('invBody', 'inv', rows);
  sortMark('invBody', 'inv');
  const listNote = '显示 ' + rows.length + ' / ' + all.length + ' 个';
  $('invListNote').textContent = listNote;
  $('invListNote').title = listNote;
  const tb = $('invBody');
  if (!all.length) {
    tb.innerHTML = '<tr><td colspan="8"><div class="empty">账号池是空的</div></td></tr>';
    return;
  }
  if (!rows.length) {
    tb.innerHTML = '<tr><td colspan="8"><div class="empty">当前筛选没有匹配的账号</div></td></tr>';
    return;
  }
  tb.innerHTML = page.map(a => {
    const c = a.invite || {};
    const used = Number(c.used || 0), max = Number(c.max || 0);
    const full = max > 0 && used >= max;
    const usedCell = max ? (used + ' / ' + max + (full ? ' <span class="tag bad">已满</span>' : '')) : '—';
    const st = c.status ? esc(c.status) : '—';
    return '<tr>' +
      '<td class="mark" aria-hidden="true"><i></i></td>' +
      '<td><div class="nm">' + remarkName(a.name, esc(a.name)) + '</div>' +
      (a.enabled ? '' : '<div class="id">已禁用</div>') + '</td>' +
      '<td><span class="tag mute" title="点一下复制">' + esc(c.code || '—') + '</span></td>' +
      '<td class="num">' + usedCell + '</td>' +
      '<td>' + st + '</td>' +
      '<td>' + invTag(a) + '</td>' +
      '<td>' + (a.applied_invite ? '<span class="tag mute">' + esc(a.applied_invite) + '</span>' : '<span class="muted">—</span>') + '</td>' +
      '<td class="acts">' +
      (a.activated === false
        ? '<button class="xs primary" data-inv="bind" data-u="' + esc(a.name) + '">用上面的码绑它</button>'
        : '') +
      '<button class="xs ghost" data-inv="redeem" data-u="' + esc(a.name) + '">兑换码</button>' +
      '</td></tr>';
  }).join('');
}

async function loadInvites() {
  try {
    renderInvites(await api('invites'));
  } catch (e) {
    toast(e.message, 'err');
  }
}

async function invScan() {
  const b = $('btnInvScan');
  b.disabled = true; b.textContent = '扫描中…';
  try {
    const r = await api('invites/scan', { method: 'POST' });
    toast('激活状态：成功 ' + r.scanned + ' / 失败 ' + r.failed + '，其中已激活 ' + r.activated, r.failed ? 'warn' : 'ok');
    await loadInvites();
  } catch (e) {
    toast(e.message, 'err');
  } finally {
    b.disabled = false; b.textContent = '扫描激活状态';
  }
}

async function invBind(dry, account) {
  const code = ($('invCodeInput').value || '').trim();
  if (!code) { toast('请先填邀请码', 'err'); return; }
  const body = { code: code, dry_run: dry };
  if (account) body.account = account;
  else if (($('invAccInput').value || '').trim()) body.account = $('invAccInput').value.trim();
  try {
    const r = await api('invites/bind', { method: 'POST', body: JSON.stringify(body) });
    if (r.dry_run) {
      const list = r.will_bind || [];
      const skip = (r.skipped || []).slice(0, 6).map(s => s.name + '（' + s.reason + '）').join('；');
      toast('预演：将绑定 ' + list.length + ' 个号' + (list.length ? '（' + list.slice(0, 8).join('、') + (list.length > 8 ? '…' : '') + '）' : '') +
        (skip ? '；跳过：' + skip : ''), list.length ? 'ok' : 'warn');
      $('btnInvBind').disabled = list.length === 0;
      return;
    }
    toast('绑定完成：成功 ' + r.bound + ' 个' + (r.failed ? '，失败 ' + r.failed + ' 个' : ''), r.failed ? 'warn' : 'ok');
    await loadInvites();
  } catch (e) {
    toast(e.message, 'err');
  }
}

async function invRedeem(account) {
  const code = ($('redeemCodeInput').value || '').trim();
  const acc = account || ($('redeemAccInput').value || '').trim();
  if (!code) { toast('请填兑换码', 'err'); return; }
  if (!acc) { toast('请指定用哪个账号兑换', 'err'); return; }
  try {
    const r = await api('invites/redeem', { method: 'POST', body: JSON.stringify({ code: code, account: acc }) });
    toast('兑换完成：' + (r.desc || 'ok'), 'ok');
    await loadInvites();
  } catch (e) {
    toast(e.message, 'err');
  }
}

$('btnUsage').onclick = loadUsage;
// 时间范围控件绑定：任何改动（预设切换 / 自定义起止）都重新拉一次用量。
trangeBind('usRange', loadUsage);

/* 邀请页按钮与行内操作。绑定是写操作，确认框里把「不可逆」和将绑的数量说清楚。 */
$('invFilter').onchange = () => {
  invFilter = $('invFilter').value;
  PG.inv.page = 0;                 // 换筛选条件回第一页，否则会停在空页
  renderInvites(INV || {});
};
$('btnInvScan').onclick = invScan;
$('btnInvReload').onclick = loadInvites;
$('btnInvDry').onclick = () => invBind(true);
$('btnInvBind').onclick = () => {
  const code = ($('invCodeInput').value || '').trim();
  const acc = ($('invAccInput').value || '').trim();
  if (!code) { toast('请先填邀请码', 'err'); return; }
  if (!confirm('绑定邀请码是**一次性、不可逆**的：绑定后无法改绑。\n\n将用 ' + code +
    (acc ? ' 绑定账号 ' + acc : ' 绑定全部「未激活」的号（状态未知的会被跳过）') +
    '\n\n建议先点「预演」看一眼名单。确认继续？')) return;
  invBind(false);
};
$('btnRedeem').onclick = () => invRedeem();
$('invBody').addEventListener('click', ev => {
  const b = ev.target.closest('button[data-inv]');
  if (!b) return;
  const u = b.dataset.u;
  if (b.dataset.inv === 'bind') {
    $('invCodeInput').value = (LAST.inv.find(x => x.name === u) || {}).invite?.code || ($('invCodeInput').value || '');
    $('invAccInput').value = u;
    toast('已填入 ' + u + '，确认无误后点「确认绑定」', 'ok');
    return;
  }
  $('redeemAccInput').value = u;
  toast('已选择账号 ' + u + '，填入兑换码后点「兑换」', 'ok');
});

async function loadUsage() {
  const q = trangeQuery('usRange', true);
  try {
    const d = await api('usage?' + q.toString());
    renderUsage(normalizeUsage(d));
  } catch (e) {
    // 失败时三块都要清干净：只改图表会留下上一次窗口的数字，看起来像"刷新成功"。
    usageData = null;
    $('usChart').innerHTML = '<div class="us-empty">读取用量失败：' + esc(e.message) + '</div>';
    $('usChartNote').textContent = '—';
    $('usStats').innerHTML = '';
    $('usCreditStats').innerHTML = '';
    $('usNote').textContent = '—';
    $('usDimNote').textContent = '—';
    $('usDimHead').innerHTML = '';
    $('usCreditHead').innerHTML = '';
    $('usDimTabs').innerHTML = usTabsHtml(US_DIM_TABS, usDim, null);
    $('usCreditTabs').innerHTML = usTabsHtml(US_DIM_TABS, usCreditDim, null);
    $('usDimBody').innerHTML = '<tr><td colspan="9" class="empty">读取用量失败</td></tr>';
    $('usCreditBody').innerHTML = '<tr><td colspan="6" class="empty">读取用量失败</td></tr>';
    $('usHourBody').innerHTML = '<tr><td colspan="6" class="empty">读取用量失败</td></tr>';
  }
}

/* ── 积分构成 ─────────────────────────────────────────────────────── */
/* Loomy 口径（抓包核对）：余额 = 每日赠送（登录后刷新 5000，次日周期到期）+
   长期积分（注册奖励/邀请，不到期）；扣费先活动/兑换码、后长期（上游执行）。
   后端 packages 已把额度折算成「包」，这里吃蓝本的包渲染。 */
const PK_COLORS = ['#4f8cff', '#25b08b', '#e8a33d', '#c96bd6', '#e2607a',
                   '#5aa9e6', '#8fbf3f', '#b58b5a', '#7d8fa8', '#d4785c'];
const PK_ACCOUNT_COLORS = ['#4f8cff', '#25b08b', '#e8a33d', '#c96bd6',
                           '#e2607a', '#20a4a4', '#8fbf3f', '#d4785c',
                           '#7c83db', '#c48a2f', '#b45f8c', '#5aa9e6'];
function pkColor(i) { return PK_COLORS[i % PK_COLORS.length]; }
const PK_DAY_MS = 24 * 3600 * 1000;

// pkAccountColorMap 按 UID 稳定分配颜色：排序后分配，账号刷新/重排不会换色。
function pkAccountColorMap(list) {
  const uids = (list || [])
    .filter(a => a && !a.error && a.uid)
    .map(a => String(a.uid))
    .sort();
  const colors = new Map();
  uids.forEach((uid, i) => colors.set(uid, PK_ACCOUNT_COLORS[i % PK_ACCOUNT_COLORS.length]));
  return colors;
}

// pkExpiryMs 包到期毫秒时间戳（Loomy 每日包的 end_time 是 "YYYY-MM-DD"，
// 无时区后缀 → 按 +08:00 解析，与上游运营口径一致）。
function pkExpiryMs(p) {
  const text = String((p && p.end_time) || '').trim();
  if (!text) return null;
  let iso = text.includes('T') ? text : text.replace(' ', 'T');
  if (!/(?:Z|[+-]\d\d:?\d\d)$/.test(iso)) iso += '+08:00';
  const parsed = Date.parse(iso);
  return Number.isFinite(parsed) ? parsed : null;
}
function pkExpiryText(expiresAt) {
  if (!expiresAt) return '无到期时间';
  const diff = expiresAt - Date.now();
  if (diff <= 0) return '已到期';
  const minutes = Math.max(1, Math.ceil(diff / 60000));
  if (minutes < 60) return '剩余 ' + minutes + ' 分钟';
  const hours = Math.ceil(diff / 3600000);
  if (hours < 24) return '剩余 ' + hours + ' 小时';
  return '剩余 ' + Math.ceil(diff / PK_DAY_MS) + ' 天';
}
function pkCreditOpacity(days) {
  if (days == null || !Number.isFinite(Number(days))) return 1;
  return 0.25 + 0.75 * Math.max(0, Math.min(29, Number(days) - 1)) / 29;
}

/* pkBySource 把包按名称归并：「来源 → 面额/剩余/个数」。 */
function pkBySource(packs) {
  const m = new Map();
  for (const p of packs) {
    const k = (p.package_code || '') + '|' + (p.name || '(未命名)');
    const e = m.get(k) || {
      key: k, name: p.name || '(未命名)', code: p.package_code || '',
      n: 0, remain: 0, size: 0, used: 0, minEnd: '', minCreated: '',
    };
    e.n += 1;
    e.remain += Number(p.remain || 0);
    e.size += Number(p.size || 0);
    e.used += Number(p.used || 0);
    const t = String(p.end_time || '').slice(0, 10);
    if (t && (!e.minEnd || t < e.minEnd)) e.minEnd = t;
    const c = String(p.created_at || '').slice(0, 10);
    if (c && (!e.minCreated || c < e.minCreated)) e.minCreated = c;
    m.set(k, e);
  }
  return [...m.values()].sort((a, b) => b.size - a.size);
}

function pkAccountSegments(a, now) {
  let balance = Math.max(0, Number(a.remain || 0));
  const out = [];
  for (const p of a.packages || []) {
    const remain = Number(p.remain || 0);
    if (!Number.isFinite(remain) || remain <= 0 || balance <= 0) continue;
    const amount = Math.min(balance, remain);
    const expiresAt = pkExpiryMs(p);
    out.push({
      amount, expiresAt, uid: String(a.uid || ''),
      days: expiresAt == null ? null : Math.max(0, Math.ceil((expiresAt - now) / PK_DAY_MS)),
      source: p.name || '积分',
      accountName: a.nickname || String(a.uid || '') || '未命名账号',
    });
    balance -= amount;
  }
  return out.sort((x, y) => {
    if (x.expiresAt == null && y.expiresAt != null) return 1;
    if (x.expiresAt != null && y.expiresAt == null) return -1;
    return (x.expiresAt || 0) - (y.expiresAt || 0);
  });
}

function summarizeCreditDays(list, now) {
  const buckets = new Map();
  let unavailable = 0;
  for (const a of list || []) {
    if (a.error || !Number.isFinite(Number(a.remain))) { unavailable++; continue; }
    for (const segment of pkAccountSegments(a, now)) {
      if (segment.days == null) continue;
      let row = buckets.get(segment.days);
      if (!row) { row = { days: segment.days, credits: 0, segments: [] }; buckets.set(segment.days, row); }
      row.credits += segment.amount;
      row.segments.push(segment);
    }
  }
  const rows = [...buckets.values()].sort((a, b) => a.days - b.days);
  return { rows, accountCount: (list || []).length, unavailable };
}

function renderExpiryDistribution(list, now) {
  const summary = summarizeCreditDays(list, now);
  const colors = pkAccountColorMap(list);
  const rows = summary.rows.map(row => {
    const total = row.credits || 1;
    const nodes = row.segments.map(segment => {
      const color = colors.get(segment.uid) || 'var(--accent)';
      const title = segment.source + '\n' + fmtTok(segment.amount) + ' 积分\n' +
        (segment.expiresAt ? '到期 ' + new Date(segment.expiresAt).toLocaleString('zh-CN', { hour12: false }) + '（' + pkExpiryText(segment.expiresAt) + '）' : '不到期') + '\n' +
        segment.accountName;
      return '<span class="pk-expiry-seg" style="--seg-color:' + color +
        ';opacity:' + pkCreditOpacity(segment.days).toFixed(5) +
        ';flex:' + Math.max(0.008, segment.amount / total).toFixed(4) +
        ' 1 0" title="' + esc(title) + '" aria-label="' + esc(title) + '"></span>';
    }).join('');
    return '<div class="pk-expiry-row"><span>' + esc(row.days === 0 ? '今天到期' : row.days + ' 天') +
      '</span><div class="pk-expiry-track">' + nodes + '</div><b>' + esc(fmtTok(row.credits)) +
      '</b></div>';
  }).join('');
  const foot = summary.accountCount + ' 个账号' +
    (summary.unavailable ? ' · ' + summary.unavailable + ' 个未获取余额' : '');
  const legend = (list || []).filter(a =>
    a && !a.error && a.uid && pkAccountSegments(a, now).some(s => s.days != null)
  ).map(a => '<span><i style="background:' + (colors.get(String(a.uid)) || 'var(--accent)') +
    '"></i>' + esc(a.nickname || String(a.uid)) + '</span>').join('');
  const hdr = '<div class="pk-expiry-hdr"><span>剩余天数</span><span style="text-align:center">各账号该批剩余</span><b>剩余积分</b></div>';
  $('pkExpiry').innerHTML = (rows
    ? hdr + '<div class="pk-expiry-chart">' + rows + '</div>'
    : '<div class="pk-expiry-empty">暂无将到期积分（每日赠送次日到期；长期积分不到期、不入图）</div>') +
    (legend ? '<div class="pk-expiry-legend">' + legend + '</div>' : '') +
    '<div class="pk-expiry-foot">' + esc(foot) + '</div>';
}

function pkDetailCompare(a, b) {
  const sizeOf = p => { const n = Number(p && p.size); return Number.isFinite(n) ? n : 0; };
  const ea = pkExpiryMs(a), eb = pkExpiryMs(b);
  if (ea == null && eb != null) return 1;
  if (ea != null && eb == null) return -1;
  if (ea != null && eb != null && ea !== eb) return ea - eb;
  return sizeOf(b) - sizeOf(a);
}
function pkDetailGroups(packs) {
  const active = [], used = [];
  let usedSize = 0;
  for (const p of packs || []) {
    const remain = Number(p && p.remain);
    if (remain > 0) { active.push(p); continue; }
    used.push(p);
    const size = Number(p && p.size);
    if (Number.isFinite(size)) usedSize += size;
  }
  active.sort(pkDetailCompare);
  used.sort(pkDetailCompare);
  return { active, used, usedSize };
}

function renderPackages(d) {
  const list = (d.accounts || []);
  const now = Date.now();
  renderExpiryDistribution(list, now);
  if (!list.length) {
    $('pkSummary').innerHTML = '<div class="empty">没有账号</div>';
    $('pkdBody').innerHTML = '<tr><td colspan="8" class="empty">查询中…（逐账号向上游实时查询）</td></tr>';
    return;
  }
  const names = [];
  for (const a of list) for (const s of pkBySource(a.packages || [])) {
    if (!names.includes(s.key)) names.push(s.key);
  }
  names.sort((x, y) => {
    const sz = n => Math.max(...list.map(a => {
      const f = pkBySource(a.packages || []).find(s => s.key === n);
      return f ? f.size : 0;
    }));
    return sz(y) - sz(x);
  });
  const colorOf = n => pkColor(names.indexOf(n));
  const maxRemain = Math.max(1, ...list.map(a => Number(a.remain || 0)));

  // 136 张卡片一次性进 DOM 是这页 7k 元素的主因，按页渲染。
  const pkPage = pgApply('pkSummary', 'pk', list);
  $('pkSummary').innerHTML = pkPage.map(a => {
    if (a.error) {
      return '<div class="pk-card"><div class="who"><span class="nm">' + esc(a.nickname || a.uid) + '</span></div>' +
        '<div class="err">查询失败：' + esc(a.error) + '</div></div>';
    }
    const srcs = pkBySource(a.packages || []);
    const total = Math.max(1, Number(a.size || 0));
    const bar = srcs.map(s =>
      '<i style="width:' + (s.size / total * 100).toFixed(2) + '%;background:' + colorOf(s.key) +
      '" title="' + esc(s.name) + ' ' + fmtPoints(s.size) + '"></i>').join('');
    const legend = srcs.map(s =>
      '<span><i style="background:' + colorOf(s.key) + '"></i>' + esc(s.name) + ' ×' + s.n +
      ' · ' + fmtPoints(s.size) + (s.minCreated ? ' · 首发 ' + esc(s.minCreated.slice(5)) : '') + '</span>').join('');
    const inv = (a.invitation_codes || []).map(c =>
      '<span class="tag mute" title="邀请码 ' + esc(c.inviteCode || '') + ' 已用 ' + (c.usedCount || 0) + '/' + (c.maxUses || 0) + '">' +
      esc(c.inviteCode || '') + '</span>').join(' ');
    return '<div class="pk-card">' +
      '<div class="who"><span class="nm">' + remarkName(a.uid, esc(a.nickname || a.uid)) + '</span>' +
      (a.daily_cycle_date ? '<span class="realm">' + esc(a.daily_cycle_date) + (a.checkin_done ? ' · 已签到' : ' · 未签到') + '</span>' : '') + '</div>' +
      '<div class="big">' + fmtPoints(a.remain) + '</div>' +
      '<div class="sub">共 ' + fmtPoints(a.size) + ' · ' + (a.packages || []).length + ' 个口径 · 占最高 ' +
      (Number(a.remain || 0) / maxRemain * 100).toFixed(0) + '%</div>' +
      '<div class="mixbar">' + bar + '</div>' +
      '<div class="pk-legend">' + legend + '</div>' +
      (inv ? '<div class="pk-legend">' + inv + '</div>' : '') +
      '</div>';
  }).join('');

  $('pkNote').textContent = list.length + ' 个账号 · 实时查询上游';

  // 明细原来是「每个账号一个 box + 一张表」：136 个账号 = 135 个 box / 273 行，
  // 单这一块就让页面变成 7k 元素、28 屏。改成一张扁平表 + 分页。
  const detailRows = [];
  for (const a of list) {
    if (a.error) { detailRows.push({ acc: a.nickname || a.uid, err: a.error }); continue; }
    for (const p of (a.packages || [])) detailRows.push({ acc: a.nickname || a.uid, p: p });
  }
  const pageDetail = pgApply('pkdBody', 'pkd', detailRows);
  $('pkdBody').innerHTML = pageDetail.map(r => {
    if (r.err) {
      return '<tr><td class="mark" aria-hidden="true"></td><td>' + esc(r.acc) + '</td>' +
        '<td colspan="6" class="empty">查询失败：' + esc(r.err) + '</td></tr>';
    }
    const p = r.p;
    const key = (p.package_code || '') + '|' + (p.name || '(未命名)');
    return '<tr><td class="mark" aria-hidden="true"><i style="background:' + colorOf(key) + '"></i></td>' +
      '<td>' + remarkName(r.acc, esc(r.acc)) + '</td>' +
      '<td>' + esc(p.name || '(未命名)') + '<div class="note">' + esc(p.package_code || '') + '</div></td>' +
      '<td class="num">' + fmtPoints(p.size) + '</td>' +
      '<td class="num">' + (p.remain == null ? '—' : fmtPoints(p.remain)) + '</td>' +
      '<td class="num">' + (p.used == null ? '—' : fmtPoints(p.used)) + '</td>' +
      '<td class="num">' + esc(String(p.created_at || '').slice(0, 16) || '—') + '</td>' +
      '<td class="num">' + esc(String(p.end_time || '').slice(0, 10) || '不到期') + '</td></tr>';
  }).join('') || '<tr><td colspan="8" class="empty">没有口径数据</td></tr>';
  const pkdNote = $('pkdNote');
  if (pkdNote) pkdNote.textContent = detailRows.length + ' 个口径 · ' + list.length + ' 个账号';
}

// 按需拉取（蓝本 8391a05）：packages 是**逐账号实时查上游**，切进本视图就打一次，
// 账号一多既慢又压上游。有缓存先直接渲染（标注数据年龄），只有首次进入或显式刷新生效。
let lastPackages = null, lastPackagesAt = 0;
function invalidatePackages() { lastPackages = null; lastPackagesAt = 0; }

async function loadPackages(force) {
  if (!force && lastPackages) {
    renderPackages(lastPackages);
    const ageMin = Math.floor((Date.now() - lastPackagesAt) / 60000);
    if (ageMin > 0) $('pkNote').textContent = lastPackages.accounts.length + ' 个账号 · ' + ageMin + ' 分钟前的数据，点「刷新」更新';
    return;
  }
  $('pkSummary').innerHTML = '<div class="empty">查询中…（逐账号向上游实时查询）</div>';
  $('pkdBody').innerHTML = '<tr><td colspan="8" class="empty">查询中…（逐账号向上游实时查询）</td></tr>';
  $('pkExpiry').innerHTML = '<div class="pk-expiry-empty">查询中…</div>';
  try {
    // 刷新按钮显式绕过服务端 120s 缓存（缓存让二次打开从 15s 降到毫秒级）
    const d = await api('packages' + (force ? '?force=1' : ''));
    lastPackages = d;
    lastPackagesAt = Date.now();
    renderPackages(d);
  } catch (e) {
    $('pkSummary').innerHTML = '<div class="empty">读取失败：' + esc(e.message) + '</div>';
    $('pkExpiry').innerHTML = '<div class="pk-expiry-empty">读取失败：' + esc(e.message) + '</div>';
  }
}

// 「刷新」始终实时查：必须显式 force —— 直接 `onclick = loadPackages` 会把事件对象
// 当真值传进去，恒等于强刷。
$('btnPk').onclick = () => loadPackages(true);

/* ══ 账号备注（存后端 auths/<账号>.json 的 remark 键；账号池 / 用量 / 积分构成共用）══
   备注是纯展示信息，不参与选号 / 计费 / 鉴权，但**属于账号资料**：换浏览器、换入口
   （127.0.0.1 与局域网 IP 是两个 origin）、清站点数据都不该丢，所以跟着账号文件走。
   前端只在内存里按 name 建索引（remarksAll），真值一律以 overview 下发的 remark 为准。 */
function remarksAll() {
  if (remarksCache) return remarksCache;
  const map = {};
  for (const s of (overviewData && overviewData.accounts) || []) {
    const r = String(s.remark || '');
    if (r) map[String(s.name || s.uid || '')] = r;
  }
  remarksCache = map;
  return map;
}
function remarkOf(key) {
  key = String(key == null ? '' : key);
  return key ? String(remarksAll()[key] || '') : '';
}
/* nameHtml 必须是已转义的 HTML；有备注时返回「备注 + 原标识（浅色虚体）」 */
function remarkName(key, nameHtml) {
  const r = remarkOf(key);
  return r ? esc(r) + '<span class="rm-ghost">' + nameHtml + '</span>' : nameHtml;
}
/* invalidateRemarks 只丢内存索引：真值在后端，重新拉 overview 就能拿回最新的。 */
function invalidateRemarks() { remarksCache = null; }
function remarkFormRows() {
  const rows = ((overviewData && overviewData.accounts) || [])
    .map(s => ({ uid: String(s.name || ''), who: s.name || '未命名' }))
    .filter(r => r.uid);
  for (const k of Object.keys(remarksAll())) {
    if (!rows.some(r => r.uid === k)) rows.push({ uid: k, who: k });
  }
  return rows;
}
function renderRemarkBody() {
  const box = $('remarkBody');
  const rows = remarkFormRows();
  box.innerHTML = rows.length
    ? rows.map(r => '<div class="rm-row"><span class="rm-who" title="' + esc(r.who) + '">' + esc(r.who) + '</span>' +
        '<input type="text" data-uid="' + esc(r.uid) + '" value="' + esc(remarksAll()[r.uid] || '') + '" placeholder="备注（留空即清除）" maxlength="24"></div>').join('')
    : '<div class="empty">暂无账号：先在「账号池」加载一次账号列表。</div>';
}
function openRemarks() {
  renderRemarkBody();
  $('remarkVeil').classList.add('on');
}
function closeRemarks() { $('remarkVeil').classList.remove('on'); }
/* saveRemarkForm 只提交真正改动过的账号：一个号一条 POST，失败逐条报，
   不让「其中一个写得进、另一个写不进」被一句「已保存」盖掉。 */
async function saveRemarkForm() {
  const prev = remarksAll();
  const changed = Array.from(document.querySelectorAll('#remarkBody input[data-uid]'))
    .map(inp => ({ name: inp.getAttribute('data-uid'), remark: inp.value.trim() }))
    .filter(it => (prev[it.name] || '') !== it.remark);
  if (!changed.length) { closeRemarks(); toast('备注无改动', 'ok'); return; }
  const btn = $('btnRemarkSave');
  btn.disabled = true;
  const errs = [];
  let ok = 0;
  try {
    for (const it of changed) {
      try {
        await api('accounts/' + encodeURIComponent(it.name) + '/remark',
          { method: 'POST', body: JSON.stringify({ remark: it.remark }) });
        ok++;
      } catch (e) { errs.push(it.name + '：' + e.message); }
    }
  } finally { btn.disabled = false; }
  invalidateRemarks();
  closeRemarks();
  // 备注已落盘到账号文件：必须重新拉 overview 才能拿到后端真值（本地不再缓存）。
  await loadOverview(true);
  if (view === 'usage' && usageData) renderUsage(usageData);
  if (errs.length) toast('备注保存失败 ' + errs.length + ' 个 — ' + errs[0], 'err');
  else toast('备注已保存（' + ok + ' 个账号）', 'ok');
}
$('btnRemarks').onclick = openRemarks;
$('btnRemarkClose').onclick = closeRemarks;
/* 「清空全部」= 把当前有备注的账号逐个置空（后端以空串表示清除），
   而不是只清本地索引——否则刷新页面备注会全部回来。 */
$('btnRemarkClear').onclick = async () => {
  const names = Object.keys(remarksAll());
  if (!names.length) { renderRemarkBody(); return; }
  const btn = $('btnRemarkClear');
  btn.disabled = true;
  const errs = [];
  try {
    for (const name of names) {
      try {
        await api('accounts/' + encodeURIComponent(name) + '/remark',
          { method: 'POST', body: JSON.stringify({ remark: '' }) });
      } catch (e) { errs.push(name + '：' + e.message); }
    }
  } finally { btn.disabled = false; }
  invalidateRemarks();
  await loadOverview(true);
  renderRemarkBody();
  if (errs.length) toast('清除失败 ' + errs.length + ' 个 — ' + errs[0], 'err');
  else toast('已清除全部备注', 'ok');
};
$('btnRemarkSave').onclick = saveRemarkForm;


/* ── 分页重渲染登记：换页 / 改每页条数时，各列表从缓存数据重画当前页 ── */
PG_RENDER.acc = () => renderAccounts(LAST.acc || []);
PG_RENDER.exp = () => renderExpiry(LAST.acc || []);
PG_RENDER.ml = () => renderModelLocks(LAST.ml || []);
PG_RENDER.dm = () => renderDeadModels(LAST.dm || []);
PG_RENDER.md = () => renderModels();
PG_RENDER.req = () => renderRequestTable();
PG_RENDER.err = () => renderErrorSummary(LAST.err);
PG_RENDER.credit = () => renderCreditHistory(LAST.credit);
PG_RENDER.usHour = () => renderHourlyTable(LAST.hour || []);
PG_RENDER.usDim = () => renderUsageDim();
// 邀请页：分页、表头排序、筛选都靠这一个重渲染入口（缺了它，点下一页/点表头
// 只改状态不重画，表现就是「分页不管用、排序没反应」）。
PG_RENDER.inv = () => renderInvites(INV || {});
PG_RENDER.usCredit = () => renderCreditDim();
// 积分构成：卡片网格与明细表共用同一份数据（lastPackages），换页时重画即可。
PG_RENDER.pk = () => { if (lastPackages) renderPackages(lastPackages); };
PG_RENDER.pkd = () => { if (lastPackages) renderPackages(lastPackages); };

/* ── 代理池 ──────────────────────────────────────────────────────
   短效代理 IP 池（优先走 IP：有请求即按并发取 IP，无可用 IP 时才受限回退直连）。
   数据接口：GET proxy/status · POST proxy/balance · GET proxy/events。
   配置走 /panel/api/config 的 proxy_pool 段（只提交该段，深合并到 config.json）。 */
let proxyConfigLoaded = false;
let proxyCfg = null;
let proxyFormSnap = '';

function proxyProviderLabel(p) {
  if (p === 'kuaidaili') return '快代理';
  if (!p || p === 'none') return '未配置';
  return String(p);
}

// proxyCalcHint：把「并发 → 单 IP 承载 → 需要几个 IP / 直连兜底上限」的关联关系可视化。
function proxyCalcHint() {
  const f = $('proxyForm');
  if (!f) return;
  const v = n => { const el = f.elements[n]; if (!el) return 0; const x = Number(el.value); return isFinite(x) ? x : 0; };
  const dc = Math.max(0, v('proxy_direct_max_concurrency'));
  const ic = Math.max(1, v('proxy_ip_capacity_concurrency') || 15);
  const max = Math.max(0, v('proxy_max_ips'));
  const simEl = $('proxySimConc');
  const sim = Math.max(0, simEl ? (Number(simEl.value) || 0) : 40);
  const rawNeed = sim > 0 ? Math.ceil(sim / ic) : 0;
  const need = (max > 0 && rawNeed > max) ? max : rawNeed;
  const set = (id, text) => { const el = $(id); if (el) el.textContent = text; };
  set('calcDirect', String(dc));
  set('calcIps', String(need));
  const note = $('proxyCalcNote');
  if (note) {
    const base = '并发全部由 IP 槽位承载（每 IP ' + ic + ' 个并发槽位，任何账号可占任意槽位）；无可用 IP/槽位时最多 ' + dc + ' 个并发直连兜底' + (dc > 0 ? '' : '（0 = 不直连）') + '，超过返回 503。';
    note.textContent = (max > 0 && rawNeed > max)
      ? '模拟并发 ' + sim + ' 时理论需要 ' + rawNeed + ' 个 IP，已按「最大 IP 数 ' + max + '」封顶；超出承载的并发回落直连兜底。' + base
      : '模拟并发 ' + sim + ' 需要 ' + need + ' 个 IP。' + base;
  }
  const ttl = v('proxy_ttl_seconds');
  const ttlHint = $('proxyTtlHint');
  if (ttlHint) ttlHint.textContent = ttl > 0 ? (ttl + ' 秒 = ' + dur(ttl)) : '按默认 7200 秒（2 小时）';
  const chk = v('proxy_check_interval_seconds');
  const chkHint = $('proxyCheckHint');
  if (chkHint) chkHint.textContent = chk > 0
    ? ('每 ' + dur(chk) + ' 主动验活一次，供应商确认失效的 IP 摘除')
    : '0 = 关闭主动验活';
}

// PROXY_MAP：表单控件名 → proxy_pool 配置键（与 config.ProxyPoolConfig 的 json 键一致）。
const PROXY_MAP = {
  proxy_enabled: 'enabled', proxy_provider: 'provider',
  proxy_secret_id: 'secret_id', proxy_secret_key: 'secret_key',
  proxy_order_id: 'order_id', proxy_username: 'username',
  proxy_password: 'password',
  proxy_direct_max_concurrency: 'direct_max_concurrency',
  proxy_ip_capacity_concurrency: 'ip_capacity_concurrency',
  proxy_max_ips: 'max_ips',
  proxy_ttl_seconds: 'ttl_seconds', proxy_check_interval_seconds: 'check_interval_seconds',
  proxy_probe_url: 'probe_url', proxy_fallback_direct: 'fallback_direct',
};
const PROXY_BOOL_FIELDS = ['proxy_enabled', 'proxy_fallback_direct'];
const PROXY_NUM_FIELDS = [
  'proxy_direct_max_concurrency', 'proxy_ip_capacity_concurrency', 'proxy_max_ips',
  'proxy_ttl_seconds', 'proxy_check_interval_seconds'];

// proxyFormState：表单当前值快照，用来判断设置弹层是否有未保存修改。
function proxyFormState() {
  const f = $('proxyForm');
  if (!f) return '';
  const out = {};
  for (const [name] of Object.entries(PROXY_MAP)) {
    const el = f.elements[name];
    if (!el) continue;
    out[name] = el.type === 'checkbox' ? (el.checked ? '1' : '0') : el.value;
  }
  return JSON.stringify(out);
}

// renderProxyPolicy：运行页顶部的策略摘要 chips，不打开设置也能看清当前配置。
function renderProxyPolicy(cfg) {
  const box = $('proxyPolicy');
  if (!box) return;
  const px = (cfg && cfg.proxy_pool) || {};
  const dc = Number(px.direct_max_concurrency) || 0;
  const ic = Number(px.ip_capacity_concurrency) || 15;
  const max = Number(px.max_ips) || 0;
  const ttl = Number(px.ttl_seconds) || 0;
  const chk = Number(px.check_interval_seconds) || 0;
  const chips = [
    '供应商 <b>' + esc(proxyProviderLabel(px.provider)) + '</b>',
    '直连兜底 ≤ <b>' + dc + '</b> 并发',
    '每 IP <b>' + ic + '</b> 并发槽位',
    max > 0 ? ('最多 <b>' + max + '</b> IP') : 'IP 数 <b>不限</b>',
    'TTL <b>' + (ttl > 0 ? dur(ttl) : '默认') + '</b>',
    chk > 0 ? ('验活 <b>' + dur(chk) + '</b>') : '验活 <b>关闭</b>',
    px.fallback_direct === false ? '失效 <b>不回退</b>' : '失效 <b>回退直连</b>',
  ];
  box.innerHTML = chips.map(c => '<span class="pchip">' + c + '</span>').join('');
}

async function refreshProxyBalance() {
  const btn = $('btnProxyBalance');
  if (btn) btn.disabled = true;
  try {
    const d = await api('proxy/balance', { method: 'POST', body: '{}' });
    if (d.ok) toast('余额已刷新', 'ok');
    else toast('余额刷新失败：' + (d.error || '未知错误'), 'err');
    await loadProxy();
  } catch (e) { toast('余额刷新失败：' + e.message, 'err'); }
  finally { if (btn) btn.disabled = false; }
}

async function loadProxy() {
  try {
    if (!proxyConfigLoaded) {
      const cd = await api('config');
      proxyCfg = cd.config || {};
      fillProxyForm(proxyCfg);
      proxyConfigLoaded = true;
    }
    renderProxyPolicy(proxyCfg);
    const d = await api('proxy/status');
    const now = Date.now();
    const px = (proxyCfg && proxyCfg.proxy_pool) || {};
    const enabled = !!d.enabled;
    const dot = $('proxyDot'), tag = $('proxyStateTag');
    if (dot) dot.classList.toggle('on', enabled);
    if (tag) {
      tag.className = 'tag ' + (enabled ? 'ok' : (px.enabled ? 'warn' : 'mute'));
      tag.textContent = enabled ? '运行中' : (px.enabled ? '未生效' : '未启用');
    }
    if ($('proxyDesc')) $('proxyDesc').textContent = enabled
      ? '有请求即按并发提取短效 IP 并优先走 IP；每个 IP 提供 N 个并发槽位（任何账号可占），请求结束归还；IP 在生命周期内始终可用；无可用 IP 时受限回退直连。'
      : '未启用：全部请求走原生直连。点击右上角「代理设置」开启并填写快代理凭据。';
    const box = $('proxyStats');
    const tb = $('proxyBody');
    const evTb = $('proxyEventBody');
    if (!enabled) {
      if (box) box.innerHTML = '<div class="proxy-empty-hero" style="grid-column:1/-1"><b>代理池未启用</b> · 当前全部请求走原生直连。点击右上角「代理设置」即可开启。</div>';
      if (tb) tb.innerHTML = '<tr><td colspan="14"><div class="empty"><div class="big">代理池未启用</div>开启后会在这里显示活跃代理 IP</div></td></tr>';
      if ($('proxyStatusNote')) $('proxyStatusNote').textContent = '—';
    } else {
      const snap = d.snapshot || {};
      const st = snap.stats || {};
      const ips = snap.ips || [];
      const load = snap.load || {};
      const conc = Number(load.concurrency) || 0;
      const needed = Number(load.needed_ips) || 0;
      const usedSlots = Number(load.used_slots) || 0;
      const totalSlots = Number(load.total_slots) || 0;
      const balNote = st.balance_error ? (' · 余额查询失败：' + st.balance_error) : '';
      if ($('proxyStatusNote')) $('proxyStatusNote').textContent =
        (ips.length
          ? (ips.length + ' 个活跃 IP · 槽位 ' + usedSlots + '/' + totalSlots + ' · 当前并发 ' + conc + ' · 需要 ' + needed + ' 个')
          : ('当前无可用 IP（直连兜底）· 当前并发 ' + conc + (st.last_error ? ' · 最近错误：' + st.last_error : ''))) + balNote;
      if (box) {
        const kpis = [
          { k: '活跃 IP', v: st.active_ips || 0, s: '当前需要 ' + needed + ' 个', c: 'c-accent' },
          { k: '槽位占用', v: usedSlots + ' / ' + totalSlots, s: '每 IP ' + (Number(px.ip_capacity_concurrency) || 15) + ' 并发槽位', c: 'c-soft' },
          { k: '当前并发', v: conc, s: '直连兜底上限 ' + (Number(px.direct_max_concurrency) || 0) + ' 并发', c: 'c-soft' },
          { k: '请求 / 失败', v: (st.total_requests || 0) + ' / ' + (st.total_fail || 0), s: '累计获取 ' + (st.total_acquired || 0) + ' · 风控 ' + (st.total_risk_locks || 0), c: (st.total_fail > 0 || st.total_risk_locks > 0) ? 'c-warn' : 'c-ok' },
        ];
        box.innerHTML = kpis.map(x => '<div class="kpi ' + x.c + '"><div class="k">' + esc(x.k) + '</div><div class="v">' + esc(String(x.v)) + '</div><div class="s">' + esc(x.s) + '</div></div>').join('');
      }
      if (tb) {
        const fmt = t => t ? new Date(t).toLocaleString('zh-CN', { hour12: false }) : '—';
        const ipRow = ip => {
          const exp = ip.expires_at ? new Date(ip.expires_at).getTime() : 0;
          const acq = ip.acquired_at ? new Date(ip.acquired_at).getTime() : 0;
          const leftMs = exp ? Math.max(0, exp - now) : 0;
          const totalMs = (exp && acq && exp > acq) ? (exp - acq) : ((Number(px.ttl_seconds) || 7200) * 1000);
          const pct = Math.max(0, Math.min(100, totalMs ? (leftMs / totalMs * 100) : 0));
          const barCls = pct < 15 ? 'bad' : (pct < 35 ? 'warn' : '');
          const left = exp ? dur(leftMs / 1000) : '—';
          // 状态：活跃 IP 按自测结果细分「可用 / 待自测 / 自测失败」；其余按池状态。
          const checked = !!ip.last_check_at;
          const checkOK = ip.last_check_ok === true;
          const stateLabel = {
            active: !checked ? '待自测' : (checkOK ? '可用' : '自测失败'),
            expired: '已到期', invalid: '已失效', released: '已释放',
          }[ip.state] || ip.state || '可用';
          const stateCls = ip.state !== 'active' ? 'mute' : (!checked ? 'warn' : (checkOK ? 'ok' : 'bad'));
          const stateTitle = ip.last_error ? ('最近错误：' + ip.last_error) : '';
          // 自测列：最近一次验活结果 + 时间；未测过显示「未测」。
          const checkLabel = !checked ? '未测' : (checkOK ? '通过' : '失败');
          const checkCls = !checked ? 'mute' : (checkOK ? 'ok' : 'bad');
          const checkTitle = checked ? ('最近验活：' + fmt(ip.last_check_at) + '（' + ago(ip.last_check_at) + '）' + (ip.last_error ? '\n最近错误：' + ip.last_error : '')) : '尚未执行验活，点击「自测」';
          const checkCell = '<span class="tag ' + checkCls + '" title="' + esc(checkTitle) + '">' + esc(checkLabel) + '</span>' +
            (checked ? '<div class="proxy-ck-ago">' + esc(ago(ip.last_check_at)) + '</div>' : '');
          const inflight = Number(ip.in_flight) || 0;
          const cap = Number(ip.capacity) || (Number(px.ip_capacity_concurrency) || 15);
          const slotCls = inflight >= cap ? 'bad' : (inflight > cap / 2 ? 'warn' : '');
          const accs = Object.entries(ip.in_flight_accounts || {}).map(([k, v]) => k + (v > 1 ? '×' + v : '')).join(', ');
          const accTitle = accs || '当前无占用账号';
          // 只有确实不可用的 IP（已失效/已到期/自测失败）才允许释放；健康活跃 IP 生命周期内始终可用。
          const canRelease = ip.state === 'invalid' || ip.state === 'expired' || (ip.state === 'active' && checked && !checkOK);
          const opCell = ip.state === 'active'
            ? '<button type="button" class="xs ghost" data-proxy-check="' + esc(ip.addr) + '">自测</button>' +
              (canRelease ? '<button type="button" class="xs ghost" data-proxy-release="' + esc(ip.addr) + '">释放</button>' : '')
            : (canRelease ? '<button type="button" class="xs ghost" data-proxy-release="' + esc(ip.addr) + '">释放</button>' : '—');
          return '<tr><td class="mark" aria-hidden="true"><i></i></td>' +
            '<td style="font-family:var(--mono)">' + esc(ip.addr) + '</td>' +
            '<td><span class="tag ' + stateCls + '" title="' + esc(stateTitle) + '">' + esc(stateLabel) + '</span></td>' +
            '<td>' + checkCell + '</td>' +
            '<td><div class="proxy-rem"><span class="t">' + esc(left) + '</span><div class="bar ' + barCls + '"><i style="width:' + pct.toFixed(0) + '%"></i></div></div></td>' +
            '<td>' + esc(fmt(ip.expires_at)) + '</td>' +
            '<td class="num"><span class="tag ' + slotCls + '">' + inflight + ' / ' + cap + '</span></td>' +
            '<td class="num">' + (ip.requests || 0) + '</td><td class="num">' + (ip.success || 0) + '</td>' +
            '<td class="num">' + (ip.fail || 0) + '</td><td class="num">' + (ip.risk_locks || 0) + '</td>' +
            '<td class="num" title="' + (ip.tokens || 0) + '">' + esc(fmtTok(ip.tokens)) + '</td>' +
            '<td title="' + esc(accTitle) + '">' + esc(accs ? (Object.keys(ip.in_flight_accounts || {}).length + ' 个') : '—') + '</td>' +
            '<td style="white-space:nowrap">' + opCell + '</td></tr>';
        };
        const rows = ips.slice();
        // 最近不可用（已失效 / 已到期 / 已释放）也列出来并标注状态，可人工释放。
        const recent = (snap.recent || []).filter(ip => ip.state !== 'released' && !ips.some(x => x.addr === ip.addr));
        const html = rows.map(ipRow).concat(recent.map(ipRow)).join('');
        tb.innerHTML = html || '<tr><td colspan="14"><div class="empty"><div class="big">当前没有代理 IP</div>有请求时会自动提取；无可用 IP 时按直连兜底上限回退直连</div></td></tr>';
      }
    }
    // 生命周期记录：JSONL 解析成表格（最新在上），解析失败的行忽略。
    const ev = await api('proxy/events?lines=100').catch(() => ({ events: [] }));
    if ($('proxyLogNote')) {
      const p = ev.path || '';
      $('proxyLogNote').textContent = p ? p.split('/').pop() : '—';
      $('proxyLogNote').title = p;
    }
    if (evTb) {
      const evMeta = {
        acquire: ['ok', '提取'], expire: ['mute', '到期'], invalid: ['warn', '失效'],
        release: ['mute', '人工释放'],
      };
      const rows = [];
      for (const line of (ev.events || [])) {
        try { rows.push(JSON.parse(line)); } catch (_) { /* 忽略半截行 */ }
      }
      rows.reverse();
      evTb.innerHTML = rows.length ? rows.map(x => {
        const meta = evMeta[x.event] || ['mute', x.event || '事件'];
        const t = x.time ? new Date(x.time) : null;
        const ts = t ? t.toLocaleString('zh-CN', { month: '2-digit', day: '2-digit', hour: '2-digit', minute: '2-digit', second: '2-digit', hour12: false }) : '—';
        const acq = x.acquired ? new Date(x.acquired).getTime() : 0;
        const durTxt = (x.event !== 'acquire' && t && acq) ? dur(Math.max(0, (t.getTime() - acq) / 1000)) : '—';
        return '<tr><td class="mark" aria-hidden="true"><i></i></td>' +
          '<td style="white-space:nowrap">' + esc(ts) + '</td>' +
          '<td><span class="tag ' + meta[0] + '">' + esc(meta[1]) + '</span></td>' +
          '<td style="font-family:var(--mono)">' + esc(x.addr || '—') + '</td>' +
          '<td class="num">' + esc(durTxt) + '</td>' +
          '<td class="num">' + (x.requests || 0) + '</td><td class="num">' + (x.success || 0) + '</td>' +
          '<td class="num">' + (x.fail || 0) + '</td><td class="num">' + (x.risk_locks || 0) + '</td>' +
          '<td class="num" title="' + (x.tokens || 0) + '">' + esc(fmtTok(x.tokens)) + '</td>' +
          '<td class="num">' + (x.in_flight || 0) + '</td></tr>';
      }).join('') : '<tr><td colspan="11"><div class="proxy-ev-empty">暂无生命周期记录（提取、到期、失效、人工释放都会记录在这里）</div></td></tr>';
    }
  } catch (e) {
    if ($('proxyStatusNote')) $('proxyStatusNote').textContent = '读取失败：' + e.message;
  }
}

function fillProxyForm(cfg) {
  const f = $('proxyForm');
  if (!f) return;
  const px = (cfg && cfg.proxy_pool) || {};
  for (const [name, prop] of Object.entries(PROXY_MAP)) {
    const el = f.elements[name];
    if (!el) continue;
    const v = px[prop];
    if (el.type === 'checkbox') el.checked = !!v;
    else if (PROXY_BOOL_FIELDS.includes(name)) {
      // select 二选一：旧配置缺键时用默认 true（服务端默认 fallback_direct=true），
      // 不能因为 v==null 就显示成 false 并在保存时写回 false。
      el.value = (v === false) ? 'false' : 'true';
    } else if (v == null) {
      // 配置里没有这个键（旧配置没写过 proxy_pool 段）：留空不显示假值；
      // 保存时 collectProxyConfig 也会跳过空值，服务端 normalize 会补默认值。
      el.value = '';
    } else el.value = v;
  }
  proxyCalcHint();
}
function collectProxyConfig() {
  const f = $('proxyForm');
  const out = {};
  for (const [name, prop] of Object.entries(PROXY_MAP)) {
    const el = f.elements[name];
    if (!el) continue;
    if (el.type === 'checkbox') { out[prop] = !!el.checked; continue; }
    const raw = el.value.trim();
    // 脱敏占位符 = 未修改：跳过（服务端保留真实值）。
    if (isMasked(raw)) continue;
    if (el.type === 'number') {
      // 数值框留空：跳过（保留服务端当前值；服务端 normalize 补默认，清空不能变 0）。
      if (raw === '') continue;
      const n = Number(raw);
      if (Number.isFinite(n)) out[prop] = n;
      continue;
    }
    if (PROXY_BOOL_FIELDS.includes(name)) { out[prop] = raw === 'true'; continue; }
    // 文本框空串照常提交（= 显式清空，如把 secret_key 清掉）。
    out[prop] = raw;
  }
  return out;
}
async function openProxySettings() {
  try {
    const cd = await api('config');
    proxyCfg = cd.config || {};
    proxyConfigLoaded = true;
    fillProxyForm(proxyCfg);
    renderProxyPolicy(proxyCfg);
  } catch (e) { toast('读取配置失败：' + e.message, 'err'); return; }
  proxyFormSnap = proxyFormState();
  if ($('proxyCfgNote')) $('proxyCfgNote').textContent = '修改后点击「保存设置」，热生效';
  $('proxySettingsVeil').classList.add('on');
  setTimeout(() => {
    const el = $('proxyForm').elements['proxy_provider'];
    if (el) el.focus();
  }, 60);
}
function proxySettingsDirty() {
  const veil = $('proxySettingsVeil');
  return !!(veil && veil.classList.contains('on') && proxyFormState() !== proxyFormSnap);
}
function closeProxySettings(force) {
  if (!force && proxySettingsDirty() && !confirm('代理池设置有未保存的修改，确定放弃？')) return;
  $('proxySettingsVeil').classList.remove('on');
}
async function saveProxyConfig() {
  const btn = $('btnProxySave');
  if (btn) btn.disabled = true;
  try {
    const cd = await api('config');
    const cfg = cd.config || {};
    const merged = Object.assign({}, cfg.proxy_pool || {}, collectProxyConfig());
    // 只提交 proxy_pool 段（服务端 Save 是 patch 深合并，不碰其它配置）。
    const r = await api('config', { method: 'POST', body: JSON.stringify({ proxy_pool: merged }) });
    proxyConfigLoaded = false;
    proxyCfg = Object.assign({}, cfg, { proxy_pool: merged });
    renderProxyPolicy(proxyCfg);
    fillProxyForm(proxyCfg);
    const restart = (r.restart_required || []).filter(x => String(x).startsWith('proxy'));
    if ($('proxyCfgNote')) {
      $('proxyCfgNote').textContent = restart.length
        ? ('已保存，需重启生效：' + restart.join('、'))
        : '已保存，热生效';
    }
    toast(restart.length ? '代理池配置已保存，部分项需重启生效' : '代理池设置已保存', 'ok');
    proxyFormSnap = proxyFormState();
    if (!restart.length) closeProxySettings(true);
    loadProxy();
  } catch (e) { toast('保存失败：' + e.message, 'err'); }
  finally { if (btn) btn.disabled = false; }
}
if ($('proxyForm')) {
  $('proxyForm').addEventListener('input', proxyCalcHint);
  $('proxyForm').onsubmit = ev => { ev.preventDefault(); saveProxyConfig(); };
}
if ($('btnProxySettings')) $('btnProxySettings').onclick = openProxySettings;
if ($('btnProxySettingsClose')) $('btnProxySettingsClose').onclick = () => closeProxySettings(false);
if ($('btnProxyCancel')) $('btnProxyCancel').onclick = () => closeProxySettings(false);
if ($('btnProxyReload')) $('btnProxyReload').onclick = () => loadProxy();
if ($('btnProxyBalance')) $('btnProxyBalance').onclick = refreshProxyBalance;

// 立即自测（验活）：单个 IP 或全部活跃 IP。验活失败的 IP 标失效，需人工释放才退出。
async function proxyCheck(addr) {
  const body = addr ? { addr } : { all: true };
  const d = await api('proxy/check', { method: 'POST', body: JSON.stringify(body) });
  const snap = (d && d.snapshot) || {};
  const bad = (snap.ips || []).filter(ip => ip.last_check_ok === false).length;
  toast(addr ? ('已自测 ' + addr + (bad ? '：不可用' : '：通过')) : ('已自测全部活跃 IP' + (bad ? '，' + bad + ' 个不可用' : '，全部通过')), bad ? 'err' : 'ok');
  await loadProxy();
}
if ($('proxyBody')) {
  $('proxyBody').addEventListener('click', async ev => {
    const ck = ev.target.closest('button[data-proxy-check]');
    if (ck) {
      const addr = ck.dataset.proxyCheck;
      ck.disabled = true;
      try { await proxyCheck(addr); } catch (e) { toast('自测失败：' + e.message, 'err'); ck.disabled = false; }
      return;
    }
    const btn = ev.target.closest('button[data-proxy-release]');
    if (!btn) return;
    const addr = btn.dataset.proxyRelease;
    if (!addr || !confirm('释放不可用的代理 IP ' + addr + '？释放后不再分配，等下次按需扩容再取新 IP。')) return;
    btn.disabled = true;
    try {
      await api('proxy/release', { method: 'POST', body: JSON.stringify({ addr }) });
      toast('已释放 ' + addr, 'ok');
      await loadProxy();
    } catch (e) { toast('释放失败：' + e.message, 'err'); btn.disabled = false; }
  });
}
if ($('btnProxyCheckAll')) {
  $('btnProxyCheckAll').onclick = async () => {
    const btn = $('btnProxyCheckAll');
    btn.disabled = true;
    try { await proxyCheck(''); } catch (e) { toast('自测失败：' + e.message, 'err'); }
    finally { btn.disabled = false; }
  };
}
if ($('btnProxyReleaseAll')) {
  $('btnProxyReleaseAll').onclick = async () => {
    if (!confirm('释放全部不可用（已失效 / 已到期）的代理 IP？释放后不再分配，等下次按需扩容再取新 IP。')) return;
    const btn = $('btnProxyReleaseAll');
    btn.disabled = true;
    try {
      const d = await api('proxy/release', { method: 'POST', body: JSON.stringify({ all: true }) });
      toast('已释放 ' + (d.released || 0) + ' 个不可用 IP', 'ok');
      await loadProxy();
    } catch (e) { toast('释放失败：' + e.message, 'err'); }
    finally { btn.disabled = false; }
  };
}
