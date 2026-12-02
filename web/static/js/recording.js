// Call recording UI: the record button, the "being recorded" indicator that
// every participant sees, and the list of a channel's recordings.
// See docs/adr/0001-recording-and-transcription.md.

let recordingState = { active: false };
let recordingTicker = null;
// Whether this user may start/stop recording in the current call: the
// server's recording policy, sent on joining (ADR-0002 §1). Hidden until
// it arrives.
let recordingCanRecord = false;

function recordingEnabled() {
    return !!window.VOCALA_RECORDING;
}

function recordingKeptFor() {
    const days = Number(window.VOCALA_AUDIO_DAYS) || 0;
    return days > 0 ? `. The audio is kept for ${days} days, the transcript longer` : '';
}

function handleRecordingPolicy(msg) {
    if (msg.channel_id !== activeCallChannelID && msg.channel_id !== currentChannelID) return;
    recordingCanRecord = !!msg.can_record;
    renderRecordingState();
}

function handleRecordingError(msg) {
    if (msg.error === 'recording_forbidden' || msg.error === 'recording_disabled') {
        showRecordingNotice(msg.text || 'You cannot record this call');
    }
}

function recordButtonHTML() {
    if (!recordingEnabled()) return '';
    return `<button onclick="toggleRecording()" id="record-btn" title="Start recording"
        class="flex items-center justify-center w-10 h-10 rounded-full bg-vc-channel hover:bg-vc-hover text-vc-text transition">
        <svg class="w-5 h-5" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2">
            <circle cx="12" cy="12" r="9"/>
            <circle id="record-btn-dot" cx="12" cy="12" r="4" fill="currentColor" stroke="none"/>
        </svg>
    </button>`;
}

function recordingIndicatorHTML() {
    if (!recordingEnabled()) return '';
    return `<div id="rec-indicator" class="hidden items-center gap-1.5 ml-1 px-2 py-0.5 rounded-full bg-vc-red/15 text-vc-red text-xs font-medium flex-shrink-0">
        <span class="w-2 h-2 rounded-full bg-vc-red animate-pulse"></span>
        <span>REC</span>
        <span id="rec-elapsed" class="tabular-nums">0:00</span>
    </div>`;
}

function recordingsButtonHTML(channelID) {
    if (!recordingEnabled() || window.VOCALA_GUEST_CHANNEL) return '';
    return `<button onclick="openRecordings(${Number(channelID)})" title="Recordings of this channel"
        class="px-3 py-1.5 bg-vc-channel hover:bg-vc-hover text-vc-muted hover:text-vc-text text-xs md:text-sm rounded-lg transition flex-shrink-0 border border-vc-border">
        Recordings
    </button>`;
}

async function toggleRecording() {
    if (recordingState.active) {
        const ok = await confirmModal('Stop recording for everyone in the call?', { okText: 'Stop recording', danger: true });
        if (ok) sendWS({ type: 'recording_stop' });
        return;
    }
    const ok = await confirmModal(
        `Start recording this call?\nEveryone in the call will see that it is being recorded. The recording is available to the channel members and to everyone in the call${recordingKeptFor()}.`,
        { okText: 'Start recording' });
    if (ok) sendWS({ type: 'recording_start' });
}

// Recordings this client saw stop; ids only grow, so a set is enough.
const stoppedRecordings = new Set();

// The server sends recording_state when a recording starts or stops, and
// to every participant who joins the call.
function handleRecordingState(msg) {
    if (msg.channel_id !== activeCallChannelID) return;
    // The "started" of a recording can arrive after its own "stopped".
    if (msg.active && stoppedRecordings.has(msg.recording_id)) return;
    if (!msg.active && msg.recording_id) stoppedRecordings.add(msg.recording_id);
    // A "stopped" of an earlier recording can arrive after the next one
    // started; it must not hide the indicator of the running one.
    if (!msg.active && msg.recording_id && recordingState.active &&
        msg.recording_id !== recordingState.recording_id) return;
    const wasActive = recordingState.active;
    recordingState = msg;
    renderRecordingState();
    if (msg.active && !wasActive) {
        showRecordingNotice(`This call is being recorded (started by ${msg.started_by})`);
    } else if (!msg.active && wasActive) {
        showRecordingNotice('Recording stopped. It is available in Recordings.');
    }
}

