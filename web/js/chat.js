// chat.js - chat list management
//
// History loads: opening a chat (page load, switch, create) only swaps the
// SSE subscription (see subscribe); the "sync" event that opens every
// subscription performs the one and only GET /api/chats/<title> of that
// open. Callers must not add their own loadMessages() on top of it.
var ChatList = {
    currentTitle: null,
    titles: [], // titles of the last refresh(), for existence checks without an extra GET
    chats: [], // last refresh()'s summaries: {title, running, root_dir, user_msgs}
    loadSeq: 0, // ticket of the newest history load; older in-flight responses are dropped

    // sidebar list filters (see initFilters): user-message threshold and
    // sandbox base dir. Both persisted, both purely presentational —
    // titles keeps ALL chats so existence checks never depend on them.
    filterUser: false,
    filterBase: '',

    // base dir -> CSS color, rebuilt per refresh by assignBaseColors().
    // Shared by the list bars and the base dropdown so the two always
    // agree (the dropdown doubles as the color legend).
    baseColors: {},

    init: async function () {
        document.getElementById('btn-new-chat').addEventListener('click', function () {
            ChatList.create();
        });

        // sessionStorage so multiple tabs can each view their own chat;
        // fall back to the legacy localStorage key once
        var savedTitle = sessionStorage.getItem('current_chat') || localStorage.getItem('current_chat');
        this.initFilters();
        // Set tentatively so the initial refresh() keeps the open chat
        // visible under active list filters; cleared again below when the
        // chat no longer exists.
        this.currentTitle = savedTitle || null;
        await this.refresh();

        if (savedTitle && this.titles.indexOf(savedTitle) >= 0) {
            this.currentTitle = savedTitle;
            this.markActive(savedTitle);
            await this.subscribe(savedTitle);
            return;
        }

        if (savedTitle) {
            // Chat was deleted — clean up stale state
            this.currentTitle = null;
            sessionStorage.removeItem('current_chat');
            localStorage.removeItem('current_chat');
        }
        Messages.render(null, document.getElementById('messages'));
    },

    getCurrentTitle: function () {
        return this.currentTitle;
    },

    saveCurrentTitle: function (title) {
        if (title) {
            sessionStorage.setItem('current_chat', title);
            localStorage.removeItem('current_chat');
        } else {
            sessionStorage.removeItem('current_chat');
        }
    },

    refresh: async function () {
        var resp = await fetch('api/chats');
        var chats = await resp.json();
        this.chats = Array.isArray(chats) ? chats : [];
        this.titles = this.chats.map(function (chat) {
            return chat.title;
        });
        this.assignBaseColors();
        this.renderBaseFilterOptions();
        var visible = this.chats.filter(function (chat) {
            return ChatList.passesFilter(chat);
        });
        var list = document.getElementById('chat-list');
        list.innerHTML = '';
        if (visible.length > 0) {
            visible.forEach(function (chat) {
                ChatList.renderItem(chat);
            });
        } else {
            list.innerHTML = '<li class="chat-list-empty">'
                + (this.chats.length > 0 ? 'No chats match the filters' : 'No chats yet')
                + '</li>';
        }
        // reconcile markers with the (possibly fresher) SSE status snapshot
        if (window.ChatStatus) {
            window.ChatStatus.applyMarkers();
        }
    },

    // ---- sidebar filters (index.html #chat-filters) ----

    // Restores the persisted filter state and wires the controls. Runs
    // before the first refresh() so the initial render already filters.
    initFilters: function () {
        var userBtn = document.getElementById('filter-user');
        var baseSel = document.getElementById('filter-base');
        if (!userBtn || !baseSel) return;

        // >= 2 user messages = a conversation a human took part in;
        // unattended (gaslighting/loop) chats hold at most 1 user message
        this.filterUser = localStorage.getItem('filter_user2') === 'true';
        userBtn.classList.toggle('active', this.filterUser);
        userBtn.addEventListener('click', function () {
            ChatList.filterUser = !ChatList.filterUser;
            if (ChatList.filterUser) {
                localStorage.setItem('filter_user2', 'true');
            } else {
                localStorage.removeItem('filter_user2');
            }
            userBtn.classList.toggle('active', ChatList.filterUser);
            ChatList.refresh();
        });

        this.filterBase = localStorage.getItem('filter_base') || '';
        baseSel.addEventListener('change', function () {
            ChatList.filterBase = baseSel.value;
            if (ChatList.filterBase) {
                localStorage.setItem('filter_base', ChatList.filterBase);
            } else {
                localStorage.removeItem('filter_base');
            }
            ChatList.refresh();
        });
    },

    // The open chat always stays listed (even with 0 user messages) so
    // "+ New" never makes the chat you are looking at vanish.
    passesFilter: function (chat) {
        if (chat.title === this.currentTitle) {
            return true;
        }
        if (this.filterUser && (chat.user_msgs || 0) < 2) {
            return false;
        }
        if (this.filterBase && (chat.root_dir || '') !== this.filterBase) {
            return false;
        }
        return true;
    },

    // Rebuilds the base dropdown from the summaries of the last refresh.
    // Options cover ALL chats (not the filtered subset) so the two
    // filters combine freely. A persisted base that no longer has any
    // chat is dropped instead of silently hiding the whole list.
    // Each option carries its base's color (■ + tinted label) — the
    // dropdown is the legend for the list bars.
    renderBaseFilterOptions: function () {
        var sel = document.getElementById('filter-base');
        if (!sel) return;
        var dirs = {};
        this.chats.forEach(function (c) {
            if (c.root_dir) {
                dirs[c.root_dir] = true;
            }
        });
        if (this.filterBase && !dirs[this.filterBase]) {
            this.filterBase = '';
            localStorage.removeItem('filter_base');
        }
        sel.innerHTML = '';
        var all = document.createElement('option');
        all.value = '';
        all.textContent = 'All bases';
        sel.appendChild(all);
        Object.keys(dirs).sort().forEach(function (d) {
            var opt = document.createElement('option');
            opt.value = d;
            opt.textContent = '■ ' + d;
            opt.style.color = ChatList.baseColor(d);
            sel.appendChild(opt);
        });
        sel.value = this.filterBase;
    },

    // Color assignment for the base bars and the dropdown legend: the
    // distinct bases of the CURRENT chat set get hues evenly spaced
    // around the color wheel — base i of N gets i*360/N. Unlike hashing
    // into a fixed palette, neighbors are always maximally far apart and
    // distinct bases never share a color. The price is set-relativity:
    // adding/removing a base reshuffles the hues (staying evenly spread),
    // which is the right trade for a legend. Tone follows the theme
    // (bright on dark, deeper on light); theme switches reload the page,
    // so the check at render time is always current.
    assignBaseColors: function () {
        var dirs = {};
        this.chats.forEach(function (c) {
            if (c.root_dir) {
                dirs[c.root_dir] = true;
            }
        });
        var keys = Object.keys(dirs).sort();
        var light = document.documentElement.getAttribute('data-theme') === 'light';
        var sat = light ? '80%' : '75%';
        var lig = light ? '40%' : '60%';
        this.baseColors = {};
        for (var i = 0; i < keys.length; i++) {
            this.baseColors[keys[i]] = 'hsl(' + Math.round(i * 360 / keys.length) + ',' + sat + ',' + lig + ')';
        }
    },

    // Bar/legend color of a base (see assignBaseColors); unknown or empty
    // bases fall back to a neutral tone instead of inheriting.
    baseColor: function (dir) {
        return (dir && this.baseColors[dir]) || 'var(--border)';
    },

    renderItem: function (chat) {
        var list = document.getElementById('chat-list');
        var li = document.createElement('li');
        li.dataset.title = chat.title;
        var base = chat.root_dir || '';
        var userMsgs = chat.user_msgs || 0;
        // tooltip: base dir + user-message count, the two facts behind
        // the filters; the bar color encodes the base
        var meta = (base ? 'base: ' + base + ' · ' : '') + userMsgs + ' user message' + (userMsgs === 1 ? '' : 's');
        li.innerHTML = '<span class="chat-base-bar" style="background:' + this.baseColor(base) + '"></span>'
            + '<span class="chat-title" title="' + this.escAttr(meta) + '">' + this.esc(chat.title) + '</span>'
            + (chat.running ? '<span class="chat-running" title="Generating...">●</span>' : '')
            + '<span class="chat-actions">'
            + '<button class="btn-rename" title="Rename">&#x270E;</button>'
            + '<button class="btn-dupe" title="Duplicate">&#x2398;</button>'
            + '<button class="btn-delete danger" title="Delete">&times;</button>'
            + '</span>';
        if (chat.title === this.currentTitle) {
            li.classList.add('active');
        }
        li.querySelector('.chat-title').addEventListener('dblclick', function () {
            ChatList.startRename(li, chat);
        });
        li.querySelector('.btn-rename').addEventListener('click', function (e) {
            e.stopPropagation();
            ChatList.startRename(li, chat);
        });
        li.querySelector('.btn-dupe').addEventListener('click', function (e) {
            e.stopPropagation();
            ChatList.dupe(chat.title);
        });
        li.querySelector('.btn-delete').addEventListener('click', function (e) {
            e.stopPropagation();
            ChatList.del(chat.title);
        });
        li.addEventListener('click', function () {
            ChatList.select(chat.title);
        });
        list.appendChild(li);
    },

    create: async function () {
        var body = null;
        if (this.currentTitle) {
            try {
                var currentResp = await fetch('api/chats/' + encodeURIComponent(this.currentTitle));
                if (currentResp.ok) {
                    var current = await currentResp.json();
                    if (current.root_dir) {
                        body = JSON.stringify({root_dir: current.root_dir});
                    }
                }
            } catch (e) {
                // If the current chat cannot be read, fall back to the
                // server default root dir rather than failing to create.
            }
        }
        var resp = await fetch('api/chats', {
            method: 'POST',
            headers: body ? {'Content-Type': 'application/json'} : {},
            body: body
        });
        if (resp.ok) {
            var chat = await resp.json();
            this.currentTitle = chat.title;
            this.saveCurrentTitle(chat.title);
            // the subscription's sync renders the fresh (empty) chat
            var subscribed = this.subscribe(chat.title);
            // mobile: a fresh chat gets the full screen right away
            if (window.Sidebar) {
                window.Sidebar.autoClose();
            }
            await this.refresh();
            await subscribed;
        }
    },

    select: async function (title) {
        // mobile: picking a chat closes the sidebar drawer
        if (window.Sidebar) {
            window.Sidebar.autoClose();
        }
        // switch subscription only — a running chat keeps running in the background
        this.currentTitle = title;
        this.saveCurrentTitle(title);
        this.markActive(title);
        await this.subscribe(title);
    },

    // Opens the chat's stream subscription. The "sync" that the server
    // sends on (re)connect re-baselines the history with a single
    // GET /api/chats/<title>; the returned promise settles once that render
    // is done, so callers (e.g. search jumps) can rely on the messages
    // being on screen. Without the stream module there is no sync, so the
    // history is loaded directly.
    subscribe: async function (title) {
        if (window.ContinueModule) {
            await window.ContinueModule.switchChat(title);
        } else {
            await this.loadMessages();
        }
    },

    markActive: function (title) {
        // dataset-based so both click handlers and programmatic callers
        // (e.g. search results) mark the active chat correctly
        document.querySelectorAll('#chat-list li').forEach(function (li) {
            li.classList.toggle('active', li.dataset.title === title);
        });
    },

    updateContextSize: function (n) {
        var el = document.getElementById('context-size');
        if (!n) {
            el.textContent = '';
            el.style.display = 'none';
            return;
        }
        el.style.display = '';
        el.textContent = 'Ctx ' + this.formatTokens(n);
        el.title = n + ' input tokens (last request)';
    },

    formatTokens: function (n) {
        if (n >= 1000) {
            return (n / 1000).toFixed(1).replace(/\.0$/, '') + 'k';
        }
        return String(n);
    },

    loadMessages: async function () {
        var seq = ++this.loadSeq;
        var title = this.currentTitle;
        if (!title) {
            Messages.render(null, document.getElementById('messages'));
            this.updateContextSize(0);
            if (window.DsApp && window.DsApp.updateRootDirSelector) {
                window.DsApp.updateRootDirSelector('');
            }
            if (window.ContinueModule) {
                window.ContinueModule.onHistoryLoaded(0);
            }
            return;
        }
        var resp = await fetch('api/chats/' + encodeURIComponent(title));
        var chat = resp.ok ? await resp.json() : null;
        // latest wins: a newer load (or a chat switch) was issued while this
        // request was in flight, so its result must not overwrite the view
        if (seq !== this.loadSeq || this.currentTitle !== title) {
            return;
        }
        if (!resp.ok) {
            if (resp.status === 404) {
                this.currentTitle = null;
                this.saveCurrentTitle(null);
                Messages.render(null, document.getElementById('messages'));
                this.updateContextSize(0);
                if (window.ContinueModule) {
                    window.ContinueModule.onHistoryLoaded(0);
                }
            }
            return;
        }
        Messages.render(chat.messages || [], document.getElementById('messages'));
        this.updateContextSize(chat.context_size);
        if (window.DsApp && window.DsApp.updateRootDirSelector) {
            window.DsApp.updateRootDirSelector(chat.root_dir || '');
        }
        if (window.ContinueModule) {
            window.ContinueModule.onHistoryLoaded(chat.saved_pos || 0);
        }
        if (window.AskUserPrompt) {
            window.AskUserPrompt.maybeShow(chat);
        }
    },

    dupe: async function (title) {
        await fetch('api/chats/' + encodeURIComponent(title) + '/dupe', {method: 'POST'});
        await this.refresh();
    },

    del: async function (title) {
        var resp = await fetch('api/chats/' + encodeURIComponent(title), {method: 'DELETE'});
        if (!resp.ok) {
            var data = await resp.json();
            alert('Delete failed: ' + (data.error || 'Unknown'));
            return;
        }
        if (this.currentTitle === title) {
            this.currentTitle = null;
            this.saveCurrentTitle(null);
            if (window.ContinueModule) {
                window.ContinueModule.disconnect();
            }
        }
        await this.refresh();
        await this.loadMessages();
    },

    startRename: function (li, chat) {
        var span = li.querySelector('.chat-title');
        var input = document.createElement('input');
        input.type = 'text';
        input.value = chat.title;
        input.style.cssText = 'flex:1;background:var(--bg-primary);color:var(--text-primary);border:1px solid var(--accent);padding:2px 4px;border-radius:2px;font-size:13px;';
        span.replaceWith(input);
        input.focus();
        input.select();
        var self = this;
        var save = async function () {
            var newTitle = input.value.trim();
            if (newTitle && newTitle !== chat.title) {
                var resp = await fetch('api/chats/' + encodeURIComponent(chat.title) + '/rename', {
                    method: 'PUT',
                    headers: {'Content-Type': 'application/json'},
                    body: JSON.stringify({title: newTitle})
                });
                if (resp.ok) {
                    if (self.currentTitle === chat.title) {
                        self.currentTitle = newTitle;
                        self.saveCurrentTitle(newTitle);
                        if (window.ContinueModule) {
                            window.ContinueModule.switchChat(newTitle);
                        }
                    }
                    input.removeEventListener('blur', save);
                    await self.refresh();
                    return;
                }
                var data = await resp.json();
                alert('Rename failed: ' + (data.error || 'Unknown'));
            }
            input.replaceWith(span);
        };
        var keyHandler = function (e) {
            if (e.key === 'Enter') {
                e.preventDefault();
                input.removeEventListener('blur', save);
                save();
            }
            if (e.key === 'Escape') {
                input.removeEventListener('blur', save);
                input.replaceWith(span);
            }
        };
        input.addEventListener('blur', save);
        input.addEventListener('keydown', keyHandler);
    },

    esc: function (s) {
        var d = document.createElement('div');
        d.textContent = s;
        return d.innerHTML;
    },

    // attribute-safe variant of esc(): text-content escaping only covers
    // & < >, attribute values quoted with " also need the quotes escaped
    escAttr: function (s) {
        return this.esc(s).replace(/"/g, '&quot;').replace(/'/g, '&#39;');
    }
};
