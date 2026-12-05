// continue.js - reentrant stream subscription + send/interrupt
//
// Protocol (per chat):
//   GET /api/chat/stream?title=X  (SSE, EventSource)
//     event: sync   {gen, saved_pos, running, errors?} - on connect and on new run
//                   ("errors" re-delivers the run's error events, which are
//                   never persisted and could otherwise be lost when a run
//                   fails before the client processes the sync)
//     event: <delta|reasoning_delta|tool_call|tool_result|user_added|...> - replay + live
//     event: idle   {gen} - run finished (or immediately when idle)
//   POST /api/chat/continue {title, input, auto_continue} - start a run
//   POST /api/chat/interrupt {title} - stop a run
//
// Rendering invariant: history DOM reflects disk (messages up to saved_pos),
// the streaming layer (".stream-live" elements) is rebuilt from the event
// log starting at saved_pos. Any reload of history re-baselines saved_pos
// and replays only events with seq >= saved_pos, so nothing is ever
// rendered twice and no message is ever split.
//
// While a text selection intersects a streaming block, that block's DOM
// writes are deferred and its buffer stays authoritative (the same
// invariant the reasoning throttle uses), so a selection formed while the
// text streams survives; see the selection-safe rendering section.
//
// Streaming-layer blocks carry the same .msg-actions buttons as history
// blocks (see appendStreamActions): Copy works right away from the locally
// accumulated text, while the mutating buttons (Edit/Del/InsB/InsA/
// Approve) need a persisted message index and a non-running chat, so they
// alert until the run finishes and the idle reload swaps the layer for a
// full history render.
//
// History ownership: the "sync" that opens every subscription performs the
// single history load (GET /api/chats/<title>) of that open, and switchChat()
// resolves once that load has settled. The "idle" the server sends right
// after a sync of a non-running chat is only the handshake's closing marker
// and does NOT reload; only the idle that ends a real run does (final save).
(function () {
    'use strict';

    var isRunning = false;
    var currentAssistant = null;
    var toastTimer = null;
    var stopSoundFlag = false;
    var lastSoundAt = 0;
    var stopSoundContext = null;
    var activeAskKey = null;

    // ---- subscription state ----

    var evtSource = null;
    var subscribedTitle = null;
    var readyResolve = null; // settles the promise returned by switchChat
    var idleAfterSync = false; // the next idle merely closes a sync{running:false} handshake
    var curGen = -1;
    var nextSeq = 0;          // seq (index in session event log) of the next event
    var historySavedPos = 0;  // saved_pos that the rendered history reflects
    var historyReady = false; // history rendered and baselined
    var pending = [];         // events buffered while historyReady === false
    var applied = [];         // DOM-producing events of the current streaming layer
    var pendingErrors = [];
    var shownErrors = {};     // error keys already surfaced for the current subscription

    var STREAM_EVENT_TYPES = [
        'delta', 'reasoning_delta', 'tool_call', 'tool_execute',
        'tool_result', 'user_added', 'assistant_done', 'usage', 'error'
    ];

    // ---- reasoning render throttle ----
    //
    // Long-CoT models (e.g. glm) stream tens of KB of reasoning at
    // ~200 deltas/s. Re-parsing the whole accumulated markdown and
    // rebuilding the DOM per delta is O(n^2) and freezes the page, so
    // reasoning rendering is rate-limited (the ONLY throttled field:
    // normal content/tool args have never reached pathological sizes).
    // The buffer (contentEl.dataset.rawText) stays authoritative and is
    // updated per delta; the DOM is a lossy view of it. There is no timer:
    // dropped renders are picked up by the next delta, and the tail is
    // guaranteed by flushReasoning() before every non-reasoning event.
    var REASONING_RENDER_INTERVAL = 200; // ms (max ~5 fps)
    var reasoningLastRenderAt = 0;
    var reasoningPendingEl = null; // reasoning content el with unrendered text
    var replaying = false;         // replayApplied: render synchronously

    function renderReasoning(contentEl, force) {
        var now = Date.now();
        // A selection held on this block defers the write too (see the
        // selection-safe rendering section below): the buffer stays
        // authoritative and the tail renders once the selection is gone.
        if (selectionHolds(contentEl)) {
            reasoningPendingEl = contentEl;
            return false;
        }
        if (!force && now - reasoningLastRenderAt < REASONING_RENDER_INTERVAL) {
            reasoningPendingEl = contentEl;
            return false;
        }
        reasoningLastRenderAt = now;
        reasoningPendingEl = null;
        contentEl.innerHTML = marked.parse(contentEl.dataset.rawText || '');
        return true;
    }

    // Renders any buffered reasoning text. Must run before applying any
    // non-reasoning event (content delta, tool_call, tool_result,
    // user_added, assistant_done, error) and before the streaming DOM is
    // torn down — otherwise the stream tail stays invisible until the next
    // history reload. A held selection keeps the block deferred: the
    // forced render would destroy it.
    function flushReasoning() {
        if (!reasoningPendingEl) return;
        var el = reasoningPendingEl;
        if (el.isConnected && selectionHolds(el)) return;
        reasoningPendingEl = null;
        reasoningLastRenderAt = Date.now();
        if (el.isConnected) {
            el.innerHTML = marked.parse(el.dataset.rawText || '');
        }
    }

    // ---- selection-safe rendering ----
    //
    // Replacing an element's innerHTML destroys every text selection whose
    // range intersects it. Streaming used to rebuild each block per delta,
    // so a selection formed inside streaming text died within one delta
    // (~tens of ms); mid-drag even the drag's anchor node got invalidated,
    // so a selection could not even form. Every per-delta innerHTML write
    // (content, reasoning, tool-call args) therefore goes through
    // renderOrDefer(): while the user holds a selection intersecting the
    // element — or a mouse press that may still become one is in progress —
    // the write is deferred and queued, and runs as soon as the selection
    // is gone. The buffer (dataset.rawText / the captured event data) stays
    // authoritative and the DOM is a lossy view of it, so the stream merely
    // appears paused for the block that is being read.
    var deferredRenders = []; // {el, fn}: DOM writes waiting for the selection to clear
    var pressInFlow = false;  // mouse press inside the message flow

    function selectionHolds(el) {
        // A press between mousedown and the first mousemove has no
        // selection yet, but a render in that window would invalidate the
        // drag's anchor node, so any press in the flow defers all writes.
        if (pressInFlow) return true;
        var sel = window.getSelection();
        if (!sel || sel.rangeCount === 0 || sel.isCollapsed) return false;
        for (var i = 0; i < sel.rangeCount; i++) {
            if (sel.getRangeAt(i).intersectsNode(el)) return true;
        }
        return false;
    }

    // Runs fn now, or defers it while a selection holds el. A deferred fn
    // is replaced (not duplicated) when the same element defers again, so
    // the queue always flushes the newest view of each block.
    function renderOrDefer(el, fn) {
        if (!selectionHolds(el)) {
            fn();
            return false;
        }
        for (var i = 0; i < deferredRenders.length; i++) {
            if (deferredRenders[i].el === el) {
                deferredRenders[i].fn = fn;
                return true;
            }
        }
        deferredRenders.push({el: el, fn: fn});
        return true;
    }

    // Catch-up render of every deferred write whose element is no longer
    // held. Blocks still under a selection stay deferred; entries whose
    // element went away with the streaming layer are dropped.
    function flushDeferredRenders() {
        if (!deferredRenders.length) return;
        var kept = [];
        var rendered = false;
        deferredRenders.forEach(function (p) {
            if (!p.el.isConnected) return;
            if (selectionHolds(p.el)) {
                kept.push(p);
                return;
            }
            p.fn();
            rendered = true;
        });
        deferredRenders = kept;
        if (rendered) {
            scrollIfNearBottom(document.getElementById('messages'));
        }
    }

    // Runs whenever the selection may have gone away: flushes the
    // reasoning buffer and every deferred write that is free again.
    function flushAllDeferred() {
        flushReasoning();
        flushDeferredRenders();
    }

    document.getElementById('messages').addEventListener('mousedown', function () {
        // start of a possible text-selection drag
        pressInFlow = true;
    });
    document.addEventListener('mouseup', function () {
        if (!pressInFlow) return;
        pressInFlow = false;
        // A real drag now holds a selection (its blocks stay deferred);
        // a plain click collapsed it, so deferred writes render right away.
        flushAllDeferred();
    });
    document.addEventListener('mousemove', function (e) {
        // Self-heal: a press that ended without a mouseup reaching us
        // (e.g. released outside the window) must not wedge the deferral.
        // e.buttons is 0 whenever no button is held anywhere, so a
        // still-set flag together with buttons 0 means the mouseup was
        // lost and the stream may resume rendering.
        if (pressInFlow && !e.buttons) {
            pressInFlow = false;
            flushAllDeferred();
        }
    });
    document.addEventListener('selectionchange', function () {
        // Clicking elsewhere (or Escape) collapses the selection: reading
        // is over and the deferred blocks may catch up. pressInFlow is
        // deliberately not touched here — mousedown collapses the
        // selection too, and the press's anchor protection must survive
        // that event; mouseup owns the flag.
        var sel = window.getSelection();
        if (!sel || sel.rangeCount === 0 || sel.isCollapsed) {
            flushAllDeferred();
        }
    });

    function showToast(msg) {
        var toast = document.getElementById('error-toast');
        if (!toast) {
            toast = document.createElement('div');
            toast.id = 'error-toast';
            document.body.appendChild(toast);
        }
        if (toastTimer) {
            clearTimeout(toastTimer);
        }
        toast.textContent = msg;
        toast.classList.add('visible');
        toastTimer = setTimeout(function () {
            toast.classList.remove('visible');
        }, 2500);
    }

    function scrollIfNearBottom(container) {
        var threshold = 80;
        if (container.scrollHeight - container.scrollTop - container.clientHeight < threshold) {
            container.scrollTop = container.scrollHeight;
        }
    }

    var btnContinue = document.getElementById('btn-continue');

    function setRunning(running) {
        isRunning = running;
        var noobActive = window.NoobMode && window.NoobMode.isActive();
        if (running) {
            btnContinue.textContent = 'Interrupt';
            btnContinue.classList.add('interrupt');
            btnContinue.disabled = noobActive;
        } else {
            btnContinue.textContent = 'Send';
            btnContinue.classList.remove('interrupt');
            btnContinue.disabled = false;
        }
    }

    btnContinue.addEventListener('click', function () {
        if (isRunning && window.NoobMode && window.NoobMode.isActive()) return;
        if (isRunning) {
            doInterrupt();
        } else {
            doContinue();
        }
    });

    document.getElementById('user-input').addEventListener('keydown', function (e) {
        if (e.key === 'Enter' && !e.shiftKey) {
            e.preventDefault();
            if (isRunning && window.NoobMode && window.NoobMode.isActive()) return;
            if (isRunning) {
                doInterrupt();
            } else {
                doContinue();
            }
        }
    });

    // ---- subscription ----

    function disconnect() {
        if (evtSource) {
            evtSource.close();
            evtSource = null;
        }
        subscribedTitle = null;
        idleAfterSync = false;
        historyReady = false;
        pending = [];
        applied = [];
        pendingErrors = [];
        shownErrors = {};
        reasoningPendingEl = null;
        deferredRenders = [];
        curGen = -1;
        setRunning(false);
        settleReady();
    }

    // ---- error surfacing ----
    //
    // Errors are identified by chat + gen + type: a run stops at its first
    // error, so this names exactly one failure. The key is remembered per
    // tab (sessionStorage) so a historical error is toasted at most once
    // per tab, while a new tab still learns why the last run failed.
    function errorKey(gen, evt) {
        var e = evt && evt.error ? evt.error : {};
        return subscribedTitle + '|' + gen + '|' + (e.type || 'error');
    }

    function errorSeen(key) {
        try {
            return sessionStorage.getItem('dschat_error_seen:' + key) === '1';
        } catch (e) {
            return false;
        }
    }

    function markErrorSeen(key) {
        try {
            sessionStorage.setItem('dschat_error_seen:' + key, '1');
        } catch (e) {
            // storage unavailable (privacy mode, quota): fall back to
            // per-page memory, i.e. the toast repeats on the next load
        }
    }

    // Historical failure: notify, but never render a message-like box.
    function notifyHistoricalError(evt) {
        var e = evt && evt.error;
        if (e) {
            showToast(e.detail || e.type || 'Unknown error');
        }
    }

    // Surfaces one error exactly once per subscription. Live errors get the
    // in-flow box; historical ones only a toast, and only the first time
    // this tab hears about them.
    function surfaceError(item) {
        var key = errorKey(item.gen, item.evt);
        if (shownErrors[key]) {
            return;
        }
        shownErrors[key] = true;
        if (!item.stale) {
            markErrorSeen(key);
            applyEvent('error', item.evt, false, 0);
            return;
        }
        if (!errorSeen(key)) {
            markErrorSeen(key);
            notifyHistoricalError(item.evt);
        }
    }

    function settleReady() {
        if (!readyResolve) return;
        var resolve = readyResolve;
        readyResolve = null;
        resolve();
    }

    function switchChat(title) {
        disconnect();
        if (!title) return Promise.resolve();
        subscribedTitle = title;
        var ready = new Promise(function (resolve) {
            readyResolve = resolve;
        });
        var es = new EventSource('api/chat/stream?title=' + encodeURIComponent(title));
        evtSource = es;
        es.addEventListener('sync', function (e) {
            var d;
            try {
                d = JSON.parse(e.data);
            } catch (err) {
                return;
            }
            onSync(d);
        });
        STREAM_EVENT_TYPES.forEach(function (t) {
            es.addEventListener(t, function (e) {
                var evt;
                try {
                    evt = JSON.parse(e.data);
                } catch (err) {
                    return;
                }
                onStreamEvent(t, evt);
            });
        });
        es.addEventListener('idle', function () {
            onIdle();
        });
        es.onerror = function () {
            // CLOSED is terminal (the server answered the stream request
            // with a non-200, e.g. a proxy that does not pass SSE through):
            // no sync will ever arrive, so the history would never render.
            // Fall back to a plain load; the streaming layer just stays
            // empty. CONNECTING errors are network blips that the browser
            // retries by itself, and the resync then loads the history.
            if (es.readyState !== EventSource.CLOSED || subscribedTitle !== title) {
                return;
            }
            settleReady();
            ChatList.loadMessages();
        };
        // EventSource auto-reconnects on errors; the server resends "sync"
        // on every reconnect, which resets and replays the streaming layer.
        return ready;
    }

    function onSync(d) {
        curGen = d.gen;
        nextSeq = d.saved_pos || 0;
        pending = [];
        applied = [];
        shownErrors = {};
        // The sync's errors belong to the run of d.gen. With running:false
        // that run is already over — it failed before this subscription
        // attached — so its errors are history (toast once), not a live
        // failure of this view.
        pendingErrors = (d.errors || []).map(function (evt) {
            return {evt: evt, gen: d.gen, stale: !d.running};
        });
        historyReady = false;
        resetStreamDOM();
        setRunning(!!d.running);
        // The server sends "idle" right after this sync's replay when the
        // chat is not running. That idle carries nothing new: the history
        // load below reads the disk after the sync's baseline, so it
        // already shows everything on disk. Reloading on it would double
        // the GETs of every page open, chat switch and SSE reconnect.
        idleAfterSync = !d.running;
        // The SSE stream re-syncs after every reconnect. A reconnect may
        // follow a backend restart, which resets the server mode to
        // readonly; re-fetch it so the Read/Write/Sudo UI stays truthful.
        if (window.DsApp && window.DsApp.refreshMode) {
            window.DsApp.refreshMode();
        }
        // re-baseline history; onHistoryLoaded will flush pending events.
        // The promise returned by switchChat settles with this load.
        Promise.resolve(ChatList.loadMessages()).then(settleReady, settleReady);
    }

    function onStreamEvent(type, evt) {
        // Error events are never persisted; they must always be shown
        // regardless of the saved_pos / seq alignment (see failChat).
        // A live error is a failure this subscription witnessed: it gets
        // the in-flow box, once (the sync may carry the same error too).
        if (type === 'error') {
            if (!historyReady) {
                pendingErrors.push({evt: evt, gen: curGen, stale: false});
                return;
            }
            surfaceError({evt: evt, gen: curGen, stale: false});
            return;
        }
        var seq = nextSeq++;
        if (!historyReady) {
            pending.push({seq: seq, type: type, evt: evt});
            return;
        }
        if (seq < historySavedPos) {
            return; // already persisted, rendered as part of history
        }
        applyEvent(type, evt, true, seq);
    }

    function onIdle() {
        // Only a genuine running -> idle transition (inference just
        // finished) warrants the stop sound. The server also emits idle
        // on every connect/sync of an already-idle chat, so switching
        // chats or SSE reconnects must not beep.
        var wasRunning = isRunning;
        setRunning(false);
        applied = [];
        pending = [];
        if (wasRunning) {
            setStopSoundFlag();
        }
        // The idle closing a sync{running:false} handshake has nothing to
        // reload: the sync's own history load already read the disk after
        // the baseline (see onSync), and no save can happen without a run,
        // i.e. without another sync in between.
        if (idleAfterSync) {
            idleAfterSync = false;
            return;
        }
        // disk is now authoritative; replace the streaming layer
        ChatList.loadMessages();
    }

    // Called by ChatList.loadMessages after history has been re-rendered.
    // saved_pos tells us exactly which stream events are already on disk.
    function onHistoryLoaded(savedPos) {
        historySavedPos = savedPos || 0;
        historyReady = true;
        var kept = [];
        pending.forEach(function (p) {
            if (p.seq >= historySavedPos) {
                kept.push({seqStart: p.seq, seqEnd: p.seq, type: p.type, evt: p.evt});
            }
        });
        pending = [];
        // drop events that have been persisted since (saves happen at
        // message boundaries, so an entry is either fully saved or not)
        applied = applied.filter(function (a) {
            return a.seqEnd >= historySavedPos;
        });
        applied = mergeEvents(applied.concat(kept));
        replayApplied();
        // errors from the sync payload and from live events that arrived
        // before history was ready: show them now, after history has been
        // re-rendered, so tool-call highlighting can find its DOM. Live
        // failures go first: when the same error is both carried by the
        // sync and replayed as an event, the live copy must win so it gets
        // the in-flow box instead of the historical toast.
        if (pendingErrors.length) {
            var errs = pendingErrors;
            pendingErrors = [];
            errs.sort(function (a, b) {
                return (a.stale ? 1 : 0) - (b.stale ? 1 : 0);
            });
            errs.forEach(surfaceError);
        }
    }

    // merge adjacent delta events of the same kind so replays stay cheap
    function mergeEvents(list) {
        var out = [];
        list.forEach(function (item) {
            var last = out[out.length - 1];
            if (last && last.type === item.type
                && (item.type === 'delta' || item.type === 'reasoning_delta')) {
                last.evt = {content: (last.evt.content || '') + (item.evt.content || '')};
                last.seqEnd = item.seqEnd;
                return;
            }
            if (item.type === 'delta' || item.type === 'reasoning_delta') {
                out.push({
                    seqStart: item.seqStart,
                    seqEnd: item.seqEnd,
                    type: item.type,
                    evt: {content: item.evt.content || ''}
                });
            } else {
                out.push(item);
            }
        });
        return out;
    }

    function replayApplied() {
        resetStreamDOM();
        // Replay applies merged segments back to back; the throttle's time
        // check would drop all but the first, so replay renders are forced
        // and the tail is flushed explicitly.
        replaying = true;
        try {
            applied.forEach(function (a) {
                applyEvent(a.type, a.evt, false, 0);
            });
        } finally {
            replaying = false;
        }
        flushReasoning();
    }

    function resetStreamDOM() {
        reasoningPendingEl = null;
        // the queue's elements are removed with the layer below; replay
        // re-renders everything from the buffers anyway
        deferredRenders = [];
        var container = document.getElementById('messages');
        container.querySelectorAll('.stream-live').forEach(function (el) {
            el.remove();
        });
        currentAssistant = null;
    }

    // assistant_done and usage are recorded too: they produce no DOM, but
    // assistant_done acts as a barrier so deltas of two different assistant
    // messages never merge across a save boundary, and usage carries the
    // live Ctx count that a mid-run reconnect must restore on replay.
    function isDomEvent(type) {
        return type === 'delta' || type === 'reasoning_delta'
            || type === 'tool_call' || type === 'tool_result' || type === 'user_added'
            || type === 'assistant_done' || type === 'usage';
    }

    function applyEvent(type, evt, record, seq) {
        // Any event that is not a reasoning delta must see the reasoning
        // buffer fully rendered first (stream tail + block ordering).
        if (type !== 'reasoning_delta') {
            flushReasoning();
        }
        switch (type) {
            case 'delta':
                appendToAssistant(evt.content || '', 'content');
                break;
            case 'reasoning_delta':
                appendToAssistant(evt.content || '', 'reasoning', replaying);
                break;
            case 'tool_call':
                if (evt.tool_call && !(window.NoobMode && window.NoobMode.isActive())) {
                    appendToolCall(evt.tool_call);
                }
                break;
            case 'tool_result':
                if (evt.tool_result && !(window.NoobMode && window.NoobMode.isActive())) {
                    appendToolResult(evt.tool_result.message);
                }
                break;
            case 'user_added':
                appendUserMessage(evt.content || '');
                break;
            case 'assistant_done':
                // next stream segment starts a new assistant message
                currentAssistant = null;
                break;
            case 'usage':
                // Live input-token count of the just-finished LLM request.
                // Without this, the Ctx counter would stay frozen at the
                // pre-run value for the whole run (which can span many
                // requests with tools/auto-continue) and only update on
                // the next history reload.
                ChatList.updateContextSize(evt.prompt_tokens || 0);
                break;
            case 'error':
                if (evt.error && evt.error.ids) {
                    evt.error.ids.forEach(function (id) {
                        var el = document.querySelector('.tool-call-item[data-tool-call-id="' + id + '"]');
                        if (el) {
                            el.classList.add('highlight-error');
                            setTimeout(function () {
                                el.classList.remove('highlight-error');
                            }, 5000);
                        }
                    });
                }
                if (evt.error) {
                    showToast(evt.error.detail || evt.error.type || 'Unknown error');
                    // Also render a stream-live error div so the failure is
                    // visible in the message flow immediately. It is purely
                    // transient: errors are never persisted to the chat file,
                    // and this div is removed on the next stream resync
                    // (resetStreamDOM).
                    appendErrorMessage(evt.error);
                }
                break;
        }
        if (record && isDomEvent(type)) {
            pushApplied(type, evt, seq);
        }
    }

    function pushApplied(type, evt, seq) {
        var last = applied[applied.length - 1];
        if (last && last.type === type && (type === 'delta' || type === 'reasoning_delta')) {
            last.evt.content = (last.evt.content || '') + (evt.content || '');
            last.seqEnd = seq;
            return;
        }
        if (type === 'delta' || type === 'reasoning_delta') {
            applied.push({seqStart: seq, seqEnd: seq, type: type, evt: {content: evt.content || ''}});
        } else {
            applied.push({seqStart: seq, seqEnd: seq, type: type, evt: evt});
        }
    }

    // ---- send / interrupt ----

    async function doInterrupt() {
        var title = ChatList.getCurrentTitle();
        try {
            var resp = await fetch('api/chat/interrupt', {
                method: 'POST',
                headers: {'Content-Type': 'application/json'},
                body: JSON.stringify({title: title})
            });
            if (!resp.ok) {
                var err = await resp.json();
                showToast('Interrupt failed: ' + (err.error || 'Unknown'));
                return;
            }
            var data = await resp.json();
            // Do not optimistically switch to Send. Some tools (e.g. CLI
            // tools) may ignore the interrupt and keep running; the SSE
            // stream remains authoritative and will emit idle only when the
            // run has truly stopped.
            if (data && data.accepted === false) {
                setRunning(false);
            }
        } catch (e) {
            showToast('Interrupt failed: ' + (e.message || e));
        }
    }

    async function doContinue(forcedInput) {
        clearStopSoundFlag();
        var title = ChatList.getCurrentTitle();
        if (!title) {
            showToast('Please create or open a session');
            return;
        }

        if (await reopenPendingAsk(title)) {
            showToast('Please answer the pending question first');
            return;
        }

        var inputArea = document.getElementById('user-input');
        var input = forcedInput !== undefined ? forcedInput : inputArea.value.trim();
        var autoContinue = document.getElementById('auto-continue').checked;
        if (forcedInput === undefined) {
            inputArea.value = '';
        }

        try {
            var resp = await fetch('api/chat/continue', {
                method: 'POST',
                headers: {'Content-Type': 'application/json'},
                body: JSON.stringify({
                    title: title,
                    input: input || '',
                    auto_continue: autoContinue
                })
            });
            if (!resp.ok) {
                var err = await resp.json();
                showToast(err.error || 'Unknown');
                return;
            }
            // running state and rendering are driven by the SSE subscription
            setRunning(true);
        } catch (e) {
            showToast('Continue error: ' + (e.message || e));
        }
    }

    async function reopenPendingAsk(title) {
        try {
            var resp = await fetch('api/chats/' + encodeURIComponent(title));
            if (!resp.ok) return false;
            var chat = await resp.json();
            var pendingAsk = getPendingAsk(chat);
            if (!pendingAsk) return false;
            showAskUserModal(pendingAsk);
            return true;
        } catch (e) {
            return false;
        }
    }

    // ---- streaming DOM builders (all elements tagged .stream-live) ----

    // Same .msg-actions bar as history renders (messages.js), attached to
    // streaming-layer blocks so every new message shows its buttons right
    // away — including Copy, which works fully from the locally
    // accumulated text. The mutating buttons (Edit/Del/InsB/InsA/Approve)
    // have no persisted message index yet and the server answers message
    // mutations with 409 while the chat runs, so editor.js alerts on click;
    // when the run finishes, the idle reload replaces the layer with a
    // history render and they become functional. Keeping the markup
    // identical to messages.js means the hover CSS applies unchanged.
    function appendStreamActions(div, role) {
        var actions = document.createElement('div');
        actions.className = 'msg-actions';
        var isReadonly = window.DsApp && window.DsApp.getMode && window.DsApp.getMode() === 'readonly';
        var isNoob = window.NoobMode && window.NoobMode.isActive();
        // History shows Del in readonly only on the very last message (a
        // stopgap to trim a bad tail once the chat is idle). Streaming
        // blocks are all mid-run: their Del could only ever alert (the
        // server rejects message mutations with 409 while running), and the
        // layer is replaced by a history render when the run ends, so in
        // readonly they show no Del at all instead of rows of dead ones.
        var showDel = !isReadonly && !isNoob;
        if (isReadonly) {
            if (role === 'assistant') {
                actions.innerHTML = '<button class="btn-approve-msg" title="Toggle Approve">Approve</button>'
                    + (showDel ? '<button class="btn-del-msg" title="Delete">Del</button>' : '')
                    + '<button class="btn-copy-msg" title="Copy content">Copy</button>';
            } else {
                actions.innerHTML = (showDel ? '<button class="btn-del-msg" title="Delete">Del</button>' : '')
                    + '<button class="btn-copy-msg" title="Copy content">Copy</button>';
            }
        } else {
            actions.innerHTML = '<button class="btn-edit-msg" title="Edit">Edit</button>'
                + '<button class="btn-del-msg" title="Delete">Del</button>'
                + '<button class="btn-insb-msg" title="Insert Before">InsB</button>'
                + '<button class="btn-insa-msg" title="Insert After">InsA</button>'
                + '<button class="btn-copy-msg" title="Copy content">Copy</button>';
        }
        div.appendChild(actions);
    }

    function getOrCreateAssistant() {
        var container = document.getElementById('messages');

        if (currentAssistant && currentAssistant.parentNode === container) {
            return currentAssistant;
        }

        if (currentAssistant) {
            currentAssistant.remove();
        }
        currentAssistant = document.createElement('div');
        currentAssistant.className = 'message role-assistant assistant-streaming stream-live';
        appendStreamActions(currentAssistant, 'assistant');
        container.appendChild(currentAssistant);
        scrollIfNearBottom(container);
        return currentAssistant;
    }

    function appendToAssistant(text, field, force) {
        var el = getOrCreateAssistant();
        if (field === 'reasoning') {
            var reasoningEl = el.querySelector('.reasoning-block');
            if (!reasoningEl) {
                reasoningEl = document.createElement('div');
                reasoningEl.className = 'reasoning-block';
                var toggle = document.createElement('div');
                toggle.className = 'reasoning-toggle';
                toggle.textContent = 'Reasoning ▶';
                var contentEl = document.createElement('div');
                // keep .reasoning-content (queried below), add .msg-content
                // to reuse the markdown typography rules
                contentEl.className = 'msg-content reasoning-content';
                contentEl.style.display = 'none';
                contentEl.dataset.rawText = '';
                toggle.addEventListener('click', function () {
                    if (contentEl.style.display === 'none') {
                        contentEl.style.display = 'block';
                        toggle.textContent = 'Reasoning ▼';
                    } else {
                        contentEl.style.display = 'none';
                        toggle.textContent = 'Reasoning ▶';
                    }
                });
                reasoningEl.appendChild(toggle);
                reasoningEl.appendChild(contentEl);
                el.appendChild(reasoningEl);
            }
            var contentEl = reasoningEl.querySelector('.reasoning-content');
            // The buffer is always updated; only the DOM write is throttled.
            contentEl.dataset.rawText = (contentEl.dataset.rawText || '') + text;
            if (renderReasoning(contentEl, force)) {
                scrollIfNearBottom(document.getElementById('messages'));
            }
            return;
        }
        // The reasoning block's content also carries .msg-content (for
        // markdown typography) - exclude it, or content deltas would
        // land inside the reasoning block.
        var contentEl = el.querySelector('.msg-content:not(.reasoning-content)');
        if (!contentEl) {
            contentEl = document.createElement('div');
            contentEl.className = 'msg-content';
            contentEl.dataset.rawText = '';
            el.appendChild(contentEl);
        }
        // Content is NOT throttled: only reasoning reaches pathological
        // sizes in practice (long-CoT models); normal answers stay live.
        // A held selection defers the write (selection-safe rendering);
        // the buffer above stays authoritative and the deferred render
        // reads it at flush time, so nothing is ever lost. Math renders
        // through MathRender (memoized: ~0.5ms for a formula-heavy
        // message) so per-delta full re-parses stay cheap.
        contentEl.dataset.rawText = (contentEl.dataset.rawText || '') + text;
        renderOrDefer(contentEl, function () {
            contentEl.innerHTML = MathRender.parse(contentEl.dataset.rawText);
        });
        scrollIfNearBottom(document.getElementById('messages'));
    }

    function appendToolCall(tc) {
        var fn = tc.function || {};
        var name = fn.name || '';
        var args = fn.arguments || '{}';
        var id = tc.id || '';

        var el = getOrCreateAssistant();
        var tcBlock = el.querySelector('.tool-calls-block');
        if (!tcBlock) {
            tcBlock = document.createElement('div');
            tcBlock.className = 'tool-calls-block';
            var tcToggle = document.createElement('div');
            tcToggle.className = 'tool-calls-toggle';
            tcToggle.textContent = 'Tool Calls (1) ▶';
            var tcl = document.createElement('div');
            tcl.className = 'tool-calls-list';
            tcl.style.display = 'none';
            tcToggle.addEventListener('click', function () {
                var count = tcl.querySelectorAll('.tool-call-item').length;
                if (tcl.style.display === 'none') {
                    tcl.style.display = 'flex';
                    tcToggle.textContent = 'Tool Calls (' + count + ') ▼';
                } else {
                    tcl.style.display = 'none';
                    tcToggle.textContent = 'Tool Calls (' + count + ') ▶';
                }
            });
            tcBlock.appendChild(tcToggle);
            tcBlock.appendChild(tcl);
            el.appendChild(tcBlock);
        }

        var tcl = tcBlock.querySelector('.tool-calls-list');
        var tcToggle = tcBlock.querySelector('.tool-calls-toggle');

        var existing = tcl.querySelector('.tool-call-item[data-tool-call-id="' + id + '"]');
        var item;
        if (existing) {
            item = existing;
        } else {
            item = document.createElement('div');
            item.className = 'tool-call-item';
            item.dataset.toolCallId = id;
            tcl.appendChild(item);
        }

        try {
            var formatted = JSON.stringify(JSON.parse(args), null, 2);
        } catch (e) {
            formatted = args;
        }
        // Streaming tool arguments rewrite the item per delta: defer the
        // write while a selection holds it (name/formatted are captured
        // per event and a deferred fn is replaced by the next delta's, so
        // the flush always renders the newest arguments).
        renderOrDefer(item, function () {
            item.innerHTML = '<div class="tool-call-name">' + Messages.escHtml(name) + '</div>'
                + '<div class="tool-call-args">' + Messages.escHtml(formatted) + '</div>';
        });

        var count = tcl.querySelectorAll('.tool-call-item').length;
        if (tcl.style.display === 'none') {
            tcToggle.textContent = 'Tool Calls (' + count + ') ▶';
        } else {
            tcToggle.textContent = 'Tool Calls (' + count + ') ▼';
        }

        scrollIfNearBottom(document.getElementById('messages'));
    }

    function appendToolResult(msg) {
        var container = document.getElementById('messages');
        var div = document.createElement('div');
        div.className = 'message role-tool stream-live';

        var headerDiv = document.createElement('div');
        headerDiv.className = 'msg-header';
        headerDiv.innerHTML = '<span class="msg-role">TOOL</span><span class="msg-tags"><span class="msg-tag">' + Messages.escHtml(msg.name || '') + '</span></span>';

        var contentDiv = document.createElement('div');
        contentDiv.className = 'msg-content';
        contentDiv.style.display = 'none';
        contentDiv.innerHTML = '<pre><code>' + Messages.escHtml(msg.content || '') + '</code></pre>';
        contentDiv.dataset.rawText = msg.content || '';

        var toolToggle = document.createElement('span');
        toolToggle.className = 'tool-result-toggle';
        toolToggle.textContent = ' ▶';
        toolToggle.addEventListener('click', function (e) {
            e.stopPropagation();
            if (contentDiv.style.display === 'none') {
                contentDiv.style.display = 'block';
                toolToggle.textContent = ' ▼';
            } else {
                contentDiv.style.display = 'none';
                toolToggle.textContent = ' ▶';
            }
        });
        headerDiv.appendChild(toolToggle);

        div.appendChild(headerDiv);
        div.appendChild(contentDiv);
        appendStreamActions(div, 'tool');
        container.appendChild(div);

        currentAssistant = null;
        scrollIfNearBottom(document.getElementById('messages'));
    }

    function appendUserMessage(content) {
        var container = document.getElementById('messages');

        var emptyState = container.querySelector('.empty-state');
        if (emptyState) {
            emptyState.remove();
        }

        var div = document.createElement('div');
        div.className = 'message role-user stream-live';
        div.innerHTML = '<div class="msg-header"><span class="msg-role">USER</span></div>'
            + '<div class="msg-content">' + MathRender.parse(content) + '</div>';
        var contentEl = div.querySelector('.msg-content');
        if (contentEl) {
            contentEl.dataset.rawText = content;
        }
        appendStreamActions(div, 'user');
        container.appendChild(div);
        scrollIfNearBottom(container);
    }

    function appendErrorMessage(err) {
        var container = document.getElementById('messages');
        var div = document.createElement('div');
        div.className = 'message role-error stream-live';
        div.innerHTML = '<div class="msg-header"><span class="msg-role">ERROR</span></div>'
            + '<div class="msg-content">' + Messages.escHtml(err.detail || err.type || 'Unknown error') + '</div>';
        container.appendChild(div);
        scrollIfNearBottom(container);
    }

    // ---- stop sound ----

    function setStopSoundFlag() {
        stopSoundFlag = true;
        lastSoundAt = 0;
        updateMuteButton();
        pollStopSound();
    }

    function clearStopSoundFlag() {
        stopSoundFlag = false;
        updateMuteButton();
    }

    function pollStopSound() {
        if (!stopSoundFlag) return;
        if (localStorage.getItem('stop_sound') !== 'true') {
            clearStopSoundFlag();
            return;
        }

        var now = Date.now();
        if (now - lastSoundAt < 1000) return;
        lastSoundAt = now;
        playBeep();

        if (localStorage.getItem('loop_stop_sound') !== 'true') {
            clearStopSoundFlag();
        }
    }

    function updateMuteButton() {
        var btn = document.getElementById('btn-mute-sound');
        if (!btn) return;
        btn.style.display = stopSoundFlag
        && localStorage.getItem('stop_sound') === 'true'
        && localStorage.getItem('loop_stop_sound') === 'true' ? '' : 'none';
    }

    function playBeep() {
        try {
            var AudioCtx = window.AudioContext || window.webkitAudioContext;
            if (!AudioCtx) return;
            if (!stopSoundContext) stopSoundContext = new AudioCtx();
            var ctx = stopSoundContext;
            if (ctx.state === 'suspended') ctx.resume();

            var osc = ctx.createOscillator();
            var gain = ctx.createGain();
            osc.type = 'sine';
            osc.frequency.setValueAtTime(880, ctx.currentTime);
            osc.frequency.setValueAtTime(660, ctx.currentTime + 0.12);
            gain.gain.setValueAtTime(0.001, ctx.currentTime);
            gain.gain.exponentialRampToValueAtTime(0.35, ctx.currentTime + 0.02);
            gain.gain.exponentialRampToValueAtTime(0.001, ctx.currentTime + 0.38);
            osc.connect(gain);
            gain.connect(ctx.destination);
            osc.start();
            osc.stop(ctx.currentTime + 0.4);
        } catch (e) {
        }
    }

    // ---- ask_user ----

    function extractAskQuestion(tc) {
        var args = tc && tc.function ? tc.function.arguments : '{}';
        try {
            var parsed = JSON.parse(args || '{}');
            return parsed.question || parsed.prompt || 'The assistant needs more information.';
        } catch (e) {
            return 'The assistant needs more information.';
        }
    }

    function getPendingAsk(chat) {
        if (!chat || !chat.messages || chat.messages.length === 0) return null;
        var idx = chat.messages.length - 1;
        var answered = {};
        while (idx >= 0 && chat.messages[idx].role === 'tool') {
            answered[chat.messages[idx].tool_call_id] = true;
            idx--;
        }
        var assistant = chat.messages[idx];
        if (!assistant || assistant.role !== 'assistant' || !assistant.tool_calls || assistant.tool_calls.length === 0) return null;

        var questions = [];
        assistant.tool_calls.forEach(function (tc) {
            if (tc && tc.function && tc.function.name === 'ask_user' && tc.id && !answered[tc.id]) {
                questions.push({toolCall: tc, question: extractAskQuestion(tc)});
            }
        });
        if (questions.length === 0) return null;
        return {messageIndex: idx, questions: questions};
    }

    function maybeShowAskUser(chat) {
        if (isRunning) return;
        var pending = getPendingAsk(chat);
        if (!pending) {
            hideAskUserModal();
            return;
        }
        var key = pending.questions.map(function (q) {
            return q.toolCall.id;
        }).join('|');
        if (activeAskKey === key) return;
        showAskUserModal(pending);
    }

    function showAskUserModal(pending) {
        var overlay = document.getElementById('ask-user-overlay');
        var listEl = document.getElementById('ask-user-list');
        if (!overlay || !listEl) return;

        activeAskKey = pending.questions.map(function (q) {
            return q.toolCall.id;
        }).join('|');
        listEl.innerHTML = '';
        pending.questions.forEach(function (q, index) {
            var item = document.createElement('div');
            item.className = 'ask-user-item';
            item.dataset.toolCallId = q.toolCall.id;

            var question = document.createElement('div');
            question.className = 'ask-user-question';
            question.textContent = q.question;

            var textarea = document.createElement('textarea');
            textarea.className = 'ask-user-answer';
            textarea.placeholder = 'Type your answer...';
            textarea.rows = 4;

            var row = document.createElement('div');
            row.className = 'ask-user-item-actions';
            var status = document.createElement('span');
            status.className = 'ask-user-status';
            var saveBtn = document.createElement('button');
            saveBtn.type = 'button';
            saveBtn.textContent = 'Save';
            saveBtn.addEventListener('click', function () {
                saveAskAnswer(pending, q, textarea, saveBtn, status, item);
            });

            row.appendChild(status);
            row.appendChild(saveBtn);
            item.appendChild(question);
            item.appendChild(textarea);
            item.appendChild(row);
            listEl.appendChild(item);

            if (index === 0) {
                setTimeout(function () {
                    textarea.focus();
                }, 0);
            }
        });
        overlay.classList.remove('hidden');
    }

    async function saveAskAnswer(pending, q, textarea, saveBtn, status, item) {
        var answer = textarea.value.trim();
        if (!answer) return;
        saveBtn.disabled = true;
        saveBtn.textContent = 'Saving...';
        status.textContent = '';
        try {
            var title = ChatList.getCurrentTitle();
            var chatResp = await fetch('api/chats/' + encodeURIComponent(title));
            if (!chatResp.ok) throw new Error('Failed to reload chat');
            var chat = await chatResp.json();
            var resp = await fetch('api/chat/' + encodeURIComponent(title) + '/message/' + chat.messages.length, {
                method: 'POST',
                headers: {'Content-Type': 'application/json'},
                body: JSON.stringify({
                    role: 'tool',
                    name: 'ask_user',
                    tool_call_id: q.toolCall.id,
                    content: answer,
                    send_to_server: true
                })
            });
            if (!resp.ok) {
                var data = await resp.json();
                throw new Error(data.error || 'Failed to save answer');
            }

            textarea.disabled = true;
            saveBtn.textContent = 'Saved';
            status.textContent = 'Saved';
            item.classList.add('saved');

            if (allAskAnswersSaved()) {
                closeAskUserModal();
                await ChatList.loadMessages();
                doContinue('');
            }
        } catch (e) {
            saveBtn.disabled = false;
            saveBtn.textContent = 'Save';
            status.textContent = e.message || 'Failed';
        }
    }

    function allAskAnswersSaved() {
        var items = document.querySelectorAll('#ask-user-list .ask-user-item');
        if (!items.length) return false;
        for (var i = 0; i < items.length; i++) {
            if (!items[i].classList.contains('saved')) return false;
        }
        return true;
    }

    function closeAskUserModal() {
        hideAskUserModal();
        clearStopSoundFlag();
    }

    function hideAskUserModal() {
        var overlay = document.getElementById('ask-user-overlay');
        if (overlay) overlay.classList.add('hidden');
        activeAskKey = null;
    }

    document.getElementById('ask-user-close').addEventListener('click', closeAskUserModal);
    document.getElementById('ask-user-cancel').addEventListener('click', closeAskUserModal);
    document.getElementById('ask-user-overlay').addEventListener('click', function (e) {
        if (e.target === this) closeAskUserModal();
    });
    document.addEventListener('keydown', clearStopSoundFlag);
    document.addEventListener('mousemove', clearStopSoundFlag);

    var muteBtn = document.getElementById('btn-mute-sound');
    if (muteBtn) {
        muteBtn.addEventListener('click', clearStopSoundFlag);
    }
    setInterval(pollStopSound, 1000);

    window.AskUserPrompt = {
        maybeShow: maybeShowAskUser,
        updateMuteButton: updateMuteButton
    };

    window.ContinueModule = {
        isRunning: function () {
            return isRunning;
        },
        doInterrupt: doInterrupt,
        switchChat: switchChat,
        disconnect: disconnect,
        onHistoryLoaded: onHistoryLoaded
    };
})();
