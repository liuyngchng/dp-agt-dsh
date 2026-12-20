const API = '/admin';

// ============================================================
// 全局 fetch 包装：统一处理 401 未登录 → 跳转登录页
// ============================================================
const _nativeFetch = window.fetch.bind(window);
window.fetch = async function(...args) {
    try {
        const resp = await _nativeFetch(...args);
        if (resp.status === 401) {
            redirectToLogin();
            throw new Error('未登录或登录已过期');
        }
        return resp;
    } catch (err) {
        // 网络错误也走这里，但登录页本身除外
        if (err && err.message === '未登录或登录已过期') throw err;
        throw err;
    }
};

let _loginRedirecting = false;
function redirectToLogin() {
    if (_loginRedirecting) return;
    _loginRedirecting = true;
    window.location.href = '/login';
}

// ============================================================
// 闲置超时自动登出（默认 30 分钟无操作）
// ============================================================
const IDLE_TIMEOUT_MS = 30 * 60 * 1000;
let _idleTimer = null;
function resetIdleTimer() {
    if (_idleTimer) clearTimeout(_idleTimer);
    _idleTimer = setTimeout(() => {
        doLogout();
    }, IDLE_TIMEOUT_MS);
}
['click', 'keydown', 'mousemove', 'scroll', 'touchstart'].forEach(evt =>
    document.addEventListener(evt, resetIdleTimer, { passive: true })
);
resetIdleTimer();

// ==== 根据后端 nav 渲染侧边栏 + 绑定事件 ====
async function initNav() {
    try {
        const res = await fetch(API + '/nav');
        const json = await res.json();
        const tabs = json.data?.tabs || [];
        const defaultTab = json.data?.default_tab || 'audit';

        const sidebar = document.getElementById('cfgSidebar');
        sidebar.innerHTML = tabs.map(t =>
            `<div class="cfg-tab" data-tab="${t.id}">
                <i class="fas ${t.icon}"></i> ${t.label}
            </div>`
        ).join('');

        // 绑定 tab 点击
        sidebar.querySelectorAll('.cfg-tab').forEach(tab => {
            tab.addEventListener('click', () => {
                // 切到非监控页时停止轮询
                if (tab.dataset.tab !== 'monitor') stopMonitorTimer();
                sidebar.querySelectorAll('.cfg-tab').forEach(t => t.classList.remove('active'));
                tab.classList.add('active');
                document.querySelectorAll('.cfg-section').forEach(s => s.classList.remove('active'));
                const section = document.getElementById('section-' + tab.dataset.tab);
                if (section) section.classList.add('active');
                if (tab.dataset.tab === 'interfaces') { switchInterfaceTab('paths'); loadConfigKeys(); loadPreview(); }
                else if (tab.dataset.tab === 'memory') { switchMemoryTab('list'); }
                else if (tab.dataset.tab === 'simulate') loadSimulateTab();
                else if (tab.dataset.tab === 'tasks') loadTasks();
                else if (tab.dataset.tab === 'sys') { switchSysTab('settings'); loadDataTables(); }
                else if (tab.dataset.tab === 'users') loadUsers();
                else if (tab.dataset.tab === 'audit') loadAudit(0);
                else if (tab.dataset.tab === 'sessions') loadSessions();
                else if (tab.dataset.tab === 'monitor') { startMonitorTimer(); loadMonitor(); }
            });
        });

        // 页面隐藏时停止轮询
        document.addEventListener('visibilitychange', () => {
            if (document.hidden) stopMonitorTimer();
        });

        // 激活默认 tab
        const defaultEl = sidebar.querySelector('[data-tab="' + defaultTab + '"]');
        if (defaultEl) defaultEl.click();

        // 预加载访问路径→功能名映射，供任务/审计表格 tooltip 使用
        refreshIfaceNameMap();
    } catch (_) {}
}

// backward compat: old querySelectorAll removed, replaced by initNav above
// stub kept for manual window.onload — called at bottom

// ==== Toast ====
function toast(msg, type) {
    const el = document.getElementById('toast');
    el.textContent = msg;
    el.className = 'cfg-toast ' + (type || 'success');
    el.style.display = 'block';
    setTimeout(() => { el.style.display = 'none'; }, 2500);
}

// ==== Modal helpers ====
function closeTaskModal() { document.getElementById('taskModal').classList.remove('show'); }

// ==== 访问路径 → 功能名 缓存（用于任务/审计表格的访问路径 tooltip） ====
let _ifaceNameMap = {};
function _setIfaceNameMap(list) {
    const m = {};
    (list || []).forEach(i => { if (i.path) m[i.path] = i.name || ''; });
    _ifaceNameMap = m;
}
async function refreshIfaceNameMap() {
    try {
        const res = await fetch(API + '/interfaces');
        const json = await res.json();
        _setIfaceNameMap(Array.isArray(json.data) ? json.data : []);
    } catch (_) { /* 加载失败则 tooltip 仅显示路径 */ }
}
// 返回用于 title 的提示文本：有功能名时显示「功能名（路径）」，否则仅路径
function ifacePathTip(path) {
    const p = path || '';
    const name = _ifaceNameMap[p];
    return name ? (name + '（' + p + '）') : p;
}

// ==== Interfaces ====
async function loadInterfaces() {
    const res = await fetch(API + '/interfaces');
    const json = await res.json();
    const list = Array.isArray(json.data) ? json.data : [];
    _setIfaceNameMap(list);
    const tbody = document.getElementById('ifacesTbody');
    if (list.length === 0) {
        tbody.innerHTML = '<tr><td colspan="4" style="text-align:center;color:#999;padding:24px;">暂无访问路径</td></tr>';
        return;
    }
    tbody.innerHTML = list.map((i, idx) => {
        const name = escHtml(i.name);
        const path = escHtml(i.path);
        const ts = fmtTs(i.updated_at);
        return `<tr>
            <td class="col-seq">${idx + 1}</td>
            <td>${name}</td>
            <td>${path}</td>
            <td>${ts}</td>
        </tr>`;
    }).join('');
}

// 模板管理：横向子 tab 切换
function switchInterfaceTab(name) {
    document.querySelectorAll('#section-interfaces .sub-tab').forEach(b => {
        b.classList.toggle('active', b.dataset.subtab === name);
    });
    document.querySelectorAll('#section-interfaces .sub-panel').forEach(p => {
        p.classList.toggle('active', p.id === 'sub-' + name);
    });
    if (name === 'paths') loadInterfaces();
    else if (name === 'templates') loadPreview();
    else if (name === 'placeholder-preview') loadConfigKeys();
}

// ==== 模板管理（CSV / Tar / 预览） ====

// 下载 CSV 模板
function downloadCsvTemplate() {
    window.location.href = API + '/prompt-config/template';
}

// 上传 CSV
async function uploadCsv() {
    const input = document.getElementById('csvFileInput');
    const file = input.files[0];
    if (!file) return toast('请选择 CSV 文件', 'error');

    const fd = new FormData();
    fd.append('file', file);
    const res = await fetch(API + '/prompt-config/upload-csv', { method: 'POST', body: fd });
    const json = await res.json();
    if (json.code !== 0) {
        document.getElementById('csvResult').innerHTML = `<span style="color:#e53935;">✗ ${escHtml(json.message || '上传失败')}</span>`;
        return;
    }
    const keys = json.data.keys || [];
    document.getElementById('csvResult').innerHTML = `<span style="color:#2e7d32;">✓ 已导入 ${json.data.imported} 个配置项</span>`;
    // 刷新 key 列表
    await loadConfigKeys();
    toast('CSV 配置已导入');
}

// 单条添加配置项（全局环境变量）— 打开弹窗
function openCfgModal() {
    document.getElementById('cfgKeyInput').value = '';
    document.getElementById('cfgValueInput').value = '';
    document.getElementById('cfgNoteInput').value = '';
    document.getElementById('cfgModal').classList.add('show');
    document.getElementById('cfgKeyInput').focus();
}

function closeCfgModal() {
    document.getElementById('cfgModal').classList.remove('show');
}

// 单条添加配置项 — 提交保存
async function addConfigItem() {
    const key = document.getElementById('cfgKeyInput').value.trim();
    const value = document.getElementById('cfgValueInput').value;
    const note = document.getElementById('cfgNoteInput').value.trim();
    if (!key) return toast('请输入 key', 'error');
    if (/^dp_/i.test(key)) return toast('key 不能以 DP_ 开头（前缀由系统自动添加）', 'error');
    if (!value) return toast('请输入 value', 'error');

    const res = await fetch(API + '/prompt-config/item', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ key, value, note }),
    });
    const json = await res.json();
    if (json.code !== 0) {
        toast(json.message || '添加失败', 'error');
        return;
    }
    closeCfgModal();
    await loadConfigKeys();
    toast('已添加');
}

// 单条删除配置项
async function deleteConfigItem(key) {
    if (!confirm('确认删除配置项 ' + key + ' ？')) return;
    const res = await fetch(API + '/prompt-config/item/' + encodeURIComponent(key), { method: 'DELETE' });
    const json = await res.json();
    if (json.code !== 0) {
        toast(json.message || '删除失败', 'error');
        return;
    }
    await loadConfigKeys();
    toast('已删除');
}

// 复制文本到剪贴板：优先异步 API，失败时回退到 execCommand
async function copyText(text) {
    if (navigator.clipboard && window.isSecureContext) {
        try { await navigator.clipboard.writeText(text); return true; } catch {}
    }
    const ta = document.createElement('textarea');
    ta.value = text; ta.style.position = 'fixed'; ta.style.left = '-9999px'; ta.style.top = '0';
    document.body.appendChild(ta); ta.focus(); ta.select();
    let ok = false;
    try { ok = document.execCommand('copy'); } catch {}
    document.body.removeChild(ta);
    return ok;
}

// 复制全部系统变量（key=value 逐行）
async function copyAllConfigKeys() {
    try {
        const rr = await fetch(API + '/prompt-config?reveal=1');
        const rj = await rr.json();
        const rrows = (rj.data && rj.data.rows) || [];
        if (rrows.length === 0) return toast('暂无配置项', 'error');
        const text = rrows.map(r => r.key + '=' + r.value).join('\n');
        const ok = await copyText(text);
        toast(ok ? '已复制全部 ' + rrows.length + ' 项' : '复制失败', ok ? 'success' : 'error');
    } catch (err) {
        toast('复制失败: ' + err.message, 'error');
    }
}

// 加载配置 key 列表
async function loadConfigKeys() {
    const res = await fetch(API + '/prompt-config');
    const json = await res.json();
    const rows = (json.data && json.data.rows) || [];
    const table = document.getElementById('configKeysTable');
    const empty = document.getElementById('configKeysEmpty');
    if (rows.length === 0) {
        if (table) table.innerHTML = '';
        if (empty) empty.style.display = 'block';
        return;
    }
    if (empty) empty.style.display = 'none';

    // 先获取明文（供敏感项切换用）
    let revealMap = {};
    try {
        const rr = await fetch(API + '/prompt-config?reveal=1');
        const rj = await rr.json();
        const rrows = (rj.data && rj.data.rows) || [];
        rrows.forEach(r => { revealMap[r.key] = r.value; });
    } catch {}

    let html = '<table class="result-table" style="font-size:0.85rem;">';
    html += '<thead><tr><th>Key</th><th>值</th><th>说明</th><th class="col-action">操作</th></tr></thead><tbody>';
    rows.forEach((r, idx) => {
        const key = escHtml(r.key);
        const note = escHtml(r.note || '-');
        const uid = 'val-' + idx;
        const delBtn = '<button class="cfg-btn-sm del-btn" data-key="' + key + '" title="删除"><i class="fas fa-trash-alt"></i></button>';
        const copyBtn = '<button class="cfg-btn-sm copy-btn" data-key="' + key + '" data-idx="' + idx + '" title="复制值"><i class="fas fa-copy"></i></button>';
        if (r.is_secret) {
            html += '<tr><td><code>' + key + '</code></td>'
                + '<td class="val-cell"><span class="val-text" id="' + uid + '" title="' + escHtml(r.value) + '">' + escHtml(r.value) + '</span> '
                + '<button class="cfg-btn-sm eye-btn" data-idx="' + idx + '" data-key="' + key + '"><i class="fas fa-eye"></i></button></td>'
                + '<td>' + note + '</td>'
                + '<td>' + copyBtn + ' ' + delBtn + '</td></tr>';
        } else {
            html += '<tr><td><code>' + key + '</code></td>'
                + '<td class="val-cell"><span class="val-text" title="' + escHtml(r.value) + '">' + escHtml(r.value) + '</span></td>'
                + '<td>' + note + '</td>'
                + '<td>' + copyBtn + ' ' + delBtn + '</td></tr>';
        }
    });
    html += '</tbody></table>';
    if (table) table.innerHTML = html;

    // 事件委托：复制按钮
    if (table) table.querySelectorAll('.copy-btn').forEach(btn => {
        btn.addEventListener('click', function() {
            const idx = parseInt(this.dataset.idx);
            const key = this.dataset.key;
            const plain = (revealMap[key] !== undefined ? revealMap[key] : (rows[idx] && rows[idx].value)) || '';
            copyText(plain).then(ok => {
                toast(ok ? '已复制 ' + key : '复制失败', ok ? 'success' : 'error');
            });
        });
    });

    // 事件委托：眼睛按钮
    if (table) table.querySelectorAll('.eye-btn').forEach(btn => {
        btn.addEventListener('click', function() {
            const idx = parseInt(this.dataset.idx);
            const key = this.dataset.key;
            const span = document.getElementById('val-' + idx);
            if (!span) return;
            if (span.dataset.revealed === '1') {
                // 切回脱敏
                span.textContent = rows[idx].value;
                span.title = rows[idx].value;
                span.dataset.revealed = '0';
                this.innerHTML = '<i class="fas fa-eye"></i>';
            } else {
                // 切到明文
                const plain = revealMap[key] || rows[idx].value;
                span.textContent = plain;
                span.title = plain;
                span.dataset.revealed = '1';
                this.innerHTML = '<i class="fas fa-eye-slash"></i>';
            }
        });
    });

    // 事件委托：删除按钮
    if (table) table.querySelectorAll('.del-btn').forEach(btn => {
        btn.addEventListener('click', function() {
            deleteConfigItem(this.dataset.key);
        });
    });
}

// 上传 Tar
async function uploadTar() {
    const input = document.getElementById('tarFileInput');
    const file = input.files[0];
    if (!file) return toast('请选择 .tar / .tar.gz / .tgz / .zip 文件', 'error');

    const fd = new FormData();
    fd.append('file', file);
    const res = await fetch(API + '/prompt-tar/upload', { method: 'POST', body: fd });
    const json = await res.json();
    const resultEl = document.getElementById('tarResult');
    if (json.code !== 0) {
        let html = `<span style="color:#e53935;">✗ ${escHtml(json.message || '上传失败')}</span>`;
        if (json.data && json.data.errors && json.data.errors.length) {
            html += '<ul style="margin-top:8px;color:#e53935;">' + json.data.errors.map(e => `<li>${escHtml(e)}</li>`).join('') + '</ul>';
        }
        resultEl.innerHTML = html;
        return;
    }
    resultEl.innerHTML = `<span style="color:#2e7d32;">✓ 已上传 ${json.data.total} 个文件</span>`;
    if (json.data.warnings && json.data.warnings.length) {
        resultEl.innerHTML += '<ul style="margin-top:8px;color:#e65100;">' + json.data.warnings.map(w => `<li>⚠ ${escHtml(w)}</li>`).join('') + '</ul>';
    }
    toast('Prompt 文件包已上传');
    await loadPreview();
}

// 下载 tar
function downloadTar() {
    window.location.href = API + '/prompt-tar/download';
}

// 加载预览
async function loadPreview() {
    const res = await fetch(API + '/prompt-preview');
    const json = await res.json();
    const previews = (json.data && json.data.previews) || [];
    const wrap = document.getElementById('previewWrap');
    const container = document.getElementById('previewFiles');
    if (previews.length === 0) {
        wrap.style.display = 'none';
        return;
    }
    wrap.style.display = 'block';
    // 按路径构建目录树：{ dirs: {名: 子树}, files: [{name, idx}] }
    const root = { dirs: {}, files: [] };
    previews.forEach((p, idx) => {
        const parts = p.file.split('/');
        let node = root;
        parts.forEach((part, i) => {
            if (i === parts.length - 1) {
                node.files.push({ name: part, idx });
            } else {
                if (!node.dirs[part]) node.dirs[part] = { dirs: {}, files: [] };
                node = node.dirs[part];
            }
        });
    });
    container.innerHTML =
        '<div class="file-tree-root"><i class="fas fa-folder-open"></i> prompts/</div>' +
        renderFileTree(root, '');
    // 缓存预览数据供弹窗使用
    window._promptPreviews = previews;
}