// Runs fn (a WebRTC teardown that is not leaving the call) without losing
// the recording indicator: the server only resends the state on join.
function preservingRecordingState(fn) {
    const saved = recordingState;
    try {
        fn();
    } finally {
        recordingState = saved;
        renderRecordingState();
    }
}

// Called when the client leaves the call.
function resetRecordingState() {
    recordingState = { active: false };
    renderRecordingState();
    const notice = document.getElementById('recording-notice');
    if (notice) notice.remove();
}

function renderRecordingState() {
    const active = !!recordingState.active;
    const indicator = document.getElementById('rec-indicator');
    if (indicator) {
        indicator.classList.toggle('hidden', !active);
        indicator.classList.toggle('flex', active);
        indicator.title = active ? `Recording started by ${recordingState.started_by}` : '';
    }
    const btn = document.getElementById('record-btn');
    if (btn) {
        btn.classList.toggle('hidden', !recordingCanRecord);
        btn.classList.toggle('flex', recordingCanRecord);
        btn.title = active ? 'Stop recording' : 'Start recording';
        btn.classList.toggle('bg-vc-red/20', active);
        btn.classList.toggle('text-vc-red', active);
        btn.classList.toggle('bg-vc-channel', !active);
        btn.classList.toggle('text-vc-text', !active);
    }
    clearInterval(recordingTicker);
    recordingTicker = null;
    if (active) {
        updateRecordingElapsed();
        recordingTicker = setInterval(updateRecordingElapsed, 1000);
    }
}

function updateRecordingElapsed() {
    const el = document.getElementById('rec-elapsed');
    if (el && recordingState.started_at) {
        el.textContent = formatRecordingDuration(Date.now() - recordingState.started_at);
    }
}

function showRecordingNotice(text) {
    const old = document.getElementById('recording-notice');
    if (old) old.remove();
    const notice = document.createElement('div');
    notice.id = 'recording-notice';
    notice.className = 'fixed top-2 left-1/2 -translate-x-1/2 z-50 flex items-center gap-2 px-4 py-2 rounded-lg bg-vc-sidebar border border-vc-red/50 text-vc-text shadow-lg text-sm max-w-[calc(100vw-2rem)]';
    notice.innerHTML = `<span class="w-2 h-2 rounded-full bg-vc-red flex-shrink-0"></span><span></span>`;
    notice.lastChild.textContent = text;
    document.body.appendChild(notice);
    setTimeout(() => notice.remove(), 6000);
}

function formatRecordingDuration(ms) {
    const total = Math.max(0, Math.floor(ms / 1000));
    const h = Math.floor(total / 3600);
    const m = Math.floor((total % 3600) / 60);
    const s = String(total % 60).padStart(2, '0');
    return h > 0 ? `${h}:${String(m).padStart(2, '0')}:${s}` : `${m}:${s}`;
}

// --- Recordings list ---

async function refreshRecordings(body) {
    if (!document.body.contains(body)) return; // modal closed
    const query = body.dataset.query;
    try {
        const res = await fetch(`/api/recordings?${query}`, { credentials: 'same-origin' });
        if (!res.ok) return;
        const recordings = await res.json();
        // Not a list the user switched away from (Mine / All) meanwhile.
        if (body.dataset.query === query) renderRecordingsList(body, recordings);
    } catch (_) {}
}

// My recordings: the ones the user took part in, in any channel, also
// after a group call's channel is gone.
function openMyRecordings() {
    openRecordings(null);
}

