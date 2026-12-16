// Preview page: waveforms, the A/B player and unlock.
(function () {
    const root = document.getElementById('preview');
    if (!root) return;
    const fileId = encodeURIComponent(root.dataset.fileId);

    setupUnlock();
    if (document.getElementById('player')) setupPlayer();

    function setupUnlock() {
        const button = document.getElementById('unlock-button');
        if (!button) return;
        const errorText = document.getElementById('unlock-error');
        const buyLink = document.getElementById('buy-credits');

        button.addEventListener('click', async function () {
            button.disabled = true;
            errorText.classList.add('hidden');
            try {
                const response = await fetch('/api/preview/' + encodeURIComponent(root.dataset.jobId) + '/unlock', { method: 'POST' });
                const data = await response.json().catch(() => ({}));
                if (response.ok && data.results_url) {
                    // Start the download here (it is served as an attachment, so the
                    // page stays) and keep the player for another listen.
                    window.location.href = '/download/' + fileId;
                    document.getElementById('locked-section').classList.add('hidden');
                    document.getElementById('unlocked-text').textContent =
                        'Unlocked. Your download has started. It stays available from your dashboard for 30 days.';
                    document.getElementById('unlocked-section').classList.remove('hidden');
                    return;
                }
                if (response.status === 402 && data.buy_credits_url) {
                    buyLink.href = data.buy_credits_url;
                    buyLink.classList.remove('hidden');
                }
                errorText.textContent = data.error || 'Unlock failed. Please try again.';
                errorText.classList.remove('hidden');
            } catch (e) {
                errorText.textContent = 'Unlock failed. Please try again.';
                errorText.classList.remove('hidden');
            }
            button.disabled = false;
        });
    }

    function setupPlayer() {
        const playButton = document.getElementById('play-button');
        const beforeButton = document.getElementById('ab-before');
        const afterButton = document.getElementById('ab-after');
        const timeText = document.getElementById('play-time');
        const errorText = document.getElementById('player-error');
        const waves = [
            { canvas: document.getElementById('wave-original'), key: 'original' },
            { canvas: document.getElementById('wave-processed'), key: 'processed' },
        ];
        const playheads = document.querySelectorAll('#player .playhead');

        const css = getComputedStyle(document.documentElement);
        const color = (name, fallback) => css.getPropertyValue(name).trim() || fallback;
        const colors = {
            window: color('--color-surface-container-highest', '#353532'),
            inside: color('--color-arctic', '#4A8AC7'),
            outside: color('--color-surface-bright', '#3A3937'),
        };

        let peaks = null;
        let ctx = null;
        let buffers = null;     // { original, processed }
        let gains = null;       // { original, processed }
        let sources = [];
        let playing = false;
        let startedAt = 0;      // ctx.currentTime when playback (re)started
        let startOffset = 0;    // clip position at startedAt, in seconds
        let clipLength = 0;
        let listenTo = 'processed';

        load();

        async function load() {
            try {
                const peaksResponse = await fetch('/api/preview/' + fileId + '/peaks');
                if (!peaksResponse.ok) throw new Error('peaks ' + peaksResponse.status);
                peaks = await peaksResponse.json();
                draw();
                window.addEventListener('resize', draw);

                const AudioCtx = window.AudioContext || window.webkitAudioContext;
                ctx = new AudioCtx();
                const [original, processed] = await Promise.all(['original', 'processed'].map(async (which) => {
                    const response = await fetch('/api/preview/' + fileId + '/clip/' + which);
                    if (!response.ok) throw new Error(which + ' clip ' + response.status);
                    return ctx.decodeAudioData(await response.arrayBuffer());
                }));
                buffers = { original, processed };
                clipLength = Math.min(original.duration, processed.duration);

                gains = {};
                for (const which of ['original', 'processed']) {
                    gains[which] = ctx.createGain();
                    gains[which].gain.value = which === listenTo ? 1 : 0;
                    gains[which].connect(ctx.destination);
                }

                playButton.disabled = false;
                playButton.textContent = 'Play';
                setListen(listenTo);
                updatePosition();
            } catch (e) {
                console.error('preview player:', e);
                playButton.textContent = 'Unavailable';
                errorText.textContent = 'The preview could not be loaded. Reload the page to try again.';
                errorText.classList.remove('hidden');
            }
        }

        function draw() {
            for (const wave of waves) {
                const canvas = wave.canvas;
                const ratio = window.devicePixelRatio || 1;
                const width = canvas.clientWidth;
                const height = canvas.clientHeight;
                canvas.width = Math.round(width * ratio);
                canvas.height = Math.round(height * ratio);
                const g = canvas.getContext('2d');
                g.setTransform(ratio, 0, 0, ratio, 0, 0);
                g.clearRect(0, 0, width, height);

                const winStart = peaks.window.start / peaks.duration * width;
                const winEnd = peaks.window.end / peaks.duration * width;
                g.fillStyle = colors.window;
                g.fillRect(winStart, 0, winEnd - winStart, height);

                const data = peaks[wave.key];
                const mid = height / 2;
                const step = width / data.length;
                for (let i = 0; i < data.length; i++) {
                    const x = i * step;
                    const top = mid - data[i][1] * mid;
                    const bottom = mid - data[i][0] * mid;
                    g.fillStyle = (x >= winStart && x < winEnd) ? colors.inside : colors.outside;
                    g.fillRect(x, top, Math.max(step, 1), Math.max(bottom - top, 1));
                }
            }
        }

        function position() {
            if (!playing) return startOffset;
            return Math.min(startOffset + ctx.currentTime - startedAt, clipLength);
        }

        function play(offset) {
            stopSources();
            const when = ctx.currentTime + 0.05;
            for (const which of ['original', 'processed']) {
                const source = ctx.createBufferSource();
                source.buffer = buffers[which];
                source.connect(gains[which]);
                source.start(when, offset, clipLength - offset);
                sources.push(source);
            }
            // One source ending means the clip is over: both share start and length.
            sources[0].onended = function () {
                if (sources[0] !== this) return;
                playing = false;
                startOffset = 0;
                sources = [];
                playButton.textContent = 'Play';
                updatePosition();
            };
            startedAt = when;
            startOffset = offset;
            playing = true;
            playButton.textContent = 'Pause';
            requestAnimationFrame(tick);
        }

        function pause() {
            startOffset = position();
            playing = false;
            stopSources();
            playButton.textContent = 'Play';
            updatePosition();
        }

        function stopSources() {
            for (const source of sources) {
                source.onended = null;
                try { source.stop(); } catch (e) { /* not started yet */ }
            }
            sources = [];
        }

        async function togglePlay() {
            if (!buffers) return;
            if (ctx.state === 'suspended') await ctx.resume();
            if (playing) pause();
            else play(startOffset >= clipLength ? 0 : startOffset);
        }

        function setListen(which) {
            listenTo = which;
            if (gains) {
                // A short ramp avoids a click; both sources keep running, so the switch keeps its place.
                const now = ctx.currentTime;
                gains.original.gain.setTargetAtTime(which === 'original' ? 1 : 0, now, 0.005);
                gains.processed.gain.setTargetAtTime(which === 'processed' ? 1 : 0, now, 0.005);
            }
            beforeButton.setAttribute('aria-pressed', String(which === 'original'));
            afterButton.setAttribute('aria-pressed', String(which === 'processed'));
            beforeButton.className = which === 'original' ? 'btn-sand' : 'btn-ghost';
            afterButton.className = which === 'processed' ? 'btn-sand' : 'btn-ghost';
        }

        function seek(offset) {
            offset = Math.max(0, Math.min(offset, clipLength));
            if (playing) play(offset);
            else {
                startOffset = offset;
                updatePosition();
            }
        }

        function tick() {
            updatePosition();
            if (playing) requestAnimationFrame(tick);
        }

        function updatePosition() {
            const pos = position();
            timeText.textContent = formatTime(pos) + ' / ' + formatTime(clipLength);
            if (!peaks) return;
            const left = (peaks.window.start + pos) / peaks.duration * 100;
            playheads.forEach((p) => {
                p.style.left = 'calc(' + left + '% - 1px)';
                p.style.display = 'block';
            });
        }

        function formatTime(seconds) {
            const s = Math.floor(seconds);
            return Math.floor(s / 60) + ':' + String(s % 60).padStart(2, '0');
        }

        playButton.addEventListener('click', togglePlay);
        beforeButton.addEventListener('click', () => setListen('original'));
        afterButton.addEventListener('click', () => setListen('processed'));

        for (const wave of waves) {
            wave.canvas.addEventListener('click', function (event) {
                if (!buffers) return;
                const rect = wave.canvas.getBoundingClientRect();
                const t = (event.clientX - rect.left) / rect.width * peaks.duration;
                if (t < peaks.window.start || t > peaks.window.end) return;
                seek(t - peaks.window.start);
            });
        }

        document.addEventListener('keydown', function (event) {
            if (event.target.closest('input, textarea, select, [contenteditable]')) return;
            if (event.ctrlKey || event.metaKey || event.altKey) return;
            const key = event.key.toLowerCase();
            if (key === 'a') setListen('original');
            else if (key === 'b') setListen('processed');
            // A focused button already handles space itself.
            else if (key === ' ' && !event.target.closest('button, a')) {
                event.preventDefault();
                togglePlay();
            }
        });
    }
})();
