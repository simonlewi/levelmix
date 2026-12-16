// Preview page: unlock. Waveforms and the A/B player come with the preview UI.
(function () {
    const root = document.getElementById('preview');
    const button = document.getElementById('unlock-button');
    if (!root || !button) return;

    const errorText = document.getElementById('unlock-error');
    const buyLink = document.getElementById('buy-credits');

    button.addEventListener('click', async function () {
        button.disabled = true;
        errorText.classList.add('hidden');
        try {
            const response = await fetch('/api/preview/' + encodeURIComponent(root.dataset.jobId) + '/unlock', { method: 'POST' });
            const data = await response.json().catch(() => ({}));
            if (response.ok && data.results_url) {
                window.location.href = data.results_url;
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
})();