// openRecordings shows a channel's recordings, or with a null channel the
// user's own.
async function openRecordings(channelID) {
    const mine = channelID === null;
    const existing = document.getElementById('recordings-modal');
    if (existing) existing.remove();

    const modal = document.createElement('div');
    modal.id = 'recordings-modal';
    modal.className = 'fixed inset-0 z-50 flex items-center justify-center bg-black/60 px-4';
    modal.innerHTML = `
        <div class="bg-vc-sidebar border border-vc-border rounded-xl shadow-xl w-full max-w-2xl max-h-[85vh] flex flex-col">
            <div class="px-5 py-3 border-b border-vc-border flex items-center">
                <h3 class="font-semibold text-vc-text">${mine ? 'My recordings' : 'Recordings'}</h3>
                ${mine && window.VOCALA_IS_ADMIN ? `<div class="ml-3 flex text-xs rounded-lg border border-vc-border overflow-hidden">
                    <button data-scope="mine=1" class="px-2 py-1 bg-vc-hover text-vc-text">Mine</button>
                    <button data-scope="all=1" class="px-2 py-1 text-vc-muted hover:text-vc-text" title="Every recording on the server (admin)">All</button>
                </div>` : ''}
                <button data-act="close" class="ml-auto text-vc-muted hover:text-vc-text transition" title="Close">
                    <svg class="w-5 h-5" fill="none" stroke="currentColor" viewBox="0 0 24 24"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M6 18L18 6M6 6l12 12"/></svg>
                </button>
            </div>
            <div id="recordings-body" class="overflow-y-auto p-4 space-y-3 text-sm text-vc-muted">Loading…</div>
        </div>
    `;
    const close = () => {
        document.removeEventListener('keydown', onKey);
        modal.remove();
    };
    const onKey = (e) => { if (e.key === 'Escape') close(); };
    modal.querySelector('[data-act="close"]').addEventListener('click', close);
    modal.addEventListener('click', (e) => { if (e.target === modal) close(); });
    document.addEventListener('keydown', onKey);
    document.body.appendChild(modal);

    const body = modal.querySelector('#recordings-body');
    body.dataset.query = mine ? 'mine=1' : `channel_id=${encodeURIComponent(channelID)}`;
    body.dataset.mine = mine ? '1' : '';
    // Admins switch My recordings to every recording on the server.
    modal.querySelectorAll('[data-scope]').forEach(btn => btn.addEventListener('click', () => {
        modal.querySelectorAll('[data-scope]').forEach(b => {
            const on = b === btn;
            b.classList.toggle('bg-vc-hover', on);
            b.classList.toggle('text-vc-text', on);
            b.classList.toggle('text-vc-muted', !on);
        });
        modal.querySelector('h3').textContent = btn.dataset.scope === 'all=1' ? 'All recordings' : 'My recordings';
        body.dataset.query = btn.dataset.scope;
        body.textContent = 'Loading…';
        refreshRecordings(body);
    }));
    const query = body.dataset.query;
    try {
        const res = await fetch(`/api/recordings?${query}`, { credentials: 'same-origin' });
        if (!res.ok) throw new Error(`HTTP ${res.status}`);
        const recordings = await res.json();
        if (body.dataset.query === query) renderRecordingsList(body, recordings);
    } catch (err) {
        console.error('Failed to load recordings:', err);
        if (body.dataset.query === query) body.textContent = 'Failed to load recordings.';
    }
}

// While a transcript is being made, the open list refreshes itself.
let recordingsPoll = null;

function renderRecordingsList(body, recordings) {
    clearTimeout(recordingsPoll);
    if (recordings.some(r => r.transcript_status === 'pending' || r.transcript_status === 'running')) {
        recordingsPoll = setTimeout(() => refreshRecordings(body), 10000);
    }
    const mine = !!body.dataset.mine;
    if (!recordings.length) {
        body.textContent = body.dataset.query === 'all=1'
            ? 'No recordings on this server.'
            : mine
            ? 'No recordings with you yet. Recordings you started or spoke in appear here.'
            : 'No recordings yet. Start one with the record button in a call.';
        return;
    }
    body.innerHTML = '';
    for (const rec of recordings) {
        body.appendChild(renderRecording(rec, mine));
    }
}

// recordingChannelLabel names where a recording was made, for My recordings.
function recordingChannelLabel(rec) {
    const gone = rec.channel_deleted ? ' (removed)' : '';
    switch (rec.channel_kind) {
        case 'public':
        case 'private': return rec.channel_name ? `#${rec.channel_name}${gone}` : `Removed channel`;
        case 'dm': return 'Direct call';
        case 'meeting': return `Meeting: ${rec.channel_name || 'untitled'}`;
        case 'group': return 'Group call';
        default: return 'Removed channel';
    }
}

const incompleteReasons = {
    dropped_packets: 'some audio was lost on a busy server',
    disk_errors: 'some audio could not be written',
    transcript_skipped: 'a track could not be transcribed',
};

function canDeleteRecording(rec) {
    return !!window.VOCALA_IS_ADMIN || (rec.started_by_id > 0 && rec.started_by_id === Number(window.VOCALA_USER_ID));
}