// 递归渲染文件树（目录在前、文件在后，各自按名称排序）
function renderFileTree(node, path) {
    let html = '';
    const dirNames = Object.keys(node.dirs).sort();
    dirNames.forEach((dirName) => {
        const fullPath = path + dirName + '/';
        const uid = 'dir-' + fullPath.replace(/[^a-zA-Z0-9]/g, '_');
        html +=
            '<div class="file-tree-dir">' +
                '<div class="file-tree-row file-tree-dir-row" onclick="toggleFileDir(\'' + uid + '\')" title="' + escHtml(dirName) + '/">' +
                    '<i class="fas fa-chevron-right file-tree-chevron" id="' + uid + '-chevron"></i>' +
                    '<i class="fas fa-folder file-tree-dir-icon"></i>' +
                    '<span class="file-tree-name">' + escHtml(dirName) + '</span>' +
                '</div>' +
                '<div class="file-tree-children" id="' + uid + '" style="display:none;">' +
                    renderFileTree(node.dirs[dirName], fullPath) +
                '</div>' +
            '</div>';
    });
    const files = node.files.slice().sort((a, b) => a.name.localeCompare(b.name));
    files.forEach((f) => {
        html +=
            '<div class="file-tree-row file-tree-file-row" onclick="openPromptPreview(' + f.idx + ')" title="' + escHtml(path + f.name) + '">' +
                '<i class="fas fa-file-code file-tree-file-icon"></i>' +
                '<span class="file-tree-name">' + escHtml(f.name) + '</span>' +
            '</div>';
    });
    return html;
}

// 折叠 / 展开目录
function toggleFileDir(uid) {
    const el = document.getElementById(uid);
    const chevron = document.getElementById(uid + '-chevron');
    if (!el) return;
    const collapsed = el.style.display === 'none';
    el.style.display = collapsed ? 'block' : 'none';
    if (chevron) {
        chevron.className = 'fas ' + (collapsed ? 'fa-chevron-down' : 'fa-chevron-right') + ' file-tree-chevron';
    }
}

// 打开提示词模板预览弹窗
function openPromptPreview(idx) {
    const previews = window._promptPreviews || [];
    const p = previews[idx];
    if (!p) return;
    window._promptPreviewFile = p.file || '';
    document.getElementById('promptPreviewTitle').innerHTML = '<i class="fas fa-file-code"></i> ' + escHtml(p.file);
    document.getElementById('promptPreviewContent').textContent = p.raw || '';

    // 编辑 / 历史按钮：仅可编辑的访问路径 .md 文件显示
    const editable = isEditablePromptFile(p.file);
    document.getElementById('promptPreviewEditBtn').style.display = editable ? 'inline-block' : 'none';
    document.getElementById('promptPreviewHistoryBtn').style.display = editable ? 'inline-block' : 'none';

    // 渲染变量清单
    const varsWrap = document.getElementById('promptPreviewVars');
    const varsList = document.getElementById('promptPreviewVarsList');
    if (p.variables && p.variables.length > 0) {
        varsWrap.style.display = 'block';
        varsList.innerHTML = p.variables.map(function (v) {
            var typeConfig = {
                'request': { color: '#1565c0', bg: '#e3f2fd', icon: 'fa-arrow-right-to-bracket' },
                'section': { color: '#6a1b9a', bg: '#f3e5f5', icon: 'fa-puzzle-piece' },
                'task':    { color: '#2e7d32', bg: '#e8f5e9', icon: 'fa-hashtag' },
                'config':  { color: '#e65100', bg: '#fff3e0', icon: 'fa-gear' },
                'env':     { color: '#00838f', bg: '#e0f7fa', icon: 'fa-terminal' }
            }[v.type] || { color: '#555', bg: '#f0f0f0', icon: 'fa-circle' };
            return '<span title="' + escHtml(v.hint) + '" style="display:inline-flex;align-items:center;gap:5px;padding:4px 10px;border-radius:6px;font-size:0.78rem;font-family:\'SF Mono\',\'Consolas\',monospace;background:' + typeConfig.bg + ';color:' + typeConfig.color + ';cursor:default;white-space:nowrap;"><i class="fas ' + typeConfig.icon + '" style="font-size:0.7rem;"></i>' + escHtml(v.label) + '</span>';
        }).join('');
    } else {
        varsWrap.style.display = 'none';
        varsList.innerHTML = '';
    }

    document.getElementById('promptPreviewModal').classList.add('show');
}

function closePromptPreview() {
    document.getElementById('promptPreviewModal').classList.remove('show');
}

// ============================================================
// 提示词在线编辑 + 历史版本回溯
// ============================================================

// 是否允许在线编辑该文件：仅访问路径下的 .md，排除 claude-md.md、sections/、_ 前缀
function isEditablePromptFile(file) {
    if (!file || !/\.md$/.test(file)) return false;
    const parts = String(file).split('/');
    for (const seg of parts) {
        if (seg === 'sections' || seg.startsWith('_')) return false;
    }
    if (parts[parts.length - 1] === 'claude-md.md') return false;
    return true;
}

let _promptEditState = { file: '', baseHash: '' };

async function openPromptEdit() {
    const file = window._promptPreviewFile;
    if (!file) return toast('未定位到文件', 'error');
    try {
        const res = await fetch(API + '/prompt-file?file=' + encodeURIComponent(file));
        const json = await res.json();
        if (json.code !== 0) { toast(json.message || '读取失败', 'error'); return; }
        _promptEditState.file = file;
        _promptEditState.baseHash = json.data.hash || '';
        document.getElementById('promptEditTitle').textContent = file;
        document.getElementById('promptEditContent').value = json.data.content || '';
        document.getElementById('promptEditConflict').style.display = 'none';
        document.getElementById('promptEditModal').classList.add('show');
        document.getElementById('promptEditContent').focus();
    } catch (err) { toast('读取失败: ' + err.message, 'error'); }
}

function closePromptEdit() {
    document.getElementById('promptEditModal').classList.remove('show');
}

async function savePromptEdit(force) {
    const file = _promptEditState.file;
    const content = document.getElementById('promptEditContent').value;
    if (!file) return toast('未定位到文件', 'error');
    try {
        const res = await fetch(API + '/prompt-file', {
            method: 'PUT',
            headers: { 'Content-Type': 'application/json' },
            body: JSON.stringify({ file, content, base_hash: _promptEditState.baseHash, force: !!force }),
        });
        const json = await res.json();
        if (res.status === 409) {
            const serverHash = (json.data && json.data.hash) || '';
            _promptEditState.baseHash = serverHash;
            document.getElementById('promptEditConflict').innerHTML =
                '<strong>⚠ 文件已被他人或上传包修改，你的改动尚未保存。</strong> 可点击「强制覆盖」以当前编辑内容覆盖，或先取消再手动合并。';
            document.getElementById('promptEditConflict').style.display = 'block';
            // 替换保存按钮为强制覆盖
            toast('检测到冲突，请确认是否强制覆盖', 'error');
            return;
        }
        if (json.code !== 0) { toast(json.message || '保存失败', 'error'); return; }
        toast('保存成功，下一个新任务生效');
        _promptEditState.baseHash = (json.data && json.data.hash) || '';
        closePromptEdit();
        // 刷新预览列表 + 当前预览
        await loadPreview();
        const previews = window._promptPreviews || [];
        const idx = previews.findIndex(p => p.file === file);
        if (idx >= 0) openPromptPreview(idx);
    } catch (err) { toast('保存失败: ' + err.message, 'error'); }
}

function openPromptHistory() {
    const file = window._promptPreviewFile;
    if (!file) return toast('未定位到文件', 'error');
    document.getElementById('promptHistoryTitle').textContent = file;
    document.getElementById('promptHistoryVersions').innerHTML = '<div style="color:#999;text-align:center;padding:32px;">加载中...</div>';
    document.getElementById('promptHistoryModal').classList.add('show');
    switchPromptHistoryTab('versions');
    loadPromptHistoryContent(file);
}

function closePromptHistory() {
    document.getElementById('promptHistoryModal').classList.remove('show');
}

function switchPromptHistoryTab(tab) {
    document.querySelectorAll('[data-histtab]').forEach(b => b.classList.toggle('active', b.dataset.histtab === tab));
    document.getElementById('promptHistoryVersions').style.display = tab === 'versions' ? 'block' : 'none';
    document.getElementById('promptHistoryBatches').style.display = tab === 'batches' ? 'block' : 'none';
    if (tab === 'batches') loadPromptBatches();
}

async function loadPromptHistoryContent(file) {
    const el = document.getElementById('promptHistoryVersions');
    try {
        const res = await fetch(API + '/prompt-version?file=' + encodeURIComponent(file));
        const json = await res.json();
        if (json.code !== 0) { el.innerHTML = '<div style="color:#e53e3e;text-align:center;padding:32px;">' + escHtml(json.message || '加载失败') + '</div>'; return; }
        const versions = (json.data && json.data.versions) || [];
        if (versions.length === 0) {
            el.innerHTML = '<div style="color:#999;text-align:center;padding:32px;">暂无历史版本（该文件尚未有过改动）</div>';
            return;
        }
        const sourceLabel = { edit: '在线编辑', upload: '文件包上传', rollback: '回滚' };
        el.innerHTML = versions.map(function (v) {
            const src = sourceLabel[v.source] || v.source || '-';
            const stageTag = v.stage === 'before' ? '<span style="font-size:0.72rem;background:#e8f5e9;color:#2e7d32;padding:1px 6px;border-radius:4px;">上传前</span>'
                : v.stage === 'after' ? '<span style="font-size:0.72rem;background:#fff3e0;color:#e65100;padding:1px 6px;border-radius:4px;">上传后</span>' : '';
            return '<div style="display:flex;align-items:center;gap:10px;padding:10px 0;border-bottom:1px solid #f0f0f0;">'
                + '<span style="color:#2c3e50;font-weight:600;">v' + v.version + '</span>'
                + '<span style="color:#888;font-size:0.82rem;">' + fmtTs(v.created_at) + '</span>'
                + '<span style="color:#888;font-size:0.82rem;">' + src + '</span>'
                + stageTag
                + (v.by ? '<span style="color:#888;font-size:0.82rem;">' + escHtml(v.by) + '</span>' : '')
                + '<span style="margin-left:auto;display:flex;gap:8px;">'
                + '<button type="button" class="cfg-btn-sm" onclick="viewPromptVersion(' + v.id + ')">查看</button>'
                + '<button type="button" class="cfg-btn-sm" onclick="rollbackPromptVersion(' + v.id + ')">回滚到此版本</button>'
                + '</span></div>';
        }).join('');
    } catch (err) {
        el.innerHTML = '<div style="color:#e53e3e;text-align:center;padding:32px;">加载失败: ' + escHtml(err.message) + '</div>';
    }
}

async function viewPromptVersion(id) {
    try {
        const res = await fetch(API + '/prompt-version/' + id);
        const json = await res.json();
        if (json.code !== 0) { toast(json.message || '读取失败', 'error'); return; }
        const v = json.data && json.data.version;
        if (!v) return toast('版本不存在', 'error');
        // 在预览弹窗展示该版本内容（只读）
        document.getElementById('promptPreviewTitle').innerHTML = '<i class="fas fa-file-code"></i> ' + escHtml(v.file || '');
        document.getElementById('promptPreviewContent').textContent = v.content || '';
        document.getElementById('promptPreviewEditBtn').style.display = 'none';
        document.getElementById('promptPreviewHistoryBtn').style.display = 'none';
        document.getElementById('promptPreviewVars').style.display = 'none';
        closePromptHistory();
        document.getElementById('promptPreviewModal').classList.add('show');
        toast('正在查看版本 v' + v.version + '（只读）');
    } catch (err) { toast('读取失败: ' + err.message, 'error'); }
}

async function rollbackPromptVersion(id) {
    const file = window._promptPreviewFile;
    if (!file) return;
    if (!confirm('确定回滚「' + file + '」到此版本？当前内容会被覆盖，回滚会作为新版本记录。')) return;
    try {
        const res = await fetch(API + '/prompt-version/rollback', {
            method: 'POST',
            headers: { 'Content-Type': 'application/json' },
            body: JSON.stringify({ file: file, version_id: id }),
        });
        const json = await res.json();
        if (json.code !== 0) { toast(json.message || '回滚失败', 'error'); return; }
        toast('回滚成功，下一个新任务生效');
        closePromptHistory();
        await loadPreview();
        const previews = window._promptPreviews || [];
        const idx = previews.findIndex(p => p.file === file);
        if (idx >= 0) openPromptPreview(idx);
    } catch (err) { toast('回滚失败: ' + err.message, 'error'); }
}

async function loadPromptBatches() {
    const tbody = document.getElementById('promptBatchesTbody');
    tbody.innerHTML = '<tr><td colspan="4" style="text-align:center;color:#999;padding:16px;">加载中...</td></tr>';
    try {
        const res = await fetch(API + '/prompt-version/batches');
        const json = await res.json();
        if (json.code !== 0) { tbody.innerHTML = '<tr><td colspan="4" style="text-align:center;color:#e53e3e;padding:16px;">' + escHtml(json.message || '加载失败') + '</td></tr>'; return; }
        const batches = (json.data && json.data.batches) || [];
        if (batches.length === 0) {
            tbody.innerHTML = '<tr><td colspan="4" style="text-align:center;color:#999;padding:16px;">暂无上传批次历史</td></tr>';
            return;
        }
        tbody.innerHTML = batches.map(function (b) {
            return '<tr>'
                + '<td class="col-date">' + fmtTs(b.created_at) + '</td>'
                + '<td>' + b.file_count + '</td>'
                + '<td>' + escHtml(b.batch_label || '-') + '</td>'
                + '<td class="col-action"><button type="button" class="cfg-btn-danger-sm" onclick="rollbackPromptBatch(\'' + escJs(b.batch_id) + '\')">整批回滚</button></td>'
                + '</tr>';
        }).join('');
    } catch (err) {
        tbody.innerHTML = '<tr><td colspan="4" style="text-align:center;color:#e53e3e;padding:16px;">加载失败: ' + escHtml(err.message) + '</td></tr>';
    }
}

async function rollbackPromptBatch(batchId) {
    if (!confirm('确定回滚整个上传批次？将恢复到该批次上传前的提示词状态，回滚会作为新版本记录。')) return;
    try {
        const res = await fetch(API + '/prompt-version/rollback-batch', {
            method: 'POST',
            headers: { 'Content-Type': 'application/json' },
            body: JSON.stringify({ batch_id: batchId }),
        });
        const json = await res.json();
        if (json.code !== 0) { toast(json.message || '回滚失败', 'error'); return; }
        toast('批次回滚成功，下一个新任务生效');
        await loadPromptBatches();
        await loadPreview();
        const previews = window._promptPreviews || [];
        const idx = previews.findIndex(p => p.file === window._promptPreviewFile);
        if (idx >= 0) openPromptPreview(idx);
    } catch (err) { toast('回滚失败: ' + err.message, 'error'); }
}

// ==== 记忆管理 ====
function switchMemoryTab(name) {
    document.querySelectorAll('#section-memory .sub-tab').forEach(b => {
        b.classList.toggle('active', b.dataset.subtab === name);
    });
    document.querySelectorAll('#section-memory .sub-panel').forEach(p => {
        p.classList.toggle('active', p.id === 'sub-memory-' + name);
    });
    if (name === 'list') loadMemories();
}

async function loadMemories() {
    const tbody = document.getElementById('memoryTbody');
    if (!tbody) return;
    tbody.innerHTML = '<tr><td colspan="5" style="text-align:center;color:#999;padding:24px;">加载中...</td></tr>';
    try {
        const res = await fetch(API + '/memory');
        const json = await res.json();
        const items = (json.data && json.data.items) || [];
        if (items.length === 0) {
            tbody.innerHTML = '<tr><td colspan="5" style="text-align:center;color:#999;padding:24px;">暂无记忆文件，请上传业务知识文档</td></tr>';
            return;
        }
        tbody.innerHTML = items.map((m, i) => {
            const name = escHtml(m.filename);
            const title = escHtml(m.title || '-');
            const size = m.size ? (m.size < 1024 ? m.size + ' B' : (m.size / 1024).toFixed(1) + ' KB') : '-';
            return '<tr><td class="col-seq">' + (i + 1) + '</td>' +
                '<td><code style="font-size:0.8rem;">' + name + '</code></td>' +
                '<td>' + title + '</td>' +
                '<td>' + size + '</td>' +
                '<td class="col-action">' +
                '<button class="cfg-btn-sm cfg-btn-icon cfg-btn-icon-primary" onclick="previewMemory(\'' + escJs(m.filename) + '\')" title="预览" style="margin-right:4px;"><i class="fas fa-eye"></i></button>' +
                '<button class="cfg-btn-danger-sm" onclick="deleteMemoryFile(\'' + escJs(m.filename) + '\')" title="删除"><i class="fas fa-trash-alt"></i></button>' +
                '</td></tr>';
        }).join('');
    } catch (err) {
        tbody.innerHTML = '<tr><td colspan="5" style="text-align:center;color:#e53e3e;padding:24px;">加载失败: ' + escHtml(err.message) + '</td></tr>';
    }
}

function escJs(s) {
    if (!s) return '';
    return String(s).replace(/\\/g, '\\\\').replace(/'/g, "\\'").replace(/"/g, '\\"').replace(/\n/g, '\\n').replace(/\r/g, '\\r');
}

async function uploadMemory() {
    const input = document.getElementById('memoryFileInput');
    const file = input.files[0];
    if (!file) return toast('请选择 .md / .xmind 文件', 'error');

    // 单文件快速预检（.md / .xmind 都适用，压缩包后端处理）
    const singleFile = /\.(md|xmind)$/i.test(file.name);
    if (singleFile && file.size > 100 * 1024) {
        toast('单个文件超过 100KB 上限，请精简内容', 'error');
        return;
    }

    const fd = new FormData();
    fd.append('file', file);
    const res = await fetch(API + '/memory/upload', { method: 'POST', body: fd });
    const json = await res.json();
    const resultEl = document.getElementById('memoryResult');
    if (json.code !== 0) {
        resultEl.innerHTML = '<span style="color:#e53935;">✗ ' + escHtml(json.message || '上传失败') + '</span>';
        return;
    }
    resultEl.innerHTML = '<span style="color:#2e7d32;">✓ 已上传 ' + (json.data && json.data.total || 1) + ' 个文件: ' + escHtml((json.data && json.data.files || []).join(', ')) + '</span>';
    input.value = '';
    toast('记忆文件已上传');
    switchMemoryTab('list');
}

