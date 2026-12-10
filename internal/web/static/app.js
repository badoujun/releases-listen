(() => {
  const STATUS = {
    queued: '排队中',
    downloading: '下载中',
    verifying: '校验中',
    done: '完成',
    failed: '失败',
    available: '待下载',
  };

  async function api(method, url, body) {
    const opts = { method, headers: {} };
    if (body !== undefined) {
      opts.headers['Content-Type'] = 'application/json';
      opts.body = JSON.stringify(body);
    }
    const resp = await fetch(url, opts);
    let data = {};
    try { data = await resp.json(); } catch (_) { /* not JSON */ }
    if (!resp.ok) {
      throw new Error(data.error || `HTTP ${resp.status}`);
    }
    return data;
  }

  function toast(message, isError = false) {
    const el = document.createElement('div');
    el.className = 'toast ' + (isError ? 'err' : 'ok');
    el.textContent = message;
    document.body.appendChild(el);
    requestAnimationFrame(() => el.classList.add('show'));
    setTimeout(() => {
      el.classList.remove('show');
      setTimeout(() => el.remove(), 250);
    }, 4200);
  }

  function fmtBytes(n) {
    n = Number(n) || 0;
    if (n < 1024) return n + ' B';
    const units = ['KB', 'MB', 'GB', 'TB'];
    let i = -1;
    do { n /= 1024; i++; } while (n >= 1024 && i < units.length - 1);
    return n.toFixed(1) + ' ' + units[i];
  }

  function el(tag, className, text) {
    const node = document.createElement(tag);
    if (className) node.className = className;
    if (text !== undefined) node.textContent = text;
    return node;
  }

  let releaseAssets = null;
  let releaseMeta = null;
  const ASSET_FILTER_KEY = 'releases-listen.assetFilters';

  function assetFilterInputs() {
    return Array.from(document.querySelectorAll('#asset-filters input[data-ext]'));
  }

  function hiddenAssetSuffixes() {
    return assetFilterInputs()
      .filter((input) => input.checked)
      .map((input) => input.dataset.ext.toLowerCase());
  }

  function loadAssetFilters() {
    let saved = {};
    try { saved = JSON.parse(localStorage.getItem(ASSET_FILTER_KEY) || '{}'); } catch (_) { /* ignore */ }
    assetFilterInputs().forEach((input) => {
      if (typeof saved[input.dataset.ext] === 'boolean') input.checked = saved[input.dataset.ext];
    });
  }

  function saveAssetFilters() {
    const state = {};
    assetFilterInputs().forEach((input) => { state[input.dataset.ext] = input.checked; });
    try { localStorage.setItem(ASSET_FILTER_KEY, JSON.stringify(state)); } catch (_) { /* ignore */ }
  }

  function renderRelease() {
    const box = document.getElementById('release-box');
    if (!box || !releaseMeta) return;
    const suffixes = hiddenAssetSuffixes();
    const assets = releaseAssets || [];
    const visible = assets.filter((asset) => {
      const name = asset.name.toLowerCase();
      return !suffixes.some((suffix) => name.endsWith(suffix));
    });

    const frag = document.createDocumentFragment();
    const head = el('p', 'hint');
    head.textContent = `最新版本 ${releaseMeta.tag}` +
      (releaseMeta.published ? ` · 发布于 ${releaseMeta.published}` : '') +
      ` · 共 ${assets.length} 个资产` +
      (visible.length !== assets.length ? `，已隐藏 ${assets.length - visible.length} 个` : '');
    frag.appendChild(head);

    if (!visible.length) {
      frag.appendChild(el('p', 'empty', assets.length ? '当前过滤条件下没有资产。' : '该版本没有资产。'));
      box.replaceChildren(frag);
      return;
    }

    const table = el('table');
    table.innerHTML = '<thead><tr><th>资产</th><th>大小</th><th>sha256</th><th>命中规则</th><th></th></tr></thead>';
    const tbody = el('tbody');
    for (const asset of visible) {
      const tr = el('tr');

      const nameTd = el('td', 'asset');
      nameTd.appendChild(el('code', null, asset.name));
      tr.appendChild(nameTd);

      tr.appendChild(el('td', null, fmtBytes(asset.size)));

      const digest = asset.digest ? asset.digest.replace('sha256:', '') : '';
      tr.appendChild(el('td', 'mono', digest ? digest.slice(0, 12) + '…' : '—'));

      const matchTd = el('td');
      if (asset.matched && asset.matched.length) {
        for (const label of asset.matched) {
          matchTd.appendChild(el('span', 'badge ok', label));
          matchTd.appendChild(document.createTextNode(' '));
        }
      } else {
        matchTd.appendChild(el('span', 'badge muted', '未命中'));
      }
      tr.appendChild(matchTd);

      const actionTd = el('td');
      const use = el('button', 'btn small', '用作规则');
      use.type = 'button';
      use.addEventListener('click', () => {
        const pattern = document.getElementById('rule-pattern');
        if (!pattern) return;
        pattern.value = asset.name;
        pattern.scrollIntoView({ block: 'center', behavior: 'smooth' });
        pattern.focus();
        pattern.select();
      });
      actionTd.appendChild(use);
      tr.appendChild(actionTd);

      tbody.appendChild(tr);
    }
    table.appendChild(tbody);
    frag.appendChild(table);
    box.replaceChildren(frag);
  }

  async function loadRelease(button) {
    const box = document.getElementById('release-box');
    if (!box) return;
    box.replaceChildren(el('p', 'hint', '加载中…'));
    button.disabled = true;
    try {
      const data = await api('GET', `/api/repos/${button.dataset.repo}/release`);
      releaseMeta = data;
      releaseAssets = data.assets || [];
      renderRelease();
    } catch (err) {
      releaseMeta = null;
      releaseAssets = null;
      box.replaceChildren(el('p', 'alert err', err.message));
    } finally {
      button.disabled = false;
    }
  }

  async function startDownload(button) {
    button.disabled = true;
    try {
      const res = await api('POST', `/api/downloads/${button.dataset.start}/start`);
      toast(res.message || '已加入队列');
      setTimeout(() => location.reload(), 600);
    } catch (err) {
      toast(err.message, true);
      button.disabled = false;
    }
  }

  document.addEventListener('submit', (event) => {
    const form = event.target.closest('form[data-confirm]');
    if (form && !window.confirm(form.dataset.confirm)) {
      event.preventDefault();
    }
  });

  document.addEventListener('submit', async (event) => {
    const form = event.target.closest('#rule-form, form[data-delete-rule]');
    if (!form || event.defaultPrevented) return;
    event.preventDefault();
    const isAdd = form.id === 'rule-form';
    const url = isAdd
      ? `/api/repos/${form.dataset.repo}/rules`
      : `/api/rules/${form.dataset.deleteRule}/delete`;
    const button = form.querySelector('button[type="submit"]');
    if (button) button.disabled = true;
    try {
      const resp = await fetch(url, {
        method: 'POST',
        body: isAdd ? new FormData(form) : undefined,
      });
      const text = await resp.text();
      if (!resp.ok) {
        let message = text;
        try { message = JSON.parse(text).error || text; } catch (_) { /* plain text */ }
        throw new Error(message);
      }
      const rulesBox = document.getElementById('rules-box');
      if (rulesBox) rulesBox.innerHTML = text;
      if (isAdd) {
        form.querySelectorAll('input[name="label"], input[name="pattern"]').forEach((input) => {
          input.value = '';
        });
        toast('规则已添加，下次检查生效');
      } else {
        toast('规则已删除');
      }
    } catch (err) {
      toast(err.message || '操作失败', true);
    } finally {
      if (button) button.disabled = false;
    }
  });

  document.addEventListener('click', (event) => {
    const check = event.target.closest('[data-check]');
    if (check) {
      check.disabled = true;
      api('POST', `/api/repos/${check.dataset.check}/check`)
        .then((res) => {
          toast(res.message || '检查完成', res.status === 'error');
          setTimeout(() => location.reload(), 700);
        })
        .catch((err) => {
          toast(err.message, true);
          check.disabled = false;
        });
      return;
    }

    const pause = event.target.closest('[data-pause]');
    if (pause) {
      pause.disabled = true;
      api('POST', `/api/downloads/${pause.dataset.pause}/pause`)
        .then((res) => {
          toast(res.message || '已暂停');
          setTimeout(() => location.reload(), 500);
        })
        .catch((err) => {
          toast(err.message, true);
          pause.disabled = false;
        });
      return;
    }

    const del = event.target.closest('[data-delete]');
    if (del) {
      if (!window.confirm('删除该下载记录和本地文件？未完成的断点也会删除。')) return;
      del.disabled = true;
      api('POST', `/api/downloads/${del.dataset.delete}/delete`)
        .then((res) => {
          toast(res.message || '已删除');
          setTimeout(() => location.reload(), 500);
        })
        .catch((err) => {
          toast(err.message, true);
          del.disabled = false;
        });
      return;
    }

    const start = event.target.closest('[data-start]');
    if (start) {
      startDownload(start);
      return;
    }

    const reveal = event.target.closest('[data-reveal]');
    if (reveal) {
      api('POST', `/api/downloads/${reveal.dataset.reveal}/reveal`)
        .then(() => toast('已调用文件管理器打开目录'))
        .catch((err) => toast(err.message, true));
      return;
    }

    const upload = event.target.closest('[data-upload]');
    if (upload) {
      upload.disabled = true;
      api('POST', `/api/downloads/${upload.dataset.upload}/upload`)
        .then((res) => {
          toast(res.message || '已开始上传');
          setTimeout(() => location.reload(), 700);
        })
        .catch((err) => {
          toast(err.message, true);
          upload.disabled = false;
        });
      return;
    }

    const syncUpload = event.target.closest('[data-sync-upload]');
    if (syncUpload) {
      syncUpload.disabled = true;
      api('POST', `/api/repos/${syncUpload.dataset.syncUpload}/upload`)
        .then((res) => {
          toast(res.message || '已开始上传');
          setTimeout(() => location.reload(), 800);
        })
        .catch((err) => {
          toast(err.message, true);
          syncUpload.disabled = false;
        });
      return;
    }

    const load = event.target.closest('#load-release');
    if (load) {
      loadRelease(load);
    }
  });

  const testButton = document.getElementById('test-connection');
  if (testButton) {
    testButton.addEventListener('click', async () => {
      const out = document.getElementById('test-result');
      out.textContent = '测试中…';
      out.className = 'hint';
      try {
        const res = await api('POST', '/api/test-connection');
        if (res.ok) {
          out.textContent = `连接正常 · ${res.channel || "未知通道"} · HTTP ${res.status} · ${res.duration_ms} ms · 限额剩余 ${res.rate_remaining}`;
          out.className = 'hint ok-text';
        } else {
          out.textContent = `失败：${res.error || '未知错误'}`;
          out.className = 'hint err-text';
        }
      } catch (err) {
        out.textContent = err.message;
        out.className = 'hint err-text';
      }
    });
  }

  const sumNodes = document.querySelectorAll('[data-sum]');
  if (sumNodes.length) {
    setInterval(() => {
      api('GET', '/api/summary')
        .then((summary) => {
          sumNodes.forEach((node) => {
            const value = summary[node.dataset.sum];
            if (value !== undefined) node.textContent = value;
          });
        })
        .catch(() => {});
    }, 5000);
  }

  const filterInputs = assetFilterInputs();
  if (filterInputs.length) {
    loadAssetFilters();
    filterInputs.forEach((input) => {
      input.addEventListener('change', () => {
        saveAssetFilters();
        if (releaseMeta) renderRelease();
      });
    });
  }

  const rows = document.querySelectorAll('[data-download]');
  if (rows.length) {
    const poll = async () => {
      let reload = false;
      try {
        const data = await api('GET', '/api/downloads/active');
        const byID = new Map(data.downloads.map((d) => [Number(d.id), d]));
        let uploadPending = false;
        for (const row of rows) {
          const id = Number(row.dataset.download);
          const uploadBadge = row.querySelector(`[data-upload-badge="${id}"]`);
          if (uploadBadge && uploadBadge.textContent === '上传中') uploadPending = true;
          const live = byID.get(id);
          const badge = row.querySelector(`[data-status="${id}"]`);
          if (!live) {
            if (badge && ['下载中', '排队中', '校验中'].includes(badge.textContent)) reload = true;
            continue;
          }
          const size = Number(row.dataset.size) || live.size || 0;
          const bar = row.querySelector(`[data-bar="${id}"]`);
          if (bar) bar.style.width = (size > 0 ? Math.min(100, live.bytes * 100 / size) : 0) + '%';
          const bytesEl = row.querySelector(`[data-bytes="${id}"]`);
          if (bytesEl) bytesEl.textContent = `${fmtBytes(live.bytes)} / ${fmtBytes(size)}`;
          const speedEl = row.querySelector(`[data-speed="${id}"]`);
          if (speedEl) speedEl.textContent = live.speed > 0 ? `${fmtBytes(live.speed)}/s` : '—';
          const label = STATUS[live.status] || live.status;
          if (badge && badge.textContent !== label) badge.textContent = label;
        }
      } catch (_) { /* retry next tick */ }
      if (reload) {
        setTimeout(() => location.reload(), 700);
        return;
      }
      if (uploadPending) {
        setTimeout(() => location.reload(), 4000);
        return;
      }
      setTimeout(poll, 1500);
    };
    poll();
  }
})();