async function deleteRecording(rec, card) {
    const ok = await confirmModal('Delete this recording with its audio and transcript? This cannot be undone.', { okText: 'Delete', danger: true });
    if (!ok) return;
    const form = new FormData();
    form.append('recording_id', rec.id);
    form.append('csrf_token', getCSRFToken());
    try {
        const res = await fetch('/api/recordings/delete', { method: 'POST', body: form, credentials: 'same-origin' });
        if (!res.ok) throw new Error(await res.text() || `HTTP ${res.status}`);
        card.remove();
    } catch (err) {
        console.error('Failed to delete recording:', err);
        showRecordingNotice(`Could not delete: ${err.message}`);
    }
}

function renderRecording(rec, showChannel) {
    const card = document.createElement('div');
    card.className = 'border border-vc-border rounded-lg p-3 bg-vc-bg/40';

    const started = new Date(rec.started_at);
    const duration = rec.ended_at ? formatRecordingDuration(rec.ended_at - rec.started_at) : '';
    let statusBadge = {
        recording: '<span class="px-1.5 py-0.5 rounded bg-vc-red/20 text-vc-red text-[11px]">recording…</span>',
        failed: '<span class="px-1.5 py-0.5 rounded bg-vc-yellow/20 text-vc-yellow text-[11px]" title="Some audio could not be saved">partly saved</span>',
    }[rec.status] || '';
    if (!statusBadge && rec.incomplete && rec.incomplete.length) {
        const why = rec.incomplete.map(r => incompleteReasons[r] || r).join('; ');
        statusBadge = `<span class="px-1.5 py-0.5 rounded bg-vc-yellow/20 text-vc-yellow text-[11px]" title="${escapeHTML(why)}">partly recorded</span>`;
    }
    const starter = rec.started_by_id > 0 ? `started by ${escapeHTML(rec.started_by)}` : 'recorded automatically';

    card.innerHTML = `
        <div class="flex flex-wrap items-baseline gap-x-2 gap-y-1">
            ${showChannel ? `<span class="font-medium text-vc-text">${escapeHTML(recordingChannelLabel(rec))}</span>` : ''}
            <span class="${showChannel ? '' : 'font-medium text-vc-text'}">${escapeHTML(started.toLocaleString())}</span>
            ${duration ? `<span class="text-xs">${duration}</span>` : ''}
            ${statusBadge}
            <span class="text-xs ml-auto">${starter}</span>
            ${rec.status !== 'recording' && canDeleteRecording(rec) ? '<button data-act="delete" class="text-xs text-vc-red hover:underline" title="Delete the recording">Delete</button>' : ''}
        </div>
        <div class="mt-2 space-y-2" data-segments></div>
    `;
    card.querySelector('[data-act="delete"]')?.addEventListener('click', () => deleteRecording(rec, card));
    const list = card.querySelector('[data-segments]');
    const withAudio = rec.segments.filter(s => !s.audio_deleted);
    if (rec.status === 'recording') {
        list.innerHTML = '<div class="text-xs">The call is still being recorded.</div>';
    } else if (!rec.segments.length) {
        list.innerHTML = '<div class="text-xs">No audio was captured.</div>';
    } else if (rec.audio_deleted || (!withAudio.length && rec.mix_status !== 'ready')) {
        list.innerHTML = `<div class="text-xs">The audio was kept for ${Number(window.VOCALA_AUDIO_DAYS) || 'a few'} days and is gone; the transcript stays.</div>`;
    }
    if (rec.status !== 'recording') {
        if (rec.mix_status === 'ready') {
            list.appendChild(renderMix(rec));
        }
        // Once mixed, single voices are for admins only (the server agrees).
        if (rec.mix_status !== 'ready' || window.VOCALA_IS_ADMIN) {
            for (const seg of withAudio) {
                list.appendChild(renderSegment(rec, seg));
            }
        }
        // A partly saved recording is transcribed once the rest is stored;
        // a transcript is made from the tracks, so not once they are gone.
        if (window.VOCALA_TRANSCRIPTION && rec.segments.length && rec.status === 'ready'
            && (withAudio.length || rec.transcript_status === 'ready' || rec.transcript_status === 'pending' || rec.transcript_status === 'running')) {
            card.appendChild(renderTranscriptBlock(rec));
        }
    }
    return card;
}

function audioLinks(src) {
    return window.VOCALA_IS_ADMIN
        ? `<a href="${src}&download=1" class="text-xs text-vc-accent hover:underline flex-shrink-0">Download</a>`
        : '';
}

