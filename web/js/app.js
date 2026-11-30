// app.js - main controller
(function () {
    'use strict';
    var currentMode = 'readonly';

    // Global 401 guard: when the auth cookie expires or the config
    // password changes, bounce the whole tab to the login page instead
    // of letting every request fail individually. Relative target keeps
    // this working behind path-prefix proxies. Must wrap fetch before
    // any module below issues its first request.
    var rawFetch = window.fetch.bind(window);
    window.fetch = function () {
        return rawFetch.apply(null, arguments).then(function (resp) {
            if (resp.status === 401 && location.pathname !== '/login') {
                location.href = 'login';
            }
            return resp;
        });
    };

    window.DsApp = {};

    window.DsApp.getMode = function () {
        return currentMode;
    };

    window.NoobMode = {
        isActive: function () {
            return localStorage.getItem('noob_mode') === 'true'
                && currentMode === 'readonly';
        }
    };

    function applyNoobModeUI() {
        var noobActive = window.NoobMode.isActive();
        document.getElementById('mode-controls').style.display = noobActive ? 'none' : '';
        document.getElementById('btn-continue').disabled = noobActive && (window.ContinueModule ? window.ContinueModule.isRunning() : false);
    }

    function handleModeChangeForNoob() {
        var label = document.getElementById('noob-mode-label');
        var cb = document.getElementById('noob-mode');
        var disabled = currentMode !== 'readonly';
        cb.disabled = disabled;
        label.classList.toggle('disabled', disabled);
        applyNoobModeUI();
    }

    function initNoobMode() {
        var cb = document.getElementById('noob-mode');
        cb.checked = localStorage.getItem('noob_mode') === 'true';
        handleModeChangeForNoob();
        applyNoobModeUI();

        cb.addEventListener('change', function () {
            if (cb.checked) {
                localStorage.setItem('noob_mode', 'true');
            } else {
                localStorage.removeItem('noob_mode');
            }
            applyNoobModeUI();
            if (ChatList.getCurrentTitle()) {
                ChatList.loadMessages();
            }
        });
    }

    async function refreshMode() {
        try {
            var resp = await fetch('api/mode');
            var data = await resp.json();
            currentMode = data.mode;
            updateModeUI();
            handleModeChangeForNoob();
        } catch (e) {
            console.error('Failed to load mode:', e);
        }
    }

    window.DsApp.refreshMode = refreshMode;

    async function init() {
        await refreshMode();
        initNoobMode();
        initPreferencesModal();
        initSkipConfirm();
        initStopSoundSettings();
        await loadBackendSettings();
        ChatList.init();
    }

    function updateModeUI() {
        document.querySelectorAll('.mode-btn').forEach(function (btn) {
            btn.classList.toggle('active', btn.dataset.mode === currentMode);
        });
    }

    var versionOverlay = document.getElementById('version-overlay');

    document.getElementById('btn-version').addEventListener('click', function () {
        versionOverlay.classList.remove('hidden');
    });

    document.getElementById('version-close').addEventListener('click', function () {
        versionOverlay.classList.add('hidden');
    });

    versionOverlay.addEventListener('click', function (e) {
        if (e.target === versionOverlay) {
            versionOverlay.classList.add('hidden');
        }
    });

    function initPreferencesModal() {
        var overlay = document.getElementById('preferences-overlay');
        document.getElementById('btn-preferences').addEventListener('click', function () {
            overlay.classList.remove('hidden');
            loadBackendSettings();
        });
        document.getElementById('preferences-close').addEventListener('click', function () {
            overlay.classList.add('hidden');
        });
        overlay.addEventListener('click', function (e) {
            if (e.target === overlay) {
                overlay.classList.add('hidden');
            }
        });
        initBackendSettings();
    }

    var backendConfig = null;

    async function loadBackendSettings() {
        try {
            var resp = await fetch('api/config');
            backendConfig = await resp.json();
            renderBackendSettings();
        } catch (e) {
            console.error('Failed to load config:', e);
        }
    }

    function renderBackendSettings() {
        if (!backendConfig) return;
        renderRootDirList();
        renderRootDirSelector();
        renderProvidersList();
        var providerSel = document.getElementById('pref-provider');
        providerSel.innerHTML = '';
        (backendConfig.providers || []).forEach(function (p) {
            var opt = document.createElement('option');
            opt.value = p.name;
            opt.textContent = p.name;
            if (p.name === backendConfig.provider) opt.selected = true;
            providerSel.appendChild(opt);
        });
        renderModelOptions();
        renderPicProviderOptions();
        renderGaslightingSettings();
    }

    // ---- gaslighting (unattended loop) ----

    function gaslightingCfg() {
        return (backendConfig && backendConfig.gaslighting) || {};
    }

    function renderGaslightingSettings() {
        var cb = document.getElementById('pref-gaslight');
        if (!cb) return;
        var g = gaslightingCfg();
        cb.checked = !!g.enabled;
        document.getElementById('pref-gaslight-prompt').value = g.prompt || '';
        document.getElementById('pref-gaslight-cmd').value = g.command || '';

        var dirSel = document.getElementById('pref-gaslight-dir');
        var current = g.base_dir || '';
        var dirs = rootDirs();
        dirSel.innerHTML = '';
        var defOpt = document.createElement('option');
        defOpt.value = '';
        defOpt.textContent = '(default: ' + (dirs[0] || './agent') + ')';
        dirSel.appendChild(defOpt);
        var matched = false;
        dirs.forEach(function (d) {
            var opt = document.createElement('option');
            opt.value = d;
            opt.textContent = d;
            if (d === current) {
                opt.selected = true;
                matched = true;
            }
            dirSel.appendChild(opt);
        });
        // A base dir that is no longer a configured root dir (removed
        // since) stays visible instead of silently pointing elsewhere;
        // the backend falls back to the default at loop time.
        if (current && !matched) {
            var stale = document.createElement('option');
            stale.value = current;
            stale.textContent = current + ' (not in list)';
            stale.selected = true;
            dirSel.appendChild(stale);
        }
    }

    function initGaslightingSettings() {
        var cb = document.getElementById('pref-gaslight');
        if (!cb) return;
        cb.addEventListener('change', function () {
            saveBackendSettings({gaslighting_enabled: this.checked});
        });
        document.getElementById('pref-gaslight-dir').addEventListener('change', function () {
            saveBackendSettings({gaslighting_base_dir: this.value});
        });
        // prompt/command are free text: saving per keystroke would thrash
        // config.json, so they persist on blur. Server-side an empty
        // prompt resets to the shipped default, while an empty command
        // means "the process terminates itself" (dead-key self-kill).
        document.getElementById('pref-gaslight-prompt').addEventListener('blur', function () {
            saveBackendSettings({gaslighting_prompt: this.value});
        });
        document.getElementById('pref-gaslight-cmd').addEventListener('blur', function () {
            saveBackendSettings({gaslighting_command: this.value});
        });
    }

    function renderPicProviderOptions() {
        var sel = document.getElementById('pref-pic-provider');
        if (!sel) return;
        var current = (backendConfig.check_picture && backendConfig.check_picture.provider) || '';
        sel.innerHTML = '';
        var found = false;
        (backendConfig.providers || []).forEach(function (p) {
            var opt = document.createElement('option');
            opt.value = p.name;
            opt.textContent = p.name;
            if (p.name === current) {
                opt.selected = true;
                found = true;
            }
            sel.appendChild(opt);
        });
        // A configured provider missing from the registry (e.g. after a
        // providers edit) stays visible instead of silently displaying a
        // different provider than the one that will actually be used.
        if (current && !found) {
            var opt = document.createElement('option');
            opt.value = current;
            opt.textContent = current + ' (not in registry)';
            opt.selected = true;
            sel.appendChild(opt);
        }
        renderPicModelOptions();
    }

    function renderPicModelOptions() {
        var modelSel = document.getElementById('pref-pic-model');
        if (!modelSel) return;
        var providerName = document.getElementById('pref-pic-provider').value;
        var current = (backendConfig.check_picture && backendConfig.check_picture.model) || '';
        modelSel.innerHTML = '';
        (backendConfig.providers || []).forEach(function (p) {
            if (p.name !== providerName) return;
            (p.models || []).forEach(function (m) {
                var opt = document.createElement('option');
                opt.value = m;
                opt.textContent = m;
                if (m === current) opt.selected = true;
                modelSel.appendChild(opt);
            });
        });
    }

    // ---- provider CRUD (unified onto GET/PUT /api/config) ----

    var editingProvider = null;

    function renderProvidersList() {
        var box = document.getElementById('pref-providers');
        if (!box) return;
        box.innerHTML = '';
        (backendConfig.providers || []).forEach(function (p) {
            var row = document.createElement('div');
            row.className = 'pref-provider-item';
            var label = document.createElement('span');
            label.className = 'pref-provider-name';
            label.textContent = p.name + (p.name === backendConfig.provider ? ' ✓' : '');
            label.title = p.endpoint || '';
            var btns = document.createElement('span');
            btns.className = 'pref-provider-btns';
            var edit = document.createElement('button');
            edit.textContent = 'Edit';
            edit.title = 'Edit provider';
            edit.addEventListener('click', function () {
                editProvider(p.name);
            });
            var del = document.createElement('button');
            del.textContent = '×';
            del.title = 'Delete provider';
            del.addEventListener('click', function () {
                deleteProvider(p.name);
            });
            btns.appendChild(edit);
            btns.appendChild(del);
            row.appendChild(label);
            row.appendChild(btns);
            box.appendChild(row);
        });
    }

    function resetProviderForm() {
        editingProvider = null;
        document.getElementById('pref-prov-name').value = '';
        document.getElementById('pref-prov-endpoint').value = '';
        document.getElementById('pref-prov-key').value = '';
        document.getElementById('pref-prov-models').value = '';
        document.getElementById('pref-provider-form-label').textContent = 'Add provider';
        document.getElementById('pref-prov-save').textContent = 'Add';
        document.getElementById('pref-prov-cancel').style.display = 'none';
    }

    function editProvider(name) {
        var p = null;
        (backendConfig.providers || []).forEach(function (x) {
            if (x.name === name) p = x;
        });
        if (!p) return;
        editingProvider = name;
        document.getElementById('pref-prov-name').value = p.name;
        document.getElementById('pref-prov-endpoint').value = p.endpoint || '';
        document.getElementById('pref-prov-key').value = p.api_key || '';
        document.getElementById('pref-prov-models').value = (p.models || []).join(', ');
        document.getElementById('pref-provider-form-label').textContent = 'Edit provider';
        document.getElementById('pref-prov-save').textContent = 'Save';
        document.getElementById('pref-prov-cancel').style.display = '';
    }

    function parseModels(text) {
        var out = [];
        (text || '').split(',').forEach(function (m) {
            m = m.trim();
            if (m && out.indexOf(m) < 0) out.push(m);
        });
        return out;
    }

    function providersSnapshot() {
        return (backendConfig.providers || []).map(function (p) {
            return {name: p.name, endpoint: p.endpoint || '', api_key: p.api_key || '', models: p.models || []};
        });
    }

    async function saveProvider() {
        var name = document.getElementById('pref-prov-name').value.trim();
        var endpoint = document.getElementById('pref-prov-endpoint').value.trim();
        var key = document.getElementById('pref-prov-key').value.trim();
        var models = parseModels(document.getElementById('pref-prov-models').value);
        if (!name || !endpoint) {
            alert('Provider name and endpoint are required.');
            return;
        }
        var providers = providersSnapshot();
        var entry = {name: name, endpoint: endpoint, api_key: key, models: models};
        if (editingProvider) {
            var found = false;
            providers = providers.map(function (p) {
                if (p.name !== editingProvider) return p;
                found = true;
                return entry;
            });
            if (!found) providers.push(entry);
        } else {
            for (var i = 0; i < providers.length; i++) {
                if (providers[i].name === name) {
                    alert('Provider "' + name + '" already exists. Use Edit instead.');
                    return;
                }
            }
            providers.push(entry);
        }
        var update = {providers: providers};
        // Renaming the selected provider: follow the rename so the
        // selection does not silently fall back to the first provider.
        if (editingProvider && backendConfig.provider === editingProvider && name !== editingProvider) {
            update.provider = name;
        }
        if (await saveBackendSettings(update)) {
            resetProviderForm();
        }
    }

    async function deleteProvider(name) {
        if (!window.isSkipConfirm() && !confirm('Delete provider "' + name + '"?')) return;
        var providers = providersSnapshot().filter(function (p) {
            return p.name !== name;
        });
        if (editingProvider === name) resetProviderForm();
        await saveBackendSettings({providers: providers});
    }

    function rootDirs() {
        return (backendConfig && backendConfig.root_dirs) || [];
    }

    function renderRootDirList() {
        var box = document.getElementById('pref-root-dirs');
        box.innerHTML = '';
        rootDirs().forEach(function (dir) {
            var row = document.createElement('div');
            row.className = 'pref-root-dir-item';
            var label = document.createElement('span');
            label.textContent = dir;
            var del = document.createElement('button');
            del.textContent = '×';
            del.title = 'Remove';
            del.addEventListener('click', function () {
                removeRootDir(dir);
            });
            row.appendChild(label);
            row.appendChild(del);
            box.appendChild(row);
        });
    }

    function renderRootDirSelector() {
        var sel = document.getElementById('root-dir-select');
        var current = sel.value;
        sel.innerHTML = '';
        rootDirs().forEach(function (dir) {
            var opt = document.createElement('option');
            opt.value = dir;
            opt.textContent = dir;
            sel.appendChild(opt);
        });
        if (current && rootDirs().indexOf(current) >= 0) {
            sel.value = current;
        }
        sel.disabled = !ChatList.getCurrentTitle() || rootDirs().length === 0;
    }

    async function addRootDir(dir) {
        if (!dir || rootDirs().indexOf(dir) >= 0) return;
        await saveBackendSettings({root_dirs: rootDirs().concat([dir])});
    }

    async function removeRootDir(dir) {
        var dirs = rootDirs().filter(function (d) {
            return d !== dir;
        });
        if (dirs.length === 0) {
            alert('At least one root dir is required.');
            return;
        }
        await saveBackendSettings({root_dirs: dirs});
    }

    // DsApp.updateRootDirSelector is called by chat.js whenever the
    // current chat (or its stored root dir) changes.
    window.DsApp.updateRootDirSelector = function (chatRootDir) {
        var sel = document.getElementById('root-dir-select');
        var dirs = rootDirs();
        if (chatRootDir && dirs.indexOf(chatRootDir) >= 0) {
            sel.value = chatRootDir;
        } else if (dirs.length > 0) {
            sel.value = dirs[0];
        }
        sel.dataset.chatRootDir = sel.value;
        sel.disabled = !ChatList.getCurrentTitle() || dirs.length === 0;
    };

    async function switchChatRootDir(dir) {
        var title = ChatList.getCurrentTitle();
        var sel = document.getElementById('root-dir-select');
        if (!title) return;
        var resp = await fetch('api/chats/' + encodeURIComponent(title) + '/rootdir', {
            method: 'PUT',
            headers: {'Content-Type': 'application/json'},
            body: JSON.stringify({root_dir: dir})
        });
        if (!resp.ok) {
            var err = await resp.json();
            alert('Switch root dir failed: ' + (err.error || 'Unknown'));
            window.DsApp.updateRootDirSelector(sel.dataset.chatRootDir || '');
            return;
        }
        sel.dataset.chatRootDir = dir;
    }

    function initRootDirSelector() {
        document.getElementById('root-dir-select').addEventListener('change', function () {
            switchChatRootDir(this.value);
        });
    }

    function renderModelOptions() {
        var modelSel = document.getElementById('pref-model');
        modelSel.innerHTML = '';
        var providerName = document.getElementById('pref-provider').value;
        (backendConfig.providers || []).forEach(function (p) {
            if (p.name !== providerName) return;
            (p.models || []).forEach(function (m) {
                var opt = document.createElement('option');
                opt.value = m;
                opt.textContent = m;
                if (m === backendConfig.model && p.name === backendConfig.provider) opt.selected = true;
                modelSel.appendChild(opt);
            });
        });
    }

    async function saveBackendSettings(update) {
        try {
            var resp = await fetch('api/config', {
                method: 'PUT',
                headers: {'Content-Type': 'application/json'},
                body: JSON.stringify(update)
            });
            if (!resp.ok) {
                var err = await resp.json();
                console.error('Failed to save config:', err.error);
                alert('Save failed: ' + (err.error || 'Unknown'));
                return false;
            }
            backendConfig = await resp.json();
            renderBackendSettings();
            return true;
        } catch (e) {
            console.error('Failed to save config:', e);
            return false;
        }
    }

    function initBackendSettings() {
        document.getElementById('pref-root-dir-add').addEventListener('click', function () {
            var input = document.getElementById('pref-root-dir-new');
            var dir = input.value.trim();
            if (dir) {
                input.value = '';
                addRootDir(dir);
            }
        });
        document.getElementById('pref-root-dir-new').addEventListener('keydown', function (e) {
            if (e.key === 'Enter') {
                e.preventDefault();
                document.getElementById('pref-root-dir-add').click();
            }
        });
        document.getElementById('pref-prov-save').addEventListener('click', saveProvider);
        document.getElementById('pref-prov-cancel').addEventListener('click', resetProviderForm);
        document.getElementById('pref-provider').addEventListener('change', function () {
            saveBackendSettings({provider: this.value});
        });
        document.getElementById('pref-model').addEventListener('change', function () {
            saveBackendSettings({model: this.value});
        });
        document.getElementById('pref-pic-provider').addEventListener('change', function () {
            saveBackendSettings({check_picture_provider: this.value});
        });
        document.getElementById('pref-pic-model').addEventListener('change', function () {
            saveBackendSettings({check_picture_model: this.value});
        });
        initGaslightingSettings();
        initRootDirSelector();
    }

    document.addEventListener('DOMContentLoaded', init);

    document.getElementById('mode-controls').addEventListener('click', async function (e) {
        var btn = e.target.closest('.mode-btn');
        if (!btn) return;
        var mode = btn.dataset.mode;
        await fetch('api/mode', {
            method: 'PUT',
            headers: {'Content-Type': 'application/json'},
            body: JSON.stringify({mode: mode})
        });
        currentMode = mode;
        updateModeUI();
        handleModeChangeForNoob();

        if (ChatList.getCurrentTitle()) {
            await ChatList.loadMessages();
        }
    });

    function initSkipConfirm() {
        var cb = document.getElementById('skip-confirm');
        if (cb) {
            cb.checked = localStorage.getItem('skip_confirm') === 'true';
            cb.addEventListener('change', function () {
                if (cb.checked) {
                    localStorage.setItem('skip_confirm', 'true');
                } else {
                    localStorage.removeItem('skip_confirm');
                }
            });
        }
    }

    window.isSkipConfirm = function () {
        return localStorage.getItem('skip_confirm') === 'true';
    };

    function initStopSoundSettings() {
        bindStoredCheckbox('stop-sound', 'stop_sound');
        bindStoredCheckbox('loop-sound', 'loop_stop_sound');
    }

    function bindStoredCheckbox(id, key) {
        var cb = document.getElementById(id);
        if (!cb) return;
        cb.checked = localStorage.getItem(key) === 'true';
        cb.addEventListener('change', function () {
            if (cb.checked) {
                localStorage.setItem(key, 'true');
            } else {
                localStorage.removeItem(key);
            }
            if (window.AskUserPrompt && window.AskUserPrompt.updateMuteButton) {
                window.AskUserPrompt.updateMuteButton();
            }
        });
    }

    document.getElementById('btn-export').addEventListener('click', function () {
        Messages.exportToHtml();
    });
})();
