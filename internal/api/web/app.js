/* TresorBot owner dashboard.
 *
 * One file, no build step, no framework: the page is small enough that a
 * dependency would cost more than it saves. Everything is rendered from data
 * the API already returns.
 *
 * Two rules shape the code below.
 *
 * 1. Render, do not mutate. Each tab builds its own DOM from a fresh read, so a
 *    stale card cannot linger after a change made elsewhere. The one exception
 *    is text fields that save on blur: they keep their own text while the rest
 *    of the card is rebuilt, because stealing focus mid-edit is worse than a
 *    stale heading.
 * 2. Say what happened. Every button that writes reports its outcome in the
 *    status line, and every failure keeps what the owner typed.
 */
(() => {
'use strict';

const TABS = [
    { id: 'bots', label: 'Bots' },
    { id: 'attention', label: 'Needs attention' },
    { id: 'earth', label: 'Earth' },
    { id: 'environments', label: 'Environments' },
    { id: 'memory', label: 'Memory' },
    { id: 'settings', label: 'Settings' },
];

// Only these states mean work is over and can never continue.
const TERMINAL = new Set(['completed', 'failed', 'cancelled']);

const $ = (sel) => document.querySelector(sel);

let csrf = '';
let authenticated = false;
let current = 'bots';
// The currently open task detail, so a live event can refresh it in place.
let openTask = '';
// Memory editor state survives tab switches, because losing an unsaved document
// to a stray click is unacceptable.
const memoryState = { scope: 'shared', path: '', revision: '', content: '', dirty: false };

/* ============================================================
   Small DOM helpers
   ============================================================ */

// el builds an element with text content, which is set with textContent and so
// is never parsed as HTML. Everything the owner sees comes from this.
function el(tag, text, cls) {
    const n = document.createElement(tag);
    if (text !== undefined && text !== null) n.textContent = String(text);
    if (cls) n.className = cls;
    return n;
}

function frag(...nodes) {
    const f = document.createDocumentFragment();
    for (const n of nodes) if (n) f.append(n);
    return f;
}

function say(text, isError) {
    const s = $('#status');
    s.textContent = text || '';
    s.className = isError ? 'error' : '';
}

// withBusy disables the button while its action runs, so a double click cannot
// create two bots. It also swallows the click event, which keeps a button
// inside a form from submitting it and reloading the page.
function withBusy(button, fn) {
    return async (event) => {
        if (event && typeof event.preventDefault === 'function') event.preventDefault();
        if (button.disabled) return;
        button.disabled = true;
        try {
            await fn();
        } catch (e) {
            say(e.message || String(e), true);
        } finally {
            button.disabled = false;
        }
    };
}

function btn(parent, label, fn, cls) {
    const b = el('button', label, cls || 'btn-small');
    b.type = 'button';
    b.onclick = withBusy(b, fn);
    parent.append(b);
    return b;
}

function panel(title) {
    const root = el('div');
    const head = el('div', null, 'header-actions');
    head.append(el('h2', title));
    root.append(head);
    const body = el('div');
    root.append(body);
    root.body = body;
    return root;
}

function empty(title, hint, icon) {
    const box = el('div', null, 'empty');
    box.append(el('div', icon || '·', 'empty-icon'));
    box.append(el('p', title));
    if (hint) box.append(el('p', hint, 'empty-hint'));
    return box;
}

function card() { return el('div', null, 'card'); }

function field(parent, label, value, tag) {
    const l = el('label', label);
    const i = el(tag || 'input');
    i.value = value === undefined || value === null ? '' : String(value);
    l.append(i);
    parent.append(l);
    return i;
}

function checkbox(parent, label, checked) {
    const l = el('label', null, 'checkbox');
    const i = el('input');
    i.type = 'checkbox';
    i.checked = !!checked;
    l.append(i, el('span', label));
    parent.append(l);
    return i;
}

// One dropdown is open at a time. Kept here so opening a second closes the
// first, which is what a pointer user assumes after clicking somewhere else.
let closeOpenMenu = null;
let menuSeq = 0;

// dropdown builds a select: a themed trigger plus a listbox.
//
// A native <select> is deliberately not used. Its popup is drawn by the
// operating system and cannot be themed, so beside the rest of the page it
// reads as a different widget -- the same reason Tresor's routing mode picker
// is a button and a list. This mirrors that component: same classes, same
// keyboard handling, same behaviour where a failed save reverts the label.
//
// options  [{label, value}]
// onPick   called with the chosen value. The trigger shows the choice at once;
//          if onPick throws, the label reverts so the control never claims a
//          value the server rejected.
function dropdown(parent, label, options, current, onPick) {
    // Deliberately not a <label>: a label forwards clicks on anything inside it
    // to its control, so clicking an option would also click the trigger and
    // reopen the menu that was just dismissed.
    const wrap = el('div', null, 'dropdown-field');
    if (label) wrap.append(el('div', label, 'dropdown-label'));
    const picker = el('div', null, 'dropdown-picker');
    const trigger = el('button', null, 'dropdown-trigger');
    trigger.type = 'button';
    trigger.setAttribute('aria-haspopup', 'listbox');
    trigger.setAttribute('aria-expanded', 'false');

    const menu = el('div', null, 'dropdown-menu');
    menu.id = 'dropdown-menu-' + (++menuSeq);
    menu.hidden = true;
    menu.setAttribute('role', 'listbox');
    if (label) menu.setAttribute('aria-label', label);
    trigger.setAttribute('aria-controls', menu.id);

    let chosen = current;

    function labelFor(value) {
        const found = options.find(o => o.value === value);
        return found ? found.label : (options[0] || {}).label || '';
    }
    function setLabel(value) {
        const text = labelFor(value);
        trigger.textContent = text;
        trigger.setAttribute('aria-label', label ? label + ': ' + text : text);
        items.forEach((item, i) => item.setAttribute('aria-selected', String(options[i].value === value)));
    }

    const items = options.map(({ value, label: text }) => {
        const option = el('div', text, 'dropdown-option');
        option.tabIndex = -1;
        option.setAttribute('role', 'option');
        option.setAttribute('aria-selected', String(value === current));
        option.onclick = () => choose(value);
        menu.append(option);
        return option;
    });

    function dismiss(restoreFocus) {
        menu.hidden = true;
        trigger.setAttribute('aria-expanded', 'false');
        document.removeEventListener('pointerdown', onOutside);
        window.removeEventListener('resize', dismiss);
        window.removeEventListener('scroll', onScroll, true);
        if (closeOpenMenu === dismiss) closeOpenMenu = null;
        if (restoreFocus && trigger.isConnected) trigger.focus();
    }
    const onOutside = (event) => { if (!picker.contains(event.target)) dismiss(); };
    const onScroll = (event) => { if (!menu.contains(event.target)) dismiss(); };

    function open() {
        if (closeOpenMenu) closeOpenMenu();
        menu.hidden = false;
        trigger.setAttribute('aria-expanded', 'true');
        // Fixed positioning against the trigger's own rectangle, flipped above
        // when there is no room below, so a menu near the bottom stays visible.
        const rect = trigger.getBoundingClientRect();
        menu.style.left = Math.max(8, Math.min(rect.left, window.innerWidth - menu.offsetWidth - 8)) + 'px';
        // Flip above the trigger when there is no room below, and clamp into the
        // viewport in either direction: a control near the bottom of a long pane
        // would otherwise open a menu that cannot be seen or reached.
        const below = rect.bottom + menu.offsetHeight + 12 > window.innerHeight;
        const top = below ? rect.top - menu.offsetHeight - 6 : rect.bottom + 6;
        menu.style.top = Math.max(8, Math.min(top, window.innerHeight - menu.offsetHeight - 8)) + 'px';
        closeOpenMenu = dismiss;
        document.addEventListener('pointerdown', onOutside);
        window.addEventListener('resize', dismiss);
        window.addEventListener('scroll', onScroll, true);
        const index = options.findIndex(o => o.value === current);
        (items[index] || items[0]).focus();
    }

    async function choose(value) {
        dismiss(true);
        if (value === current) return;
        const previous = current;
        current = value;
        setLabel(value);
        if (!onPick) return;
        try {
            await onPick(value);
        } catch (e) {
            current = previous;
            setLabel(previous);
            say(e.message || String(e), true);
        }
    }

    trigger.onclick = () => { if (menu.hidden) open(); else dismiss(true); };
    picker.onkeydown = (event) => {
        if (event.key === 'Escape') { if (!menu.hidden) { event.preventDefault(); dismiss(true); } return; }
        if (event.key === 'Tab') { dismiss(true); return; }
        if (['ArrowDown', 'ArrowUp', 'Home', 'End'].includes(event.key)) {
            event.preventDefault();
            if (menu.hidden) { open(); if (event.key !== 'Home' && event.key !== 'End') return; }
            const index = items.indexOf(document.activeElement);
            const next = event.key === 'Home' ? 0
                : event.key === 'End' ? items.length - 1
                : (index + (event.key === 'ArrowDown' ? 1 : -1) + items.length) % items.length;
            items[next].focus();
        } else if (!menu.hidden && (event.key === 'Enter' || event.key === ' ')) {
            const index = items.indexOf(document.activeElement);
            if (index >= 0) { event.preventDefault(); choose(options[index].value); }
        }
    };
    picker.onfocusout = (event) => { if (!picker.contains(event.relatedTarget)) dismiss(); };

    picker.append(trigger, menu);
    wrap.append(picker);
    parent.append(wrap);
    setLabel(current);
    return { trigger, get value() { return current; }, set: setLabel };
}

// secretField is an input that shows dots until asked.
//
// A masked field you cannot read is a field you cannot check: a mistyped token
// looks exactly like a correct one. Reveal is never remembered between renders,
// so a revealed secret does not stay revealed because a tab was left open.
function secretField(parent, label, value, placeholder) {
    const l = el('label', label);
    const wrap = el('div', null, 'secret');
    const i = el('input');
    i.type = 'password';
    i.value = value === undefined || value === null ? '' : String(value);
    i.autocomplete = 'new-password';
    if (placeholder) i.placeholder = placeholder;
    const t = el('button', 'Show', 'btn-small reveal');
    t.type = 'button';
    t.setAttribute('aria-label', 'Show ' + label);
    t.onclick = () => {
        const shown = i.type === 'text';
        i.type = shown ? 'password' : 'text';
        t.textContent = shown ? 'Show' : 'Hide';
        t.setAttribute('aria-label', (shown ? 'Show ' : 'Hide ') + label);
    };
    wrap.append(i, t);
    l.append(wrap);
    parent.append(l);
    return i;
}

// alertBox renders the outcome of an action inline, next to the button that
// caused it, so the reason a step failed is not separated from the step.
function alertBox(parent, tone, title, lines) {
    const box = el('div', null, 'notice notice-' + tone);
    if (title) box.append(el('strong', title));
    for (const line of lines || []) box.append(el('div', line));
    parent.append(box);
    return box;
}

function badge(text, tone) {
    return el('span', text, 'badge' + (tone ? ' badge-' + tone : ''));
}

/* ============================================================
   Time and formatting
   ============================================================ */

// Timestamps arrive as "YYYY-MM-DD HH:MM:SS" in UTC.
function since(iso) {
    if (!iso) return '';
    const t = Date.parse(String(iso).replace(' ', 'T') + 'Z');
    if (isNaN(t)) return '';
    const secs = Math.round((Date.now() - t) / 1000);
    if (secs < 60) return 'just now';
    const m = Math.round(secs / 60);
    if (m < 60) return m + (m === 1 ? ' minute ago' : ' minutes ago');
    const h = Math.round(m / 60);
    if (h < 24) return h + (h === 1 ? ' hour ago' : ' hours ago');
    const d = Math.round(h / 24);
    return d + (d === 1 ? ' day ago' : ' days ago');
}

// pretty renders a JSON payload for reading. A string that is not JSON is shown
// as itself, which is what most citation fields are.
function pretty(raw) {
    if (raw === undefined || raw === null || raw === '') return '';
    let v = raw;
    if (typeof v === 'string') {
        try { v = JSON.parse(v); } catch (e) { return v; }
    }
    if (typeof v === 'string') return v;
    return JSON.stringify(v, null, 2);
}

/* ============================================================
   HTTP
   ============================================================ */

async function req(path, opts = {}) {
    const method = opts.method || 'GET';
    const headers = Object.assign({}, opts.headers || {});
    if (opts.body !== undefined) headers['Content-Type'] = 'application/json';
    if (method !== 'GET') {
        headers['X-CSRF-Token'] = csrf;
        headers.Origin = location.origin;
    }
    const res = await fetch('/api' + path, Object.assign({}, opts, { headers, credentials: 'same-origin' }));
    let data = null;
    try { data = await res.json(); } catch (e) { data = {}; }
    if (!res.ok) {
        const err = new Error((data && data.error) || ('Request failed (' + res.status + ')'));
        err.status = res.status;
        err.code = data && data.code;
        err.retryable = data && data.retryable;
        throw err;
    }
    return data;
}

const send = (path, method, body) => req(path, { method, body: JSON.stringify(body === undefined ? {} : body) });

// once loads a read-after-render into a placeholder.
//
// A tab renders in the order a person reads it, but some of its cards need an
// extra request. Those requests are started after the tab is on screen and land
// in their own placeholder, so one slow lookup never holds up the whole page.
function once(node, promise, build) {
    promise.then((data) => node.replaceChildren(...[].concat(build(data))))
        .catch((e) => node.replaceChildren(el('p', e.message, 'muted')));
    return node;
}

/* ============================================================
   Shell: tabs, theme, mobile nav
   ============================================================ */

function setTab(id) {
    current = id;
    for (const b of document.querySelectorAll('#tabs .tab')) {
        const on = b.dataset.tab === id;
        b.classList.toggle('active', on);
        b.setAttribute('aria-current', on ? 'page' : 'false');
    }
    for (const s of document.querySelectorAll('.tab-content')) {
        s.classList.toggle('active', s.id === 'tab-' + id);
    }
    // The mobile drawer covers the content, so a choice has to close it.
    $('#sidebar').classList.remove('open');
    $('#menu-toggle').setAttribute('aria-expanded', 'false');
    render();
}

function applyTheme(theme) {
    document.documentElement.setAttribute('data-theme', theme);
    try { localStorage.setItem('tresorbot-theme', theme); } catch (e) {}
}

function setupTheme() {
    // The head script already applied the right theme before paint; this only
    // wires the switch. Flipping from the current value keeps a first visit that
    // followed the OS preference from jumping to the wrong theme.
    $('#theme-toggle').onclick = () => {
        const now = document.documentElement.getAttribute('data-theme');
        applyTheme(now === 'light' ? 'dark' : 'light');
    };
}

function setupMenu() {
    const toggle = $('#menu-toggle');
    const sidebar = $('#sidebar');
    toggle.onclick = () => {
        const open = sidebar.classList.toggle('open');
        toggle.setAttribute('aria-expanded', open ? 'true' : 'false');
    };
    // A click anywhere outside the drawer closes it, which is what a phone user
    // expects after picking a section.
    document.addEventListener('click', (e) => {
        if (!sidebar.classList.contains('open')) return;
        if (sidebar.contains(e.target) || toggle.contains(e.target)) return;
        sidebar.classList.remove('open');
        toggle.setAttribute('aria-expanded', 'false');
    });
}

function markLive(on) {
    const dot = $('#live-dot');
    dot.classList.toggle('on', !!on);
    dot.classList.toggle('off', !on);
    $('#live-text').textContent = on ? 'Live' : 'Reconnecting…';
}

/* ============================================================
   Task detail
   ============================================================ */

/* ============================================================
   Master-detail shell
   ============================================================

   Bots, Earth and Environments all have the same shape: a handful of things,
   each with its own settings. They share one layout -- a searchable list on the
   left, one detail pane on the right -- so the dashboard behaves the same way
   wherever you are. The same shape as Tresor's Providers tab. */

// masterDetail builds the shell. It returns the layout plus the pieces a caller
// fills in, and keeps the row-rebuilding logic in one place so every tab filters
// and selects identically.
//
// rows      [{ key, title, sub, on }] in display order; `on` is the ON/OFF pill,
//           null to leave it off entirely
// selected  a function returning the current key, not the key itself: the value
//           has to be read at render time, or a rebuilt list keeps highlighting
//           whatever was selected when the tab was first drawn
// onSelect  called with the row key
// addLabel  text for the dashed button that opens a creation pane
// onAdd     called when that button is pressed
function masterDetail({ placeholder, rows, selected, onSelect, addLabel, onAdd }) {
    const layout = el('div', null, 'split-layout');
    const sidebar = el('aside', null, 'split-sidebar');

    const search = el('div', null, 'split-search');
    const searchIn = el('input');
    searchIn.type = 'search';
    searchIn.placeholder = placeholder;
    searchIn.autocomplete = 'off';
    search.append(searchIn);
    sidebar.append(search);

    const list = el('ul', null, 'split-list');
    sidebar.append(list);

    if (addLabel) {
        const add = el('button', addLabel, 'btn-add-sidebar');
        add.type = 'button';
        add.onclick = onAdd;
        sidebar.append(add);
    }

    const detail = el('section', null, 'split-detail');
    layout.append(sidebar, detail);

    function renderList(all) {
        const q = searchIn.value.toLowerCase().trim();
        const shown = q
            ? all.filter(r => (r.title + ' ' + (r.sub || '')).toLowerCase().includes(q))
            : all;
        list.replaceChildren();
        if (!shown.length) {
            list.append(el('li', all.length ? 'No matches' : 'Nothing here yet', 'split-empty'));
            return;
        }
        for (const r of shown) {
            const li = el('li');
            li.classList.toggle('selected', r.key === selected());
            const main = el('div', null, 'split-main');
            // The first line is the thing itself; the second is context. The
            // alias leads for a bot because that is how you address it.
            main.append(el('div', r.title, 'split-name'));
            if (r.sub) main.append(el('div', r.sub, 'split-sub'));
            li.append(main);
            if (r.on !== null && r.on !== undefined) {
                li.append(el('span', r.on ? 'ON' : 'OFF', 'ds-on-pill' + (r.on ? '' : ' off')));
            }
            li.onclick = () => onSelect(r.key);
            list.append(li);
        }
    }

    searchIn.oninput = () => renderList(rows());
    return { layout, detail, renderList, search: searchIn };
}

// openPane is the slide-over used for creation forms. A creation flow is a
// short, self-contained conversation, so it does not belong in the detail pane
// where it would compete with the thing already being edited.
function openPane(title, build) {
    openTask = '';
    if (paneCloser) { paneCloser(); paneCloser = null; }
    const pane = $('#pane');
    pane.hidden = false;
    const body = $('#pane-body');
    const parts = [];
    const head = el('div', null, 'pane-head');
    head.append(el('h2', title));
    const close = el('button', 'Close', 'btn-secondary');
    close.type = 'button';
    close.onclick = closePane;
    head.append(close);
    parts.push(head);
    body.replaceChildren(...parts);
    build(body, closePane);
}

// The pane's open streams are torn down when it closes or reopens, so a detail
// view left behind cannot keep reading a response nobody is looking at.
let paneCloser = null;

function closePane() {
    openTask = '';
    if (paneCloser) { paneCloser(); paneCloser = null; }
    $('#pane').hidden = true;
    $('#pane-body').replaceChildren();
}

// openTaskPane builds the detail view from the task record and then streams its
// event history. The same pane is used from the attention list, from a bot's
// recent work and from a link inside another task, so it always fetches by id
// rather than relying on what the caller happened to have.
async function openTaskPane(id) {
    openTask = id;
    const pane = $('#pane');
    const body = $('#pane-body');
    pane.hidden = false;
    body.replaceChildren(el('div', 'Loading…', 'muted'));

    let task;
    try {
        task = await req('/tasks/' + encodeURIComponent(id));
    } catch (e) {
        body.replaceChildren(el('p', e.message, 'notice notice-danger'));
        return;
    }
    if (openTask !== id) return;

    const parts = [];
    const head = el('div', null, 'pane-head');
    head.append(el('h2', 'Task'));
    const close = el('button', 'Close', 'btn-secondary');
    close.type = 'button';
    close.onclick = closePane;
    head.append(close);
    parts.push(head);

    const state = String(task.state || '').toLowerCase();
    const metaRows = [
        ['State', state || 'unknown'],
        ['Bot', task.bot_name || task.bot_id],
        ['Started by', task.parent_id ? 'another bot' : 'the owner'],
        ['Updated', (task.updated_at || '') + (task.updated_at ? ' · ' + since(task.updated_at) : '')],
    ];
    const table = el('table');
    const tbody = el('tbody');
    for (const [k, v] of metaRows) {
        const tr = el('tr');
        tr.append(el('th', k), el('td', v || '—'));
        tbody.append(tr);
    }
    table.append(tbody);
    parts.push(table);

    if (task.cancel_requested && !TERMINAL.has(state)) {
        parts.push(alertBox(el('div'), 'warn', 'Stop requested', ['The bot was asked to stop. It stays here until the work confirms it ended.']));
    }

    parts.push(el('h4', 'Request'));
    parts.push(el('pre', pretty(task.input) || 'No request recorded.', 'payload'));

    if (task.result) {
        parts.push(el('h4', state === 'failed' ? 'Failure' : 'Result'));
        parts.push(el('pre', pretty(task.result), 'payload'));
    } else {
        parts.push(el('h4', 'Result'));
        parts.push(el('p', TERMINAL.has(state) ? 'No result was recorded.' : 'Still working.', 'muted'));
    }

    const actions = el('div', null, 'actions');
    if (state === 'failed') {
        btn(actions, 'Retry', async () => {
            if (!confirm('Retry may repeat side effects the bot already caused. Continue?')) return;
            await send('/tasks/' + encodeURIComponent(task.id) + '/retry', 'POST', {});
            say('Retrying');
            render();
            closePane();
        }, 'btn-secondary');
    }
    if (!TERMINAL.has(state) && !task.cancel_requested) {
        btn(actions, 'Stop', async () => {
            if (!confirm('Ask the bot to stop? Work already done stays done.')) return;
            await req('/tasks/' + encodeURIComponent(task.id), { method: 'DELETE' });
            say('Stop requested');
            render();
            setTimeout(() => openTaskPane(task.id), 600);
        }, 'btn-danger');
    }
    if (task.parent_id) {
        btn(actions, 'Open parent', () => openTaskPane(task.parent_id), 'btn-secondary');
    }
    parts.push(actions);

    parts.push(el('h4', 'Event timeline'));
    const timeline = el('div', null, 'timeline');
    timeline.append(el('p', 'Loading events…', 'muted'));
    parts.push(timeline);

    body.replaceChildren(...parts);

    // The events route is the owner event stream, which is server-sent events
    // even for a single task. It replays from the beginning when given no
    // cursor, so the timeline fills from history and then stops at the end of
    // the current backlog; the SSE connection opened by the shell keeps the
    // surrounding views current.
    const stop = new AbortController();
    (async () => {
        try {
            const res = await fetch('/api/events?task_id=' + encodeURIComponent(task.id), {
                credentials: 'same-origin',
                signal: stop.signal,
            });
            if (!res.ok || !res.body) throw new Error('Events unavailable (' + res.status + ')');
            const reader = res.body.getReader();
            const decoder = new TextDecoder();
            let buffer = '';
            timeline.replaceChildren();
            let shown = 0;
            for (;;) {
                const { done, value } = await reader.read();
                if (done) break;
                buffer += decoder.decode(value, { stream: true });
                let cut;
                while ((cut = buffer.indexOf('\n\n')) >= 0) {
                    const chunk = buffer.slice(0, cut);
                    buffer = buffer.slice(cut + 2);
                    let data = '';
                    for (const line of chunk.split('\n')) {
                        if (line.startsWith('data: ')) data += line.slice(6);
                    }
                    if (!data) continue;
                    let e;
                    try { e = JSON.parse(data); } catch (err) { continue; }
                    shown++;
                    const row = el('div', null, 'event');
                    row.append(el('span', e.kind || 'event', 'kind'));
                    row.append(el('span', pretty(e.payload) || '', 'mono'));
                    timeline.append(row);
                }
            }
            if (!shown) timeline.replaceChildren(el('p', 'No events were recorded for this task.', 'muted'));
        } catch (e) {
            if (e.name !== 'AbortError') timeline.replaceChildren(el('p', e.message, 'muted'));
        }
    })();
    // Reopening the pane must not leave the previous reader running.
    const previous = paneCloser;
    paneCloser = () => { previous && previous(); stop.abort(); };
}

/* ============================================================
   Tab: Bots
   ============================================================ */

// adapterNames lists the adapters offered by the selected Earth. With no Earth
// chosen it unions every runner's catalogue, and it always keeps the bot's
// current adapter so an existing choice is never silently dropped.
function adapterNames(earths, runnerId, currentAdapter) {
    const names = new Set();
    for (const r of earths) {
        if (runnerId && r.id !== runnerId) continue;
        for (const a of (r.adapters || [])) names.add(a);
    }
    if (currentAdapter) names.add(currentAdapter);
    return [...names].sort();
}

// adapterChoices is the picker for an agent adapter. "No agent runtime" comes
// first and is the default: a bot is a conversation identity whose chat the
// model answers, and an agent is only needed when work must run on a machine.
// Leaving it empty is a real choice, not an unset field, so it is never dropped
// from the list the way an absent value used to be.
function adapterChoices(earths, runnerId, currentAdapter) {
    return [{ label: 'No agent runtime — the bot answers as a conversation', value: '' }]
        .concat(adapterNames(earths, runnerId, currentAdapter).map(n => ({ label: n, value: n })));
}

// taskRow is the shared shape for any list of work. Clicking it opens the
// detail pane, which is where the request, the result and the timeline live.
function taskRow(task) {
    const row = el('div', null, 'row task-row clickable');
    const main = el('div', null, 'task-main');
    main.append(el('div', task.summary || '(no request text)', 'task-title'));
    const meta = [task.bot_name, task.state, since(task.updated_at)].filter(Boolean).join(' · ');
    main.append(el('div', meta, 'task-meta'));
    row.append(main);
    row.append(badge(task.state || 'unknown', taskStateTone(task.state)));
    row.onclick = () => openTaskPane(task.id);
    return row;
}

function taskStateTone(state) {
    switch (String(state || '').toLowerCase()) {
        case 'completed': return 'ok';
        case 'failed': case 'cancelled': return 'danger';
        case 'needs_attention': case 'cancelling': return 'warn';
        default: return '';
    }
}

async function tabBots() {
    const root = panel('Bots');
    const body = root.body;

    const [earths, allBots] = await Promise.all([req('/runners'), req('/bots')]);

    if (!allBots.length) {
        body.append(empty('No bots yet.', 'A bot is a conversation identity. Create one to get started.', '🧠'));
        const create = el('div', null, 'actions');
        btn(create, '＋ Create the first bot', () => openCreateBot(earths), 'btn-primary');
        body.append(create);
        return root;
    }

    if (!allBots.some(b => b.id === selectedBot)) selectedBot = allBots[0].id;

    // The alias is the name you address the bot by, so it leads the row and the
    // display name sits under it.
    const rows = () => allBots.map(b => ({
        key: b.id,
        title: b.alias,
        sub: b.name && b.name !== b.alias ? b.name : '',
        on: b.enabled !== false,
    }));

    const shell = masterDetail({
        placeholder: 'Search bots…',
        rows,
        selected: () => selectedBot,
        onSelect: (id) => { selectedBot = id; shell.renderList(rows()); renderDetail(); },
        addLabel: '＋ New bot',
        onAdd: () => openCreateBot(earths),
    });
    body.append(shell.layout);

    function renderDetail() {
        const b = allBots.find(x => x.id === selectedBot);
        if (!b) { shell.detail.replaceChildren(el('div', 'Select a bot on the left.', 'split-detail-empty')); return; }
        shell.detail.replaceChildren(botDetail(b, allBots, earths));
    }

    shell.renderList(rows());
    renderDetail();
    return root;
}

// Which bot the Bots tab has selected. Kept outside the tab so switching tabs
// and coming back lands on the same bot.
let selectedBot = '';

function openCreateBot(earths) {
    openPane('New bot', (body, done) => {
        body.append(el('p', 'A bot is a conversation identity with its own instructions and memory. It needs no Earth to exist; an Earth is only where its work runs.', 'muted'));
        const aliasIn = field(body, 'Alias (what you address it by)', '');
        const nameIn = field(body, 'Display name', '');
        const adapterPick = dropdown(body, 'Agent adapter', adapterChoices(earths, null, ''), '');

        const actions = el('div', null, 'actions');
        btn(actions, 'Create bot', async () => {
            if (!aliasIn.value.trim() || !nameIn.value.trim()) throw new Error('Enter an alias and a display name.');
            const created = await send('/bots', 'POST', {
                alias: aliasIn.value.trim(),
                name: nameIn.value.trim(),
                adapter: adapterPick.value,
                enabled: true,
            });
            if (created && created.id) selectedBot = created.id;
            say('Bot created. Use “Make reachable” so Tresor routes its alias to Sun.');
            done();
            render();
        }, 'btn-primary');
        body.append(actions);
    });
}

// botDetail is the right-hand pane for one bot. Everything that used to be a
// card is a section here.
function botDetail(b, allBots, earths) {
    const c = el('div');
    const path = '/bots/' + encodeURIComponent(b.id);

    // savePUT carries the revision the pane last saw and adopts the one that
    // comes back. Without that a second edit in the same session is rejected as
    // a conflict against its own earlier write.
    async function savePUT(patch, what) {
        const res = await send(path, 'PUT', Object.assign({ revision: b.revision }, patch));
        b.revision = res.revision !== undefined ? res.revision : b.revision;
        Object.assign(b, patch);
        say(what + ' saved');
    }

    /* Header: the name is an editable heading, on/off is a switch ---------- */
    const head = el('div', null, 'detail-header');
    const nameIn = el('input', null, 'detail-edit-name');
    nameIn.value = b.name || b.alias;
    nameIn.placeholder = b.alias;
    nameIn.title = 'Display name';
    nameIn.onblur = withBusy(nameIn, async () => {
        const next = nameIn.value.trim();
        // An emptied name falls back to the alias rather than clearing it: a bot
        // with no label anywhere would appear as a bare set of settings.
        if (!next || next === (b.name || '')) { nameIn.value = b.name || b.alias; return; }
        try { await savePUT({ name: next }, 'Name'); }
        catch (e) { say(e.message, true); nameIn.value = b.name || b.alias; }
    });
    head.append(nameIn);

    const headActions = el('div', null, 'header-actions');
    const toggle = el('label', null, 'ds-toggle');
    toggle.title = b.enabled ? 'Enabled — click to disable' : 'Disabled — click to enable';
    const toggleIn = el('input');
    toggleIn.type = 'checkbox';
    toggleIn.checked = b.enabled !== false;
    toggle.append(toggleIn, el('span', null, 'ds-toggle-track'));
    toggleIn.onchange = withBusy(toggleIn, async () => {
        try {
            await savePUT({ enabled: toggleIn.checked }, 'Enabled');
            say(toggleIn.checked ? 'Bot enabled' : 'Bot disabled — it will not answer');
        } catch (e) {
            say(e.message, true);
            toggleIn.checked = b.enabled !== false;
        }
    });
    headActions.append(toggle);
    const del = el('button', '🗑', 'detail-delete');
    del.type = 'button';
    del.title = 'Delete this bot';
    del.setAttribute('aria-label', 'Delete ' + (b.name || b.alias));
    del.onclick = withBusy(del, async () => {
        if (!confirm('Delete ' + (b.name || b.alias) + '? Existing task evidence is kept.')) return;
        await req(path, { method: 'DELETE' });
        say('Bot deleted');
        selectedBot = '';
        render();
    });
    headActions.append(del);
    head.append(headActions);
    c.append(head);

    /* Facts: what this bot is, without making the owner read a form -------- */
    const earth = earths.find(r => r.id === b.runner_id);
    const facts = el('div', null, 'fact-grid');
    for (const [label, value] of [
        ['Alias', b.alias],
        ['Adapter', b.adapter || 'Not set'],
        ['Earth', earth ? earth.name : 'None'],
        ['Shared memory', b.shared_write ? 'Writable' : 'Read-only'],
    ]) {
        const f = el('div', null, 'fact');
        f.append(el('div', label, 'fact-label'), el('div', value, 'fact-value'));
        facts.append(f);
    }
    c.append(facts);

    /* Identity ------------------------------------------------------------ */
    const ident = el('div', null, 'detail-section');
    ident.append(el('div', 'Settings', 'detail-label'));
    // Text fields save on blur and compare against the last known value, so
    // tabbing through the pane does not write anything.
    for (const [key, label, tag, hint] of [
        ['alias', 'Alias', 'input', 'How you address this bot. Tresor routes on it.'],
        ['workspace', 'Workspace override', 'input', ''],
        ['instructions', 'Instructions', 'textarea', ''],
    ]) {
        const input = field(ident, label, b[key], tag);
        if (key === 'workspace') input.placeholder = (earth && earth.default_workspace) || 'Leave empty to use the Earth default';
        if (key === 'instructions') input.classList.add('code');
        if (hint) ident.append(el('p', hint, 'hint'));
        input.onblur = withBusy(input, async () => {
            if (input.value === (b[key] || '')) return;
            try {
                await savePUT({ [key]: input.value }, label);
                if (key === 'alias' || key === 'name') refreshSidebarLabel();
            } catch (e) {
                say(e.message, true);
                input.value = b[key] || '';
            }
        });
    }

    // The dropdown shows the new value immediately and reverts it if the save
    // fails, so the handler does not need to restore the control itself.
    dropdown(ident, 'Earth', [{ label: 'No Earth — the bot still answers', value: '' }].concat(earths.map(r => ({ label: r.name + (r.revoked ? ' (revoked)' : ''), value: r.id }))), b.runner_id || '', async (value) => {
        await savePUT({ runner_id: value }, 'Earth');
        render();
    });

    dropdown(ident, 'Agent adapter', adapterChoices(earths, b.runner_id, b.adapter), b.adapter || '', async (value) => {
        await savePUT({ adapter: value }, 'Adapter');
    });

    const shared = checkbox(ident, 'Allow writes to shared memory', b.shared_write);
    shared.onchange = withBusy(shared, async () => {
        try { await savePUT({ shared_write: shared.checked }, 'Shared memory'); }
        catch (e) { say(e.message, true); shared.checked = !!b.shared_write; }
    });
    c.append(ident);

    /* Reachability --------------------------------------------------------- */
    const reach = el('div', null, 'detail-section');
    reach.append(el('div', 'Reachability', 'detail-label'));
    reach.append(el('p', 'A bot answers only if Tresor sends its alias to Sun. Check first; making it reachable writes the route.', 'hint'));
    const verdict = el('div');
    reach.append(verdict);
    const routing = el('div', null, 'actions');

    function showReport(rep, changed) {
        verdict.replaceChildren();
        const lines = (rep.steps || []).map(x => (x.action === 'blocked' ? 'Needs attention: ' : '') + x.detail);
        if (changed) {
            const text = !rep.ok ? 'Could not complete.' : (rep.changed ? 'Done. Tresor now routes this bot.' : 'Already routed; nothing to change.');
            alertBox(verdict, rep.ok ? 'success' : 'danger', text, lines);
        } else {
            const text = rep.ok ? 'This bot can be reached.' : 'This bot cannot be reached yet.';
            alertBox(verdict, rep.ok ? 'success' : 'warn', text, lines);
        }
    }

    btn(routing, 'Check routing', async () => {
        verdict.replaceChildren(el('p', 'Checking…', 'muted'));
        showReport(await send(path + '/register', 'POST', { dry_run: true }), false);
    }, 'btn-secondary');

    btn(routing, 'Make reachable', async () => {
        if (!confirm('Let Sun add ' + b.alias + ' to the TresorBot routing rule in Tresor?')) return;
        showReport(await send(path + '/register', 'POST', { dry_run: false }), true);
    }, 'btn-primary');
    reach.append(routing);
    c.append(reach);

    /* Contacts ------------------------------------------------------------- */
    const contactsSec = el('div', null, 'detail-section');
    contactsSec.append(el('div', 'Contacts', 'detail-label'));
    contactsSec.append(el('p', 'Who this bot may message. A delegated task goes to one of these and its answer comes back here.', 'hint'));
    const contactsBox = el('div', null, 'rows');
    contactsBox.append(el('p', 'Loading…', 'muted'));
    contactsSec.append(contactsBox);

    function showContacts(rows) {
        if (!rows.length) return el('p', 'No contacts yet.', 'muted');
        const out = [];
        for (const q of rows) {
            const row = el('div', null, 'row');
            const target = allBots.find(x => x.id === q.target);
            const text = el('div', null, 'grow');
            text.append(el('div', target ? target.name + ' · ' + target.alias : 'Another bot'));
            if (q.description) text.append(el('div', q.description, 'hint'));
            row.append(text);
            const actions = el('div', null, 'row-actions');
            btn(actions, 'Remove', async () => {
                await send(path + '/contacts', 'PUT', { contacts: rows.filter(x => x.target !== q.target) });
                say('Contact removed');
                await refreshContacts();
            });
            row.append(actions);
            out.push(row);
        }
        return out;
    }
    const refreshContacts = () => once(contactsBox, req(path + '/contacts'), showContacts);
    refreshContacts();

    const others = allBots.filter(x => x.id !== b.id);
    if (others.length) {
        const addRow = el('div', null, 'field-row');
        const target = dropdown(addRow, 'Bot to add', others.map(o => ({ label: o.name + ' (' + o.alias + ')', value: o.id })), others[0].id);
        const desc = field(addRow, 'What it is for', '');
        const addBtn = btn(addRow, 'Add', async () => {
            const rows = await req(path + '/contacts');
            if (rows.some(x => x.target === target.value)) throw new Error('That bot is already a contact.');
            await send(path + '/contacts', 'PUT', { contacts: [...rows, { target: target.value, description: desc.value.trim() }] });
            say('Contact added');
            await refreshContacts();
        }, 'btn-secondary');
        addBtn.style.marginTop = '1.55rem';
        contactsSec.append(addRow);
    }
    c.append(contactsSec);

    /* Recent work ---------------------------------------------------------- */
    const work = el('div', null, 'detail-section');
    work.append(el('div', 'Recent work', 'detail-label'));
    const recent = el('div', null, 'rows');
    recent.append(el('p', 'Loading…', 'muted'));
    work.append(recent);
    once(recent, req('/tasks?bot_id=' + encodeURIComponent(b.id) + '&limit=5'), (rows) => {
        if (!rows.length) return el('p', 'Nothing yet. Send it a message to start.', 'muted');
        return rows.map(taskRow);
    });
    c.append(work);

    return c;
}

// The list shows the alias as its primary label, so an edit to that or to the
// display name has to be reflected without throwing away the pane the owner is
// working in. Re-selecting the entry re-reads the list; the pane stays put.
function refreshSidebarLabel() {
    const selected = document.querySelector('.split-list li.selected');
    if (selected) selected.click();
}

/* ============================================================
   Tab: Needs attention
   ============================================================ */

// Work is started by talking to a bot, so this tab reports only what needs a
// decision: work that stopped, or a stop that has not confirmed.
const ATTENTION_WORDING = {
    failed: 'Interrupted',
    needs_attention: 'Stopped unexpectedly',
    cancelling: 'Stopping',
};

async function tabAttention() {
    const root = panel('Needs attention');
    const body = root.body;
    const rows = await req('/tasks?attention=1');
    if (!rows.length) {
        body.append(empty('Nothing needs attention.', 'Work that stops without finishing shows up here.', '✅'));
        return root;
    }
    body.append(el('p', 'Work that did not finish. Acknowledging keeps it here as a reminder; dismissing removes it. Neither changes what already happened.', 'muted'));

    for (const t of rows) {
        const state = String(t.state || '').toLowerCase();
        const seen = !!t.acknowledged_at;
        const c = card();

        const head = el('div', null, 'card-head');
        head.append(el('h3', ATTENTION_WORDING[state] || 'Needs attention'));
        head.append(badge(state, taskStateTone(state)));
        if (seen) head.append(badge('Acknowledged'));
        c.append(head);

        const meta = [t.bot_name, since(t.updated_at)].filter(Boolean).join(' · ');
        if (meta) c.append(el('p', meta, 'muted'));
        if (t.summary) c.append(el('p', t.summary));
        if (t.parent_id) c.append(el('p', 'Started by another bot', 'hint'));
        if (seen) c.append(el('p', 'Kept as a reminder because changes may have been made.', 'hint'));

        const actions = el('div', null, 'actions');
        btn(actions, 'Details', () => openTaskPane(t.id), 'btn-secondary');
        if (!seen && state !== 'cancelling') {
            btn(actions, 'Acknowledge', async () => {
                await send('/tasks/' + encodeURIComponent(t.id) + '/acknowledge', 'POST', {});
                say('Acknowledged');
                render();
            });
        }
        if (state === 'failed') {
            btn(actions, 'Retry', async () => {
                if (!confirm('Retry may repeat side effects. Continue?')) return;
                await send('/tasks/' + encodeURIComponent(t.id) + '/retry', 'POST', {});
                say('Retrying');
                render();
            });
        }
        btn(actions, 'Dismiss', async () => {
            if (!confirm('Remove this from the list? Any changes it already made will stay.')) return;
            await send('/tasks/' + encodeURIComponent(t.id) + '/dismiss', 'POST', {});
            say('Dismissed');
            render();
        });
        c.append(actions);
        body.append(c);
    }
    return root;
}

/* ============================================================
   Tab: Earth
   ============================================================ */

async function tabEarth() {
    const root = panel('Earth');
    const body = root.body;

    const runners = await req('/runners');

    if (!runners.length) {
        body.append(empty('No Earths registered.', 'A bot works without one; this is only where dispatched work runs.', '🌍'));
        const actions = el('div', null, 'actions');
        btn(actions, '＋ Register the first Earth', () => openRegisterEarth(), 'btn-primary');
        body.append(actions);
        return root;
    }

    const earthStatus = (r) => {
        if (r.revoked) return { text: 'Revoked', tone: 'danger', on: false };
        const s = String(r.status || '').toLowerCase();
        if (s === 'connected' || s === 'available' || s === 'online') return { text: r.status, tone: 'ok', on: true };
        return { text: r.status || 'Disconnected', tone: 'warn', on: false };
    };

    if (!runners.some(r => r.id === selectedEarth)) selectedEarth = runners[0].id;

    const rows = () => runners.map(r => ({
        key: r.id,
        title: r.name,
        sub: r.platform ? r.platform + ' · ' + earthStatus(r).text : earthStatus(r).text,
        on: earthStatus(r).on,
    }));

    const shell = masterDetail({
        placeholder: 'Search Earths…',
        rows,
        selected: () => selectedEarth,
        onSelect: (id) => { selectedEarth = id; shell.renderList(rows()); renderEarthDetail(); },
        addLabel: '＋ Register Earth',
        onAdd: () => openRegisterEarth(),
    });
    body.append(shell.layout);

    function renderEarthDetail() {
        const r = runners.find(x => x.id === selectedEarth);
        if (!r) { shell.detail.replaceChildren(el('div', 'Select an Earth on the left.', 'split-detail-empty')); return; }
        shell.detail.replaceChildren(earthDetail(r));
    }

    // The shell filters against a snapshot, so it is rebuilt when a row changes.
    shell.renderList(rows());
    renderEarthDetail();
    return root;
}

// Which Earth the tab has selected, kept outside so returning to the tab lands
// on the same machine.
let selectedEarth = '';

function openRegisterEarth() {
    openPane('Register an Earth', (body, done) => {
        body.append(el('p', 'An Earth is a machine that runs work. Registering it creates an identity; the machine then connects outbound using a credential you issue next.', 'muted'));
        const name = field(body, 'Name', '');
        const actions = el('div', null, 'actions');
        btn(actions, 'Register', async () => {
            if (!name.value.trim()) throw new Error('Enter an Earth name.');
            const created = await send('/runners', 'POST', { name: name.value.trim() });
            if (created && created.id) selectedEarth = created.id;
            say('Earth registered. Issue its credential to connect it.');
            done();
            render();
        }, 'btn-primary');
        body.append(actions);
    });
}

function earthDetail(r) {
    const c = el('div');
    const path = '/runners/' + encodeURIComponent(r.id);
    const st = (() => {
        if (r.revoked) return { text: 'Revoked', tone: 'danger' };
        const s = String(r.status || '').toLowerCase();
        return (s === 'connected' || s === 'available' || s === 'online')
            ? { text: r.status, tone: 'ok' }
            : { text: r.status || 'Disconnected', tone: 'warn' };
    })();

    const head = el('div', null, 'detail-header');
    head.append(el('h2', r.name));
    const headActions = el('div', null, 'header-actions');
    headActions.append(badge(st.text, st.tone));
    head.append(headActions);
    c.append(head);

    const facts = el('div', null, 'fact-grid');
    for (const [label, value, wide] of [
        ['Platform', r.platform || 'Not reported', false],
        ['Default workspace', r.default_workspace || 'Not configured', true],
        ['Adapters', (r.adapters || []).length ? r.adapters.join(', ') : 'None reported', false],
        ['Default adapter', r.default_adapter || 'None', false],
    ]) {
        const f = el('div', null, wide ? 'fact fact-value-wide' : 'fact');
        f.append(el('div', label, 'fact-label'), el('div', value, 'fact-value'));
        facts.append(f);
    }
    c.append(facts);

    if (r.revoked) {
        c.append(alertBox(el('div'), 'warn', 'Revoked', ['This Earth can no longer receive work. Register a new one to replace it.']));
        return c;
    }

    // Reaching this machine ------------------------------------------------
    const connect = el('div', null, 'detail-section');
    connect.append(el('div', 'Connect it', 'detail-label'));
    connect.append(el('p', 'The Earth connects outbound to Sun using a credential. Issuing a new one disconnects the old configuration immediately, so rotate only when you can update that machine.', 'hint'));
    const credentialBox = el('div');
    connect.append(credentialBox);

    const connectActions = el('div', null, 'actions');
    btn(connectActions, 'Issue or rotate credential', async () => {
        if (!confirm('Issue a new credential? Any previous credential and connection will stop working.')) return;
        const issued = await send(path + '/credential', 'POST', {});
        // Shown once, in place, and never re-fetchable: Sun stores only a hash,
        // so this is the only moment the value exists.
        credentialBox.replaceChildren();
        const show = el('div', null, 'issue-block');
        show.append(el('strong', 'Copy these into that Earth’s configuration. They are shown only now.'));
        const nameField = field(show, 'Earth name', r.name);
        nameField.readOnly = true;
        const token = field(show, 'Earth token', issued.runner_token);
        token.readOnly = true;
        btn(show, 'Dismiss', () => show.remove(), 'btn-secondary');
        credentialBox.append(show);
        say('Credential issued');
    }, 'btn-primary');

    btn(connectActions, 'Revoke', async () => {
        if (!confirm('Revoke this Earth? Processes it started may still be running.')) return;
        await req(path + '/revoke', { method: 'POST' });
        say('Earth revoked');
        render();
    }, 'btn-danger');
    connect.append(connectActions);
    c.append(connect);

    c.append(el('p', 'The default workspace is set on that Earth’s own local setup page.', 'hint'));
    return c;
}

/* ============================================================
   Tab: Inputs
   ============================================================ */

// An environment is a surface the bot acts on in both directions: a chat, a
// webhook, a schedule. Each instance binds one installed input to one bot, so the same
// input can feed several bots. Installing one is a button here: the request
// names an input, and Sun reads the URL and digest from the official release
// itself, so a browser session never supplies either.
async function tabEnvironments() {
    const root = panel('Environments');
    const body = root.body;
    const [data, bots] = await Promise.all([req('/environments'), req('/bots')]);
    const catalogue = data.catalogue || [];
    const instances = data.instances || [];

    // Problems and the catalogue are state, not configuration, so they sit
    // above the list where they are seen before anything is edited.
    if (!data.enabled) {
        body.append(alertBox(el('div'), 'warn', 'Environments are turned off', [
            'Add an environments section with enabled: true to the Sun configuration and restart to turn them on.',
        ]));
    }
    for (const [name, message] of Object.entries(data.problems || {})) {
        body.append(alertBox(el('div'), 'danger', 'Environment host problem: ' + name, [message]));
    }

    if (!instances.length) {
        body.append(empty(
            'No instances configured.',
            'A bot needs no environment to answer in Tresor. Connect one to reach it from a chat, a webhook or a schedule.',
            '🔌'));
        const actions = el('div', null, 'actions');
        const add = btn(actions, '＋ Add the first instance', () => openAddInstance(data, catalogue, bots), 'btn-primary');
        add.disabled = !catalogue.length;
        if (!catalogue.length) actions.append(el('span', 'Install an environment below first.', 'hint'));
        body.append(actions);
        body.append(installableSection(data, catalogue));
        return root;
    }

    if (!instances.some(i => i.name === selectedEnvironment)) selectedEnvironment = instances[0].name;

    const rows = () => instances.map(i => ({
        key: i.name,
        title: i.display_name || i.name,
        sub: (i.display_name && i.display_name !== i.name ? i.name + ' · ' : '') + i.input + (bots.find(b => b.id === i.bot_id) ? ' · ' + (bots.find(b => b.id === i.bot_id).name) : ''),
        on: i.enabled !== false,
    }));

    const shell = masterDetail({
        placeholder: 'Search instances…',
        rows,
        selected: () => selectedEnvironment,
        onSelect: (name) => { selectedEnvironment = name; shell.renderList(rows()); renderEnvDetail(); },
        addLabel: '＋ Add instance',
        onAdd: () => openAddInstance(data, catalogue, bots),
    });
    body.append(shell.layout);

    function renderEnvDetail() {
        const inst = instances.find(i => i.name === selectedEnvironment);
        if (!inst) { shell.detail.replaceChildren(el('div', 'Select an instance on the left.', 'split-detail-empty')); return; }
        shell.detail.replaceChildren(inputCard(inst, bots));
    }

    shell.renderList(rows());
    renderEnvDetail();

    // What can be installed is only consulted when adding one, so it lives at
    // the foot of the tab rather than between the list and the pane.
    body.append(installableSection(data, catalogue));
    return root;
}

// Which instance the tab has selected.
let selectedEnvironment = '';

// deriveInstanceID mirrors Sun's slug rule closely enough to preview the id as
// the operator types. The server remains authoritative; a collision appends -2.
function deriveInstanceID(value) {
    return String(value || '').toLowerCase().trim()
        .replace(/[^a-z0-9]+/g, '-')
        .replace(/^-+|-+$/g, '')
        .slice(0, 48)
        .replace(/-+$/g, '');
}

// openAddInstance is the creation flow, in a pane rather than inline: it is a
// one-off conversation with its own settings form, and leaving it open in the
// tab pushed the actual instances below the fold.
function openAddInstance(data, catalogue, bots) {
    openPane('Add an instance', (body, done) => {
        body.append(el('p', 'An instance binds one installed environment to one bot. The same environment can feed several bots, so give each binding a name you will recognise.', 'muted'));

        if (!catalogue.length) {
            body.append(alertBox(el('div'), 'warn', 'Nothing installed yet', ['Install an environment from the list in the tab first.']));
            return;
        }
        if (!bots.length) {
            body.append(alertBox(el('div'), 'warn', 'No bots yet', ['Create a bot first; an instance has to belong to one.']));
            return;
        }

        const nameIn = field(body, 'Instance name', '');
        nameIn.placeholder = 'e.g. Discord Bot';
        nameIn.title = 'Free choice. Sun derives a lowercase id from it for URLs and tool names.';
        const idHint = el('p', '', 'hint');
        nameIn.oninput = () => {
            const slug = deriveInstanceID(nameIn.value);
            idHint.textContent = slug ? 'Internal id: ' + slug + ' — used in webhook URLs and tool names.' : '';
        };
        body.append(idHint);
        const envOptions = catalogue.map(i => ({
            label: i.name + (i.version ? ' ' + i.version : '') + (i.healthy === false ? ' (broken)' : ''),
            value: i.name,
        }));
        const botOptions = bots.map(b => ({ label: b.name + ' (' + b.alias + ')', value: b.id }));

        const fields2 = el('div');
        const settingsBox = el('div');
        const envPick = dropdown(fields2, 'Environment', envOptions, envOptions[0].value, () => renderSettings());
        const botPick = dropdown(fields2, 'Bot', botOptions, botOptions[0].value);
        body.append(fields2);
        body.append(settingsBox);
        let fields = {};

        // Settings are rendered from the environment's own descriptors, so one
        // that adds a setting needs no change here.

        function renderSettings() {
            settingsBox.replaceChildren();
            fields = {};
            const info = catalogue.find(x => x.name === envPick.value);
            if (!info) return;
            settingsBox.append(el('div', 'Settings', 'detail-label'));
            if (info.description) settingsBox.append(el('p', info.description, 'hint'));
            for (const d of (info.settings || [])) {
                fields[d.key] = newSettingField(settingsBox, d, undefined);
            }
        }
        renderSettings();

        const actions = el('div', null, 'actions');
        btn(actions, 'Add instance', async () => {
            if (!nameIn.value.trim()) throw new Error('Enter an instance name.');
            const settings = {};
            for (const [key, entry] of Object.entries(fields)) collectOne(settings, key, entry);
            const created = await send('/environments', 'POST', {
                display_name: nameIn.value.trim(),
                environment: envPick.value,
                bot_id: botPick.value,
                enabled: true,
                settings,
            });
            selectedEnvironment = created.name || '';
            say('Instance added');
            done();
            render();
        }, 'btn-primary');
        body.append(actions);
    });
}

// newSettingField builds one control from a descriptor. Sensitive fields hold
// the saved value so they show dots; saving unchanged keeps the same secret,
// which means blank really means blank.
function newSettingField(parent, d, current) {
    const label = (d.title || d.key) + (d.required ? ' (required)' : '');
    if (d.sensitive) {
        const input = secretField(parent, label, current === undefined ? '' : current,
            d.required ? 'Required — paste the token' : 'Empty — paste a value to set it');
        if (d.description) parent.append(el('p', d.description, 'hint'));
        return { input, descriptor: d };
    }
    // An enum uses the same dropdown as the rest of the page; its handle exposes
    // `value` so collectOne stays a single code path for every field type.
    if (d.type === 'enum') {
        const values = (d.values || []).map(v => ({ label: v, value: v }));
        const picker = dropdown(parent, label, values, current || (values[0] || {}).value || '');
        if (d.description) parent.append(el('p', d.description, 'hint'));
        return { input: { get value() { return picker.value; } }, descriptor: d };
    }

    let tag = 'input';
    // A string declared multiline is a prompt or template, which newlines belong
    // in; without the hint it stays a one-line input like every other string.
    if (d.type === 'string_list' || (d.type === 'string' && d.multiline)) tag = 'textarea';

    let value = '';
    if (d.type === 'string_list') value = Array.isArray(current) ? current.join('\n') : (current || '');
    else if (d.type === 'bool') value = '';
    else value = current || '';

    const input = field(parent, label, value, tag);
    if (d.type === 'bool') {
        input.type = 'checkbox';
        input.checked = !!current;
        input.parentElement.classList.add('checkbox');
    }
    if (d.type === 'string_list') input.placeholder = 'One value per line';
    if (d.type === 'path') input.placeholder = 'Absolute path on Sun’s host';
    if (d.description) input.title = d.description;
    if (d.description) parent.append(el('p', d.description, 'hint'));
    return { input, descriptor: d };
}

function collectOne(out, key, entry) {
    const { input, descriptor } = entry;
    if (descriptor.type === 'bool') { out[key] = input.checked; return; }
    const raw = input.value.trim();
    if (raw === '') {
        // An optional empty field is left out entirely rather than written as an
        // empty string, so "not set" and "set to nothing" stay distinguishable.
        if (!descriptor.sensitive && !descriptor.required) return;
    }
    out[key] = descriptor.type === 'string_list'
        ? raw.split('\n').map(x => x.trim()).filter(Boolean)
        : raw;
}

function inputCard(inst, bots) {
    const c = el('div');
    const path = '/environments/' + encodeURIComponent(inst.name);
    const bot = bots.find(b => b.id === inst.bot_id);

    /* Header: name, the switch, and delete -------------------------------- */
    const head = el('div', null, 'detail-header');
    const titleIn = el('input', null, 'detail-edit-name');
    titleIn.value = inst.display_name || inst.name;
    titleIn.title = 'Display name (free choice; the internal id stays the same)';
    titleIn.onblur = withBusy(titleIn, async () => {
        const next = titleIn.value.trim();
        if (!next || next === (inst.display_name || inst.name)) { titleIn.value = inst.display_name || inst.name; return; }
        try {
            const res = await send(path, 'PUT', { revision: inst.revision, display_name: next });
            inst.display_name = res.display_name || next;
            inst.revision = res.revision !== undefined ? res.revision : inst.revision;
            say('Name saved');
            render();
        } catch (e) {
            say(e.message, true);
            titleIn.value = inst.display_name || inst.name;
        }
    });
    head.append(titleIn);
    const headActions = el('div', null, 'header-actions');
    const toggle = el('label', null, 'ds-toggle');
    toggle.title = inst.enabled ? 'Enabled — click to disable' : 'Disabled — click to enable';
    const toggleIn = el('input');
    toggleIn.type = 'checkbox';
    toggleIn.checked = inst.enabled !== false;
    toggle.append(toggleIn, el('span', null, 'ds-toggle-track'));
    toggleIn.onchange = withBusy(toggleIn, async () => {
        try {
            const res = await send(path, 'PUT', { revision: inst.revision, enabled: toggleIn.checked });
            inst.revision = res.revision !== undefined ? res.revision : inst.revision;
            inst.enabled = toggleIn.checked;
            say(toggleIn.checked ? 'Instance enabled' : 'Instance disabled');
        } catch (e) {
            say(e.message, true);
            toggleIn.checked = inst.enabled !== false;
        }
    });
    headActions.append(toggle);
    const del = el('button', '🗑', 'detail-delete');
    del.type = 'button';
    del.title = 'Delete this instance';
    del.setAttribute('aria-label', 'Delete instance ' + (inst.display_name || inst.name));
    del.onclick = withBusy(del, async () => {
        if (!confirm('Delete instance ' + (inst.display_name || inst.name) + '? Events already received and their tasks are kept.')) return;
        await req(path, { method: 'DELETE' });
        say('Instance deleted');
        selectedEnvironment = '';
        render();
    });
    headActions.append(del);
    head.append(headActions);
    c.append(head);

    /* Facts --------------------------------------------------------------- */
    const facts = el('div', null, 'fact-grid');
    for (const [label, value] of [
        ['Environment', inst.input],
        ['Bot', bot ? bot.name + ' (' + bot.alias + ')' : 'another bot'],
        ['Internal id', inst.name],
        ['Created', since(inst.created_at) || 'Unknown'],
    ]) {
        const f = el('div', null, 'fact');
        f.append(el('div', label, 'fact-label'), el('div', value, 'fact-value'));
        facts.append(f);
    }
    c.append(facts);

    /* Settings ------------------------------------------------------------ */
    const settingsSec = el('div', null, 'detail-section');
    settingsSec.append(el('div', 'Settings', 'detail-label'));
    const fields = {};
    for (const d of (inst.declared || [])) {
        fields[d.key] = newSettingField(settingsSec, d, inst.settings ? inst.settings[d.key] : undefined);
    }
    if (!Object.keys(fields).length) settingsSec.append(el('p', 'This environment declares no settings.', 'muted'));
    const saveRow = el('div', null, 'actions');
    btn(saveRow, 'Save settings', async () => {
        const settings = {};
        for (const [key, entry] of Object.entries(fields)) collectOne(settings, key, entry);
        const res = await send(path, 'PUT', { revision: inst.revision, settings });
        inst.revision = res.revision !== undefined ? res.revision : inst.revision;
        say('Settings saved');
        render();
    }, 'btn-primary');
    settingsSec.append(saveRow);
    c.append(settingsSec);

    /* Conversations ------------------------------------------------------- */
    c.append(conversationsSection(inst));

    /* Deliveries ---------------------------------------------------------- */
    c.append(deliveriesSection(inst));

    /* Advanced: webhook and raw events ------------------------------------ */
    const adv = el('details', null, 'detail-advanced');
    adv.append(el('summary', 'Advanced'));
    const advBody = el('div', null, 'detail-advanced-content');
    if (inst.webhook_capable) {
        const webhook = el('div', null, 'detail-section');
        webhook.append(el('div', 'Webhook', 'detail-label'));
        webhook.append(el('p', 'Post to this URL from the environment. The credential goes in an Authorization: Bearer header. It is derived, not stored.', 'hint'));
        const box = el('div');
        webhook.append(box);
        btn(webhook, 'Show webhook URL', async () => {
            const t = await send(path + '/token', 'POST', {});
            box.replaceChildren();
            const show = el('div', null, 'issue-block');
            const url = field(show, 'URL', location.origin + t.path);
            url.readOnly = true;
            const cred = field(show, 'Credential', t.token);
            cred.readOnly = true;
            btn(show, 'Dismiss', () => show.remove(), 'btn-secondary');
            box.append(show);
        }, 'btn-secondary');
        advBody.append(webhook);
    }

    const events = el('div', null, 'detail-section');
    events.append(el('div', 'Recent events', 'detail-label'));
    events.append(el('p', 'What arrived from this environment, and whether Sun accepted it.', 'hint'));
    const eventsBox = el('div');
    eventsBox.append(el('p', 'Loading…', 'muted'));
    events.append(eventsBox);
    once(eventsBox, req(path + '/events'), (d) => {
        if (!(d.events || []).length) return el('p', 'Nothing received yet.', 'muted');
        const table = el('table');
        const thead = el('thead');
        const hr = el('tr');
        for (const h of ['Kind', 'Event', 'Received', 'Rejected']) hr.append(el('th', h));
        thead.append(hr);
        const tbody = el('tbody');
        for (const e of d.events) {
            const tr = el('tr');
            tr.append(el('td', e.kind || 'event'));
            tr.append(el('td', e.event_id, 'mono'));
            tr.append(el('td', since(e.received_at) || e.received_at || '—'));
            tr.append(el('td', e.rejected_reason || '—'));
            tbody.append(tr);
        }
        table.append(thead, tbody);
        return table;
    });
    advBody.append(events);
    adv.append(advBody);
    c.append(adv);

    return c;
}

// conversationsSection is the outbound allow-list. It is shown for every
// instance because any input may publish message tools; the list is empty until
// a conversation sends something, which is the common case and needs no action.
function conversationsSection(inst) {
    const box = el('div');
    box.append(el('h4', 'Conversations it may message'));
    box.append(el('p', 'Learned automatically when a chat messages the bot. Add one to let the bot open a conversation itself; block one to stop answers.', 'muted'));
    const path = '/environments/' + encodeURIComponent(inst.name) + '/conversations';
    const list = el('div', null, 'rows');
    list.append(el('p', 'Loading…', 'muted'));
    box.append(list);

    function showRows(rows) {
        if (!rows.length) return el('p', 'None yet. The first message from a chat adds it here.', 'muted');
        const out = [];
        for (const row of rows) {
            const r = el('div', null, 'row');
            const text = el('div', null, 'grow');
            text.append(el('div', row.conversation + (row.label ? ' — ' + row.label : '')));
            text.append(el('div', row.source + (row.allowed ? '' : ' · blocked'), 'hint'));
            r.append(text);
            const acts = el('div', null, 'row-actions');
            btn(acts, row.allowed ? 'Block' : 'Allow', async () => {
                await send(path, 'POST', { conversation: row.conversation, label: row.label, allowed: !row.allowed });
                await reload();
            });
            btn(acts, 'Forget', async () => {
                if (!confirm('Forget ' + row.conversation + '? The bot will not be able to message it unless it writes again.')) return;
                await req(path + '?conversation=' + encodeURIComponent(row.conversation), { method: 'DELETE' });
                await reload();
            });
            r.append(acts);
            out.push(r);
        }
        return out;
    }
    // The route answers {"conversations": [...]}, while the contacts route
    // above answers a bare array; unwrapping here keeps showRows uniform.
    const reload = () => once(list, req(path), (data) => showRows(data.conversations || []));
    reload();

    const addRow = el('div', null, 'field-row');
    const idIn = field(addRow, 'Chat id to allow', '');
    const labelIn = field(addRow, 'Label (optional)', '');
    const addBtn = btn(addRow, 'Allow', async () => {
        if (!idIn.value.trim()) throw new Error('Enter a chat id.');
        await send(path, 'POST', { conversation: idIn.value.trim(), label: labelIn.value.trim() });
        idIn.value = '';
        labelIn.value = '';
        await reload();
    });
    addBtn.style.marginTop = '1.55rem';
    box.append(addRow);
    return box;
}

// deliveriesSection is the honest record of what Sun tried to send back.
//
// A message that never reached the user leaves a row here with state "dead";
// without this the only symptom is silence, which is indistinguishable from a
// bot that had nothing to say.
function deliveriesSection(inst) {
    const box = el('div');
    box.append(el('h4', 'Deliveries'));
    box.append(el('p', 'Replies Sun tried to send back through this input. A failed delivery means the answer never arrived, even if the work itself finished.', 'muted'));
    const path = '/environments/' + encodeURIComponent(inst.name) + '/deliveries';
    const list = el('div');
    list.append(el('p', 'Loading…', 'muted'));
    box.append(list);

    once(list, req(path), (data) => {
        // The delivery route lists every instance's rows, so the filter is here.
        // It matters: without it one instance's failure looks like another's.
        const rows = (data.deliveries || []).filter(d => d.instance === inst.name);
        const counts = { pending: 0, delivered: 0, dead: 0 };
        for (const d of rows) if (counts[d.state] !== undefined) counts[d.state]++;
        const dead = rows.filter(d => d.state === 'dead');
        const out = [];

        const summary = el('div', null, 'actions');
        summary.append(badge(counts.delivered + ' delivered', 'ok'));
        if (counts.pending) summary.append(badge(counts.pending + ' pending', 'warn'));
        summary.append(badge(counts.dead + ' failed', dead.length ? 'danger' : ''));
        out.push(summary);

        if (!dead.length) {
            out.push(el('p', 'No failed deliveries.', 'muted'));
            return out;
        }

        const table = el('table');
        const thead = el('thead');
        const hr = el('tr');
        for (const h of ['Reply for', 'Key', 'Attempts', 'Last error', 'Next try']) hr.append(el('th', h));
        thead.append(hr);
        const tbody = el('tbody');
        for (const d of dead) {
            const tr = el('tr');
            const taskCell = el('td');
            if (d.task_id) {
                const link = el('button', 'Open', 'btn-small');
                link.type = 'button';
                link.onclick = () => openTaskPane(d.task_id);
                taskCell.append(link);
            } else {
                taskCell.append(el('span', '—'));
            }
            tr.append(taskCell);
            tr.append(el('td', d.delivery_key || '—', 'mono'));
            tr.append(el('td', String(d.attempts || 0)));
            tr.append(el('td', d.last_error || '—'));
            tr.append(el('td', d.next_attempt_at ? since(d.next_attempt_at) : '—'));
            tbody.append(tr);
        }
        table.append(thead, tbody);
        out.push(table);
        out.push(el('p', 'The task itself may have completed; only the reply failed.', 'hint'));
        return out;
    });
    return box;
}

// installableSection renders the official catalogue. Sun fetches it itself, so
// this shows whatever Sun reports rather than asking the browser for a URL.
function installableSection(data, catalogue) {
    // A disclosure: the catalogue is reference material consulted when adding an
    // environment, not something to keep on screen beside the instances.
    const box = el('details', null, 'catalog-disclosure');
    const summary = el('summary');
    summary.append(el('span', 'Available to install'));
    const list = data.official || [];
    if (list.length) {
        const installed = list.filter(o => catalogue.some(c => c.name === o.name)).length;
        summary.append(el('span', installed + ' of ' + list.length + ' installed', 'catalog-count'));
    }
    box.append(summary);

    const inner = el('div', null, 'catalog-body');
    box.append(inner);
    inner.append(el('p', 'The official environments, fetched by Sun. Installing reads the release itself, so no address is supplied here.', 'hint'));

    if (data.official_error) {
        inner.append(alertBox(el('div'), 'danger', 'Could not read the official list', [data.official_error]));
        btn(inner, 'Try again', async () => { say('Retrying…'); render(); }, 'btn-secondary');
        return box;
    }
    if (!data.enabled) {
        inner.append(el('p', 'Environments are turned off, so nothing can be installed.', 'muted'));
        return box;
    }
    if (!list.length) {
        inner.append(el('p', 'No official environments are listed yet.', 'muted'));
        return box;
    }

    for (const item of list) {
        const installed = catalogue.find(i => i.name === item.name);
        const row = el('div', null, 'row');
        const text = el('div', null, 'grow');
        text.append(el('div', item.name + (installed
            ? ' — installed ' + (installed.version || item.installed_version || '')
            : ' — version ' + (item.version || ''))));
        const hints = [item.description || (installed ? 'Installed and ready to configure.' : 'Not installed.')];
        if (installed && installed.healthy === false) hints.push('This environment is broken: ' + (installed.error || 'the adapter failed to load.'));
        if (installed && installed.capabilities && installed.capabilities.length) hints.push('Supports: ' + installed.capabilities.join(', '));
        for (const h of hints) text.append(el('div', h, 'hint'));
        row.append(text);

        const acts = el('div', null, 'row-actions');
        if (installed) {
            btn(acts, 'Reinstall', () => installOne(item.name));
        } else {
            btn(acts, 'Install', () => installOne(item.name), 'btn-primary');
        }
        row.append(acts);
        inner.append(row);
    }
    return box;
}

async function installOne(name) {
    say('Installing ' + name + '…');
    const done = await send('/environments/install', 'POST', { name });
    say('Installed ' + done.name + ' ' + done.version);
    render();
}

/* ============================================================
   Tab: Memory
   ============================================================ */

async function tabMemory() {
    const root = panel('Memory');
    const body = root.body;
    body.append(el('p', 'Shared memory is one store all bots can read. A bot’s own scope is private to it. Both are plain documents you can edit here.', 'muted'));

    const bots = await req('/bots');
    let scopeSel;
    scopeSel = dropdown(body, 'Scope', [{ label: 'Shared', value: 'shared' }].concat(bots.map(b => ({ label: 'Bot: ' + b.name, value: b.id }))), memoryState.scope || 'shared', (value) => {
        memoryState.scope = value;
        memoryState.path = '';
        memoryState.revision = '';
        memoryState.content = '';
        memoryState.dirty = false;
        pathIn.value = '';
        contentIn.value = '';
        revision = '';
        loadList().catch(e => say(e.message, true));
    });

    const filesCard = card();
    filesCard.append(el('h4', 'Documents'));
    const list = el('div', null, 'rows');
    filesCard.append(list);
    body.append(filesCard);

    const editorCard = card();
    editorCard.append(el('h4', 'Editor'));
    const pathIn = field(editorCard, 'Document path', memoryState.path);
    const contentIn = field(editorCard, 'Content', memoryState.content, 'textarea');
    contentIn.classList.add('code');
    contentIn.rows = 16;
    contentIn.oninput = () => { memoryState.dirty = true; };

    let revision = memoryState.revision;

    // Saving keeps the editor text on failure, because the usual cause of a
    // failed save is a conflict and the owner's work is the thing to protect.
    async function save() {
        if (!pathIn.value.trim()) throw new Error('Enter a document path.');
        const res = await send('/memory?scope=' + encodeURIComponent(scopeSel.value), 'PUT', {
            path: pathIn.value,
            expected_revision: revision,
            content: contentIn.value,
            operation_id: crypto.randomUUID(),
        });
        revision = res.revision !== undefined ? res.revision : revision;
        memoryState.revision = revision;
        memoryState.dirty = false;
        say('Document saved');
        await loadList();
    }

    async function load() {
        if (!pathIn.value.trim()) throw new Error('Enter a document path.');
        const d = await req('/memory?scope=' + encodeURIComponent(scopeSel.value) + '&path=' + encodeURIComponent(pathIn.value));
        contentIn.value = d.content || '';
        revision = d.revision || '';
        memoryState.dirty = false;
        say('Document loaded');
    }

    async function loadList() {
        list.replaceChildren(el('p', 'Loading…', 'muted'));
        const rows = await req('/memory?scope=' + encodeURIComponent(scopeSel.value));
        list.replaceChildren();
        if (!rows.length) {
            list.append(el('p', 'No documents in this scope yet.', 'muted'));
            return;
        }
        for (const f of rows) {
            const row = el('div', null, 'row clickable');
            const text = el('div', null, 'grow');
            text.append(el('div', f.path));
            if (f.size) text.append(el('div', f.size + ' bytes', 'hint'));
            row.append(text);
            row.onclick = withBusy(row, async () => {
                pathIn.value = f.path;
                memoryState.path = f.path;
                await load();
            });
            list.append(row);
        }
    }

    const actions = el('div', null, 'actions');
    btn(actions, 'Load', load, 'btn-secondary');
    btn(actions, 'Save', save, 'btn-primary');
    editorCard.append(actions);
    body.append(editorCard);

    await loadList();
    return root;
}

/* ============================================================
   Tab: Settings
   ============================================================ */

async function tabSettings() {
    const root = panel('Settings');
    const body = root.body;

    let health, settings;
    try {
        [health, settings] = await Promise.all([req('/health'), req('/settings')]);
    } catch (e) {
        body.append(alertBox(el('div'), 'danger', 'Could not read settings', [e.message]));
        return root;
    }

    const about = card();
    about.append(el('h3', 'Service'));
    const table = el('table');
    const tbody = el('tbody');
    for (const [k, v] of [
        ['Health', health.status || 'Available'],
        ['Access', authenticated ? 'Signed in' : 'Local access'],
        ['Retention', settings.retention || 'Retained'],
        ['Listening address', settings.bind_addr || 'Not reported'],
        ['Memory root', settings.memory_root || 'Not reported'],
    ]) {
        const tr = el('tr');
        tr.append(el('th', k), el('td', String(v)));
        tbody.append(tr);
    }
    table.append(tbody);
    about.append(table);
    body.append(about);

    const streaming = card();
    streaming.append(el('h3', 'Streaming content'));
    streaming.append(el('p', 'These options shape streamed responses only. The client’s own request still governs the transport.', 'muted'));
    const heartbeat = checkbox(streaming, 'Send waiting heartbeats while the bot works', settings.stream_heartbeat);
    const intermediate = checkbox(streaming, 'Show intermediate turn texts (default: final answer only)', settings.stream_show_intermediate);
    const activity = field(streaming, 'Progress wording (shown while the bot works; {label} is the current step)', settings.stream_activity || 'Waiting for {label}…');
    activity.maxLength = 200;
    btn(streaming, 'Save streaming options', async () => {
        const d = await send('/settings', 'PUT', {
            stream_heartbeat: heartbeat.checked,
            stream_show_intermediate: intermediate.checked,
            stream_activity: activity.value,
        });
        heartbeat.checked = !!d.stream_heartbeat;
        intermediate.checked = !!d.stream_show_intermediate;
        if (d.stream_activity) activity.value = d.stream_activity;
        say('Saved');
    }, 'btn-primary');
    body.append(streaming);

    body.append(await tresorCard());
    return root;
}

// tresorCard is the one-form connection to Tresor: type the address and admin
// password, check what will happen, pick a model for new bot names, then connect.
// Checking writes nothing, so an operator can look before committing.
async function tresorCard() {
    const box = card();
    box.append(el('h3', 'Connect Tresor'));
    box.append(el('p', 'Tresor is the service that decides which model answers a chat. Connecting sets up both sides: Sun is given the Tresor address and an access token, and Tresor is given a bridge back to Sun plus a routing rule for every enabled bot.', 'muted'));

    let state = {};
    try {
        state = await req('/tresor');
    } catch (e) { /* the form still works; it just cannot prefill */ }

    if (state.configured) {
        box.append(el('p', 'Connected to ' + (state.gateway_url || 'a gateway') + '. Connecting again keeps the tokens already in use, so addresses you have handed out keep working.', 'muted'));
    }
    const url = field(box, 'Tresor address', state.gateway_url || 'http://127.0.0.1:11510');
    url.placeholder = 'http://127.0.0.1:11510';
    const password = field(box, 'Tresor admin password', '');
    password.type = 'password';
    password.autocomplete = 'new-password';
    password.placeholder = state.password_stored ? 'Saved already; type it again to connect' : '';
    const publicURL = field(box, 'Sun address Tresor should call (leave empty to use this Sun’s own address)', state.self_url || '');
    publicURL.placeholder = state.self_url || 'https://sun.example.com';
    if (!state.self_url) {
        box.append(el('p', 'This Sun listens on all addresses, so it cannot tell what address Tresor should call. Fill this in with an address Tresor can reach; a Sun on another machine needs HTTPS.', 'muted'));
    }

    const result = el('div');
    box.append(result);

    let chosen = { downstream_id: '', output_model_id: '' };
    let chosenLabel = '';
    let picked = false;

    function renderProbe(probe) {
        result.replaceChildren();
        const t = probe.tresor || {};
        const lines = [];
        const latest = t.latest_version ? ' (newest published: ' + t.latest_version + ')' : '';
        lines.push(t.plugin_active
            ? 'The bridge is installed in Tresor' + (t.plugin_version ? ' (version ' + t.plugin_version + ')' : '') + latest + '. An installed bridge is kept as it is.'
            : t.plugin_installed
                ? 'The bridge is installed in Tresor but switched off; connecting turns it on.'
                : 'The bridge is not installed in Tresor yet; connecting downloads the newest published version' + latest + ' and installs it.');
        lines.push(t.bridge_rule_id
            ? 'Tresor already has a routing rule for Sun' + (t.rule_enabled ? '.' : ', but it is switched off.')
            : 'Tresor has no routing rule for Sun yet; connecting creates one.');
        if ((t.routed_bots || []).length) lines.push('Already routed into Sun: ' + t.routed_bots.join(', ') + '.');
        if ((t.missing || []).length) lines.push('Will be added to the rule: ' + t.missing.join(', ') + '.');
        if ((t.alias_known || []).length) lines.push('Can already be picked as a model in Tresor: ' + t.alias_known.join(', ') + '.');
        if ((t.needs_alias || []).length) lines.push('Not pickable as a model yet: ' + t.needs_alias.join(', ') + '.');
        lines.push(probe.chat_will_be_configured
            ? 'Sun will answer chat itself, using the API key Tresor asks for.'
            : 'Sun will keep sending chat to an Earth.');
        result.append(alertBox(el('div'), 'info', 'What connecting will do', lines));
        for (const w of (probe.warnings || [])) {
            result.append(el('p', w, 'muted'));
        }

        const models = t.models || [];
        if (!models.length) {
            result.append(el('p', 'Tresor has no enabled model to point bot names at, so no new model names can be created. Add a model provider in Tresor first, then check again.', 'muted'));
            return;
        }
        const options = models.map(m => ({
            value: m.downstream_id + '|' + m.output_model_id,
            label: m.output_model_id + ' — ' + m.downstream_name,
        }));
        result.append(el('p', 'New bot names point at this model. Only bot names Tresor does not know yet are added; anything Tresor already knows is left alone.', 'muted'));
        dropdown(result, 'Model for new bot names', options, picked ? chosen.downstream_id + '|' + chosen.output_model_id : options[0].value, (value) => {
            const [downstream_id, output_model_id] = value.split('|');
            chosen = { downstream_id, output_model_id };
            chosenLabel = value;
            picked = true;
        });
        if (!picked) {
            chosen = { downstream_id: models[0].downstream_id, output_model_id: models[0].output_model_id };
            chosenLabel = options[0].value;
        }
    }

    function renderReport(report) {
        result.replaceChildren();
        const lines = (report.steps || []).map(s => s.detail);
        result.append(alertBox(el('div'), report.ok ? 'info' : 'danger', report.ok ? 'Connected' : 'Connected with a problem', lines));
        for (const w of (report.warnings || [])) {
            result.append(el('p', w, 'muted'));
        }
    }

    btn(box, 'Check connection', async () => {
        const probe = await send('/tresor/probe', 'POST', { url: url.value, admin_password: password.value });
        renderProbe(probe);
        if (probe.public_url && !publicURL.value) publicURL.value = probe.public_url;
    });

    btn(box, 'Connect', async () => {
        const report = await send('/tresor/connect', 'POST', {
            url: url.value,
            admin_password: password.value,
            public_url: publicURL.value,
            downstream_id: chosen.downstream_id,
            output_model_id: chosen.output_model_id,
        });
        renderReport(report);
        say(report.ok ? 'Connected to Tresor' : 'Connected with a problem');
    }, 'btn-primary');

    return box;
}

/* ============================================================
   Rendering
   ============================================================ */

const RENDERERS = {
    bots: tabBots,
    attention: tabAttention,
    earth: tabEarth,
    environments: tabEnvironments,
    memory: tabMemory,
    settings: tabSettings,
};

let renderToken = 0;

async function render() {
    // A slow tab must not overwrite a newer one. The token makes the last
    // request win even when responses arrive out of order.
    const token = ++renderToken;
    say('');
    const target = document.getElementById('tab-' + current);
    if (!target) return;
    target.replaceChildren(el('p', 'Loading…', 'muted'));
    try {
        const node = await RENDERERS[current]();
        if (token !== renderToken) return;
        target.replaceChildren(node);
        refreshAttentionCount();
    } catch (e) {
        if (token !== renderToken) return;
        target.replaceChildren(el('p', e.message, 'notice notice-danger'));
    }
}

// refreshAttentionCount keeps the sidebar badge honest without re-rendering the
// open tab, so a live event never disturbs a form the owner is filling in.
async function refreshAttentionCount() {
    try {
        const rows = await req('/tasks?attention=1');
        const n = rows.filter(t => !t.acknowledged_at).length;
        const badgeEl = $('#attention-count');
        badgeEl.textContent = n ? String(n) : '';
        badgeEl.title = n ? n + ' needing attention' : '';
    } catch (e) { /* the badge is decoration; a failure must not break the page */ }
}

/* ============================================================
   Live updates
   ============================================================ */

function startEvents() {
    let backoff = 1000;
    let failures = 0;
    let controller = null;
    let pollTimer = null;

    // Polling is the fallback for a proxy that buffers the stream. It refreshes
    // only the cheap things, so it stays correct even if it is never needed.
    function startPolling() {
        if (pollTimer) return;
        markLive(false);
        pollTimer = setInterval(() => {
            refreshAttentionCount();
            if (current === 'attention' && !document.querySelector('input:focus, textarea:focus, select:focus')) render();
        }, 15000);
    }
    function stopPolling() {
        if (!pollTimer) return;
        clearInterval(pollTimer);
        pollTimer = null;
    }

    async function connect() {
        if (controller) controller.abort();
        controller = new AbortController();
        let lastId = '';
        try {
            const res = await fetch('/api/events', {
                credentials: 'same-origin',
                headers: lastId ? { 'Last-Event-ID': lastId } : {},
                signal: controller.signal,
            });
            if (!res.ok || !res.body) throw new Error('stream unavailable');
            markLive(true);
            failures = 0;
            backoff = 1000;
            stopPolling();

            const reader = res.body.getReader();
            const decoder = new TextDecoder();
            let buffer = '';
            for (;;) {
                const { done, value } = await reader.read();
                if (done) break;
                buffer += decoder.decode(value, { stream: true });
                let cut;
                while ((cut = buffer.indexOf('\n\n')) >= 0) {
                    const chunk = buffer.slice(0, cut);
                    buffer = buffer.slice(cut + 2);
                    let id = '';
                    let data = '';
                    for (const line of chunk.split('\n')) {
                        if (line.startsWith('id: ')) id = line.slice(4).trim();
                        else if (line.startsWith('data: ')) data += line.slice(6);
                    }
                    if (id) lastId = id;
                    if (data) handleEvent(data);
                }
            }
        } catch (e) {
            if (e.name === 'AbortError') return;
        }
        // The server caps a stream at about a minute, so a clean end also lands
        // here. Reconnecting immediately is right for that case; the delay only
        // matters when the endpoint is genuinely failing.
        markLive(false);
        failures++;
        if (failures > 2) startPolling();
        const wait = Math.min(backoff, 10000);
        backoff = Math.min(backoff * 2, 10000);
        setTimeout(connect, wait);
    }

    connect();
    window.addEventListener('beforeunload', () => { if (controller) controller.abort(); });
}

function handleEvent(raw) {
    let ev;
    try { ev = JSON.parse(raw); } catch (e) { return; }
    refreshAttentionCount();
    // Only repaint when nothing is being edited, so a chatty bot cannot steal
    // focus from a field being typed into.
    const editing = document.querySelector('input:focus, textarea:focus, select:focus');
    if (editing) return;
    if (current === 'attention') render();
    if (openTask && ev.task_id === openTask) openTaskPane(openTask);
}

/* ============================================================
   Login and start
   ============================================================ */

function showLogin(show) {
    $('#login-view').hidden = !show;
    $('#app').hidden = !!show;
}

async function start() {
    const s = await req('/auth/status');
    csrf = s.csrf_token || '';
    authenticated = !!s.authenticated;

    if (!authenticated && s.password_required) {
        showLogin(true);
        const form = $('#login-form');
        // One handler only: pressing Enter in the password field and clicking the
        // button both land here, and neither leaves the page reloading.
        form.onsubmit = withBusy(form.querySelector('button'), async (event) => {
            const errBox = $('#login-error');
            errBox.hidden = true;
            try {
                await send('/auth/login', 'POST', { password: $('#login-password').value });
                await start();
            } catch (e) {
                errBox.textContent = e.message;
                errBox.hidden = false;
            }
        });
        $('#login-password').focus();
        return;
    }

    showLogin(false);
    setupTheme();
    setupMenu();

    for (const b of document.querySelectorAll('#tabs .tab')) {
        b.onclick = () => setTab(b.dataset.tab);
    }

    $('#logout').onclick = withBusy($('#logout'), async () => {
        await send('/auth/logout', 'POST', {});
        authenticated = false;
        location.reload();
    });

    $('#pane').onclick = (e) => { if (e.target === $('#pane')) closePane(); };
    document.addEventListener('keydown', (e) => { if (e.key === 'Escape' && !$('#pane').hidden) closePane(); });

    setTab(current);
    startEvents();
}

start().catch(e => say(e.message, true));

})();