function renderMix(rec) {
    const src = `/api/recordings/audio?recording_id=${rec.id}&mix=1`;
    const row = document.createElement('div');
    row.className = 'flex flex-col sm:flex-row sm:items-center gap-1 sm:gap-3';
    row.innerHTML = `
        <div class="sm:w-40 flex-shrink-0 text-vc-text">Whole call</div>
        <audio controls preload="none" class="w-full h-9 min-w-0" src="${src}"></audio>
        ${audioLinks(src)}
    `;
    return row;
}

// --- Transcript ---

function renderTranscriptBlock(rec) {
    const block = document.createElement('div');
    block.className = 'mt-3 pt-2 border-t border-vc-border text-xs flex flex-wrap items-center gap-2';
    const status = rec.transcript_status;
    const button = (label, act) =>
        `<button data-act="${act}" class="px-2 py-1 rounded border border-vc-border hover:bg-vc-hover text-vc-text transition">${label}</button>`;
    if (status === 'pending' || status === 'running') {
        block.innerHTML = `<span class="flex items-center gap-1.5"><span class="w-2 h-2 rounded-full bg-vc-yellow animate-pulse"></span>Transcribing…</span>`;
    } else if (status === 'ready') {
        block.innerHTML = `<span>Transcript</span>${button('Show', 'show')}
            <a href="/api/recordings/transcript?recording_id=${rec.id}&download=1" class="text-vc-accent hover:underline">Download .md</a>
            <pre data-text class="hidden w-full mt-2 p-2 rounded bg-vc-bg border border-vc-border whitespace-pre-wrap font-sans text-sm text-vc-text max-h-80 overflow-y-auto"></pre>`;
    } else {
        const failed = status === 'failed';
        block.innerHTML = `${failed ? '<span class="text-vc-yellow">Transcription failed.</span>' : '<span>No transcript.</span>'}
            ${button(failed ? 'Try again' : 'Transcribe', 'transcribe')}`;
    }
    block.querySelector('[data-act="show"]')?.addEventListener('click', (e) => toggleTranscript(rec, block, e.target));
    block.querySelector('[data-act="transcribe"]')?.addEventListener('click', () => queueTranscript(rec, block));
    return block;
}

async function toggleTranscript(rec, block, btn) {
    const pre = block.querySelector('[data-text]');
    if (!pre.classList.contains('hidden')) {
        pre.classList.add('hidden');
        btn.textContent = 'Show';
        return;
    }
    if (!pre.dataset.loaded) {
        pre.textContent = 'Loading…';
        pre.classList.remove('hidden');
        try {
            const res = await fetch(`/api/recordings/transcript?recording_id=${rec.id}`, { credentials: 'same-origin' });
            if (!res.ok) throw new Error(`HTTP ${res.status}`);
            pre.textContent = await res.text();
            pre.dataset.loaded = '1';
        } catch (err) {
            console.error('Failed to load transcript:', err);
            pre.textContent = 'Failed to load the transcript.';
            return;
        }
    }
    pre.classList.remove('hidden');
    btn.textContent = 'Hide';
}

async function queueTranscript(rec, block) {
    const form = new FormData();
    form.append('recording_id', rec.id);
    form.append('csrf_token', getCSRFToken());
    try {
        const res = await fetch('/api/recordings/transcribe', { method: 'POST', body: form, credentials: 'same-origin' });
        if (!res.ok && res.status !== 409) throw new Error(`HTTP ${res.status}`);
        const body = document.getElementById('recordings-body');
        if (body) refreshRecordings(body);
    } catch (err) {
        console.error('Failed to queue transcription:', err);
        block.querySelector('button').textContent = 'Failed, try again';
    }
}

function renderSegment(rec, seg) {
    const src = `/api/recordings/audio?recording_id=${rec.id}&segment_id=${seg.id}`;
    const row = document.createElement('div');
    row.className = 'flex flex-col sm:flex-row sm:items-center gap-1 sm:gap-3';
    row.innerHTML = `
        <div class="sm:w-40 flex-shrink-0 min-w-0">
            <div class="text-vc-text truncate">${escapeHTML(seg.name)}</div>
            <div class="text-[11px]">from ${formatRecordingDuration(seg.started_at - rec.started_at)} · ${formatRecordingDuration(seg.duration_ms)}</div>
        </div>
        <audio controls preload="none" class="w-full h-9 min-w-0" src="${src}"></audio>
        ${audioLinks(src)}
    `;
    return row;
}
