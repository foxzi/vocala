// Meetings by link (ADR-0002 §7): create one, copy its link, and — for its
// organizer — close it to newcomers, issue a new link, send someone out or
// end it.

// Meeting channels this user sees, by channel id: from the group list.
const meetingChannels = new Map();
// The latest participants of each call, for the meeting panel.
const callParticipants = new Map();

function rememberCallParticipants(channelID, users) {
    callParticipants.set(channelID, users || []);
    const panel = document.getElementById('meeting-panel');
    if (panel && Number(panel.dataset.channel) === channelID) renderMeetingPeople(panel, channelID);
}

function rememberMeetings(groups) {
    meetingChannels.clear();
    for (const g of groups) {
        if (g.MeetingToken) meetingChannels.set(g.ID, g);
    }
}

function meetingLink(path) {
    return `${location.origin}${path}`;
}

async function createMeeting() {
    const title = await promptModal('New meeting', 'Title (optional)', '');
    if (title === null) return;
    const form = new FormData();
    form.append('title', title);
    form.append('csrf_token', getCSRFToken());
    try {
        const res = await fetch('/api/meetings', { method: 'POST', body: form, credentials: 'same-origin' });
        if (!res.ok) throw new Error(await res.text() || `HTTP ${res.status}`);
        const m = await res.json();
        if (typeof loadGroupList === 'function') await loadGroupList();
        joinChannel(m.channel_id, m.title, { forceHuddle: true });
        openMeetingPanel(m.channel_id);
    } catch (err) {
        console.error('Failed to create meeting:', err);
        alertModal(`Could not create the meeting: ${err.message}`);
    }
}

function meetingButtonHTML(channelID) {
    if (!meetingChannels.has(Number(channelID))) return '';
    return `<button onclick="openMeetingPanel(${Number(channelID)})" title="Meeting link and controls"
        class="px-3 py-1.5 bg-vc-accent/20 hover:bg-vc-accent/30 text-vc-accent text-xs md:text-sm rounded-lg transition flex-shrink-0">
        Meeting
    </button>`;
}

async function openMeetingPanel(channelID) {
    document.getElementById('meeting-panel')?.remove();
    let m;
    try {
        const res = await fetch(`/api/meetings/info?channel_id=${encodeURIComponent(channelID)}`, { credentials: 'same-origin' });
        if (!res.ok) throw new Error(`HTTP ${res.status}`);
        m = await res.json();
    } catch (err) {
        console.error('Failed to load meeting:', err);
        return;
    }
    const panel = document.createElement('div');
    panel.id = 'meeting-panel';
    panel.dataset.channel = String(channelID);
    panel.className = 'fixed inset-0 z-50 flex items-center justify-center bg-black/60 px-4';
    const close = () => { document.removeEventListener('keydown', onKey); panel.remove(); };
    const onKey = (e) => { if (e.key === 'Escape') close(); };
    panel.addEventListener('click', (e) => { if (e.target === panel) close(); });
    document.addEventListener('keydown', onKey);
    document.body.appendChild(panel);
    renderMeetingPanel(panel, m, close);
}

function renderMeetingPanel(panel, m, close) {
    const expires = new Date(m.expires_at * 1000).toLocaleString();
    const button = (act, label, cls) =>
        `<button data-act="${act}" class="px-3 py-1.5 rounded-lg text-sm border border-vc-border ${cls || 'bg-vc-channel hover:bg-vc-hover text-vc-text'}">${label}</button>`;
    panel.innerHTML = `
        <div class="bg-vc-sidebar border border-vc-border rounded-xl shadow-xl w-full max-w-lg p-5 space-y-4">
            <div class="flex items-start gap-3">
                <div class="flex-1 min-w-0">
                    <h3 class="font-semibold text-vc-text break-words"></h3>
                    <div class="text-xs text-vc-muted">Link works until ${escapeHTML(expires)}${m.locked ? ' · closed to new participants' : ''}</div>
                </div>
                <button data-act="close" class="text-vc-muted hover:text-vc-text" title="Close">✕</button>
            </div>
            <div class="flex gap-2">
                <input readonly class="flex-1 min-w-0 px-3 py-2 bg-vc-bg border border-vc-border rounded-lg text-xs font-mono" value="${escapeHTML(meetingLink(m.url))}">
                ${button('copy', 'Copy link', 'bg-vc-accent hover:bg-vc-accent/80 text-white border-transparent')}
            </div>
            <p class="text-xs text-vc-muted">Colleagues join under their own name; anyone else as a guest with the name they give.</p>
            ${m.can_manage ? `
            <div class="flex flex-wrap gap-2">
                ${m.locked ? button('unlock', 'Open to new participants') : button('lock', 'Close to new participants')}
                ${button('rotate', 'New link')}
                ${button('end', 'End meeting', 'bg-vc-red/20 hover:bg-vc-red/30 text-vc-red border-vc-red/30')}
            </div>
            <div>
                <div class="text-xs font-semibold uppercase tracking-wide text-vc-muted mb-1">In the call</div>
                <div data-people class="space-y-1 text-sm"></div>
            </div>` : ''}
        </div>`;
    panel.querySelector('h3').textContent = m.title;
    panel.querySelector('[data-act="close"]').addEventListener('click', close);
    panel.querySelector('[data-act="copy"]').addEventListener('click', (e) => {
        navigator.clipboard.writeText(meetingLink(m.url)).then(() => { e.target.textContent = 'Copied'; });
    });
    for (const act of ['lock', 'unlock', 'rotate', 'end']) {
        panel.querySelector(`[data-act="${act}"]`)?.addEventListener('click', () => manageMeeting(panel, m.channel_id, act, close));
    }
    if (m.can_manage) renderMeetingPeople(panel, m.channel_id);
}