async function previewMemory(filename) {
    try {
        const res = await fetch(API + '/memory/' + encodeURIComponent(filename) + '/content');
        const json = await res.json();
        if (json.code !== 0) return toast(json.message || '读取失败', 'error');
        document.getElementById('memoryModalTitle').innerHTML = '<i class="fas fa-file-alt"></i> ' + escHtml(filename);
        document.getElementById('memoryContent').textContent = json.data.content || '';
        document.getElementById('memoryModal').classList.add('show');
    } catch (err) { toast('读取失败: ' + err.message, 'error'); }
}

function closeMemoryModal() {
    document.getElementById('memoryModal').classList.remove('show');
}

async function deleteMemoryFile(filename) {
    if (!confirm('确定删除记忆文件 ' + filename + '？\n删除后下一个新任务将不再能查到此知识。')) return;
    try {
        const res = await fetch(API + '/memory/' + encodeURIComponent(filename), { method: 'DELETE' });
        const json = await res.json();
        if (json.code === 0) { toast('已删除', 'success'); switchMemoryTab('list'); }
        else { toast(json.message || '删除失败', 'error'); }
    } catch (err) { toast('删除失败: ' + err.message, 'error'); }
}

// ==== Tasks (server-side pagination) ====
const TASKS_PAGE_SIZE = 10;
let _tasksPage = 1;
let _tasksTotal = 0;

async function loadTasks(page = 1) {
    _tasksPage = page;
    const res = await fetch(API + '/tasks?page=' + page + '&page_size=' + TASKS_PAGE_SIZE);
    const json = await res.json();
    const data = json.data || {};
    const list = Array.isArray(data.items) ? data.items : [];
    _tasksTotal = data.total || 0;
    renderTasksPage(list);
}

function renderTasksPage(list) {
    const total = _tasksTotal;
    const totalPages = Math.max(1, Math.ceil(total / TASKS_PAGE_SIZE));
    const tbody = document.getElementById('tasksTbody');
    if (total === 0) {
        tbody.innerHTML = '<tr><td colspan="9" style="text-align:center;color:#999;padding:24px;">暂无任务</td></tr>';
        document.getElementById('tasksPager').innerHTML = '';
        return;
    }
    const start = (_tasksPage - 1) * TASKS_PAGE_SIZE;
    tbody.innerHTML = list.map((t, i) => {
        const no = start + i + 1;
        const rid = 'trow-' + no;
        const taskId = escHtml(t.task_id);
        const title = t.title || '-';
        const titleDisplay = title.length > 20 ? escHtml(title.substring(0, 20)) + '...' : escHtml(title);
        // 会话记录按钮（主行）：仅 session 仍 active 时可点；已关闭/无 session 时置灰。
        const hasSession = !!t.session_id;
        const sessionOpen = hasSession && t.session_status === 'active';
        const viewBtn = sessionOpen
            ? `<button class="cfg-btn-sm cfg-btn-icon cfg-btn-icon-primary" onclick="viewSession('${escHtml(t.session_id)}', '${taskId}', '${escHtml(t.status || '')}')" title="会话记录"><i class="fas fa-comments"></i></button>`
            : `<button class="cfg-btn-sm cfg-btn-icon" disabled title="${hasSession ? '会话已关闭' : '无会话记录'}"><i class="fas fa-comments"></i></button>`;
        // 停止按钮：仅排队中/处理中可用（移到展开详情行）
        const canStop = t.status === 'pending' || t.status === 'processing';
        const stopBtn = canStop
            ? `<button class="cfg-btn-sm cfg-btn-icon cfg-btn-icon-danger" onclick="event.stopPropagation();stopTask('${taskId}', '${escHtml(t.status || '')}')" title="停止任务" style="margin-left:4px;"><i class="fas fa-stop"></i></button>`
            : '';
        return `<tr class="main-row">
            <td class="col-seq">${no}</td>
            <td class="col-title"><span title="${escHtml(title)}" onclick="toggleRowDetail('${rid}')" style="cursor:pointer;color:#4b6cb7;text-decoration:underline;text-decoration-style:dotted;text-underline-offset:4px;">${titleDisplay}</span></td>
            <td title="${escHtml(ifacePathTip(t.path))}">${escHtml(t.path || '-')}</td>
            <td><code style="font-size:0.78rem;">${escHtml((t.linkid || '-').substring(0,8))}...</code></td>
            <td>${statusText(t.status)}</td>
            <td class="col-date">${fmtTs(t.created_at)}</td>
            <td class="col-date">${fmtTs(t.start_at)}</td>
            <td class="col-date">${fmtTs(t.finished_at)}</td>
            <td class="col-action">${viewBtn}</td>
        </tr>
        <tr class="row-detail" id="${rid}" style="display:none;">
            <td colspan="9" style="padding:4px 12px 8px;font-size:0.82rem;color:#555;user-select:text;">
                <div style="display:flex;align-items:center;gap:16px;flex-wrap:wrap;">
                    <span><span class="audit-info-label">Task ID:</span> ${taskId}</span>
                    <span><span class="audit-info-label">LinkID:</span> ${escHtml(t.linkid || '-')}</span>
                    <span style="margin-left:auto;">${stopBtn}</span>
                </div>
            </td>
        </tr>`;
    }).join('');
    document.getElementById('tasksPager').innerHTML = pagerHtml(_tasksPage, totalPages, 'loadTasks');
}

async function viewTask(taskId) {
    const res = await fetch(API + '/tasks/' + encodeURIComponent(taskId));
    const json = await res.json();
    const t = json.data;
    if (!t) return toast('未找到', 'error');

    document.getElementById('taskDetail').innerHTML = taskDetailHtml(t);
    document.getElementById('taskModal').classList.add('show');
}

async function stopTask(taskId, status) {
    const label = status === 'processing' ? '停止' : '取消';
    if (!confirm('确认' + label + '该任务？\n\n' + (status === 'processing'
        ? '将中断正在执行的 Agent。'
        : '将从队列中移除该排队任务。'))) return;
    try {
        const res = await fetch(API + '/tasks/' + encodeURIComponent(taskId), { method: 'DELETE' });
        const json = await res.json();
        if (json.code !== 0) return toast(json.message || '操作失败', 'error');
        toast(json.message || '已提交', 'success');
        loadTasks(_tasksPage);
    } catch (e) {
        toast('请求失败: ' + (e.message || e), 'error');
    }
}

function taskDetailHtml(t) {
    let step = 0;
    const errMsg = t.error_message || '';
    // 信息头 — 固定不动
    let html = '<div class="task-info-bar" style="flex-shrink:0;">' +
        '<div class="task-info-row"><span class="task-info-label">标题：</span>' + escHtml(t.title || '-') + '</div>' +
        '<div class="task-info-row"><span class="task-info-label">Task ID：</span>' + escHtml(t.task_id) + '<span class="task-info-label" style="margin-left:8px;">LinkID：</span>' + escHtml(t.linkid || '-') + '<span class="task-info-label" style="margin-left:8px;">Session：</span>' + escHtml((t.session_id || '-').substring(0,8)) + '</div>' +
        '<div class="task-info-row"><span class="task-info-label">访问路径：</span><span title="' + escHtml(ifacePathTip(t.path)) + '">' + escHtml(t.path || '-') + '</span><span class="task-info-label" style="margin-left:8px;">状态：</span>' + statusText(t.status) + '</div>' +
        '<div class="task-info-row"><span class="task-info-label">创建：</span>' + fmtTs(t.created_at) + '<span class="task-info-label" style="margin-left:8px;">开始：</span>' + fmtTs(t.start_at) + '<span class="task-info-label" style="margin-left:8px;">完成：</span>' + fmtTs(t.finished_at) + '</div>' +
        (errMsg ? '<div class="task-info-row" style="color:#c62828;"><span class="task-info-label">错误信息：</span>' + escHtml(errMsg) + '</div>' : '') +
        '</div>';
    // 折叠区 — 可滚动
    html += '<div class="task-steps-scroll" style="flex:1;min-height:0;overflow-y:auto;padding-top:12px;">';
    html += '<div class="kv-section" onclick="toggleTaskDetail(this)" style="cursor:pointer;"><i class="fas fa-arrow-right"></i> ' + (++step) + '. 请求体 <i class="fas fa-chevron-right task-detail-toggle" style="margin-left:auto;color:#999;font-size:0.75rem;"></i></div>';
    html += '<div class="task-detail-json term-box" style="display:none;">' + escHtml(jsonFmt(t.request_body)) + '</div>';
    html += '<div class="kv-section" onclick="toggleTaskDetail(this)" style="cursor:pointer;"><i class="fas fa-arrow-left"></i> ' + (++step) + '. 请求体返回 <i class="fas fa-chevron-right task-detail-toggle" style="margin-left:auto;color:#999;font-size:0.75rem;"></i></div>';
    html += '<div class="task-detail-json term-box" style="display:none;">' + escHtml(jsonFmt(t.request_response)) + '</div>';
    html += '<div class="kv-section" onclick="toggleTaskDetail(this)" style="cursor:pointer;"><i class="fas fa-arrow-right"></i> ' + (++step) + '. 提示词 <i class="fas fa-chevron-right task-detail-toggle" style="margin-left:auto;color:#999;font-size:0.75rem;"></i></div>';
    html += '<div class="task-detail-json term-box" style="display:none;">' + escHtml(t.prompt || '(未记录)') + '</div>';
    html += '<div class="kv-section" onclick="toggleTaskDetail(this)" style="cursor:pointer;"><i class="fas fa-arrow-right"></i> ' + (++step) + '. Agent 输出 <i class="fas fa-chevron-right task-detail-toggle" style="margin-left:auto;color:#999;font-size:0.75rem;"></i></div>';
    html += '<div class="task-detail-json term-box" style="display:none;">' + escHtml(t.sdk_output || '(未记录)') + '</div>';
    html += '</div>';
    return html;
}

// ==============================
document.getElementById('auditDetailModal').addEventListener('click', function(e) { if (e.target === this) closeAuditDetail(); });
document.getElementById('streamModal').addEventListener('click', function(e) { if (e.target === this) closeStreamModal(); });
document.getElementById('chatModal').addEventListener('click', function(e) { if (e.target === this) closeChatModal(); });
document.getElementById('memoryModal').addEventListener('click', function(e) { if (e.target === this) closeMemoryModal(); });

// Init
initNav();
loadSysConfig();
bindFileLabel('tarFileInput', 'tarFileName');
bindFileLabel('csvFileInput', 'csvFileName');
bindFileLabel('memoryFileInput', 'memoryFileName');

