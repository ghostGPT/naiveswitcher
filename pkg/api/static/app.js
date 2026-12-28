'use strict';

const $ = id => document.getElementById(id);
const pages = {'/': 'home', '/b': 'benchmark', '/s': 'nodes', '/p': 'ping'};
const page = pages[location.pathname] || 'home';
let statusData = {}, reports = {}, selectedTab, loading = false, testing = false;
let savingNodes = false;
const statusLabels = {ok:'可用', timeout:'超时', failed:'失败', skipped:'未测试', interrupted:'提前结束', unresolved:'解析失败', excluded:'未参与'};
const families = {ipv4:'IPv4', ipv6:'IPv6', domain:'域名', unknown:'未识别'};

function el(tag, className, text) {
    const element = document.createElement(tag);
    if (className) element.className = className;
    if (text !== undefined) element.textContent = text;
    return element;
}

function message(id, value) {
    $(id).textContent = value || '';
    $(id).hidden = !value;
}

function toast(text) {
    const item = el('div', 'toast', text);
    $('toast-container').append(item);
    setTimeout(() => item.remove(), 4000);
}

async function api(path, post, body = {}) {
    const response = await fetch('/api/' + path, post ? {
        method:'POST', headers:{'Content-Type':'application/json'}, body:JSON.stringify(body)
    } : {cache:'no-store'});
    const result = await response.json();
    if (!result.success) throw new Error(result.error || '请求失败');
    return result.data;
}

function action(id, pending, handler) {
    const button = $(id);
    button.addEventListener('click', async () => {
        const original = button.textContent;
        button.disabled = true;
        button.textContent = pending;
        button.dataset.busy = '1';
        try { await handler(); }
        catch (err) { toast(err.message); }
        finally {
            button.disabled = false;
            if (button.textContent === pending) button.textContent = original;
            delete button.dataset.busy;
            if (page === 'home') {
                renderControls();
                if (id === 'naive-update-btn' && statusData.naive_updating) button.disabled = true;
            }
            if (page === 'benchmark') renderBenchmark();
        }
    });
}