function renderMeetingPeople(panel, channelID) {
    const box = panel.querySelector('[data-people]');
    if (!box) return;
    const users = (callParticipants.get(channelID) || []).filter(u => u.ID !== Number(window.VOCALA_USER_ID));
    box.innerHTML = users.length ? '' : '<div class="text-xs text-vc-muted">Nobody else yet.</div>';
    for (const u of users) {
        const row = document.createElement('div');
        row.className = 'flex items-center gap-2';
        row.innerHTML = `<span class="flex-1 truncate"></span>
            <button class="px-2 py-0.5 text-xs rounded bg-vc-red/20 text-vc-red hover:bg-vc-red/30">Remove</button>`;
        row.querySelector('span').textContent = u.Username;
        row.querySelector('button').addEventListener('click', async () => {
            const ok = await confirmModal(`Remove ${u.Username} from the meeting?`, { okText: 'Remove', danger: true });
            if (ok) manageMeeting(panel, channelID, 'kick', null, u.ID);
        });
        box.appendChild(row);
    }
}

async function manageMeeting(panel, channelID, action, close, userID) {
    if (action === 'end') {
        const ok = await confirmModal('End the meeting for everyone? The link stops working.', { okText: 'End meeting', danger: true });
        if (!ok) return;
    }
    if (action === 'rotate') {
        const ok = await confirmModal('Make a new link? The current one stops letting people in.', { okText: 'New link' });
        if (!ok) return;
    }
    const form = new FormData();
    form.append('channel_id', channelID);
    form.append('action', action);
    if (userID) form.append('user_id', userID);
    form.append('csrf_token', getCSRFToken());
    try {
        const res = await fetch('/api/meetings/manage', { method: 'POST', body: form, credentials: 'same-origin' });
        if (!res.ok) throw new Error(await res.text() || `HTTP ${res.status}`);
        if (action === 'end') {
            close?.();
            if (typeof loadGroupList === 'function') loadGroupList();
            return;
        }
        if (res.status !== 204) renderMeetingPanel(panel, await res.json(), () => panel.remove());
    } catch (err) {
        console.error('Meeting action failed:', err);
        alertModal(`Could not ${action}: ${err.message}`);
    }
}

// promptModal asks for one line of text; null when cancelled.
function promptModal(title, placeholder, value) {
    return new Promise(resolve => {
        const modal = document.createElement('div');
        modal.className = 'fixed inset-0 z-[60] flex items-center justify-center bg-black/60 px-4';
        modal.innerHTML = `
            <form class="bg-vc-sidebar border border-vc-border rounded-xl shadow-xl p-5 w-full max-w-sm space-y-4">
                <div class="font-semibold text-vc-text"></div>
                <input maxlength="80" class="w-full px-3 py-2 bg-vc-bg border border-vc-border rounded-lg text-sm text-vc-text focus:outline-none focus:border-vc-accent">
                <div class="flex justify-end gap-2">
                    <button type="button" data-act="cancel" class="px-3 py-1.5 rounded-lg bg-vc-channel hover:bg-vc-hover text-vc-text text-sm">Cancel</button>
                    <button type="submit" class="px-3 py-1.5 rounded-lg bg-vc-accent hover:bg-vc-accent/80 text-white text-sm font-medium">Create</button>
                </div>
            </form>`;
        modal.querySelector('.font-semibold').textContent = title;
        const input = modal.querySelector('input');
        input.placeholder = placeholder;
        input.value = value || '';
        const done = (v) => { modal.remove(); resolve(v); };
        modal.querySelector('form').addEventListener('submit', (e) => { e.preventDefault(); done(input.value.trim()); });
        modal.querySelector('[data-act="cancel"]').addEventListener('click', () => done(null));
        modal.addEventListener('keydown', (e) => { if (e.key === 'Escape') done(null); });
        modal.addEventListener('click', (e) => { if (e.target === modal) done(null); });
        document.body.appendChild(modal);
        input.focus();
    });
}

function alertModal(message) {
    return confirmModal(message, { okText: 'OK', cancelText: 'Close' });
}