// ==== Utilities ====
function escHtml(s) { if (!s) return ''; return String(s).replace(/&/g,'&amp;').replace(/</g,'&lt;').replace(/>/g,'&gt;').replace(/"/g,'&quot;'); }
function fmtSize(bytes) {
    if (!bytes && bytes !== 0) return '0 B';
    if (bytes < 1024) return bytes + ' B';
    if (bytes < 1048576) return (bytes / 1024).toFixed(1) + ' KB';
    return (bytes / 1048576).toFixed(1) + ' MB';
}
function fmtDuration(ms) {
    if (!ms || ms <= 0) return '0s';
    if (ms < 1000) return ms + 'ms';
    if (ms < 60000) return (ms / 1000).toFixed(1) + 's';
    const m = Math.floor(ms / 60000);
    const s = ((ms % 60000) / 1000).toFixed(1);
    return m + 'm ' + s + 's';
}
// 文件选择后，在自定义按钮旁显示所选文件名
function bindFileLabel(inputId, nameId) {
    const input = document.getElementById(inputId);
    const nameEl = document.getElementById(nameId);
    if (!input || !nameEl) return;
    input.addEventListener('change', () => {
        nameEl.textContent = input.files && input.files[0] ? input.files[0].name : '未选择文件';
    });
}
function fmtTs(s) { if (!s) return '-'; /* 数据库 created_at / finished_at 为 ISO，格式化为秒 */ try { const d = new Date(s); if (isNaN(d.getTime())) return s; const p = (n) => String(n).padStart(2,'0'); return d.getFullYear() + '-' + p(d.getMonth()+1) + '-' + p(d.getDate()) + ' ' + p(d.getHours()) + ':' + p(d.getMinutes()) + ':' + p(d.getSeconds()); } catch { return s; } }
/** 时间线用：保留毫秒。已格式化的时间直接返回，否则从 ISO 转换 */
function fmtTimelineTs(s) { if (!s) return ''; if (/^\d{2}:\d{2}:\d{2}/.test(s)) return s; /* 旧 HH:MM:ss.SSS */ if (/^\d{4}-\d{2}-\d{2} \d{2}:\d{2}/.test(s)) return s; /* 已是 YYYY-MM-DD HH:MM:ss(.SSS) */ try { const d = new Date(s); if (isNaN(d.getTime())) return s; const p = (n) => String(n).padStart(2,'0'); return d.getFullYear() + '-' + p(d.getMonth()+1) + '-' + p(d.getDate()) + ' ' + p(d.getHours()) + ':' + p(d.getMinutes()) + ':' + p(d.getSeconds()) + '.' + String(d.getMilliseconds()).padStart(3,'0'); } catch { return s; } }
function jsonFmt(v) { if (typeof v === 'string') try { return JSON.stringify(JSON.parse(v), null, 2); } catch { return v; } return JSON.stringify(v, null, 2); }
function statusText(s) {
    const map = {
        pending: '排队中',
        processing: '处理中',
        failed: '失败',
        completed: '已完成',
        cancelled: '已取消',
    };
    return map[s] || s || '-';
}

// Close modal on overlay click
document.getElementById('taskModal').addEventListener('click', function(e) { if (e.target === this) closeTaskModal(); });
document.getElementById('streamModal').addEventListener('click', function(e) { if (e.target === this) closeStreamModal(); });
document.getElementById('cfgModal').addEventListener('click', function(e) { if (e.target === this) closeCfgModal(); });
document.getElementById('traceModal').addEventListener('click', function(e) { if (e.target === this) closeTraceModal(); });

// Close modal on ESC
document.addEventListener('keydown', function(e) {
    if (e.key === 'Escape') {
        if (document.getElementById('taskModal').classList.contains('show')) closeTaskModal();
        if (document.getElementById('streamModal').classList.contains('show')) closeStreamModal();
        if (document.getElementById('auditDetailModal').classList.contains('show')) closeAuditDetail();
        if (document.getElementById('chatModal').classList.contains('show')) closeChatModal();
        if (document.getElementById('memoryModal').classList.contains('show')) closeMemoryModal();
        if (document.getElementById('promptPreviewModal').classList.contains('show')) closePromptPreview();
        if (document.getElementById('cfgModal').classList.contains('show')) closeCfgModal();
        if (document.getElementById('traceModal').classList.contains('show')) closeTraceModal();
    }
    // 配置弹窗内按回车提交
    if (e.key === 'Enter' && document.getElementById('cfgModal').classList.contains('show')
        && ['cfgKeyInput', 'cfgValueInput', 'cfgNoteInput'].includes(e.target.id)) {
        e.preventDefault();
        addConfigItem();
    }
});

// 终端黑框：鼠标悬停时 Ctrl+A 全选框内、Ctrl+C 复制框内
function selectTermBox(box) {
    const range = document.createRange();
    range.selectNodeContents(box);
    const sel = window.getSelection();
    sel.removeAllRanges();
    sel.addRange(range);
}

// 追踪当前鼠标悬停的终端框（keydown 的 e.target 是焦点元素，不代表鼠标位置）
let _hoveredTermBox = null;
document.addEventListener('mouseover', function(e) {
    _hoveredTermBox = e.target.closest('.term-box');
});
document.addEventListener('mouseout', function(e) {
    const box = e.target.closest('.term-box');
    if (box && !box.contains(e.relatedTarget)) _hoveredTermBox = null;
});

document.addEventListener('keydown', function(e) {
    const mod = e.ctrlKey || e.metaKey;
    if (!mod) return;

    const box = _hoveredTermBox;
    if (!box) return;

    if (e.key === 'a' || e.key === 'A') {
        e.preventDefault();
        selectTermBox(box);
        return;
    }

    if (e.key === 'c' || e.key === 'C') {
        const sel = window.getSelection();
        const hasSelection = sel && !sel.isCollapsed &&
            box.contains(sel.anchorNode) && box.contains(sel.focusNode);
        if (!hasSelection) {
            e.preventDefault();
            selectTermBox(box);
        }
        try {
            document.execCommand('copy');
            toast('已复制框内内容');
        } catch (err) {
            toast('复制失败', 'error');
        }
    }
});

// ==============================

function toggleTimelineDetail(header) {
    const detail = header.nextElementSibling;
    if (detail && detail.classList.contains('timeline-detail')) {
        const toggle = header.querySelector('.timeline-toggle');
        if (detail.style.display === 'none') {
            detail.style.display = '';
            toggle.className = 'fas fa-chevron-down timeline-toggle';
        } else {
            detail.style.display = 'none';
            toggle.className = 'fas fa-chevron-right timeline-toggle';
        }
    }
}

function toggleTaskDetail(section) {
    const detail = section.nextElementSibling;
    if (detail && detail.classList.contains('task-detail-json')) {
        const toggle = section.querySelector('.task-detail-toggle');
        if (detail.style.display === 'none') {
            detail.style.display = '';
            if (toggle) toggle.className = 'fas fa-chevron-down task-detail-toggle';
        } else {
            detail.style.display = 'none';
            if (toggle) toggle.className = 'fas fa-chevron-right task-detail-toggle';
        }
    }
}

const DEFAULT_BODY = `{
  "linkid": "sim-xxx",
  "callback_url": "",
  "files": [
    {"file_url": "http://example.com/doc.pdf", "file_name": "doc.pdf"}
  ],
  "form_data": {
    "doc_type": "company",
    "source_type": "group"
  }
}`;

async function loadSimulateTab() {
    const res = await fetch(API + '/interfaces');
    const json = await res.json();
    const list = Array.isArray(json.data) ? json.data : [];
    const sel = document.getElementById('simIface');
    sel.innerHTML = '<option value="">-- 请选择访问路径 --</option>' +
        list.map(i => '<option value="' + escHtml(i.path) + '">' + escHtml(i.name) + ' (' + escHtml(i.path) + ')</option>').join('');

    if (!document.getElementById('simBody').value.trim()) {
        try {
            const mr = await fetch(API + '/mock');
            const mj = await mr.json();
            if (mj.code === 0 && mj.data) {
                document.getElementById('simBody').value = JSON.stringify(mj.data, null, 2);
                return;
            }
        } catch { /* ignore */ }
        document.getElementById('simBody').value = DEFAULT_BODY;
    }
}

document.getElementById('simSubmit').addEventListener('click', async () => {
    const ifacePath = document.getElementById('simIface').value;
    const bodyStr = document.getElementById('simBody').value.trim();

    if (!ifacePath) return toast('请选择访问路径', 'error');
    if (!bodyStr) return toast('请输入请求体 JSON', 'error');

    let requestBody;
    try {
        requestBody = JSON.parse(bodyStr);
    } catch (e) {
        return toast('请求体 JSON 格式错误: ' + e.message, 'error');
    }

    const btn = document.getElementById('simSubmit');
    const wrap = document.getElementById('simResultWrap');
    const resultPre = document.getElementById('simResult');
    const curlPre = document.getElementById('simCurl');
    const curlToggle = document.getElementById('simCurlToggle');
    btn.disabled = true;
    btn.innerHTML = '<i class="fas fa-spinner fa-spin"></i> 提交中...';
    wrap.style.display = 'none';

    // 从后端获取真实的服务器地址（协议/IP/端口）
    let proto = window.location.protocol;
    let host = window.location.hostname;
    let port = window.location.port || (proto === 'https:' ? '443' : '80');
    try {
        const siRes = await fetch(API + '/server-info');
        const siJson = await siRes.json();
        if (siJson.data) {
            host = siJson.data.host;
            port = String(siJson.data.port);
        }
    } catch { /* fallback to window.location */ }

    // 生成等效 curl 命令
    const apiPath = '/api/v1/' + ifacePath;
    const needPort = (proto === 'https:' && port !== '443') || (proto === 'http:' && port !== '80');
    const apiUrl = proto + '//' + host + (needPort ? ':' + port : '') + apiPath;
    const bodyJson = JSON.stringify(requestBody);
    const curlCmd = `curl -k --noproxy '*' \\
  -H 'Content-Type: application/json' \\
  -H 'Authorization: Bearer sk-***' \\
  -d '${bodyJson.replace(/'/g, "'\\''")}' \\
  ${apiUrl}`;

    curlPre.textContent = curlCmd;
    curlPre.style.display = 'none';
    curlToggle.className = 'fas fa-chevron-right';

    try {
        const res = await fetch(API + '/simulate', {
            method: 'POST',
            headers: { 'Content-Type': 'application/json' },
            body: JSON.stringify({ interface_path: ifacePath, request_body: requestBody })
        });
        const json = await res.json();
        resultPre.textContent = JSON.stringify(json, null, 2);
    } catch (e) {
        resultPre.textContent = '网络错误: ' + e.message;
    }
    wrap.style.display = 'block';
    btn.disabled = false;
    btn.innerHTML = '<i class="fas fa-play"></i> 提交';
});

function toggleSimCurl() {
    const curl = document.getElementById('simCurl');
    const toggle = document.getElementById('simCurlToggle');
    if (curl.style.display === 'none') {
        curl.style.display = '';
        toggle.className = 'fas fa-chevron-down';
    } else {
        curl.style.display = 'none';
        toggle.className = 'fas fa-chevron-right';
    }
}

async function doLogout() {
    try {
        await fetch('/api/logout', { method: 'POST' });
    } catch (_) {
        // 忽略网络错误；若 token 已过期则 401 拦截器已触发跳转
    }
    if (!_loginRedirecting) {
        window.location.href = '/login';
    }
}

// ==== 系统设置 ====
async function loadSysConfig() {
    try {
        const res = await fetch(API + '/sys-config');
        const json = await res.json();
        if (json.data) {
            const sysName = json.data.sys.name || 'AI 数字员工';
            document.getElementById('sysName').value = sysName;
            // 同步更新页面标题和 header
            const title = sysName;
            document.getElementById('pageTitle').textContent = title;
            document.getElementById('sysNameHeader').textContent = title;
            const sessionKey = document.getElementById('sessionKey');
            if (sessionKey) sessionKey.value = json.data.sys.session_key || '';
            const displayField = document.getElementById('displayField');
            if (displayField) displayField.value = json.data.sys.display_field || '';
            const apiEnabled = json.data.api && json.data.api.auth_enabled;
            const hasToken = json.data.api && json.data.api.has_token;
            document.getElementById('apiAuthEnabled').checked = apiEnabled || false;
            // token 仅存哈希，不回传明文；已配置时显示占位提示，避免误清空
            const tokenInput = document.getElementById('apiAuthToken');
            tokenInput.value = '';
            tokenInput.placeholder = hasToken ? '已配置（留空保持不变）' : '设置认证 token';
            document.getElementById('apiTokenRow').style.display = apiEnabled ? 'block' : 'none';
        }
    } catch (_) {}
}

function generateAPIToken() {
    // 用密码学安全随机源生成 64 位十六进制 token（256 bit 熵）
    const bytes = new Uint8Array(32);
    crypto.getRandomValues(bytes);
    let token = '';
    for (const b of bytes) token += b.toString(16).padStart(2, '0');
    document.getElementById('apiAuthToken').value = token;
}

function toggleTokenVisibility() {
    const inp = document.getElementById('apiAuthToken');
    const icon = document.querySelector('#apiTokenRow .fa-eye, #apiTokenRow .fa-eye-slash');
    if (inp.type === 'password') {
        inp.type = 'text';
        if (icon) icon.className = 'fas fa-eye-slash';
    } else {
        inp.type = 'password';
        if (icon) icon.className = 'fas fa-eye';
    }
}

async function saveSysConfig() {
    try {
        const sessionKey = document.getElementById('sessionKey')?.value || '';
        const displayField = document.getElementById('displayField')?.value || '';
        const res = await fetch(API + '/sys-config', {
            method: 'PUT',
            headers: { 'Content-Type': 'application/json' },
            body: JSON.stringify({
                sys: {
                    name: document.getElementById('sysName').value,
                    session_key: sessionKey,
                    display_field: displayField
                },
                api: {
                    auth_enabled: document.getElementById('apiAuthEnabled').checked,
                    auth_token: document.getElementById('apiAuthToken').value
                }
            })
        });
        const json = await res.json();
        if (json.code === 0) toast('保存成功', 'success');
        else toast(json.message || '保存失败', 'error');
    } catch (err) { toast('保存失败: ' + err.message, 'error'); }
}

// ==== 数据管理 ====

function switchSysTab(name) {
    document.querySelectorAll('#section-sys .sub-tab').forEach(b => {
        b.classList.toggle('active', b.dataset.subtab === name);
    });
    document.querySelectorAll('#section-sys .sub-panel').forEach(p => {
        p.classList.toggle('active', p.id === 'sub-sys-' + name);
    });
    if (name === 'settings') {
        loadSysConfig();
    } else if (name === 'trace') {
        // 切到 SDK Trace 时默认显示最新 5 条
        loadLatestTraces();
    } else if (name === 'data') {
        loadDataTables();
        initExportDatepickers();
    } else if (name === 'cache') {
        // 缓存管理无额外加载
    }
}

// ==== 运行监控 ====
let _monitorTimer = null;

function startMonitorTimer() {
    stopMonitorTimer();
    _monitorTimer = setInterval(loadMonitor, 5000);
}

function stopMonitorTimer() {
    if (_monitorTimer) {
        clearInterval(_monitorTimer);
        _monitorTimer = null;
    }
}

function fmtAgeMs(ageMs) {
    if (ageMs == null || isNaN(ageMs)) return '-';
    if (ageMs < 1000) return '刚刚';
    if (ageMs < 60000) return Math.floor(ageMs / 1000) + ' 秒前';
    if (ageMs < 3600000) return Math.floor(ageMs / 60000) + ' 分钟前';
    return Math.floor(ageMs / 3600000) + ' 小时前';
}

function monitorStatusDot(color, title) {
    return '<span class="monitor-dot" style="background:' + color + ';" title="' + escHtml(title) + '"></span>';
}

async function loadMonitor() {
    const summaryEl = document.getElementById('monitorSummary');
    const controlEl = document.getElementById('monitorControl');
    const listEl = document.getElementById('monitorRunnerList');
    if (!summaryEl || !controlEl || !listEl) return;
    try {
        const res = await fetch(API + '/monitor');
        const json = await res.json();
        const d = json.data || {};
        const runners = d.runners || [];
        const isCluster = d.mode === 'cluster';
        const upCount = runners.filter(r => r.status === 'up').length;
        const freeSum = runners.reduce((s, r) => s + (r.free_slots || 0), 0);

        const cards = [
            { label: '部署模式', value: isCluster ? '集群（' + runners.length + ' 节点）' : '单实例（本机执行）', icon: 'fa-network-wired' },
            { label: '在线节点', value: upCount + ' / ' + runners.length, icon: 'fa-server' },
            { label: '运行中', value: d.queue.running, icon: 'fa-play-circle' },
            { label: '排队中', value: d.queue.pending, icon: 'fa-hourglass-half' },
            { label: '空闲槽位', value: isCluster ? freeSum : '-', icon: 'fa-battery-half' },
        ];
        summaryEl.innerHTML = cards.map(c =>
            '<div class="monitor-card"><div class="monitor-card-label"><i class="fas ' + c.icon + '"></i> ' + escHtml(c.label) + '</div>'
            + '<div class="monitor-card-value">' + escHtml(String(c.value)) + '</div></div>'
        ).join('');

        controlEl.innerHTML =
            '<div class="monitor-control-bar">'
            + '<span><i class="fas fa-sliders-h"></i> 全局并发上限：<strong>' + escHtml(String(d.queue.max_concurrent)) + '</strong></span>'
            + '<span><i class="fas fa-layer-group"></i> 队列上限：<strong>' + escHtml(String(d.queue.max_pending)) + '</strong></span>'
            + '<span><i class="fas fa-clock"></i> 控制面已运行：<strong>' + escHtml(fmtDuration(d.control_uptime_ms)) + '</strong></span>'
            + (isCluster ? '<span><i class="fas fa-heartbeat"></i> 心跳周期：<strong>' + escHtml(fmtDuration(d.runner.heartbeat_ms)) + '</strong></span>' : '')
            + '</div>';

        if (!isCluster) {
            listEl.innerHTML = '<p style="color:#888;">未配置远端 runner，任务在本进程内执行（单实例回退模式）。</p>';
            return;
        }

        let html = '<div class="table-scroll"><table class="result-table"><thead><tr>'
            + '<th class="col-status">状态</th><th class="col-node">节点</th><th class="col-num">容量</th>'
            + '<th class="col-num">运行中</th><th class="col-num">派发中</th><th class="col-num">空闲槽位</th>'
            + '<th class="col-date">最后心跳</th><th class="col-date">启动时长</th>'
            + '</tr></thead><tbody>';
        for (const r of runners) {
            const up = r.status === 'up';
            const ageMs = r.heartbeat_age_ms;
            const stale = !!r.stale;
            const hbCell = up && ageMs != null
                ? (stale
                    ? '<span style="color:#f9a825;font-weight:600;">' + escHtml(fmtAgeMs(ageMs)) + '（超时）</span>'
                    : escHtml(fmtAgeMs(ageMs)))
                : '<span style="color:#999;">-</span>';
            const capMismatch = up && r.reported_capacity != null && r.reported_capacity !== r.capacity;
            const capCell = capMismatch
                ? '<td class="col-num" style="color:#c62828;font-weight:600;" title="控制面配置 capacity=' + r.capacity
                    + '，runner 实际 RUNNER_MAX_CONCURRENT=' + r.reported_capacity + '，二者不一致，请对齐">⚠ ' + r.capacity + '</td>'
                : '<td class="col-num">' + r.capacity + '</td>';
            const dotColor = !up ? '#c62828' : (stale ? '#f9a825' : '#2e7d32');
            const dotTitle = !up ? '离线' : (stale ? '在线（心跳超时）' : '在线');
            html += '<tr>'
                + '<td class="col-status">' + monitorStatusDot(dotColor, dotTitle) + '</td>'
                + '<td class="col-node"><span class="node-name" title="' + escHtml(r.name + ' — ' + r.addr) + '">' + escHtml(r.name) + '</span></td>'
                + capCell
                + '<td class="col-num">' + r.running_count + '</td>'
                + '<td class="col-num">' + r.assigned + '</td>'
                + '<td class="col-num">' + r.free_slots + '</td>'
                + '<td>' + hbCell + '</td>'
                + '<td>' + escHtml(up && r.uptime_ms ? fmtDuration(r.uptime_ms) : '-') + '</td>'
                + '</tr>';
        }
        html += '</tbody></table></div>';
        listEl.innerHTML = html;
    } catch (err) {
        summaryEl.innerHTML = '<div style="color:#e53e3e;padding:12px 0;">加载失败: ' + escHtml(err.message) + '</div>';
        controlEl.innerHTML = '';
        listEl.innerHTML = '';
    }
}

// ==== 缓存管理 ====
async function refreshPromptCache() {
    try {
        const res = await fetch(API + '/cache/prompt-refresh', { method: 'POST' });
        const json = await res.json();
        if (json.code === 0) toast('提示词缓存已刷新（' + (json.data && json.data.count || 0) + ' 个文件）', 'success');
        else toast(json.message || '刷新失败', 'error');
    } catch (err) { toast('刷新失败: ' + err.message, 'error'); }
}

// ==== 记忆库同步 / 清空 ====
async function syncMemoryToRunners() {
    const resultEl = document.getElementById('memorySyncResult');
    if (resultEl) resultEl.textContent = '同步中...';
    try {
        const res = await fetch(API + '/memory/sync', { method: 'POST' });
        const json = await res.json();
        const d = json.data || {};
        if (json.code === 0) {
            const msg = '同步完成：成功 ' + d.ok + ' / 失败 ' + d.failed + ' / 离线 ' + d.down + '（共 ' + d.total + ' 个 runner）';
            if (resultEl) resultEl.textContent = msg;
            toast(msg, d.failed > 0 ? 'error' : 'success');
        } else {
            if (resultEl) resultEl.textContent = json.message || '同步失败';
            toast(json.message || '同步失败', 'error');
        }
    } catch (err) {
        if (resultEl) resultEl.textContent = '同步失败: ' + err.message;
        toast('同步失败: ' + err.message, 'error');
    }
}

async function clearAllMemories() {
    if (!confirm('确认清空全部记忆文件？此操作不可逆，且会同步清空所有 runner 上的记忆库。')) return;
    try {
        const res = await fetch(API + '/memory', { method: 'DELETE' });
        const json = await res.json();
        if (json.code === 0) {
            toast('已清空 ' + (json.data && json.data.deleted || 0) + ' 个记忆文件', 'success');
            loadMemories();
        } else {
            toast(json.message || '清空失败', 'error');
        }
    } catch (err) { toast('清空失败: ' + err.message, 'error'); }
}

let _dataTableMeta = [];
let _traceTask = null;      // 当前查看 sdk_trace 的任务
let _traceRaw = '';         // 原始 sdk_trace 字符串（导出用）

async function loadDataTables() {
    try {
        const res = await fetch(API + '/data-tables');
        const json = await res.json();
        _dataTableMeta = (json.data && json.data.tables) || [];

        let html = '';
        for (const t of _dataTableMeta) {
            html += '<div class="data-table-row" style="display:flex;align-items:center;gap:16px;padding:14px 18px;border:1px solid #e0e3e8;border-radius:8px;margin-bottom:12px;cursor:pointer;transition:all 0.15s;"'
                + ' onclick="selectDataTable(\'' + escJs(t.id) + '\')"'
                + ' id="dtRow_' + escJs(t.id) + '">'
                + '<div style="flex:1;"><div style="font-weight:600;color:#333;">' + escHtml(t.label) + '</div>'
                + '<div style="font-size:0.82rem;color:#888;margin-top:4px;">' + escHtml(t.note) + '</div></div>'
                + '<div style="font-size:0.85rem;color:#888;white-space:nowrap;"><span style="font-weight:700;color:#4b6cb7;font-size:1.2rem;">' + t.count.toLocaleString() + '</span> 条记录</div>'
                + '</div>';
        }

        if (_dataTableMeta.length === 0) {
            html = '<div style="color:#999;padding:24px;text-align:center;">暂无数据表</div>';
        }
        document.getElementById('dataTableSelector').innerHTML = html;
        document.getElementById('dataTableActions').style.display = 'none';
    } catch (err) {
        document.getElementById('dataTableSelector').innerHTML = '<div style="color:#e53e3e;">加载失败: ' + escHtml(err.message) + '</div>';
    }
}

function selectDataTable(tableId) {
    document.querySelectorAll('[id^="dtRow_"]').forEach(el => el.style.borderColor = '#e0e3e8');
    const el = document.getElementById('dtRow_' + tableId);
    if (el) el.style.borderColor = '#4b6cb7';

    const t = _dataTableMeta.find(t => t.id === tableId);
    if (!t) return;

    const actions = document.getElementById('dataTableActions');
    actions.style.display = 'block';
    actions.innerHTML =
        '<div style="background:#f8f9fb;border:1px solid #e0e3e8;border-radius:8px;padding:16px 18px;">'
        + '<div style="font-weight:600;color:#333;margin-bottom:12px;"><i class="fas fa-cog"></i> ' + escHtml(t.label) + ' — 操作</div>'
        + '<div style="display:flex;gap:10px;flex-wrap:wrap;align-items:center;">'
        + '<button class="cfg-btn cfg-btn-danger-sm" style="padding:11px 28px;font-size:0.95rem;font-weight:600;border-radius:8px;" onclick="clearDataTable(\'' + escJs(tableId) + '\', \'' + escJs(t.label) + '\', ' + t.count + ')"><i class="fas fa-trash-alt"></i> 清空全表</button>'
        + '</div></div>';
}

// ==== SDK Trace 查询 ====

function renderTraceList(items, total, label) {
    const box = document.getElementById('traceQueryResult');
    if (items.length === 0) {
        box.innerHTML = '<div style="color:#999;padding:12px 0;">暂无任务记录</div>';
        return;
    }

    let html = '<div style="font-size:0.82rem;color:#888;margin-bottom:8px;">' + label + '，共 ' + total + ' 条</div>';
    html += '<div class="table-scroll"><table class="result-table"><thead><tr>'
        + '<th class="col-seq">序号</th><th>标题</th><th>访问路径</th><th>状态</th><th class="col-date">创建时间</th><th class="col-action">操作</th>'
        + '</tr></thead><tbody>';
    items.forEach((t, idx) => {
        html += '<tr>'
            + '<td class="col-seq">' + (idx + 1) + '</td>'
            + '<td class="col-title" title="' + escHtml(t.title || '-') + '">' + escHtml(t.title || '-') + '</td>'
            + '<td title="' + escHtml(ifacePathTip(t.path)) + '">' + escHtml(t.path || '-') + '</td>'
            + '<td>' + escHtml(statusText(t.status)) + '</td>'
            + '<td>' + escHtml(fmtTs(t.created_at)) + '</td>'
            + '<td class="col-action"><button class="cfg-btn-sm cfg-btn-icon cfg-btn-icon-primary" onclick="viewTrace(\'' + escJs(t.task_id) + '\')" title="查看 sdk_trace"><i class="fas fa-terminal"></i></button></td>'
            + '</tr>';
    });
    html += '</tbody></table></div>';
    box.innerHTML = html;
}

async function loadLatestTraces() {
    try {
        const res = await fetch(API + '/data-tables/task_logs/latest?limit=5');
        const json = await res.json();
        const items = (json.data && json.data.items) || [];
        const total = (json.data && json.data.total) || 0;
        renderTraceList(items, total, '最新 5 条任务');
    } catch (err) {
        document.getElementById('traceQueryResult').innerHTML = '<div style="color:#e53e3e;padding:12px 0;">加载失败: ' + escHtml(err.message) + '</div>';
    }
}

async function queryTraceTab() {
    const taskId = document.getElementById('traceQueryTaskId').value.trim();
    if (!taskId) {
        toast('请输入 Task ID', 'error');
        return;
    }
    const params = new URLSearchParams();
    params.set('task_id', taskId);

    try {
        const res = await fetch(API + '/data-tables/task_logs/query?' + params.toString());
        const json = await res.json();
        const items = (json.data && json.data.items) || [];
        const total = (json.data && json.data.total) || 0;
        renderTraceList(items, total, '查询结果');
    } catch (err) {
        document.getElementById('traceQueryResult').innerHTML = '<div style="color:#e53e3e;padding:12px 0;">查询失败: ' + escHtml(err.message) + '</div>';
    }
}

// 过滤 sdk_trace 中的 system/message 事件（DSH SDK 内部记账，无业务价值）
function filterTraceMessages(rawStr) {
    if (!rawStr) return rawStr;
    try {
        const arr = JSON.parse(rawStr);
        if (!Array.isArray(arr)) return rawStr;
        const filtered = arr.filter(m => m.type !== 'system/message');
        return filtered.length === arr.length ? rawStr : JSON.stringify(filtered);
    } catch {
        return rawStr;
    }
}

async function viewTrace(taskId) {
    try {
        const res = await fetch(API + '/audit/' + encodeURIComponent(taskId));
        const json = await res.json();
        const t = json.data;
        if (!t) { toast('任务不存在', 'error'); return; }

        _traceTask = t;
        _traceRaw = t.sdk_trace || '';

        // 从 DSH SDK 事件流中提取统计信息：
        // - assistant/message.data.usage → 每轮 token
        // - turn/start → 轮次计数
        // - 首/末 event.time → 总耗时
        let msgCount = 0;
        let totalTokens = null;
        let numTurns = null;
        let totalDurationMs = null;
        if (_traceRaw) {
            try {
                const parsed = JSON.parse(_traceRaw);
                if (Array.isArray(parsed)) {
                    msgCount = parsed.length;
                    let tokens = 0;
                    let turns = 0;
                    let firstTime = null;
                    let lastTime = null;
                    for (const ev of parsed) {
                        if (!firstTime && ev.time) firstTime = ev.time;
                        if (ev.time) lastTime = ev.time;
                        if (ev.type === 'assistant/message' && ev.data && ev.data.usage) {
                            tokens += (ev.data.usage.totalTokens || 0);
                        }
                        if (ev.type === 'turn/start') turns++;
                    }
                    if (tokens > 0) totalTokens = tokens;
                    if (turns > 0) numTurns = turns;
                    if (firstTime && lastTime) totalDurationMs = lastTime - firstTime;
                }
            } catch { /* 解析失败按 0 处理 */ }
        }

        // 第一行：身份 + 体积 + 消息总数
        let line1 = '<strong>Task ID:</strong> <code>' + escHtml(t.task_id) + '</code>'
            + ' &nbsp;|&nbsp; <strong>Link ID:</strong> <code>' + escHtml(t.linkid || '-') + '</code>'
            + ' &nbsp;|&nbsp; <strong>大小:</strong> ' + fmtSize(_traceRaw ? new Blob([_traceRaw]).size : 0)
            + ' &nbsp;|&nbsp; <strong>消息总数:</strong> ' + msgCount;

        // 第二行：执行指标（DSH SDK 事件无 API 耗时字段，仅展示轮次/总tokens/总耗时）
        let line2 = '<strong>轮次:</strong> ' + (numTurns !== null ? numTurns : '-');
        line2 += ' &nbsp;|&nbsp; <strong>总 tokens:</strong> ' + (totalTokens !== null ? totalTokens.toLocaleString() : '-');
        line2 += ' &nbsp;|&nbsp; <strong>总耗时:</strong> ' + (totalDurationMs !== null ? fmtDuration(totalDurationMs) : '-');

        document.getElementById('traceModalTitle').innerHTML = '<i class="fas fa-terminal"></i> sdk_trace';
        document.getElementById('traceMeta').innerHTML =
            '<div>' + line1 + '</div>'
            + '<div style="margin-top:6px;">' + line2 + '</div>';

        const pre = document.getElementById('traceContent');
        if (!_traceRaw) {
            pre.textContent = '(该任务无 sdk_trace 数据)';
        } else {
            // sdk_trace 本身是 JSON 字符串（消息流数组），过滤 system/message 后美化展示
            try {
                pre.textContent = JSON.stringify(JSON.parse(filterTraceMessages(_traceRaw)), null, 2);
            } catch {
                pre.textContent = _traceRaw;
            }
        }
        document.getElementById('traceExportBtn').style.display = _traceRaw ? 'inline-flex' : 'none';
        document.getElementById('traceExportMdBtn').style.display = _traceRaw ? 'inline-flex' : 'none';
        document.getElementById('traceModal').classList.add('show');
    } catch (err) {
        toast('查看失败: ' + err.message, 'error');
    }
}

function exportTrace() {
    if (!_traceTask || !_traceRaw) { toast('无数据', 'error'); return; }
    const filtered = filterTraceMessages(_traceRaw);
    const blob = new Blob([filtered], { type: 'application/json;charset=utf-8' });
    const a = document.createElement('a');
    a.href = URL.createObjectURL(blob);
    a.download = _traceTask.task_id + '.json';
    a.click();
    URL.revokeObjectURL(a.href);
    toast('已导出 ' + _traceTask.task_id + '.json', 'success');
}

// 将 sdk_trace 消息流导出为 markdown 文档（taskid.md）
function exportTraceMd() {
    if (!_traceTask || !_traceRaw) { toast('无数据', 'error'); return; }

    let messages;
    try {
        const parsed = JSON.parse(_traceRaw);
        messages = Array.isArray(parsed) ? parsed.filter(m => m.type !== 'system/message') : [];
    } catch {
        messages = [];
    }

    const t = _traceTask;
    const totalTokens = countTraceTokens(messages);
    const md = buildTraceMd(t, messages, totalTokens);

    const blob = new Blob([md], { type: 'text/markdown;charset=utf-8' });
    const a = document.createElement('a');
    a.href = URL.createObjectURL(blob);
    a.download = t.task_id + '.md';
    a.click();
    URL.revokeObjectURL(a.href);
    toast('已导出 ' + t.task_id + '.md', 'success');
}

// 统计 result 消息中的 token 总量（输入+输出+缓存读写）
function countTraceTokens(messages) {
    for (const m of messages) {
        if (m.type === 'result' && m.usage) {
            return (m.usage.input_tokens || 0) + (m.usage.output_tokens || 0)
                + (m.usage.cache_creation_input_tokens || 0) + (m.usage.cache_read_input_tokens || 0);
        }
    }
    return 0;
}

function buildTraceMd(t, messages, totalTokens) {
    const lines = [];
    lines.push('# sdk_trace 消息流');
    lines.push('');
    lines.push('- Task ID: `' + t.task_id + '`');
    lines.push('- Link ID: `' + (t.linkid || '-') + '`');
    lines.push('- Session ID: `' + (t.session_id || '-') + '`');
    lines.push('- 访问路径: `' + (t.path || '-') + '`');
    lines.push('- 消息总数: ' + messages.length);
    lines.push('- 总 tokens: ' + (totalTokens || 0).toLocaleString());
    lines.push('- 导出时间: ' + fmtTimelineTs(new Date().toISOString()));
    lines.push('');

    messages.forEach((m, i) => {
        const ts = m.message?.timestamp || m.timestamp || '';
        const tsStr = ts ? fmtTimelineTs(ts) : '';
        const roleLabel = m.type === 'user' ? '用户' : m.type === 'assistant' ? '助手' : m.type;
        lines.push('## [' + (i + 1) + '] ' + tsStr + ' [' + roleLabel + ']');
        lines.push('');

        if (m.type === 'result') {
            lines.push(mdCodeBlock(JSON.stringify(m, null, 2), 'json'));
            return;
        }

        lines.push(mdFromContent(m.message?.content));
    });

    return lines.join('\n');
}

function closeTraceModal() {
    document.getElementById('traceModal').classList.remove('show');
}

async function clearDataTable(tableId, label, count) {
    if (!confirm('确定要清空 ' + label + ' 的全部 ' + count.toLocaleString() + ' 条记录？\n\n此操作不可逆！建议先导出备份。')) return;
    try {
        const res = await fetch(API + '/data-tables/' + encodeURIComponent(tableId), { method: 'DELETE' });
        const json = await res.json();
        if (json.code === 0) {
            toast(json.message || '已清空', 'success');
            loadDataTables();
        } else {
            toast(json.message || '清空失败', 'error');
        }
    } catch (err) {
        toast('清空失败: ' + err.message, 'error');
    }
}

async function vacuumDatabase() {
    if (!confirm('确定要压缩数据库吗？\n\n压缩会短暂锁库，且需要额外临时磁盘空间。建议在低峰期操作。')) return;
    const btn = event && event.currentTarget;
    if (btn) { btn.disabled = true; btn.innerHTML = '<i class="fas fa-spinner fa-spin"></i> 压缩中...'; }
    try {
        const res = await fetch(API + '/data-tables/vacuum', { method: 'POST' });
        const json = await res.json();
        if (json.code === 0) {
            toast(json.message || '压缩完成', 'success');
        } else {
            toast(json.message || '压缩失败', 'error');
        }
    } catch (err) {
        toast('压缩失败: ' + err.message, 'error');
    } finally {
        if (btn) { btn.disabled = false; btn.innerHTML = '<i class="fas fa-compress-alt"></i> 压缩数据库'; }
    }
}

// ==== task_logs 异步导出 CSV ====
function initExportDatepickers() {
    if (!window.flatpickr) return;
    const opts = {
        locale: 'zh',
        enableTime: true,
        enableSeconds: true,
        time_24hr: true,
        dateFormat: 'Y-m-d H:i:S',
        allowInput: true,
        plugins: [new window.confirmDatePlugin({ confirmText: '确定 ' })],
    };
    window.flatpickr('#exportStart', opts);
    window.flatpickr('#exportEnd', opts);
}

async function createTaskLogExport() {
    const startRaw = document.getElementById('exportStart').value;
    const endRaw = document.getElementById('exportEnd').value;
    if (!startRaw || !endRaw) {
        toast('请填写开始时间和结束时间', 'error');
        return;
    }

    // 接受 YYYY-MM-DD HH:mm:ss / YYYY-MM-DD HH:mm（空格或 T 分隔），统一为 YYYY-MM-DD HH:mm:ss
    const norm = (v) => {
        const t = v.trim().replace('T', ' ');
        if (!/^\d{4}-\d{2}-\d{2} \d{2}:\d{2}(:\d{2})?$/.test(t)) return null;
        return /:\d{2}$/.test(t) ? t : t + ':00';
    };
    const start = norm(startRaw);
    const end = norm(endRaw);
    if (!start || !end) {
        toast('时间格式应为 YYYY-MM-DD HH:mm:ss', 'error');
        return;
    }

    const btn = event && event.currentTarget;
    if (btn) { btn.disabled = true; btn.innerHTML = '<i class="fas fa-spinner fa-spin"></i> 提交中...'; }
    try {
        const res = await fetch(API + '/data-tables/task_logs/export', {
            method: 'POST',
            headers: { 'Content-Type': 'application/json' },
            body: JSON.stringify({ start: start, end: end }),
        });
        const json = await res.json();
        if (json.code === 0) {
            toast('导出任务已创建，正在后台生成 CSV', 'success');
            loadExportJobs();
        } else {
            toast(json.message || '创建导出任务失败', 'error');
        }
    } catch (err) {
        toast('创建导出任务失败: ' + err.message, 'error');
    } finally {
        if (btn) { btn.disabled = false; btn.innerHTML = '<i class="fas fa-play"></i> 导出'; }
    }
}

async function loadExportJobs() {
    const box = document.getElementById('exportJobsList');
    if (!box) return;
    try {
        const res = await fetch(API + '/data-tables/task_logs/export/jobs?limit=20');
        const json = await res.json();
        const items = (json.data && json.data.items) || [];
        if (items.length === 0) {
            box.innerHTML = '<div style="color:#999;padding:12px 0;">暂无导出任务</div>';
            return;
        }

        let html = '<div class="table-scroll"><table class="result-table"><thead><tr>'
            + '<th>状态</th><th>时间范围</th><th>行数</th><th>大小</th><th>创建时间</th><th class="col-action">操作</th>'
            + '</tr></thead><tbody>';
        items.forEach(j => {
            const statusBadge = j.status === 'done'
                ? '<span style="color:#2e7d32;font-weight:600;"><i class="fas fa-check-circle"></i> 完成</span>'
                : j.status === 'failed'
                    ? '<span style="color:#e53e3e;font-weight:600;" title="' + escHtml(j.error || '') + '"><i class="fas fa-times-circle"></i> 失败</span>'
                    : '<span style="color:#b7791f;font-weight:600;"><i class="fas fa-spinner fa-spin"></i> 导出中</span>';

            const range = escHtml((j.start_at || '') + ' ~ ' + (j.end_at || ''));
            const actions = j.status === 'done'
                ? '<a class="cfg-btn-sm" style="text-decoration:none;" href="' + API + '/data-tables/task_logs/export/' + encodeURIComponent(j.job_id) + '/download"><i class="fas fa-download"></i> 下载</a>'
                    + '<button class="cfg-btn-sm del-btn" style="margin-left:6px;" onclick="deleteExportJob(\'' + escJs(j.job_id) + '\')" title="删除"><i class="fas fa-trash-alt"></i></button>'
                : (j.status === 'failed'
                    ? '<button class="cfg-btn-sm del-btn" onclick="deleteExportJob(\'' + escJs(j.job_id) + '\')" title="删除"><i class="fas fa-trash-alt"></i></button>'
                    : '');

            html += '<tr>'
                + '<td>' + statusBadge + '</td>'
                + '<td>' + range + '</td>'
                + '<td>' + (j.row_count || 0).toLocaleString() + '</td>'
                + '<td>' + (j.size_bytes ? fmtSize(j.size_bytes) : '-') + '</td>'
                + '<td>' + escHtml(fmtTs(j.created_at)) + '</td>'
                + '<td class="col-action">' + actions + '</td>'
                + '</tr>';
        });
        html += '</tbody></table></div>';
        box.innerHTML = html;
    } catch (err) {
        box.innerHTML = '<div style="color:#e53e3e;">加载导出任务失败: ' + escHtml(err.message) + '</div>';
    }
}

async function deleteExportJob(jobId) {
    if (!confirm('确定要删除该导出任务及其文件吗？')) return;
    try {
        const res = await fetch(API + '/data-tables/task_logs/export/' + encodeURIComponent(jobId), { method: 'DELETE' });
        const json = await res.json();
        if (json.code === 0) {
            toast(json.message || '已删除', 'success');
            loadExportJobs();
        } else {
            toast(json.message || '删除失败', 'error');
        }
    } catch (err) {
        toast('删除失败: ' + err.message, 'error');
    }
}

// ==== 用户管理 ====
async function loadUsers() {
    try {
        const res = await fetch(API + '/users');
        const json = await res.json();
        const data = json.data || [];
        const tbody = document.getElementById('usersTbody');
        tbody.innerHTML = data.map(function(u, idx) {
            const roleLabel = u.role === 1 ? '管理员' : '普通用户';
            return '<tr><td>' + (idx + 1) + '</td><td>' + escHtml(u.user_name) + '</td><td>' + roleLabel + '</td><td>' + escHtml(u.note||'') + '</td>' +
                '<td>' + (u.user_name !== 'admin' ? '<button class="cfg-btn-danger-sm" onclick="deleteUser(\'' + escHtml(u.user_name) + '\')" title="删除"><i class="fas fa-trash-alt"></i></button>' : '') + '</td></tr>';
        }).join('');
    } catch (err) { toast('加载用户失败: ' + err.message, 'error'); }
}

async function addUser() {
    const name = document.getElementById('newUserName').value.trim();
    const pwd = document.getElementById('newUserPwd').value.trim();
    const role = parseInt(document.getElementById('newUserRole').value);
    if (!name || !pwd) { toast('用户名和密码不能为空', 'error'); return; }
    try {
        const res = await fetch(API + '/users', {
            method: 'POST',
            headers: { 'Content-Type': 'application/json' },
            body: JSON.stringify({ user_name: name, user_pwd: pwd, role: role })
        });
        const json = await res.json();
        if (json.code === 0) {
            toast('添加成功', 'success');
            loadUsers();
            document.getElementById('newUserName').value = '';
            document.getElementById('newUserPwd').value = '';
        } else {
            toast(json.message || '添加失败', 'error');
        }
    } catch (err) { toast('添加失败: ' + err.message, 'error'); }
}

async function deleteUser(username) {
    if (!confirm('确定删除用户 ' + username + '？')) return;
    try {
        const res = await fetch(API + '/users/' + encodeURIComponent(username), { method: 'DELETE' });
        const json = await res.json();
        if (json.code === 0) { toast('删除成功', 'success'); loadUsers(); }
        else { toast(json.message || '删除失败', 'error'); }
    } catch (err) { toast('删除失败: ' + err.message, 'error'); }
}

// ==== 任务审查 ====
function closeAuditDetail() {
    _auditDetailData = null;
    _linkTimelineData = null;
    document.getElementById('auditDetailModal').classList.remove('show');
    // 恢复默认标题与导出按钮
    document.querySelector('#auditDetailModal h3 span').innerHTML = '<i class="fas fa-history"></i> 任务执行时间线';
    const mdBtn = document.getElementById('linkTimelineExportMdBtn');
    if (mdBtn) mdBtn.style.display = 'none';
}

const AUDIT_PAGE_SIZE = 10;
let _auditPage = 1;
let _auditTotal = 0;
let _auditMode = 0;  // 0=最近, 1=搜索

async function loadAudit(mode, page = 1) {
    _auditMode = mode;
    let url = API + '/audit?page=' + page + '&page_size=' + AUDIT_PAGE_SIZE;
    if (mode === 1) {
        const taskId = document.getElementById('auditTaskId').value.trim();
        const linkId = document.getElementById('auditLinkId').value.trim();
        if (!taskId && !linkId) { toast('请输入 Task ID 或 Link ID', 'error'); return; }
        const params = new URLSearchParams();
        if (taskId) params.set('task_id', taskId);
        if (linkId) params.set('linkid', linkId);
        params.set('page', page);
        params.set('page_size', AUDIT_PAGE_SIZE);
        url = API + '/audit?' + params.toString();
    }

    try {
        _auditPage = page;
        const res = await fetch(url);
        const json = await res.json();
        const data = json.data || {};
        const list = Array.isArray(data.items) ? data.items : [];
        _auditTotal = data.total || 0;
        renderAuditPage(list);
    } catch (err) { toast('查询失败: ' + err.message, 'error'); }
}

function renderAuditPage(list) {
    const total = _auditTotal;
    const totalPages = Math.max(1, Math.ceil(total / AUDIT_PAGE_SIZE));
    const tbody = document.getElementById('auditTbody');
    if (total === 0) {
        tbody.innerHTML = '<tr><td colspan="9" style="text-align:center;color:#999;padding:24px;">暂无记录</td></tr>';
        document.getElementById('auditPager').innerHTML = '';
        return;
    }
    const start = (_auditPage - 1) * AUDIT_PAGE_SIZE;
    tbody.innerHTML = list.map((t, i) => {
        const no = start + i + 1;
        const rid = 'arow-' + no;
        const taskId = escHtml(t.task_id);
        const title = t.title || '-';
        const titleDisplay = title.length > 20 ? escHtml(title.substring(0, 20)) + '...' : escHtml(title);
        return `<tr class="main-row">
            <td class="col-seq">${no}</td>
            <td class="col-title"><span title="${escHtml(title)}" onclick="toggleRowDetail('${rid}')" style="cursor:pointer;color:#4b6cb7;text-decoration:underline;text-decoration-style:dotted;text-underline-offset:4px;">${titleDisplay}</span></td>
            <td title="${escHtml(ifacePathTip(t.path))}">${escHtml(t.path || '-')}</td>
            <td><code style="font-size:0.78rem;">${escHtml((t.linkid || '-').substring(0,8))}...</code></td>
            <td>${statusText(t.status)}</td>
            <td class="col-date">${fmtTs(t.created_at)}</td>
            <td class="col-action"><button class="cfg-btn-sm cfg-btn-icon cfg-btn-icon-primary" onclick="viewAuditDetail('${taskId}')" title="时间线"><i class="fas fa-history"></i></button></td>
        </tr>
        <tr class="row-detail" id="${rid}" style="display:none;">
            <td colspan="9" style="padding:4px 12px 8px;font-size:0.82rem;color:#555;user-select:text;">
                <span class="audit-info-label">Task ID:</span> <code style="font-size:0.82rem;">${taskId}</code>
                &nbsp;&nbsp;&nbsp;
                <span class="audit-info-label">Link ID:</span> <code style="font-size:0.82rem;">${escHtml(t.linkid || '-')}</code>
            </td>
        </tr>`;
    }).join('');
    document.getElementById('auditPager').innerHTML = pagerHtml(_auditPage, totalPages, 'loadAudit', _auditMode);
}

function closeStreamModal() {
    if (_streamEs) { _streamEs.close(); _streamEs = null; }
    _streamSessionId = null;
    _streamCount = 0;
    document.getElementById('streamModal').classList.remove('show');
}

// ==============================
// 会话管理
// ==============================
let _sessionsPage = 1;
const SESSIONS_PAGE_SIZE = 10;

async function loadSessions(page = 1) {
    _sessionsPage = page;
    const tbody = document.getElementById('sessionsTbody');
    if (!tbody) return;
    tbody.innerHTML = '<tr><td colspan="6" style="text-align:center;color:#999;padding:24px;">加载中...</td></tr>';
    let list = [];
    let total = 0;
    try {
        const taskId = (document.getElementById('sessionsTaskId')?.value || '').trim();
        const params = new URLSearchParams();
        params.set('page', page);
        params.set('page_size', SESSIONS_PAGE_SIZE);
        if (taskId) params.set('task_id', taskId);
        const r = await fetch('/admin/sessions?' + params.toString());
        const j = await r.json();
        const data = j.data || {};
        list = Array.isArray(data.items) ? data.items : (Array.isArray(data) ? data : []);
        total = data.total || list.length;
    } catch (e) {
        tbody.innerHTML = '<tr><td colspan="6" style="text-align:center;color:#e53e3e;padding:24px;">加载失败</td></tr>';
        document.getElementById('sessionsPager').innerHTML = '';
        return;
    }
    if (list.length === 0) {
        tbody.innerHTML = '<tr><td colspan="6" style="text-align:center;color:#999;padding:24px;">暂无会话</td></tr>';
        document.getElementById('sessionsPager').innerHTML = '';
        return;
    }
    const start = (_sessionsPage - 1) * SESSIONS_PAGE_SIZE;
    tbody.innerHTML = list.map((s, i) => {
        const sid = s.session_id || '';
        const sessionKey = s.session_key || '-';
        const rowId = 'sess-row-' + i;
        const expandId = 'sess-exp-' + i;
        const isActive = s.status === 'active';
        const chatBtn = isActive
            ? `<button class="cfg-btn-sm cfg-btn-icon cfg-btn-icon-primary" onclick="event.stopPropagation();openChat('${escHtml(sid)}', '${escHtml(sessionKey)}')" title="进入会话续聊" style="margin-right:4px;"><i class="fas fa-comment-dots"></i></button>`
            : `<button class="cfg-btn-sm cfg-btn-icon" disabled title="会话已关闭，无法续聊" style="margin-right:4px;"><i class="fas fa-comment-dots"></i></button>`;
        const delBtn = isActive
            ? `<button class="cfg-btn-danger-sm" onclick="event.stopPropagation();deleteSession('${escHtml(sid)}', '${escHtml(sessionKey)}')" title="删除会话"><i class="fas fa-trash-alt"></i></button>`
            : `<button class="cfg-btn-danger-sm" disabled title="会话已关闭" style="opacity:0.45;cursor:not-allowed;"><i class="fas fa-trash-alt"></i></button>`;
        const filesBtn = `<button class="cfg-btn-sm cfg-btn-icon cfg-btn-icon-primary" onclick="event.stopPropagation();openSessionFiles('${escHtml(sid)}', '${escHtml(sessionKey)}')" title="浏览工作目录文件" style="margin-right:4px;"><i class="fas fa-folder-open"></i></button>`;
        return `<tr id="${rowId}" style="cursor:pointer;" onclick="toggleSessionExpand('${rowId}', '${expandId}')">
            <td class="col-seq">${start + i + 1}</td>
            <td><span style="font-family:monospace;font-size:0.82rem;">${escHtml(sessionKey)}</span></td>
            <td>${isActive ? '<span class="badge badge-processing">活跃</span>' : '<span class="badge badge-cancelled">关闭</span>'}</td>
            <td class="col-date">${fmtTs(s.created_at)}</td>
            <td class="col-date">${fmtTs(s.updated_at)}</td>
            <td class="col-action" style="width:160px;">
                ${filesBtn}
                ${chatBtn}
                ${delBtn}
            </td>
        </tr>
        <tr id="${expandId}" style="display:none;">
            <td colspan="6" style="background:#fafbfc;padding:12px 20px;border-top:1px dashed #e0e3e8;">
                <i class="fas fa-chevron-down" style="color:#999;font-size:0.75rem;"></i>
                <span class="audit-info-label">Session ID:</span> <code style="font-size:0.82rem;">${escHtml(sid)}</code>
            </td>
        </tr>`;
    }).join('');
    const totalPages = Math.max(1, Math.ceil(total / SESSIONS_PAGE_SIZE));
    document.getElementById('sessionsPager').innerHTML = pagerHtml(_sessionsPage, totalPages, 'loadSessions');
}

function resetSessionFilter() {
    const input = document.getElementById('sessionsTaskId');
    if (input) input.value = '';
    loadSessions(1);
}

async function deleteSession(sessionId, linkid) {
    if (!confirm('删除会话 ' + sessionId.substring(0, 12) + '... ?\n\n将同时清理该分组 (' + (linkid || '-') + ') 的 SDK 工作目录，包含上下文快照。')) return;
    try {
        const r = await fetch('/admin/sessions/' + encodeURIComponent(sessionId), { method: 'DELETE' });
        const j = await r.json();
        if (j.code === 0) {
            toast('已删除', 'success');
            loadSessions();
        } else {
            toast(j.message || '删除失败', 'error');
        }
    } catch (e) {
        toast('删除失败: ' + e.message, 'error');
    }
}

function toggleSessionExpand(rowId, expandId) {
    const row = document.getElementById(expandId);
    if (!row) return;
    row.style.display = row.style.display === 'none' ? '' : 'none';
}

// 会话工作目录文件浏览
let _sessionFilesSessionId = '';
let _sessionFilesLinkid = '';

async function openSessionFiles(sessionId, linkid) {
    _sessionFilesSessionId = sessionId;
    _sessionFilesLinkid = linkid;
    document.getElementById('sessionFilesTitle').innerHTML = '<i class="fas fa-folder-open"></i> 工作目录文件 <span style="font-weight:normal;font-size:0.82rem;color:#888;">(' + escHtml(linkid || '-') + ')</span>';
    document.getElementById('sessionFilesMeta').textContent = '';
    document.getElementById('sessionFilesList').innerHTML = '<div style="padding:24px;text-align:center;color:#999;">加载中...</div>';
    document.getElementById('sessionFilesModal').classList.add('show');
    await loadSessionFiles(sessionId);
}

async function loadSessionFiles(sessionId) {
    const listEl = document.getElementById('sessionFilesList');
    const metaEl = document.getElementById('sessionFilesMeta');
    try {
        const r = await fetch(API + '/sessions/' + encodeURIComponent(sessionId) + '/files');
        const j = await r.json();
        if (j.code !== 0) {
            listEl.innerHTML = '<div style="padding:24px;text-align:center;color:#e53e3e;">加载失败: ' + escHtml(j.message || '未知错误') + '</div>';
            return;
        }
        const data = j.data || {};
        const files = data.files || [];
        metaEl.textContent = '目录: ' + (data.workDir || '-');
        if (files.length === 0) {
            listEl.innerHTML = '<div style="padding:24px;text-align:center;color:#999;">该会话工作目录为空</div>';
            return;
        }
        // 扁平列表 → 目录树（{ dirs: {名: 子树}, files: [{name, relPath, size}] }）
        const root = { dirs: {}, files: [] };
        for (const f of files) {
            const clean = f.isDir ? f.path.replace(/\/+$/, '') : f.path;
            const parts = clean.split('/').filter(Boolean);
            let node = root;
            parts.forEach((part, i) => {
                const isLast = i === parts.length - 1;
                if (isLast && !f.isDir) {
                    node.files.push({ name: part, relPath: f.path, size: f.size });
                } else {
                    if (!node.dirs[part]) node.dirs[part] = { dirs: {}, files: [] };
                    node = node.dirs[part];
                }
            });
        }
        listEl.innerHTML = renderSessionFileTree(root, '');
    } catch (e) {
        listEl.innerHTML = '<div style="padding:24px;text-align:center;color:#e53e3e;">加载失败: ' + escHtml(e.message) + '</div>';
    }
}

// 递归渲染会话文件树（目录在前、文件在后，各自按名称排序，文件夹默认折叠）
function renderSessionFileTree(node, prefix) {
    let html = '';
    const dirNames = Object.keys(node.dirs).sort();
    dirNames.forEach((dirName) => {
        const uid = ('sessdir-' + prefix + dirName).replace(/[^a-zA-Z0-9_-]/g, '_');
        html +=
            '<div class="file-tree-dir">' +
                '<div class="file-tree-row file-tree-dir-row" onclick="toggleSessionDir(\'' + uid + '\')" title="' + escHtml(dirName) + '/">' +
                    '<i class="fas fa-chevron-right file-tree-chevron" id="' + uid + '-chevron"></i>' +
                    '<i class="fas fa-folder file-tree-dir-icon"></i>' +
                    '<span class="file-tree-name">' + escHtml(dirName) + '</span>' +
                '</div>' +
                '<div class="file-tree-children" id="' + uid + '" style="display:none;">' +
                    renderSessionFileTree(node.dirs[dirName], prefix + dirName + '/') +
                '</div>' +
            '</div>';
    });
    node.files.slice().sort((a, b) => a.name.localeCompare(b.name)).forEach((f) => {
        const icon = fileIconForName(f.name);
        const isMd = f.name.toLowerCase().endsWith('.md');
        const previewBtn = isMd
            ? '<button class="cfg-btn-sm cfg-btn-icon cfg-btn-icon-primary" onclick="previewSessionFile(\'' + escJs(f.relPath) + '\')" title="预览" style="flex-shrink:0;"><i class="fas fa-eye"></i></button>'
            : '<button class="cfg-btn-sm cfg-btn-icon" style="visibility:hidden;flex-shrink:0;pointer-events:none;" tabindex="-1"><i class="fas fa-eye"></i></button>';
        html +=
            '<div class="file-tree-row file-tree-file-row" title="' + escHtml(f.relPath) + '">' +
                icon +
                '<span class="file-tree-name">' + escHtml(f.name) + '</span>' +
                '<span style="color:#999;font-size:0.72rem;flex-shrink:0;">' + formatFileSize(f.size) + '</span>' +
                previewBtn +
                '<button class="cfg-btn-sm cfg-btn-icon" onclick="downloadSessionFile(\'' + escJs(f.relPath) + '\')" title="下载" style="flex-shrink:0;"><i class="fas fa-download"></i></button>' +
            '</div>';
    });
    return html;
}

// 折叠 / 展开会话文件目录
function toggleSessionDir(uid) {
    const el = document.getElementById(uid);
    const chevron = document.getElementById(uid + '-chevron');
    if (!el) return;
    const collapsed = el.style.display === 'none';
    el.style.display = collapsed ? 'block' : 'none';
    if (chevron) {
        chevron.className = 'fas ' + (collapsed ? 'fa-chevron-down' : 'fa-chevron-right') + ' file-tree-chevron';
    }
}

function fileIconForName(name) {
    const ext = name.split('.').pop().toLowerCase();
    if (ext === 'md') return '<i class="fas fa-file-code" style="color:#4b6cb7;flex-shrink:0;"></i>';
    if (ext === 'json') return '<i class="fas fa-file-code" style="color:#9c27b0;flex-shrink:0;"></i>';
    if (ext === 'txt') return '<i class="fas fa-file-lines" style="color:#607d8b;flex-shrink:0;"></i>';
    if (ext === 'doc' || ext === 'docx') return '<i class="fas fa-file-word" style="color:#2b579a;flex-shrink:0;"></i>';
    if (ext === 'pdf') return '<i class="fas fa-file-pdf" style="color:#d32f2f;flex-shrink:0;"></i>';
    if (ext === 'xls' || ext === 'xlsx') return '<i class="fas fa-file-excel" style="color:#217346;flex-shrink:0;"></i>';
    if (['png','jpg','jpeg','gif'].includes(ext)) return '<i class="fas fa-file-image" style="color:#00897b;flex-shrink:0;"></i>';
    return '<i class="fas fa-file" style="color:#90a4ae;flex-shrink:0;"></i>';
}

function formatFileSize(bytes) {
    if (bytes < 1024) return bytes + ' B';
    if (bytes < 1024 * 1024) return (bytes / 1024).toFixed(1) + ' KB';
    return (bytes / 1024 / 1024).toFixed(1) + ' MB';
}

function closeSessionFiles() {
    document.getElementById('sessionFilesModal').classList.remove('show');
    _sessionFilesSessionId = '';
    _sessionFilesLinkid = '';
}

async function previewSessionFile(relPath) {
    if (!_sessionFilesSessionId) return;
    const contentEl = document.getElementById('sessionFilePreviewContent');
    document.getElementById('sessionFilePreviewTitle').innerHTML = '<i class="fas fa-file-alt"></i> ' + escHtml(relPath);
    contentEl.textContent = '加载中...';
    document.getElementById('sessionFilePreviewModal').classList.add('show');
    try {
        const r = await fetch(API + '/sessions/' + encodeURIComponent(_sessionFilesSessionId) + '/file-content?path=' + encodeURIComponent(relPath));
        const j = await r.json();
        if (j.code === 0) {
            contentEl.textContent = j.data.content || '';
        } else {
            contentEl.textContent = '无法预览: ' + (j.message || '未知错误');
        }
    } catch (e) {
        contentEl.textContent = '预览失败: ' + e.message;
    }
}

function closeSessionFilePreview() {
    document.getElementById('sessionFilePreviewModal').classList.remove('show');
}

function downloadSessionFile(relPath) {
    if (!_sessionFilesSessionId) return;
    window.location.href = API + '/sessions/' + encodeURIComponent(_sessionFilesSessionId) + '/file-download?path=' + encodeURIComponent(relPath);
}

// 会话处理时间线（按 linkid 聚合）
let _linkTimelineData = null;

async function viewLinkTimeline(linkid) {
    if (!linkid) return toast('无 LinkID', 'error');
    try {
        const res = await fetch(API + '/audit/link/' + encodeURIComponent(linkid) + '/timeline?format=json', { cache: 'no-store' });
        const json = await res.json();
        if (json.code !== 0) return toast(json.message || '加载失败', 'error');
        _linkTimelineData = json.data;
        document.getElementById('auditDetailContent').innerHTML = linkTimelineHtml(json.data);
        document.getElementById('auditDetailModal').classList.add('show');
        // 切换弹窗标题，并显示 MD 导出按钮
        document.querySelector('#auditDetailModal h3 span').innerHTML = '<i class="fas fa-history"></i> 会话处理时间线';
        document.getElementById('linkTimelineExportMdBtn').style.display = '';
    } catch (err) {
        toast('加载时间线失败: ' + err.message, 'error');
    }
}

function linkTimelineHtml(data) {
    const linkid = data.linkid || '-';
    const tasks = data.tasks || [];
    let html = '<div class="audit-info-bar" style="flex-shrink:0;">' +
        '<div class="audit-info-row"><span class="audit-info-label">Link ID:</span> <span class="audit-info-title">' + escHtml(linkid) + '</span></div>' +
        '<div class="audit-info-row"><span class="audit-info-label">处理次数:</span> ' + tasks.length + '</div>' +
        '</div>';
    html += '<div class="audit-timeline-scroll" style="flex:1;min-height:0;">';
    tasks.forEach((t, ti) => {
        // 从 events 中提取 Agent 输出详情（buildOutputOnlyEvents 只返回这一条）
        const outputEv = (t.events || []).find(e => e.type === 'output');
        const hasOutput = outputEv && outputEv.detail;
        html += '<div class="audit-task-group" style="border:1px solid #e0e3e8;border-radius:10px;margin-bottom:16px;overflow:hidden;">';
        html += '<div class="audit-task-group-head link-timeline-head" style="display:flex;flex-wrap:wrap;align-items:center;gap:12px;padding:10px 16px;background:#fafbfc;border-bottom:1px solid #edf2f7;font-size:0.85rem;' + (hasOutput ? 'cursor:pointer;' : '') + '"' + (hasOutput ? ' onclick="toggleTimelineDetail(this)"' : '') + '>' +
            '<strong><i class="fas fa-arrow-right" style="color:#4b6cb7;"></i> ' + (ti + 1) + '.</strong>' +
            '<span style="font-family:monospace;font-size:0.78rem;color:#888;">' + escHtml(fmtTs(t.finished_at)) + '</span>' +
            '<span>' + escHtml(statusText(t.status)) + '</span>' +
            '<span style="font-family:monospace;font-size:0.78rem;color:#888;">Task ID: ' + escHtml(t.task_id) + '</span>' +
            (hasOutput ? '<i class="fas fa-chevron-right timeline-toggle" style="margin-left:auto;color:#999;font-size:0.75rem;"></i>' : '') +
            '</div>';
        if (hasOutput) {
            html += '<pre class="timeline-detail term-box" style="display:none;margin:12px 16px;padding:10px 12px;background:#2d2d2d;color:#f8f8f2;border-radius:6px;font-size:0.8rem;font-family:\'SF Mono\',\'Consolas\',monospace;white-space:pre-wrap;word-break:break-all;">' + escHtml(outputEv.detail) + '</pre>';
        }
        html += '</div>';
    });
    html += '</div>';
    return html;
}

function exportLinkTimeline(fmt) {
    const data = _linkTimelineData;
    if (!data) return toast('无数据', 'error');
    const linkid = data.linkid || 'export';
    const f = fmt || 'html';
    fetch(API + '/audit/link/' + encodeURIComponent(linkid) + '/timeline?format=' + f, { cache: 'no-store' })
        .then(r => r.text())
        .then(content => {
            const mime = f === 'md' ? 'text/markdown;charset=utf-8' : 'text/html;charset=utf-8';
            const blob = new Blob([content], { type: mime });
            const a = document.createElement('a');
            a.href = URL.createObjectURL(blob);
            a.download = linkid + '_timeline.' + (f === 'md' ? 'md' : 'html');
            a.click();
            URL.revokeObjectURL(a.href);
            toast('已导出');
        })
        .catch(err => toast('导出失败: ' + err.message));
}

// ---- 会话续聊（debug 用，终端风格）----
let _chatEs = null;
let _chatSessionId = '';
let _chatCount = 0;      // 已渲染历史消息数

// 终端追加（统一走 innerHTML + escHtml，颜色用 span）
function chatAppend(html) {
    const term = document.getElementById('chatTerminal');
    term.innerHTML += html;
    term.scrollTop = term.scrollHeight;
}

function chatSet(html) {
    const term = document.getElementById('chatTerminal');
    term.innerHTML = html;
    term.scrollTop = term.scrollHeight;
}

async function openChat(sessionId, linkid) {
    _chatSessionId = sessionId;
    _chatCount = 0;
    document.getElementById('chatModalTitle').innerHTML = '<i class="fas fa-terminal"></i> 会话终端';
    document.getElementById('chatStatus').textContent = linkid || '-';
    document.getElementById('chatInput').value = '';
    document.getElementById('chatModal').classList.add('show');
    document.getElementById('chatInput').focus();

    chatSet('<span style="color:#6a9955;"># 加载历史消息...</span>');

    try {
        const res = await fetch(API + '/sessions/' + encodeURIComponent(sessionId) + '/messages');
        const json = await res.json();
        const data = json.data || {};
        const messages = Array.isArray(data.messages) ? data.messages : [];
        _chatCount = messages.length;
        const { output } = formatSessionMessages(messages, 0);
        chatSet('<span style="color:#6a9955;"># 共 ' + messages.length + ' 条消息</span>\n\n' + escHtml(output || '(空会话)'));
    } catch (e) {
        chatSet('<span style="color:#f44747;"># 加载失败: ' + escHtml(e.message) + '</span>');
    }
}

async function newChat() {
    const msg = prompt('请输入第一条消息：', '你好，请帮我分析现有业务背景知识。');
    if (!msg || !msg.trim()) return;

    _chatSessionId = '';
    _chatCount = 0;
    document.getElementById('chatModalTitle').innerHTML = '<i class="fas fa-terminal"></i> 新建聊天';
    document.getElementById('chatStatus').innerHTML = '<span style="color:#4ec9b0;">● 创建中...</span>';
    document.getElementById('chatInput').value = '';
    document.getElementById('chatModal').classList.add('show');
    document.getElementById('chatInput').focus();

    chatSet('<span style="color:#6a9955;"># 创建聊天上下文，首次发送：</span>\n' + escHtml(msg) + '\n');

    const status = document.getElementById('chatStatus');
    status.innerHTML = '<span style="color:#4ec9b0;">● thinking...</span>';

    try {
        const r = await fetch(API + '/chat/new', {
            method: 'POST',
            headers: { 'Content-Type': 'application/json' },
            body: JSON.stringify({ message: msg }),
        });
        if (!r.ok) {
            const j = await r.json().catch(() => ({}));
            throw new Error(j.message || r.statusText);
        }

        const reader = r.body.getReader();
        const decoder = new TextDecoder();
        let buffer = '';

        while (true) {
            const { done, value } = await reader.read();
            if (done) break;
            buffer += decoder.decode(value, { stream: true });
            const lines = buffer.split('\n');
            buffer = lines.pop() || '';

            for (const line of lines) {
                if (!line.startsWith('data: ')) continue;
                try {
                    const m = JSON.parse(line.slice(6));
                    const sid = m.session_id || (m.type === 'end' ? m.session_id : '');
                    if (sid && !_chatSessionId) {
                        _chatSessionId = sid;
                        document.getElementById('chatModalTitle').innerHTML = '<i class="fas fa-terminal"></i> 聊天 ' + escHtml(sid.substring(0,8));
                    }
                    if (m.type === 'end') {
                        if (m.session_id) _chatSessionId = m.session_id;
                        continue;
                    }
                    if (m.type === 'error') {
                        chatAppend('\n<span style="color:#f44747;">[错误]</span> ' + escHtml(m.message || '') + '\n');
                        continue;
                    }
                    if (m.type === 'user' || m.type === 'assistant') {
                        const { output } = formatSessionMessages([m], _chatCount);
                        chatAppend(escHtml(output));
                        _chatCount++;
                    }
                } catch { /* skip malformed */ }
            }
        }
        status.innerHTML = '<span style="color:#6a9955;">✓ done</span>';
    } catch (e) {
        chatAppend('\n<span style="color:#f44747;">[错误]</span> ' + escHtml(e.message) + '\n');
        status.innerHTML = '<span style="color:#f44747;">✗ ' + escHtml(e.message) + '</span>';
    }
    document.getElementById('chatInput').disabled = false;
    document.getElementById('chatInput').focus();
}

function closeChatModal() {
    if (_chatEs) { _chatEs.close(); _chatEs = null; }
    _chatSessionId = '';
    _chatCount = 0;
    document.getElementById('chatModal').classList.remove('show');
}

async function sendChatMessage() {
    const input = document.getElementById('chatInput');
    const msg = input.value.trim();
    if (!msg || !_chatSessionId) return;
    input.value = '';
    input.disabled = true;

    const status = document.getElementById('chatStatus');

    // 终端追加用户消息
    const ts = fmtTimelineTs(new Date().toISOString());
    chatAppend('\n[' + ts + '] <span style="color:#4ec9b0;">[你]</span>\n' + escHtml(msg) + '\n');
    status.innerHTML = '<span style="color:#4ec9b0;">● thinking...</span>';

    try {
        const r = await fetch('/admin/sessions/' + encodeURIComponent(_chatSessionId) + '/chat', {
            method: 'POST',
            headers: { 'Content-Type': 'application/json' },
            body: JSON.stringify({ message: msg }),
        });
        if (!r.ok) {
            const j = await r.json().catch(() => ({}));
            throw new Error(j.message || r.statusText);
        }

        // 收 SSE 流，复用 formatSessionMessages 保持渲染一致
        const reader = r.body.getReader();
        const decoder = new TextDecoder();
        let buffer = '';

        while (true) {
            const { done, value } = await reader.read();
            if (done) break;
            buffer += decoder.decode(value, { stream: true });
            const lines = buffer.split('\n');
            buffer = lines.pop() || '';

            for (const line of lines) {
                if (!line.startsWith('data: ')) continue;
                try {
                    const m = JSON.parse(line.slice(6));
                    if (m.type === 'end') continue;
                    if (m.type === 'error') {
                        chatAppend('\n<span style="color:#f44747;">[错误]</span> ' + escHtml(m.message || '') + '\n');
                        continue;
                    }
                    if (m.type === 'user' || m.type === 'assistant') {
                        const { output } = formatSessionMessages([m], _chatCount);
                        chatAppend(escHtml(output));
                        _chatCount++;
                    }
                } catch { /* skip malformed */ }
            }
        }
        status.innerHTML = '<span style="color:#6a9955;">✓ done</span>';
    } catch (e) {
        chatAppend('\n<span style="color:#f44747;">[错误]</span> ' + escHtml(e.message) + '\n');
        status.innerHTML = '<span style="color:#f44747;">✗ ' + escHtml(e.message) + '</span>';
    } finally {
        input.disabled = false;
        input.focus();
    }
}

// ---- 会话记录实时推送（SSE）----
let _streamEs = null;         // EventSource 实例
let _streamSessionId = null;
let _streamCount = 0;         // 已渲染消息条数
let _streamMessages = [];     // 原始消息数组，供导出使用

function formatSessionMessages(messages, startSeq) {
    let output = '';
    let seq = startSeq;
    for (const msg of messages) {
        seq++;
        const ts = msg.message?.timestamp || msg.timestamp || '';
        const tsStr = ts ? fmtTimelineTs(ts) : '';
        if (msg.type === 'user') {
            output += '\n' + '='.repeat(60) + '\n[' + seq + '] ' + tsStr + ' [用户]\n';
            const c = msg.message?.content;
            if (typeof c === 'string') {
                output += c + '\n';
            } else if (Array.isArray(c)) {
                for (const b of c) {
                    if (b.type === 'text' && b.text) {
                        output += b.text + '\n';
                    } else if (b.type === 'tool_result') {
                        output += '┌─ [工具返回]';
                        if (b.tool_use_id) output += '  (' + b.tool_use_id + ')';
                        output += '\n';
                        if (b.content) {
                            if (typeof b.content === 'string') {
                                output += '│ ' + b.content.replace(/\n/g, '\n│ ') + '\n';
                            } else if (Array.isArray(b.content)) {
                                for (const cb of b.content) {
                                    if (cb.type === 'text' && cb.text) output += '│ ' + cb.text.replace(/\n/g, '\n│ ') + '\n';
                                }
                            }
                        }
                        output += '└─\n';
                    }
                }
            }
        } else if (msg.type === 'assistant') {
            output += '\n' + '-'.repeat(60) + '\n[' + seq + '] ' + tsStr + ' [助手]\n';
            const c = msg.message?.content;
            if (typeof c === 'string') {
                output += c + '\n';
            } else if (Array.isArray(c)) {
                for (const b of c) {
                    if (b.type === 'text' && b.text) {
                        output += b.text + '\n';
                    } else if (b.type === 'tool_use') {
                        output += '┌─ >> 工具调用: ' + (b.name || '?');
                        if (b.id) output += '  (' + b.id + ')';
                        output += '\n';
                        if (b.input) {
                            output += '│ ' + JSON.stringify(b.input, null, 2).replace(/\n/g, '\n│ ') + '\n';
                        }
                        output += '└─\n';
                    } else if (b.type === 'thinking' && b.thinking) {
                        output += '┌─ 🤔 思考:\n';
                        output += '│ ' + b.thinking.replace(/\n/g, '\n│ ') + '\n';
                        output += '└─\n';
                    } else if (b.type === 'redacted_thinking') {
                        output += '┌─ 🤔 思考 (已过滤): 内容不可见\n└─\n';
                    }
                }
            }
        }
    }
    return { output, endSeq: seq };
}

function mdCodeBlock(text, lang) {
    // 动态围栏：外层反引号数比内容里最长的连续反引号串多 1，避免内容中的 ``` 提前闭合
    let maxRun = 0, run = 0;
    for (const ch of text) {
        if (ch === '`') { run++; if (run > maxRun) maxRun = run; }
        else run = 0;
    }
    const fence = '`'.repeat(Math.max(3, maxRun + 1));
    return fence + (lang || '') + '\n' + text + '\n' + fence + '\n\n';
}

// 将消息 content（string 或 block 数组）渲染为 markdown 片段（text/tool_use/tool_result/thinking）
function mdFromContent(c) {
    let out = '';
    if (typeof c === 'string') {
        out += mdCodeBlock(c);
    } else if (Array.isArray(c)) {
        for (const b of c) {
            if (b.type === 'text' && b.text) {
                out += mdCodeBlock(b.text);
            } else if (b.type === 'tool_use') {
                out += '> >> 工具调用: ' + (b.name || '?');
                if (b.id) out += '  (' + b.id + ')';
                out += '\n>\n';
                if (b.input) {
                    out += mdCodeBlock(JSON.stringify(b.input, null, 2), 'json');
                }
            } else if (b.type === 'tool_result') {
                out += '> [工具返回]';
                if (b.tool_use_id) out += '  (' + b.tool_use_id + ')';
                out += '\n>\n';
                let toolText = '';
                if (typeof b.content === 'string') {
                    toolText = b.content;
                } else if (Array.isArray(b.content)) {
                    for (const cb of b.content) {
                        if (cb.type === 'text' && cb.text) toolText += cb.text;
                    }
                }
                if (toolText) {
                    out += mdCodeBlock(toolText);
                } else {
                    out += '\n';
                }
            } else if (b.type === 'thinking' && b.thinking) {
                out += '> 🤔 思考:\n>\n';
                out += mdCodeBlock(b.thinking);
            } else if (b.type === 'redacted_thinking') {
                out += '> 🤔 思考 (已过滤): 内容不可见\n\n';
            }
        }
    }
    return out;
}

function formatSessionMessagesMD(messages, sessionId) {
    let md = '# 会话记录 ' + sessionId + '\n\n';
    let seq = 0;
    for (const msg of messages) {
        // 与界面显示保持一致：只导出 user / assistant，过滤 system 等内部消息
        if (msg.type !== 'user' && msg.type !== 'assistant') continue;
        seq++;
        const ts = msg.message?.timestamp || msg.timestamp || '';
        const tsStr = ts ? fmtTimelineTs(ts) : '';
        const roleLabel = msg.type === 'user' ? '用户' : '助手';
        md += '## [' + seq + '] ' + tsStr + ' [' + roleLabel + ']\n\n';
        md += mdFromContent(msg.message?.content);
    }
    return md;
}

function exportStreamMD() {
    if (!_streamMessages || _streamMessages.length === 0) {
        return toast('没有可导出的消息', 'error');
    }
    const sessionId = _streamSessionId || 'session';
    // 文件名只用前 8 位，避免过长
    const shortId = sessionId.length > 8 ? sessionId.substring(0, 8) : sessionId;
    const hostname = window.location.hostname || 'localhost';
    const filename = 'session_' + shortId + '_' + hostname + '.md';
    const md = formatSessionMessagesMD(_streamMessages, sessionId);
    const blob = new Blob([md], { type: 'text/markdown;charset=utf-8' });
    const url = URL.createObjectURL(blob);
    const a = document.createElement('a');
    a.href = url;
    a.download = filename;
    document.body.appendChild(a);
    a.click();
    document.body.removeChild(a);
    URL.revokeObjectURL(url);
    toast('已导出: ' + filename, 'success');
}

async function viewSession(sessionId, taskId, taskStatus) {
    if (!sessionId) return toast('该任务无关联 Session', 'error');

    // 关闭上一次的 SSE 连接
    if (_streamEs) { _streamEs.close(); _streamEs = null; }
    _streamSessionId = sessionId;
    _streamCount = 0;

    document.getElementById('streamModalTitle').innerHTML = '<i class="fas fa-comments"></i> 会话记录 <span style="font-weight:400;font-size:0.8rem;color:#888;">' + escHtml(sessionId) + '</span>';
    document.getElementById('streamStatus').innerHTML = '<span style="color:#4b6cb7;">加载中...</span>';

    const container = document.getElementById('streamMessages');
    container.textContent = '加载中...';
    document.getElementById('streamModal').classList.add('show');

    const active = ['pending', 'processing'].includes(taskStatus);

    if (!active) {
        // 任务已结束：一次性拉取完整历史
        try {
            const res = await fetch(API + '/sessions/' + encodeURIComponent(sessionId) + '/messages');
            const json = await res.json();
            const data = json.data || {};
            const messages = Array.isArray(data.messages) ? data.messages : [];
            _streamMessages = messages;
            const { output } = formatSessionMessages(messages, 0);
            container.textContent = output || '(空会话)';
            _streamCount = messages.length;
            document.getElementById('streamStatus').innerHTML = '<span style="color:#4b6cb7;">共 ' + messages.length + ' 条消息</span>';
        } catch (err) {
            container.textContent = '读取会话记录失败: ' + err.message;
        }
        return;
    }

    // 任务处理中：订阅 SSE，实时接收快照 + 增量消息
    const es = new EventSource(API + '/sessions/' + encodeURIComponent(sessionId) + '/stream');
    _streamEs = es;

    es.onmessage = (e) => {
        let msg;
        try { msg = JSON.parse(e.data); } catch { return; }

        // 快照：全量历史
        if (msg.type === 'snapshot') {
            const messages = Array.isArray(msg.messages) ? msg.messages : [];
            _streamMessages = messages;
            const { output } = formatSessionMessages(messages, 0);
            container.textContent = output || '(空会话)';
            _streamCount = messages.length;
            document.getElementById('streamStatus').innerHTML = '<span style="color:#4b6cb7;">共 ' + messages.length + ' 条消息</span>';
            container.scrollTop = container.scrollHeight;
        } else if (msg.type === 'error') {
            container.textContent = '读取会话记录失败: ' + (msg.message || '');
        } else if (msg.type === 'end') {
            // 任务结束，直接用局部引用关闭连接（防止 onerror 竞态导致 _streamEs 已被置 null）
            es.close();
            _streamEs = null;
        } else {
            // 增量消息：全部存储供导出，仅 user/assistant 更新显示和计数
            _streamMessages.push(msg);
            if (msg.type === 'user' || msg.type === 'assistant') {
                const { output } = formatSessionMessages([msg], _streamCount);
                container.textContent += output;
                _streamCount++;
                document.getElementById('streamStatus').innerHTML = '<span style="color:#4b6cb7;">共 ' + _streamCount + ' 条消息</span>';
            }
            container.scrollTop = container.scrollHeight;
        }
    };

    es.onerror = () => {
        // SSE 连接错误（如任务已结束导致服务端关闭连接），保持已显示内容
        if (_streamEs === es) {
            _streamEs = null;
        }
    };
}

function toggleRowDetail(rid) {
    var el = document.getElementById(rid);
    if (el) el.style.display = el.style.display === 'none' ? '' : 'none';
}

function pagerHtml(page, totalPages, fnName, mode) {
    const modeArg = (mode === undefined) ? '' : (mode + ',');
    return '<span style="color:#888;font-size:0.85rem;">第 ' + page + ' / ' + totalPages + ' 页</span>' +
        '<button class="cfg-btn-sm" onclick="' + fnName + '(' + modeArg + (page - 1) + ')"' + (page <= 1 ? ' disabled' : '') + '><i class="fas fa-chevron-left"></i> 上一页</button>' +
        '<button class="cfg-btn-sm" onclick="' + fnName + '(' + modeArg + (page + 1) + ')"' + (page >= totalPages ? ' disabled' : '') + '>下一页 <i class="fas fa-chevron-right"></i></button>';
}

let _auditDetailData = null;  // 当前查看的详情数据，供导出使用

async function viewAuditDetail(taskId) {
    try {
        const res = await fetch(API + '/audit/' + encodeURIComponent(taskId));
        const json = await res.json();
        const t = json.data;
        if (!t) return toast('未找到', 'error');
        _auditDetailData = t;
        _linkTimelineData = null;
        document.getElementById('auditDetailContent').innerHTML = auditTimelineHtml(t);
        document.getElementById('auditDetailModal').classList.add('show');
        document.querySelector('#auditDetailModal h3 span').innerHTML = '<i class="fas fa-history"></i> 任务执行时间线';
        document.getElementById('linkTimelineExportMdBtn').style.display = 'none';
    } catch (err) { toast('加载详情失败: ' + err.message, 'error'); }
}

function auditTimelineHtml(t) {
    const events = buildAuditEvents(t);
    const title = t.title || '-';
    const startStr = fmtTs(t.created_at);
    const endStr = t.finished_at ? fmtTs(t.finished_at) : '处理中';
    // 顶部信息条（固定不随滚动）
    let html = '<div class="audit-info-bar" style="flex-shrink:0;">' +
        '<div class="audit-info-row"><span class="audit-info-label">标题:</span> <span class="audit-info-title">' + escHtml(title) + '</span></div>' +
        '<div class="audit-info-row"><span class="audit-info-label">执行周期:</span> ' + escHtml(startStr) + ' ~ ' + escHtml(endStr) + '</div>' +
        '<div class="audit-info-row"><span class="audit-info-label">Task ID:</span> ' + escHtml(t.task_id) + ' <span class="audit-info-label" style="margin-left:16px;">Link ID:</span> ' + escHtml(t.linkid || '-') + '</div>' +
        '</div>';
    // 时间线 — 可滚动
    html += '<div class="audit-timeline-scroll" style="flex:1;min-height:0;">';
    html += '<div class="audit-timeline">';
    let step = 0;
    for (const ev of events) {
        step++;
        const icon = ev.type === 'tool' ? 'fa-wrench'
            : ev.type === 'input' ? 'fa-inbox'
            : ev.type === 'output' ? 'fa-arrow-right'
            : ev.type === 'done' ? 'fa-check-circle'
            : ev.type === 'error' ? 'fa-times-circle'
            : ev.type === 'create' ? 'fa-plus-circle'
            : ev.type === 'prompt' ? 'fa-file-code'
            : 'fa-circle';
        const cls = ev.type === 'error' ? 'error'
            : ev.type === 'done' ? 'done'
            : 'info';
        html += '<div class="timeline-item ' + cls + '">';
        html += '<div class="timeline-dot"><i class="fas ' + icon + '"></i></div>';
        html += '<div class="timeline-body">';
        html += '<div class="timeline-header" onclick="toggleTimelineDetail(this)" style="cursor:pointer;">';
        if (ev.time) html += '<span class="timeline-time">' + fmtTimelineTs(ev.time) + '</span>';
        html += '<strong>' + step + '. ' + escHtml(ev.title) + '</strong>';
        html += '<i class="fas fa-chevron-right timeline-toggle" style="margin-left:auto;color:#999;font-size:0.75rem;"></i></div>';
        if (ev.detail) {
            html += '<pre class="timeline-detail term-box" style="display:none;">' + escHtml(ev.detail) + '</pre>';
        }
        html += '</div></div>';
    }
    html += '</div>';
    html += '</div>';  // close audit-timeline-scroll
    return html;
}

function buildAuditEvents(t) {
    const events = [];
    // 1. 任务创建
    events.push({ time: t.created_at, type: 'create', title: '任务创建', detail: '访问路径: ' + (t.path || '-') });
    // 2. 收到请求数据
    if (t.request_body) {
        events.push({ time: t.created_at, type: 'input', title: '收到请求数据', detail: jsonFmt(t.request_body) });
    }
    // 3. 返回同步响应
    if (t.request_response) {
        events.push({ time: t.created_at, type: 'output', title: '返回同步响应', detail: jsonFmt(t.request_response) });
    }
    // 4. 渲染提示词
    if (t.prompt) {
        events.push({ time: t.created_at, type: 'prompt', title: '渲染提示词', detail: t.prompt });
    }
    // 5. Agent 最终输出
    if (t.sdk_output) {
        events.push({ time: t.finished_at, type: 'output', title: 'Agent 输出结果', detail: t.sdk_output });
    }
    // 6. 结果回调（从 SDK trace 中提取 Bash curl 记录）
    const cbEvent = tryExtractCallbackFromTrace(t.sdk_trace, t.finished_at);
    if (cbEvent) events.push(cbEvent);
    // 7. 完成 / 失败
    events.push({
        time: t.finished_at,
        type: t.status === 'completed' ? 'done' : (t.status === 'failed' ? 'error' : 'info'),
        title: statusText(t.status),
        detail: t.error_message || ''
    });
    return events;
}

function tryExtractCallbackFromTrace(sdkTrace, fallbackTime) {
    if (!sdkTrace) return null;
    let messages;
    try { messages = JSON.parse(sdkTrace); } catch { return null; }
    if (!Array.isArray(messages) || messages.length === 0) return null;

    // Step 1: Find actual callback Bash commands (those using /tmp/callback_payload)
    // and extract the request body from the heredoc.
    // Key insight: the prompt tells the agent to use "/tmp/callback_payload" —
    // this is the reliable marker.  Do NOT match every command that mentions
    // "callback" (e.g. "getent hosts callback.test.me" is a DNS probe, not a callback).
    const callbackMap = new Map();
    for (const msg of messages) {
        if (msg.type !== 'assistant') continue;
        for (const block of (msg.message?.content || [])) {
            if (block.type !== 'tool_use' || block.name !== 'Bash') continue;
            const cmd = typeof block.input?.command === 'string' ? block.input.command : '';
            if (!cmd.includes('/tmp/callback_payload')) continue;
            if (!block.id) continue;
            callbackMap.set(block.id, { payload: extractCallbackPayload(cmd), response: '' });
        }
    }
    if (callbackMap.size === 0) return null;

    // Step 2: Collect the tool_result (response) for each callback command
    for (const msg of messages) {
        if (msg.type !== 'user') continue;
        for (const block of (msg.message?.content || [])) {
            if (block.type !== 'tool_result') continue;
            if (!block.tool_use_id || !callbackMap.has(block.tool_use_id)) continue;
            const raw = block.content;
            const text = typeof raw === 'string'
                ? raw
                : Array.isArray(raw)
                    ? raw.map(c => (typeof c.text === 'string' ? c.text : JSON.stringify(c))).join('')
                    : '';
            callbackMap.get(block.tool_use_id).response = text.trim();
        }
    }

    const entries = Array.from(callbackMap.entries());
    const allOk = entries.every(([, e]) => {
        const resp = e.response;
        return !resp.includes('curl: (') && !resp.includes('command failed') && !resp.includes('Error');
    });

    // Build detail: for each callback, show the request body first, then the response
    const parts = entries.map(([, e], i) => {
        const prefix = entries.length > 1 ? '[回调 ' + (i + 1) + ']\n' : '';
        const payloadBlock = e.payload ? '请求体:\n' + e.payload : '(无法提取请求体)';
        const responseBlock = '响应:\n' + (e.response || '(无响应)');
        return prefix + payloadBlock + '\n\n' + responseBlock;
    });
    const detail = parts.join('\n\n---\n\n');

    return {
        time: fallbackTime,
        type: allOk ? 'done' : 'error',
        title: allOk ? '回调成功' : '回调失败',
        detail: detail
    };
}

function extractCallbackPayload(cmd) {
    // Match: cat > /tmp/callback_payload.json << 'PAYLOAD_EOF'  (or "PAYLOAD_EOF" or PAYLOAD_EOF)
    //        <content>
    //        PAYLOAD_EOF
    const m = cmd.match(/<<\s*['"]?PAYLOAD_EOF['"]?\s*\n([\s\S]*?)\nPAYLOAD_EOF/);
    return (m && m[1]) ? m[1].trim() : '';
}

function exportAuditMd() {
    // 会话处理时间线模式：复用 exportLinkTimeline 导出
    if (_linkTimelineData) {
        return exportLinkTimeline('html');
    }
    const t = _auditDetailData;
    if (!t) return toast('无数据', 'error');
    const linkid = t.linkid || t.task_id?.substring(0, 8) || 'export';

    // 直接请求后端渲染的 HTML 页面，保持与 API 一致
    fetch('/api/v1/task/log/' + encodeURIComponent(t.task_id) + '?format=html')
        .then(r => r.text())
        .then(html => {
            const blob = new Blob([html], { type: 'text/html;charset=utf-8' });
            const a = document.createElement('a');
            a.href = URL.createObjectURL(blob);
            a.download = linkid + '.html';
            a.click();
            URL.revokeObjectURL(a.href);
            toast('已导出');
        })
        .catch(err => toast('导出失败: ' + err.message));
}