function nodeLabel(node, markCurrent = false) {
    const group = el('span', 'node');
    const name = node.name || '未连接';
    const suffix = name.match(/^(.*?) · (IPv[46]) #([a-f0-9]+)$/);
    const literal = name.match(/^IPv6 #([a-f0-9]+)(:\d+)?$/);
    const family = node.family || (suffix && suffix[2]) || (literal && 'IPv6');
    const label = suffix ? suffix[1] : literal ? '固定地址' + (literal[2] || '') : name;
    group.append(el('span', 'label', label));
    if (family) group.append(el('span','tag ' + family, family === 'domain' ? '域名' : family));
    const id = suffix ? suffix[3] : literal ? literal[1] : node.id && node.id.slice(0, 6);
    if (id) group.append(el('span','id','#' + id));
    if (markCurrent && node.id && node.id === statusData.current_server_id) group.append(el('span','tag current','当前'));
    return group;
}

function serverByID(id) {
    return (statusData.available_servers || []).find(n => n.id === id);
}

function renderControls() {
    const paused = statusData.auto_switch_paused;
    const auto = $('auto-switch-btn');
    if (!auto.dataset.busy) {
        auto.disabled = paused === undefined;
        auto.textContent = paused ? '恢复自动' : '暂停自动';
    }
    if (!$('avoid-btn').dataset.busy) $('avoid-btn').disabled = !statusData.current_server_id;
    const dropdown = $('server-select');
    if (!$('switch-btn').dataset.busy) $('switch-btn').disabled = !dropdown.value || dropdown.value === statusData.current_server_id;
}

function renderHome() {
    const d = statusData, h = d.connection_health || {};
    const current = serverByID(d.current_server_id) || {id:d.current_server_id, name:d.current_server};
    $('current-server').replaceChildren(nodeLabel(current));
    $('server-status-indicator').className = !d.current_server_id ? 'off' : d.error_count ? 'warning' : '';
    $('auto-switch-status').textContent = d.auto_switch_paused ? '已锁定 · 自动切换暂停' : '自动切换已开启';
    if (current.auto_switch === false) $('auto-switch-status').textContent += ' · 当前入口仅手动';
    if (d.available_servers?.length && !d.available_servers.some(n => n.auto_switch)) {
        $('auto-switch-status').textContent += ' · 请在节点列表勾选入口';
    }
    $('last-update').textContent = new Date().toLocaleTimeString('zh-CN',{hour12:false}) + ' 更新';
    $('error-count').textContent = d.error_count;
    $('error-count').style.color = d.error_count ? 'var(--bad)' : 'var(--accent)';
    $('empty-responses').textContent = h.unconfirmed || 0;
    $('checking').textContent = h.probing ? '正在复测…' : '';
    const causes = {tcp_dial:'TCP 连接', socks:'SOCKS 握手', udp_tunnel:'UDP 隧道', confirmed_empty:'复测未通过'};
    message('error-reasons', Object.keys(causes).filter(k => h[k]).map(k => causes[k] + ' ' + h[k]).join(' · '));
    const rows = [];
    for (const key of Object.keys(families)) {
        const stats = h.targets && h.targets[key];
        if (!stats || (key === 'unknown' && !Object.values(stats).some(Boolean))) continue;
        const row = el('tr');
        const label = el('td');
        label.append(el('span', 'tag ' + families[key], families[key]));
        row.append(label,el('td','',stats.tcp),el('td','',stats.udp),
            el('td',stats.failures ? 'bad' : '',stats.failures),el('td',stats.unconfirmed ? 'warn' : '',stats.unconfirmed));
        rows.push(row);
    }
    $('target-body').replaceChildren(...rows);
    $('uptime').textContent = d.uptime;
    $('memory-usage').textContent = d.memory_usage_mb + ' MB';
    $('goroutine-count').textContent = d.goroutine_count;
    const version = (d.naive_version || '').match(/v[\d.]+-\d+/);
    $('naive-version').textContent = version ? version[0] : d.naive_version || '未知';
    $('switcher-version').textContent = d.switcher_version ? 'v' + d.switcher_version.replace(/^v/, '') : '未知';
    const latest = d.naive_latest_version;
    $('naive-update').hidden = !latest && !d.naive_updating;
    const link = $('naive-update-link');
    link.textContent = latest ? '新版 ' + latest : '';
    if (/^https:\/\/github\.com\//.test(d.naive_release_url)) link.href = d.naive_release_url;
    else link.removeAttribute('href');
    if (!$('naive-update-btn').dataset.busy) {
        $('naive-update-btn').disabled = !!d.naive_updating;
        $('naive-update-btn').textContent = d.naive_updating ? '更新中…' : '更新';
    }
    message('naive-update-error', d.naive_update_error);
    const history = Object.entries(d.down_stats || {}).sort((a,b) => b[1]-a[1]).map(([name,n]) => {
        const line = el('div','row');
        line.append(nodeLabel({name}),el('strong','',n));
        return line;
    });
    $('down-stats').replaceChildren(...(history.length ? history : [el('p','empty','本次运行尚未避开节点')]));
    const sel = $('server-select'), servers = d.available_servers || [];
    const key = d.current_server_id + ':' + servers.map(s => s.id).join(',');
    if (sel.dataset.key !== key) {
        const old = sel.value;
        sel.dataset.key = key;
        sel.replaceChildren(new Option('选择其他节点', ''));
        for (const s of servers) if (s.id !== d.current_server_id) sel.add(new Option(s.name,s.id));
        if (old && serverByID(old) && old !== d.current_server_id) sel.value = old;
    }
    renderControls();
}

async function choose(id) {
    const server = serverByID(id);
    if (!server || id === statusData.current_server_id || !confirm('切换到 ' + server.name + '？现有连接会短暂中断。')) return;
    await api('switch',true,{type:'select',target_id:id});
    toast('已切换到 ' + server.name);
    await refresh();
}

function selectButton(node) {
    const btn = el('button','','切换');
    btn.setAttribute('aria-label', '切换到 ' + node.name);
    btn.disabled = node.id === statusData.current_server_id || !serverByID(node.id) || testing || !!reports.running;
    if (node.id === statusData.current_server_id) { btn.textContent = '当前'; btn.removeAttribute('aria-label'); }
    else if (!serverByID(node.id)) btn.textContent = '已移除';
    btn.onclick = async () => {
        btn.disabled = true;
        try { await choose(node.id); } catch(err) { toast(err.message); }
        finally { btn.disabled = node.id === statusData.current_server_id; }
    };
    return btn;
}

function table(headers, rows) {
    const t = el('table','results');
    const tr = t.createTHead().insertRow();
    for (const label of headers) tr.append(el('th',label === '避开' ? 'col-avoid' : '',label));
    const body = t.createTBody();
    for (const cells of rows) {
        const row = body.insertRow();
        cells.forEach((value,i) => {
            const td = row.insertCell();
            if (headers[i] === '避开') td.className = 'col-avoid';
            td.append(value);
        });
    }
    return t;
}

async function savePolicy(input, change) {
    const focusID = input.id;
    savingNodes = true;
    for (const box of $('nodes').querySelectorAll('input')) box.disabled = true;
    try {
        await api('auto-switch/nodes',true,change);
        if (change.id) serverByID(change.id).auto_switch = change.enabled;
        else statusData.auto_switch_default = change.default_enabled;
        toast('自动切换设置已保存');
    } catch (err) {
        toast(err.message);
    } finally {
        try {
            statusData = await api('status');
            $('connection-error').hidden = true;
        } catch (_) { $('connection-error').hidden = false; }
        savingNodes = false;
        renderNodes();
        $(focusID)?.focus({preventScroll:true});
    }
}

function participation(node) {
    const label = el('label','participation');
    const input = el('input');
    input.id = 'auto-' + node.id;
    input.type = 'checkbox';
    input.checked = node.auto_switch;
    input.setAttribute('aria-label',node.name + ' 参与自动切换');
    input.onchange = () => savePolicy(input, {id:node.id, enabled:input.checked});
    label.append(input, node.auto_switch ? '参与' : '仅手动');
    return label;
}

function renderNodes() {
    const list = statusData.available_servers || [];
    const counts = ['IPv4','IPv6','domain'].map(f => [f,list.filter(n => n.family === f).length]);
    $('node-totals').textContent = [list.length + ' 个入口', ...counts.filter(a => a[1]).map(([f,n]) => (f==='domain'?'域名':f) + ' ' + n)].join(' · ');
    const enabled = list.filter(n => n.auto_switch).length;
    $('node-count').textContent = '自动切换 · ' + enabled + ' / ' + list.length + ' 参与';
    $('node-default').checked = statusData.auto_switch_default;
    $('node-default').disabled = false;
    const warnings = [];
    if (list.length && !enabled) warnings.push('没有可供自动切换的入口，请重新勾选。');
    if (statusData.auto_switch_paused) warnings.push('自动切换已暂停，可在概览中恢复。');
    else if (serverByID(statusData.current_server_id)?.auto_switch === false) warnings.push('当前连接保持不变，下次选优将尝试切换到勾选的入口。');
    message('node-warning',warnings.join(' '));
    const rows = list.map(n => [nodeLabel(n),participation(n),selectButton(n)]);
    $('node-list').replaceChildren(rows.length ? table(['节点入口','自动切换','操作'],rows) : el('p','empty','暂无节点，请刷新订阅。'));
}

function ms(value) { return value < 0.1 ? '< 0.1 ms' : value.toFixed(1) + ' ms'; }

function latency(row, max) {
    if (row.status !== 'ok') {
        const label = statusLabels[row.status] || '未知';
        const result = el('span', ['timeout','failed','unresolved'].includes(row.status) ? 'bad' : 'subtle', label);
        if (row.elapsed_ms) result.title = '已耗时 ' + ms(row.elapsed_ms);
        return result;
    }
    const value = row.elapsed_ms ?? row.ms;
    const result = el('span','rtt');
    const track = el('span','track');
    const bar = el('span');
    bar.style.width = Math.max(2,100*value/max) + '%';
    track.append(bar);
    result.append(track,ms(value));
    return result;
}

function byLatency(a,b) {
    return (b.status==='ok') - (a.status==='ok') ||
        (a.status==='ok' ? (a.elapsed_ms ?? a.ms) - (b.elapsed_ms ?? b.ms) : a.name.localeCompare(b.name));
}

function renderPing(report) {
    $('ping-summary').hidden = !report;
    if (!report) {
        $('ping-list').replaceChildren(el('p','empty','暂无记录。点击「开始 Ping」查看各入口的平均延迟和应答数。'));
        $('run-ping').textContent = '开始 Ping';
        return;
    }
    const rows = report.rows;
    $('ping-time').textContent = new Date(report.at).toLocaleString('zh-CN',{hour12:false});
    const max = rows.reduce((n,r) => Math.max(n,r.ms),1);
    const body = rows.sort(byLatency).map(n => {
        const name = nodeLabel(n,true);
        if (!serverByID(n.id)) name.append(el('span','tag','已移除'));
        return [name,latency(n,max),n.sent ? n.received + ' / ' + n.sent : '—'];
    });
    $('ping-list').replaceChildren(body.length ? table(['节点入口','平均延迟','应答 / 发送'],body) : el('p','empty','没有可测试的节点'));
    $('run-ping').textContent = '重新 Ping';
}

function renderBenchmark() {
    if (!selectedTab) {
        const newerSelection = reports.selection && (!reports.preview || Date.parse(reports.selection.at) > Date.parse(reports.preview.at));
        selectedTab = newerSelection ? 'selection' : 'preview';
    }
    const manual = selectedTab === 'preview';
    for (const key of ['preview','selection']) $(key).setAttribute('aria-pressed',key===selectedTab);
    const report = reports[selectedTab];
    const busy = testing || !!reports.running;
    $('run-benchmark').disabled = busy;
    message('probe-state', busy ? '正在测试节点，最长约 20 秒。已有结果保留至本轮结束。' : '');
    const summary = $('result-summary');
    summary.replaceChildren();
    $('round-time').textContent = '';
    if (!report) {
        $('results').replaceChildren(el('p','empty',manual ? '还没有测试结果。点击「测试全部节点」进行比较，当前连接不会切换。' : '尚无实际选优记录。手动锁定时不会定期选优。'));
        return;
    }
    const rows = [...(report.rows || [])].sort(byLatency);
    const good = rows.filter(r => r.status === 'ok');
    const eligible = rows.filter(r => !r.manual_only);
    const best = rows.find(r => r.id === report.best_id);
    const pick = rows.find(r => r.id === report.selected_id);
    const round = {startup:'启动选优',periodic:'定时选优',avoid:'避开当前',preview:'手动测试'};
    $('round-time').textContent = (round[report.mode] || '选优') + ' · ' + new Date(report.at).toLocaleString('zh-CN',{hour12:false});
    const top = el('div','row'), left = el('div');
    const pool = manual ? rows : eligible;
    left.append(el('p','', (manual ? '推荐入口' : '选优结果') + ' · ' + good.length + ' / ' + pool.length + ' 可用 · 用时 ' + (report.duration_ms / 1000).toFixed(1) + ' 秒'));
    const title = el('h2');
    if (pick) title.append(nodeLabel(pick,true));
    else title.textContent = eligible.length ? '参与自动切换的入口均未通过测试' : '没有参与自动切换的入口';
    left.append(title);
    top.append(left);
    if (pick && pick.id !== statusData.current_server_id && serverByID(pick.id)) {
        const use = selectButton(pick);
        use.className = 'primary';
        use.textContent = '切换至此';
        top.append(use);
    }
    summary.append(top);
    let reason = '';
    if (report.reason === 'threshold') reason = '推荐入口的改善未同时达到 20% 和 50 ms，保留原入口。';
    else if (report.reason === 'alternate') reason = '原入口不可用或已被避开，优先选择了同节点的另一地址族。';
    else if (best && best.id !== good.find(n => !n.manual_only)?.id) reason = '选优会考虑历史避开次数和同节点的 IPv6 优先规则。';
    if (rows.length !== eligible.length) reason += ' 推荐范围以测试时的勾选状态为准。';
    if (reason) summary.append(el('p','',reason));
    const max = good.reduce((n,r) => Math.max(n,r.elapsed_ms),1);
    const body = rows.map(n => {
        const name = nodeLabel(n,true);
        if (n.manual_only) name.append(el('span','tag','仅手动'));
        if (n.id === report.best_id) name.append(el('span','tag current','推荐'));
        const cell = el('div');
        cell.append(name,el('span','mobile-avoid','避开 ' + n.avoidances + ' 次'));
        return [cell,latency(n,max),String(n.avoidances),n.status==='ok' && n.id!==statusData.current_server_id ? selectButton(n) : '—'];
    });
    $('results').replaceChildren(table(['节点入口','耗时 ↑','避开','操作'],body));
}

async function refresh() {
    if (loading) return;
    loading = true;
    try {
        const latestStatus = await api('status');
        if (savingNodes) return;
        statusData = latestStatus;
        if (page === 'home') renderHome();
        if (page === 'nodes') renderNodes();
        if (page === 'ping' && !testing) {
            const latest = await api('ping');
            if (!testing) renderPing(latest);
        }
        if (page === 'benchmark' && !testing) {
            const latest = await api('benchmark');
            if (!testing) { reports = latest; renderBenchmark(); }
        }
        $('connection-error').hidden = true;
    } catch (_) {
        $('connection-error').hidden = false;
    } finally { loading = false; }
}

function themeButton() {
    const mode = document.documentElement.className || 'auto';
    $('theme-btn').textContent = {auto:'◐',dark:'☾',light:'☀'}[mode];
    $('theme-btn').title = '主题 · ' + {auto:'跟随系统',dark:'深色',light:'浅色'}[mode];
}
$('theme-btn').onclick = () => {
    const root = document.documentElement;
    root.className = root.className === 'light' ? 'dark' : root.className === 'dark' ? '' : 'light';
    try { localStorage.setItem('theme',root.className || 'auto'); } catch (_) {}
    themeButton();
};
$('logs-btn').onclick = async () => {
    const log = $('logs-content');
    log.textContent = '读取日志中…';
    $('logs-modal').showModal();
    try {
        const response = await fetch('/api/logs',{cache:'no-store'});
        if (!response.ok) throw new Error();
        log.textContent = (await response.text()).trim() || '暂无日志';
        log.scrollTop = log.scrollHeight;
    } catch (_) { log.textContent = '日志加载失败'; }
};
$('close-logs').onclick = () => $('logs-modal').close();
$('logs-modal').onclick = e => { if (e.target === $('logs-modal')) $('logs-modal').close(); };
$('server-select').onchange = renderControls;
action('switch-btn','切换中…',() => choose($('server-select').value));
action('avoid-btn','切换中…',async () => {
    if (!confirm('避开当前入口？将增加一次避开记录，并优先尝试同节点的另一地址族。')) return;
    await api('switch',true,{type:'avoid',avoid_id:statusData.current_server_id});
    toast('选优完成');
    await refresh();
});
action('auto-switch-btn','设置中…',async () => {
    await api('auto-switch',true,{action:statusData.auto_switch_paused ? 'resume' : 'pause'});
    await refresh();
});
action('update-btn','检查中…',async () => {
    await api('update',true);
    toast('已开始检查更新');
});
action('naive-update-btn','更新中…',async () => {
    if (!confirm('更新 NaiveProxy 会短暂中断现有连接，继续吗？')) return;
    await api('naive-update',true);
    toast('开始更新 NaiveProxy');
    await refresh();
});
$('node-default').onchange = e => savePolicy(e.target,{default_enabled:e.target.checked});
action('refresh-nodes','刷新中…',async () => {
    await api('subscription',true);
    await refresh();
    toast('订阅已更新');
});
action('run-ping','测试中…',async () => {
    testing = true;
    try {
        const report = await api('ping?format=report',true);
        if (report.rows.length) renderPing(report);
        else toast('没有可测试的入口，请先刷新订阅');
    } finally { testing = false; }
});
for (const key of ['preview','selection']) $(key).onclick = () => { selectedTab = key; renderBenchmark(); };
action('run-benchmark','测试中…',async () => {
    testing = true;
    selectedTab = 'preview';
    renderBenchmark();
    try {
        reports = await api('benchmark',true);
    } finally { testing = false; }
});

themeButton();
$(page).hidden = false;
for (const a of document.querySelectorAll('nav a')) {
    if (pages[a.pathname] === page) {
        a.setAttribute('aria-current','page');
        document.title = a.textContent + ' · NaiveSwitcher';
    }
}
refresh();
setInterval(() => {
    if (!document.hidden && (page === 'home' || reports.running || $('connection-error').hidden === false)) refresh();
},3000);
document.addEventListener('visibilitychange', () => { if (!document.hidden) refresh(); });
