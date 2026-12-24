/* TresorBot Earth setup dashboard.
 *
 * One file, no build step, no framework. Every view is rendered from the
 * responses the Earth API already returns, so a stale card cannot survive a
 * refresh. Two rules shape the code below.
 *
 * 1. Render, do not mutate. Each tab builds its own DOM from a fresh read.
 * 2. Say what happened. Every action reports its outcome beside the control
 *    that caused it, and a failed save keeps the operator's draft in place.
 */
(() => {
'use strict';

const $ = (sel) => document.querySelector(sel);

let csrf = '';
let current = 'overview';
let shellReady = false;
let renderToken = 0;
// A message produced by an action that re-renders the page, shown once on the
// tab that lands. Without it, re-rendering to show fresh status would wipe the
// success sentence before the operator could read it.
let pendingNotice = null;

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

function link(parent, text, href) {
    const a = el('a', text);
    a.href = href;
    a.target = '_blank';
    a.rel = 'noopener noreferrer';
    parent.append(a);
    return a;
}

function say(text, isError) {
    const s = $('#status');
    s.textContent = text || '';
    s.className = isError ? 'error' : '';
}

function btn(parent, label, fn, cls) {
    const b = el('button', label, cls || 'btn-small');
    b.type = 'button';
    b.onclick = withBusy(b, fn);
    parent.append(b);
    return b;
}

// withBusy disables a button while its action runs and reports a thrown error
// in the status line. It also swallows the click, so a button inside a form
// never submits the page.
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

function card() { return el('div', null, 'card'); }

function field(parent, label, value, tag) {
    const l = el('label', label);
    const i = el(tag || 'input');
    i.value = value === undefined || value === null ? '' : String(value);
    l.append(i);
    parent.append(l);
    return i;
}

// secretField is an input that shows dots until asked. A masked field you
// cannot read is a field you cannot check; reveal is never remembered between
// renders, so a revealed secret does not stay revealed because a tab was left
// open.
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

function fact(parent, label, content, wide) {
    const box = el('div', null, 'fact' + (wide ? ' fact-value-wide' : ''));
    box.append(el('div', label, 'fact-label'));
    const value = el('div', null, 'fact-value');
    if (content instanceof Node) value.append(content);
    else value.textContent = content === undefined || content === null || content === '' ? '—' : String(content);
    box.append(value);
    parent.append(box);
    return box;
}

/* ============================================================
   Dropdown
   ============================================================
   Shared with Sun's dashboard on purpose: a native <select> is drawn by the
   operating system and cannot be themed, so beside the rest of the page it
   reads as a different widget. This is a trigger button with a CSS chevron and
   a positioned listbox carrying a check on the current choice. */

let closeOpenMenu = null;
let menuSeq = 0;

// options  [{label, value}]
// onPick   optional; called with the chosen value.
function dropdown(parent, label, options, currentValue, onPick) {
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

    let chosen = currentValue;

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
        option.setAttribute('aria-selected', String(value === currentValue));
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
        const below = rect.bottom + menu.offsetHeight + 12 > window.innerHeight;
        const top = below ? rect.top - menu.offsetHeight - 6 : rect.bottom + 6;
        menu.style.top = Math.max(8, Math.min(top, window.innerHeight - menu.offsetHeight - 8)) + 'px';
        closeOpenMenu = dismiss;
        document.addEventListener('pointerdown', onOutside);
        window.addEventListener('resize', dismiss);
        window.addEventListener('scroll', onScroll, true);
        const index = options.findIndex(o => o.value === chosen);
        (items[index] || items[0]).focus();
    }

    async function choose(value) {
        dismiss(true);
        if (value === chosen) return;
        const previous = chosen;
        chosen = value;
        setLabel(value);
        if (!onPick) return;
        try {
            await onPick(value);
        } catch (e) {
            chosen = previous;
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
    setLabel(currentValue);
    return {
        trigger,
        get value() { return chosen; },
        set(value) { chosen = value; setLabel(value); },
    };
}

/* ============================================================
   HTTP
   ============================================================ */

async function req(path, opts = {}) {
    const method = opts.method || 'GET';
    const headers = Object.assign({}, opts.headers || {});
    if (opts.body !== undefined) headers['Content-Type'] = 'application/json';
    if (method !== 'GET' && csrf) headers['X-CSRF-Token'] = csrf;
    const res = await fetch('/api' + path, Object.assign({}, opts, { headers, credentials: 'same-origin' }));
    const text = await res.text();
    if (!res.ok) {
        let message = text;
        try {
            const data = JSON.parse(text);
            message = data.error || data.message || text;
        } catch (e) { /* plain-text error from http.Error */ }
        const err = new Error(message || ('Request failed (' + res.status + ')'));
        err.status = res.status;
        throw err;
    }
    if (res.status === 204 || !text) return null;
    try {
        return JSON.parse(text);
    } catch (e) {
        return text;
    }
}

const send = (path, method, body) => req(path, { method, body: JSON.stringify(body === undefined ? {} : body) });

/* ============================================================
   Status helpers
   ============================================================ */

function connectionBadge(status) {
    if (status.connected) return badge('Connected', 'ok');
    if (!status.paired) return badge('Not set up', 'warn');
    return badge('Not connected', 'warn');
}

// markConnection keeps the sidebar indicator honest without rebuilding the
// page. The dot is paired with a word, because colour alone would be unreadable
// for anyone who cannot distinguish it.
function markConnection(status) {
    const dot = $('#live-dot');
    const text = $('#live-text');
    if (!dot || !text) return;
    if (status.connected) {
        dot.className = 'live-dot on';
        text.textContent = 'Connected';
    } else if (!status.paired) {
        dot.className = 'live-dot off';
        text.textContent = 'Not set up';
    } else if (status.connection === 'connecting') {
        dot.className = 'live-dot off';
        text.textContent = 'Connecting…';
    } else {
        dot.className = 'live-dot off';
        text.textContent = 'Not connected';
    }
}

function goTab(parent, id, label, cls) {
    return btn(parent, label, () => setTab(id), cls || 'btn-secondary');
}

/* ============================================================
   Tab: Overview
   ============================================================ */

function renderOverview(status) {
    const root = el('div');
    const head = el('div', null, 'header-actions');
    head.append(el('h2', 'Overview'));
    const refresh = el('button', 'Refresh', 'btn-small');
    refresh.type = 'button';
    refresh.onclick = withBusy(refresh, () => render());
    head.append(refresh);
    root.append(head);

    const summary = card();
    const stateHead = el('div', null, 'card-head');
    stateHead.append(el('h3', 'This Earth'), connectionBadge(status));
    summary.append(stateHead);
    summary.append(el('p', 'Work Sun sends to this machine runs here. Local settings live in earth.yaml and are managed from this page.', 'muted'));

    if (!status.paired) {
        const box = alertBox(summary, 'warn', 'Not connected to Sun yet', [
            'Connect this Earth to a Sun to start receiving work. Open Connect to Sun, enter that Sun’s address and admin password, and press Connect to Sun.',
        ]);
        goTab(box, 'connect', 'Open Connect to Sun', 'btn-secondary');
    }
    if (status.paired && !status.connected && status.connection && status.connection !== 'connecting' && status.connection !== 'disconnected') {
        alertBox(summary, 'warn', 'Sun connection problem', [status.connection]);
    }
    if (status.workspace_error) {
        const box = alertBox(summary, 'warn', 'Default workspace needs attention', [status.workspace_error]);
        goTab(box, 'settings', 'Open Settings', 'btn-secondary');
    }
    if (status.runtime_error) {
        alertBox(summary, 'warn', 'Agents cannot run yet', [
            status.runtime_error,
            'Install an adapter from a terminal on this machine. The command and release page are below, along with what is already installed.',
        ]);
    }

    const facts = el('div', null, 'fact-grid');
    fact(facts, 'Connection', connectionBadge(status));
    fact(facts, 'Earth ID', status.earth_id || 'Not registered yet', true);
    fact(facts, 'Sun address', status.sun_url || 'Not set yet', true);
    fact(facts, 'Hostname', status.hostname || 'Unknown');
    fact(facts, 'Default workspace', status.default_workspace || 'Not set', true);
    fact(facts, 'Adapter directory', status.agents_dir || 'Not resolved', true);
    summary.append(facts);
    root.append(summary);

    const adapters = status.adapters || [];
    const adapterCard = card();
    const adapterHead = el('div', null, 'card-head');
    adapterHead.append(el('h3', 'Agent adapters'), badge(adapters.length + ' installed', adapters.length ? 'ok' : 'warn'));
    adapterCard.append(adapterHead);
    adapterCard.append(el('p', 'An adapter runs the agent you already use — pi, Claude Code or Codex — in a bot’s workspace. Each adapter keeps its own settings in config.json inside its folder under the adapter directory.', 'muted'));

    if (adapters.length) {
        const rows = el('div', null, 'rows adapter-list');
        for (const name of adapters) {
            const row = el('div', null, 'row');
            row.append(el('div', name, 'grow'), badge('Installed', 'ok'));
            rows.append(row);
        }
        adapterCard.append(rows);
        adapterCard.append(el('p', 'A bot uses an adapter when it is sent to this Earth and either chose one itself or this Earth has a default adapter.', 'hint'));
    } else {
        adapterCard.append(el('p', 'No agent adapters are installed yet. Install one from a terminal on this machine:', 'muted'));
        const cmd = el('code', 'tresorbot-earth agent install <bundle-url> --sha256 <digest>\ntresorbot-earth agent list', 'command-block');
        adapterCard.append(cmd);
        const hint = el('p', 'Bundles and their digests are published on the TresorBot-agents releases page: ', 'hint');
        hint.append(link(hint, 'github.com/Ladbaby/TresorBot-agents/releases', 'https://github.com/Ladbaby/TresorBot-agents/releases'));
        adapterCard.append(hint);
        adapterCard.append(el('p', 'After installing, refresh this page. Earth notices new adapters without a restart.', 'hint'));
    }
    root.append(adapterCard);
    return root;
}

/* ============================================================
   Tab: Connect to Sun
   ============================================================ */

function renderConnect(status) {
    const root = el('div');
    root.append(el('h2', 'Connect to Sun'));

    const currentCard = card();
    if (status.paired) {
        currentCard.append(el('h3', 'Current connection'));
        const facts = el('div', null, 'fact-grid');
        fact(facts, 'Status', connectionBadge(status));
        fact(facts, 'Sun address', status.sun_url || 'Not reported', true);
        fact(facts, 'Earth ID', status.earth_id || 'Not reported', true);
        currentCard.append(facts);
        currentCard.append(el('p', 'Connecting again to the same Sun reuses this Earth’s registration when that Sun still lists it, so it will not appear twice.', 'hint'));
    } else {
        currentCard.append(el('h3', 'Not connected yet'));
        currentCard.append(el('p', 'This Earth has no Sun credentials yet, so it is waiting for work that cannot arrive. Connecting registers this Earth on that Sun, gets its own credential, and starts it working without a restart.', 'muted'));
    }
    root.append(currentCard);

    const box = card();
    box.append(el('h3', status.paired ? 'Reconnect or change Sun' : 'Connect to Sun'));
    box.append(el('p', 'Type the address of the Sun you want this Earth to work for and that Sun’s admin password. The password is used once for this request and is not saved on this Earth.', 'muted'));

    const form = el('form');
    const sunURL = field(form, 'Sun address', status.sun_url || '');
    sunURL.type = 'url';
    sunURL.placeholder = 'https://sun.example.com';
    sunURL.autocomplete = 'url';
    form.append(el('p', 'A plain http:// address only works when Sun is on this same machine. Anywhere else, use https://.', 'hint'));

    const password = secretField(form, 'Sun admin password', '', 'Used once; not saved on Earth');
    const earthName = field(form, 'Name for this Earth (shown in Sun’s list)', status.hostname || '');
    earthName.placeholder = 'Defaults to this machine’s hostname';
    form.append(el('p', 'Leave the name as the machine hostname unless you want to tell this Earth apart in Sun’s list.', 'hint'));

    const result = el('div');
    const actions = el('div', null, 'actions');
    const submit = el('button', 'Connect to Sun', 'btn-primary');
    submit.type = 'submit';
    actions.append(submit);
    form.append(actions, result);

    form.onsubmit = async (event) => {
        event.preventDefault();
        result.replaceChildren();
        const url = sunURL.value.trim();
        if (!url) {
            alertBox(result, 'danger', 'Could not connect', ['Enter the address of the Sun you want to connect to.']);
            sunURL.focus();
            return;
        }
        if (!password.value) {
            alertBox(result, 'danger', 'Could not connect', ['Enter that Sun’s admin password.']);
            password.focus();
            return;
        }
        submit.disabled = true;
        submit.textContent = 'Connecting…';
        try {
            const x = await send('/pair', 'POST', {
                sun_url: url,
                admin_password: password.value,
                earth_name: earthName.value.trim(),
            });
            password.value = '';
            pendingNotice = {
                tone: 'ok',
                title: 'Connected to Sun',
                lines: [x.message || 'This Earth is connected and will start working shortly.'],
            };
            await render();
            say(x.message || 'Connected to Sun.');
        } catch (e) {
            result.replaceChildren(alertBox(el('div'), 'danger', 'Could not connect', [e.message || String(e)]));
            submit.disabled = false;
            submit.textContent = 'Connect to Sun';
        }
    };

    // The saved notice sits above the form so it is not buried under the fields
    // after the re-render that follows a successful pair.
    if (pendingNotice) {
        const n = pendingNotice;
        pendingNotice = null;
        alertBox(box, n.tone, n.title, n.lines);
    }
    box.append(form);
    root.append(box);
    return root;
}

/* ============================================================
   Tab: Settings
   ============================================================ */

async function renderSettings(status) {
    const root = el('div');
    root.append(el('h2', 'Settings'));

    let data;
    try {
        data = await req('/settings');
    } catch (e) {
        alertBox(root, 'danger', 'Could not load settings', [e.message || String(e)]);
        return root;
    }
    const s = data.settings || {};
    let revision = data.revision || '';
    const installed = status.adapters || [];

    const box = card();
    box.append(el('h3', 'Defaults'));
    box.append(el('p', 'These shape new work sent to this Earth. Work already running keeps the settings it started with.', 'muted'));

    const workspace = field(box, 'Default workspace', s.default_workspace || '');
    workspace.placeholder = '~/.tresorbot/workspace';
    box.append(el('p', 'An existing absolute directory on this machine. Bots that have no workspace override of their own run here.', 'hint'));

    const options = [{ label: 'No fallback adapter', value: '' }]
        .concat(installed.map(name => ({ label: name, value: name })));
    const savedAdapter = s.default_adapter || '';
    const missingAdapter = savedAdapter && !installed.includes(savedAdapter);
    if (missingAdapter) options.push({ label: savedAdapter + ' (not installed)', value: savedAdapter });
    const adapterPicker = dropdown(box, 'Default agent adapter', options, savedAdapter, null);
    box.append(el('p', 'Work that needs a machine runs on this adapter when the bot chose none of its own. Leave it on no fallback adapter and such work fails here with a clear message instead of guessing.', 'hint'));
    if (missingAdapter) {
        alertBox(box, 'warn', 'Default adapter is not installed', [
            'The saved adapter “' + savedAdapter + '” is not installed on this Earth. Choose an installed adapter, or install it from the command line described on the Overview tab.',
        ]);
    }

    const result = el('div');
    const actions = el('div', null, 'actions');
    const save = el('button', 'Save settings', 'btn-primary');
    save.type = 'button';
    save.onclick = async () => {
        result.replaceChildren();
        if (!workspace.value.trim()) {
            alertBox(result, 'danger', 'Save failed', ['Default workspace cannot be empty. Enter an existing absolute directory, or leave the default path in place.']);
            workspace.focus();
            return;
        }
        save.disabled = true;
        save.textContent = 'Saving…';
        try {
            const x = await send('/settings', 'PUT', {
                settings: {
                    default_workspace: workspace.value.trim(),
                    default_adapter: adapterPicker.value,
                },
                revision,
            });
            revision = x.revision || revision;
            pendingNotice = {
                tone: 'ok',
                title: 'Saved',
                lines: ['New assignments use these settings.'],
            };
            await render();
            say('Saved.');
        } catch (e) {
            if (e.status === 409) {
                const notice = alertBox(result, 'warn', 'Settings changed elsewhere', [
                    'The configuration file changed after this page loaded. Your draft is still in the form. Reload before saving again so the current values are shown.',
                ]);
                const reload = el('button', 'Reload settings', 'btn-small');
                reload.type = 'button';
                reload.onclick = withBusy(reload, () => render());
                notice.append(reload);
            } else {
                alertBox(result, 'danger', 'Save failed', [e.message || String(e)]);
            }
        } finally {
            if (save.isConnected) {
                save.disabled = false;
                save.textContent = 'Save settings';
            }
        }
    };
    actions.append(save);
    box.append(actions, result);

    if (pendingNotice) {
        const n = pendingNotice;
        pendingNotice = null;
        alertBox(box, n.tone, n.title, n.lines);
    }
    root.append(box);

    const about = card();
    about.append(el('h3', 'Local files'));
    const facts = el('div', null, 'fact-grid');
    fact(facts, 'Configuration file', 'earth.yaml beside this Earth installation', true);
    fact(facts, 'Adapter directory', status.agents_dir || 'Not resolved', true);
    fact(facts, 'Adapter settings', 'config.json inside each adapter’s folder', true);
    about.append(facts);
    root.append(about);

    return root;
}

/* ============================================================
   Shell: tabs, theme, mobile navigation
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

async function render() {
    // A slow tab must not overwrite a newer one. The token makes the last
    // request win even when responses arrive out of order.
    const token = ++renderToken;
    say('');
    const target = document.getElementById('tab-' + current);
    if (!target) return;
    target.replaceChildren(el('p', 'Loading…', 'muted'));
    try {
        const status = await req('/status');
        if (token !== renderToken) return;
        markConnection(status);
        let node;
        if (current === 'overview') node = renderOverview(status);
        else if (current === 'connect') node = renderConnect(status);
        else node = await renderSettings(status);
        if (token !== renderToken) return;
        target.replaceChildren(node);
    } catch (e) {
        if (token !== renderToken) return;
        if (e.status === 401) {
            showLogin(true);
            const err = $('#login-error');
            err.textContent = 'Sign in to continue.';
            err.hidden = false;
            return;
        }
        target.replaceChildren(el('p', e.message || String(e), 'notice notice-danger'));
    }
}

function applyTheme(theme) {
    document.documentElement.setAttribute('data-theme', theme);
    try { localStorage.setItem('tresorbot-theme', theme); } catch (e) { /* storage may be disabled */ }
}

function setupTheme() {
    // The head script already applied the right theme before paint; this only
    // wires the switch. Flipping from the current value keeps a first visit
    // that followed the OS preference from jumping to the wrong theme.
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
    // A click anywhere outside the drawer closes it, which is what a phone
    // user expects after picking a section.
    document.addEventListener('click', (event) => {
        if (!sidebar.classList.contains('open')) return;
        if (sidebar.contains(event.target) || toggle.contains(event.target)) return;
        sidebar.classList.remove('open');
        toggle.setAttribute('aria-expanded', 'false');
    });
}

function showLogin(show) {
    $('#login-view').hidden = !show;
    $('#app').hidden = !!show;
    if (show) $('#login-password').focus();
}

function wireShell() {
    if (shellReady) return;
    shellReady = true;
    setupTheme();
    setupMenu();
    for (const b of document.querySelectorAll('#tabs .tab')) {
        b.onclick = () => setTab(b.dataset.tab);
    }
    document.addEventListener('keydown', (event) => {
        if (event.key === 'Escape' && closeOpenMenu) closeOpenMenu();
    });
    $('#logout').onclick = async () => {
        try {
            await send('/auth/logout', 'POST', {});
            csrf = '';
            pendingNotice = null;
            await boot();
        } catch (e) {
            say('Could not sign out: ' + (e.message || String(e)), true);
        }
    };
}

/* ============================================================
   Login and start
   ============================================================ */

async function boot() {
    const auth = await req('/auth/status');
    csrf = auth.csrf_token || '';
    if (auth.password_required && !auth.authenticated) {
        const err = $('#login-error');
        err.hidden = true;
        err.textContent = '';
        showLogin(true);
        return;
    }
    showLogin(false);
    wireShell();
    setTab(current);
}

$('#login-form').onsubmit = async (event) => {
    event.preventDefault();
    const button = $('#login-form button[type="submit"]');
    const err = $('#login-error');
    err.hidden = true;
    err.textContent = '';
    button.disabled = true;
    try {
        const res = await send('/auth/login', 'POST', { password: $('#login-password').value });
        csrf = res.csrf_token || '';
        $('#login-password').value = '';
        await boot();
    } catch (e) {
        err.textContent = e.status === 401 ? 'That password is not correct.' : (e.message || 'Sign in failed.');
        err.hidden = false;
        $('#login-password').focus();
    } finally {
        button.disabled = false;
    }
};

boot().catch((e) => {
    showLogin(true);
    const err = $('#login-error');
    err.textContent = e.message || String(e);
    err.hidden = false;
});

})();
