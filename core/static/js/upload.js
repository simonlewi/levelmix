let selectedFile = null;
let pollInterval = null;
let selectedProcessingMode = 'fast';
let selectedPreset = 'dj';
let noiseReductionEnabled = false;


// Preset display names (keys match dropdown values, values are what shows in completion message)
const presetDisplayNames = {
    'dj': 'DJ Content',
    'streaming': 'Streaming Content',
    'podcast': 'Podcast Content',
    'broadcast': 'Broadcast Content',
    'custom': 'Custom Content'
};

// Preset descriptions (keys match dropdown values)
const presetDescriptions = {
    'dj': 'Loud and punchy, optimized for impact and energy.',
    'streaming': 'Normalized for streaming platforms like Spotify, Youtube and Apple Music.',
    'podcast': 'Clear and consistent levels for spoken word content.',
    'broadcast': 'EBU R128 standard for radio and television broadcast.',
    'custom': 'Set your own target loudness level.'
};

// Progress simulation system
let progressSimulation = {
    currentProgress: 0,
    targetProgress: 0,
    animationId: null,
    lastStatus: '',
    stageStartTime: null,
    estimatedDuration: null
};

// Get user tier from data attributes
const appContainer = document.getElementById('upload_content');
const userTier = parseInt(appContainer?.dataset.userTier || '0');
const isLoggedIn = appContainer?.dataset.isLoggedIn === 'true';
const isPremiumUser = isLoggedIn && (userTier === 2 || userTier === 3);

// Credits (only present when CREDITS_ENABLED)
const creditsEnabled = appContainer?.dataset.creditsEnabled === 'true';
const creditBalance = parseInt(appContainer?.dataset.creditBalance || '0');
const creditAudioRate = parseInt(appContainer?.dataset.creditAudioRate || '1');
const freeSecondsRemaining = parseInt(appContainer?.dataset.freeRemaining || '0');
const previewEnabled = appContainer?.dataset.previewEnabled === 'true';
const UNITS_PER_CREDIT = 180;

// "Try another preset": the server prefilled a file that is already uploaded,
// so the form re-runs it instead of uploading. Cleared when another file is picked.
let rerunFileId = appContainer?.dataset.rerunFileId || '';

// Mirrors the server's billing order: the free/plan quota is used when it applies, credits otherwise.
function wouldUseCredits(file) {
    if (!creditsEnabled) return false;
    // Previews: nothing is charged at upload, and unlock uses credits unless a plan's time covers it.
    if (previewEnabled) return !(isPremiumUser && freeSecondsRemaining > 0);
    if (freeSecondsRemaining <= 0) return true;
    if (isPremiumUser) return false;
    return !file.name.toLowerCase().endsWith('.mp3') || file.size > 300 * 1024 * 1024;
}

function formatCreditCount(units) {
    const n = Math.round(units / UNITS_PER_CREDIT * 10) / 10;
    return n === 1 ? '1 credit' : `${n} credits`;
}

// Seconds as m:ss, or h:mm:ss from one hour: the exact length that is charged.
function formatLength(seconds) {
    const h = Math.floor(seconds / 3600);
    const m = Math.floor(seconds / 60) % 60;
    const s = String(seconds % 60).padStart(2, '0');
    return h > 0 ? `${h}:${String(m).padStart(2, '0')}:${s}` : `${m}:${s}`;
}

// Estimate from the browser's reading of the file; the server measures the exact length after upload.
function showCreditEstimate(file) {
    const el = document.getElementById('credit-estimate');
    if (!el) return;
    el.classList.add('hidden');
    el.textContent = '';
    if (!wouldUseCredits(file)) return;

    const url = URL.createObjectURL(file);
    const probe = new Audio();
    probe.preload = 'metadata';
    probe.onloadedmetadata = () => {
        URL.revokeObjectURL(url);
        if (selectedFile !== file) return;
        const seconds = Math.floor(probe.duration);
        if (!isFinite(seconds) || seconds <= 0) return;
        const units = seconds * creditAudioRate;
        el.textContent = `${previewEnabled ? 'Unlocking will use' : 'This will use'} ${formatCreditCount(units)} (${formatLength(seconds)}).`;
        if (units > creditBalance) {
            el.textContent += ` You have ${formatCreditCount(creditBalance)}. `;
            const link = document.createElement('a');
            link.href = '/pricing#credits';
            link.textContent = 'Buy credits';
            link.className = 'underline';
            link.style.pointerEvents = 'auto';
            el.appendChild(link);
        }
        el.classList.remove('hidden');
    };
    probe.onerror = () => URL.revokeObjectURL(url);
    probe.src = url;
}

// Error carrying a "Buy credits" action (HTTP 402 from the server)
function creditsError(data) {
    const err = new Error(data.error || 'Not enough credits.');
    err.buyCreditsUrl = data.buy_credits_url || '/pricing';
    return err;
}

// File selection handler
function handleFileSelect(input) {
    const file = input.files[0];
    if (file) {
        endRerun();
        selectedFile = file;
        showFileInfo(file);
        document.getElementById('upload-btn').disabled = false;
    }
}

// Show selected file info
function showFileInfo(file) {
    const fileSize = (file.size / (1024 * 1024)).toFixed(2);
    document.getElementById('file-name').textContent = file.name;
    document.getElementById('file-size').textContent = `${fileSize} MB`;

    document.getElementById('drop-content').classList.add('hidden');
    document.getElementById('file-info').classList.remove('hidden');
    showCreditEstimate(file);
}

// Remove selected file
function removeFile() {
    endRerun();
    selectedFile = null;
    document.getElementById('file-input').value = '';
    document.getElementById('upload-btn').disabled = true;

    document.getElementById('drop-content').classList.remove('hidden');
    document.getElementById('file-info').classList.add('hidden');
}

// Show the prefilled file of a re-run as loaded.
function showRerunFile() {
    const data = appContainer.dataset;
    document.getElementById('file-name').textContent = data.rerunFileName;
    const seconds = parseInt(data.rerunDuration || '', 10);
    document.getElementById('file-size').textContent = seconds > 0
        ? `${Math.floor(seconds / 60)}:${String(seconds % 60).padStart(2, '0')} · already uploaded`
        : 'Already uploaded';
    document.getElementById('drop-content').classList.add('hidden');
    document.getElementById('file-info').classList.remove('hidden');
    document.getElementById('file-input').required = false;
    const button = document.getElementById('upload-btn');
    button.textContent = 'Process again';
    button.disabled = false;
}

function endRerun() {
    if (!rerunFileId) return;
    rerunFileId = '';
    document.getElementById('file-input').required = true;
    document.getElementById('upload-btn').innerHTML = 'Upload &amp; process';
}

// Noise reduction toggle
function toggleNoiseReduction() {
    noiseReductionEnabled = !noiseReductionEnabled;
    const switchEl = document.getElementById('nr-switch');
    if (switchEl) {
        switchEl.classList.toggle('on', noiseReductionEnabled);
    }
}

function updateNoiseReductionVisibility(preset) {
    const option = document.getElementById('noise-reduction-option');
    const switchEl = document.getElementById('nr-switch');
    if (!option) return;

    if (preset === 'podcast' || preset === 'broadcast') {
        option.classList.remove('hidden');
        noiseReductionEnabled = true;
        if (switchEl) switchEl.classList.add('on');
    } else {
        option.classList.add('hidden');
        noiseReductionEnabled = false;
    }
}

// Progress helpers
function getDetailedProgress(status, baseProgress, fileSize, elapsedTime, mode = 'precise') {
    if (baseProgress && baseProgress > 0) {
        return {
            progress: Math.min(baseProgress, 100),
            message: getMessageForBackendProgress(status, baseProgress, mode)
        };
    }

    const progressMaps = {
        precise: {
            'uploaded': { progress: 8, message: 'Upload complete, queuing for processing...' },
            'queued': { progress: 12, message: 'Queued for processing...' },
            'processing': {
                stages: [
                    { progress: 20, message: 'Initializing audio processor...', duration: 8 },
                    { progress: 35, message: 'Analyzing audio characteristics...', duration: 15 },
                    { progress: 50, message: 'Measuring loudness levels...', duration: 20 },
                    { progress: 75, message: 'Normalizing audio...', duration: 40 },
                    { progress: 90, message: 'Finalizing processed audio...', duration: 10 },
                    { progress: 95, message: 'Uploading normalized file...', duration: 7 }
                ]
            },
            'completed': { progress: 100, message: 'Processing complete!' },
            'failed': { progress: 0, message: 'Processing failed' }
        },
        fast: {
            'uploaded': { progress: 10, message: 'Upload complete, queuing...' },
            'queued': { progress: 20, message: 'Queued for fast processing...' },
            'processing': {
                stages: [
                    { progress: 30, message: 'Initializing fast processor...', duration: 5 },
                    { progress: 60, message: 'Fast normalizing audio...', duration: 20 },
                    { progress: 90, message: 'Finalizing processed audio...', duration: 5 },
                    { progress: 95, message: 'Uploading normalized file...', duration: 5 }
                ]
            },
            'completed': { progress: 100, message: 'Fast processing complete!' },
            'failed': { progress: 0, message: 'Fast processing failed' }
        }
    };

    const currentMap = progressMaps[mode] || progressMaps.precise;

    if (status === 'processing') {
        const stages = currentMap.processing.stages;
        let cumulativeDuration = 0;
        for (let i = 0; i < stages.length; i++) {
            cumulativeDuration += stages[i].duration;
            if (elapsedTime <= cumulativeDuration || i === stages.length - 1) {
                const stageStartProgress = i > 0 ? stages[i-1].progress : (mode === 'fast' ? 30 : 20);
                const stageEndProgress = stages[i].progress;
                const stageTimeProgress = i > 0 ?
                    (elapsedTime - (cumulativeDuration - stages[i].duration)) / stages[i].duration :
                    elapsedTime / stages[i].duration;

                return {
                    progress: Math.min(stageStartProgress + (stageEndProgress - stageStartProgress) * Math.min(stageTimeProgress, 1), 95),
                    message: stages[i].message
                };
            }
        }
        return { progress: 95, message: 'Uploading normalized file...' };
    }

    return currentMap[status] || { progress: 0, message: 'Processing...' };
}

function animateProgress(targetProgress, message) {
    // Update current and target progress
    progressSimulation.targetProgress = Math.min(targetProgress, 100);
    progressSimulation.currentProgress = progressSimulation.targetProgress;

    // Let CSS transitions handle the smooth animation
    const progressBar = document.getElementById('progress-bar');
    const statusText = document.getElementById('status-text');

    if (progressBar) {
        progressBar.style.width = `${progressSimulation.currentProgress}%`;
    }

    if (statusText && message) {
        statusText.textContent = message;
    }
}

// Initialize when DOM is ready
document.addEventListener('DOMContentLoaded', function() {
    const dropArea = document.getElementById('drop-area');
    const uploadContent = document.getElementById('upload_content');
    const uploadForm = document.getElementById('upload-form');
    const processingModeInputs = document.querySelectorAll('input[name="processing_mode"]');
    const presetInputs = document.querySelectorAll('input[name="preset"]');

    // A re-run starts from the settings of the preview it replaces.
    if (rerunFileId) {
        const data = appContainer.dataset;
        const preset = document.querySelector(`input[name="preset"][value="${CSS.escape(data.rerunPreset || '')}"]`);
        if (preset) preset.checked = true;
        const mode = document.querySelector(`input[name="processing_mode"][value="${CSS.escape(data.rerunMode || '')}"]`);
        if (mode) mode.checked = true;
    }

    // Start from whatever the page has selected, not a hardcoded default
    const checkedMode = document.querySelector('input[name="processing_mode"]:checked');
    if (checkedMode) selectedProcessingMode = checkedMode.value;
    const checkedPreset = document.querySelector('input[name="preset"]:checked');
    if (checkedPreset) selectedPreset = checkedPreset.value;
    updateNoiseReductionVisibility(selectedPreset);
    if (rerunFileId) {
        if ((appContainer.dataset.rerunNoiseReduction === 'true') !== noiseReductionEnabled &&
            !document.getElementById('noise-reduction-option')?.classList.contains('hidden')) {
            toggleNoiseReduction();
        }
        showRerunFile();
    }

    // Handle processing mode selection
    processingModeInputs.forEach(input => {
        input.addEventListener('change', function() {
            selectedProcessingMode = this.value;
        });
    });

    // Handle preset card selection
    presetInputs.forEach(input => {
        input.addEventListener('change', function() {
            selectedPreset = this.value;
            updateNoiseReductionVisibility(selectedPreset);
            console.log('[Upload] Preset changed to:', selectedPreset);
        });
    });

    // Drag and drop handling - make entire page droppable
    function handleDragOver(e) {
        e.preventDefault();
        e.stopPropagation();
        if (dropArea) {
            dropArea.classList.add('drag-over');
        }
    }

    function handleDragLeave(e) {
        e.preventDefault();
        e.stopPropagation();
        // Only remove drag-over if we're leaving the upload content entirely
        if (e.target === uploadContent && dropArea) {
            dropArea.classList.remove('drag-over');
        }
    }

    function handleDrop(e) {
        e.preventDefault();
        e.stopPropagation();
        if (dropArea) {
            dropArea.classList.remove('drag-over');
        }

        const files = e.dataTransfer.files;
        if (files.length > 0) {
            const file = files[0];
            const fileType = file.type;
            const fileName = file.name.toLowerCase();

            let isValidFile = false;
            if (creditsEnabled) {
                isValidFile = fileType.startsWith('audio/') || /\.(mp3|wav|flac)$/.test(fileName);
            } else if (isPremiumUser) {
                isValidFile = fileType.startsWith('audio/') || fileName.endsWith('.mp3') || fileName.endsWith('.wav');
            } else {
                isValidFile = fileType.startsWith('audio/mpeg') || fileName.endsWith('.mp3');
            }

            if (isValidFile) {
                const fileInput = document.getElementById('file-input');
                fileInput.files = files;
                handleFileSelect(fileInput);
            } else {
                if (isPremiumUser) {
                    alert('Please upload an audio file (MP3 or WAV supported)');
                } else {
                    alert('Please upload an audio file (MP3 only - WAV support available with Premium)');
                }
            }
        }
    }

    // Attach drag-and-drop to entire upload content area
    if (uploadContent) {
        uploadContent.addEventListener('dragover', handleDragOver);
        uploadContent.addEventListener('dragleave', handleDragLeave);
        uploadContent.addEventListener('drop', handleDrop);
    }

    // Also keep the drop area events for visual feedback
    if (dropArea) {
        dropArea.addEventListener('dragover', (e) => {
            e.preventDefault();
            e.stopPropagation();
        });
    }

    // Handle form submission
    if (uploadForm) {
        uploadForm.addEventListener('submit', async function(e) {
            e.preventDefault();

            if (rerunFileId) {
                document.getElementById('upload-btn').disabled = true;
                try {
                    await confirmUploadAndProcess(rerunFileId, appContainer.dataset.rerunFileName, selectedPreset, selectedProcessingMode,
                        `/api/preview/${encodeURIComponent(rerunFileId)}/rerun`);
                } catch (error) {
                    console.error('Re-run error:', error);
                    showErrorState(error.message || 'Processing failed. Please try again.');
                    if (error.buyCreditsUrl) {
                        showBuyCreditsAction(error.buyCreditsUrl);
                    }
                }
                return;
            }

            if (!selectedFile) {
                alert('Please select a file to upload');
                return;
            }

            try {
                showUploadingState();
                await uploadFileWithPresignedURL(selectedFile, selectedPreset, selectedProcessingMode);
            } catch (error) {
                console.error('Upload error:', error);
                showErrorState(error.message || 'Upload failed. Please try again.');
                if (error.buyCreditsUrl) {
                    showBuyCreditsAction(error.buyCreditsUrl);
                }
            }
        });
    }
});

// Status polling
function startStatusPolling(fileId) {
    if (pollInterval) clearInterval(pollInterval);

    const startTime = Date.now();
    progressSimulation.stageStartTime = startTime;
    let lastStatus = '';
    let fileSize = selectedFile ? selectedFile.size : null;

    pollInterval = setInterval(() => {
        const elapsedTime = (Date.now() - startTime) / 1000;

        fetch(`/status/${fileId}`)
            .then(response => response.json())
            .then(data => {
                if (data.status !== lastStatus) {
                    progressSimulation.stageStartTime = Date.now();
                    lastStatus = data.status;
                }

                let finalProgress, finalMessage;

                if (data.progress && data.progress > 0) {
                    finalProgress = Math.min(data.progress, 100);
                    finalMessage = getMessageForBackendProgress(data.status, data.progress, selectedProcessingMode);
                } else {
                    const stageElapsedTime = (Date.now() - progressSimulation.stageStartTime) / 1000;
                    const progressInfo = getDetailedProgress(data.status, data.progress || 0, fileSize, stageElapsedTime, selectedProcessingMode);
                    finalProgress = progressInfo.progress;
                    finalMessage = progressInfo.message;
                }

                animateProgress(finalProgress, finalMessage);

                // Update status badge based on current status
                updateStatusBadge(data.status, finalProgress);

                // Update file metadata from backend (duration and extension)
                updateFileMetadataFromBackend(data);

                const cancelBtn = document.getElementById('cancel-btn');
                if (cancelBtn && finalProgress >= 90) {
                    cancelBtn.disabled = true;
                }

                if (data.status === 'completed' && data.previewUrl) {
                    clearInterval(pollInterval);
                    window.location.href = data.previewUrl;
                } else if (data.status === 'completed') {
                    clearInterval(pollInterval);
                    setTimeout(() => showCompletedState(fileId, data), 1000);
                } else if (data.status === 'failed') {
                    clearInterval(pollInterval);
                    showErrorState(data.error || 'Processing failed');
                } else if (data.status === 'cancelled') {
                    clearInterval(pollInterval);
                    showCancelledState();
                }
            })
            .catch(error => {
                console.error('Status polling error:', error);
            });
    }, 1500);
}

function getMessageForBackendProgress(status, progress, mode = 'precise') {
    if (status === 'completed') return 'Processing complete!';
    if (status === 'failed') return 'Processing failed';

    if (status === 'processing') {
        if (progress <= 15) return mode === 'fast' ? 'Initializing fast processor...' : 'Initializing audio processor...';
        if (progress <= 35) return mode === 'fast' ? 'Fast analyzing audio...' : 'Analyzing audio characteristics...';
        if (progress <= 55) return 'Normalizing audio...';
        if (progress <= 85) return 'Finalizing processed audio...';
        if (progress <= 99) return 'Uploading normalized file...';
        return 'Processing complete!';
    }

    const statusMessages = {
        'uploaded': 'Upload complete, queuing for processing...',
        'queued': mode === 'fast' ? 'Queued for fast processing...' : 'Queued for processing...'
    };

    return statusMessages[status] || 'Processing...';
}

// Completed state
function showCompletedState(fileId, data) {
    animateProgress(100, 'Processing complete!');

    // Get preset display name from the mapping
    const presetText = presetDisplayNames[selectedPreset] || selectedPreset;
    const fullFileName = selectedFile ? selectedFile.name : 'Your audio file';
    const fileName = fullFileName.substring(0, fullFileName.lastIndexOf('.')) || fullFileName;

    // Format duration
    let durationText = '--';
    if (data.durationSeconds !== undefined && data.durationSeconds !== null) {
        const minutes = Math.floor(data.durationSeconds / 60);
        const seconds = data.durationSeconds % 60;
        durationText = `${minutes}:${seconds.toString().padStart(2, '0')}`;
    }

    // Get extension
    const extensionText = data.format ? data.format.toUpperCase() : '--';

    // Credits used (credit-paid jobs only; they also run in the faster queue)
    const creditsUsed = data.creditsUsedUnits > 0 ? data.creditsUsedUnits : 0;

    // Get queue type
    const fastQueue = isPremiumUser || creditsUsed > 0;
    const queueText = fastQueue ? 'Fast Queue' : 'Standard Queue';
    const queueClass = fastQueue ? 'queue-badge queue-fast' : 'queue-badge queue-precise';

    // Check for silence trimmed
    const showSilenceTrimNotice = data.silenceTrimmed || false;

    setTimeout(() => {
        const mainContainer = document.getElementById('main-container');
        mainContainer.className = 'state-transition mx-auto'; // Keep same layout as processing
        mainContainer.style.maxWidth = '960px'; // Match processing state width
        mainContainer.innerHTML = `
            <div id="completed-state" class="state-transition">
                <div class="processing-card complete rounded-xl p-8">
                    <!-- File Info Header -->
                    <div class="file-info-header flex items-center gap-6 mb-6">
                        <div class="file-icon-box w-16 h-16 bg-success/20 rounded-xl flex items-center justify-center flex-shrink-0">
                            <svg class="w-8 h-8 text-success" fill="currentColor" viewBox="0 0 20 20">
                                <path fill-rule="evenodd" d="M10 18a8 8 0 100-16 8 8 0 000 16zm3.707-9.293a1 1 0 00-1.414-1.414L9 10.586 7.707 9.293a1 1 0 00-1.414 1.414l2 2a1 1 0 001.414 0l4-4z"/>
                            </svg>
                        </div>
                        <div class="file-details flex-1 min-w-0">
                            <div class="text-text-primary text-lg font-semibold truncate mb-2 text-left">${fileName}</div>
                            <div class="file-meta-display flex gap-3 text-sm text-text-tertiary items-center text-left">
                                <span>${durationText}</span>
                                <span>·</span>
                                <span class="uppercase label-sm">${extensionText}</span>
                                <span>·</span>
                                <span class="${queueClass}">${queueText}</span>
                                ${creditsUsed ? `<span>·</span><span class="text-sand">−${formatCreditCount(creditsUsed)}</span>` : ''}
                            </div>
                            ${showSilenceTrimNotice ? '<div class="text-xs text-arctic mt-3 text-left">· Silence trimmed from start/end</div>' : ''}
                        </div>
                        <span class="status-badge status-complete flex-shrink-0">
                            <svg class="w-4 h-4" fill="currentColor" viewBox="0 0 20 20">
                                <path fill-rule="evenodd" d="M10 18a8 8 0 100-16 8 8 0 000 16zm3.707-9.293a1 1 0 00-1.414-1.414L9 10.586 7.707 9.293a1 1 0 00-1.414 1.414l2 2a1 1 0 001.414 0l4-4z"/>
                            </svg>
                            Complete
                        </span>
                    </div>

                    <!-- Progress Bar -->
                    <div class="bg-surface-container-lowest rounded-full mb-4" style="height: 8px;">
                        <div class="progress-bar complete rounded-full" style="width: 100%; height: 8px;"></div>
                    </div>

                    <!-- Success Message and Download Button -->
                    <p class="text-sm text-success font-medium mb-6">Processing complete! Ready to download.</p>

                    <div class="space-y-3">
                        <button onclick="downloadFile('${fileId}')"
                                class="w-full btn-sand flex items-center justify-center gap-2"
                                style="padding: 0.875rem 1.5rem; font-size: 0.875rem;">
                            <svg class="w-5 h-5" fill="none" stroke="currentColor" viewBox="0 0 24 24">
                                <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M4 16v1a3 3 0 003 3h10a3 3 0 003-3v-1m-4-4l-4 4m0 0l-4-4m4 4V4"/>
                            </svg>
                            Download Processed Audio
                        </button>

                        <button onclick="uploadAnother()"
                                class="w-full btn-ghost"
                                style="padding: 0.875rem 1.5rem;">
                            Process Another File
                        </button>
                    </div>
                </div>
            </div>
        `;
    }, 1000);
}

// Error state
function showErrorState(error) {
    const mainContainer = document.getElementById('main-container');
    mainContainer.className = 'state-transition mx-auto';
    mainContainer.style.maxWidth = '960px';
    mainContainer.innerHTML = `
        <div id="error-state" class="state-transition">
            <div class="text-center">
                <div class="w-16 h-16 bg-error/20 rounded-full flex items-center justify-center mx-auto mb-6">
                    <svg class="w-8 h-8 text-error" fill="none" stroke="currentColor" viewBox="0 0 24 24">
                        <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M6 18L18 6M6 6l12 12"></path>
                    </svg>
                </div>

                <h2 class="text-3xl font-bold mb-4 text-error">Processing Failed</h2>
                <p class="text-text-secondary mb-8">${error}</p>

                <button onclick="uploadAnother()"
                        class="w-full btn-arctic"
                        style="padding: 0.875rem 1.5rem;">
                    Try Again
                </button>
            </div>
        </div>
    `;
}

// Adds a "Buy credits" button under the error message.
function showBuyCreditsAction(url) {
    const retryButton = document.querySelector('#error-state button');
    if (!retryButton) return;
    const link = document.createElement('a');
    link.href = url;
    link.className = 'w-full btn-sand block text-center mb-3';
    link.style.textDecoration = 'none';
    link.style.padding = '0.875rem 1.5rem';
    link.textContent = 'Buy credits';
    retryButton.parentNode.insertBefore(link, retryButton);
}

// Download function
function downloadFile(fileId) {
    const button = document.querySelector(`[onclick="downloadFile('${fileId}')"]`);

    if (button) {
        const originalText = button.innerHTML;
        button.innerHTML = `
            <svg class="animate-spin w-5 h-5 mr-2 inline" fill="none" viewBox="0 0 24 24">
                <circle class="opacity-25" cx="12" cy="12" r="10" stroke="currentColor" stroke-width="4"></circle>
                <path class="opacity-75" fill="currentColor" d="m4 12a8 8 0 018-8V0C5.373 0 0 5.373 0 12h4zm2 5.291A7.962 7.962 0 014 12H0c0 3.042 1.135 5.824 3 7.938l3-2.647z"></path>
            </svg>
            Preparing Download...
        `;
        button.disabled = true;

        setTimeout(() => {
            button.innerHTML = originalText;
            button.disabled = false;
        }, 3000);
    }

    const downloadLink = document.createElement('a');
    downloadLink.href = `/download/${fileId}`;
    downloadLink.style.display = 'none';
    downloadLink.download = '';

    document.body.appendChild(downloadLink);

    try {
        downloadLink.click();
    } catch (error) {
        window.location.href = `/download/${fileId}`;
    } finally {
        setTimeout(() => {
            document.body.removeChild(downloadLink);
        }, 1000);
    }
}

function uploadAnother() {
    window.location.reload();
}

// Cancel processing
let currentFileId = null;

function cancelProcessing() {
    if (!currentFileId) return;

    const cancelBtn = document.getElementById('cancel-btn');
    if (cancelBtn) {
        cancelBtn.disabled = true;
        cancelBtn.textContent = 'Cancelling...';
    }

    fetch(`/cancel/${currentFileId}`, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' }
    })
    .then(response => response.json())
    .then(data => {
        if (data.status === 'cancelled') {
            if (pollInterval) clearInterval(pollInterval);
            showCancelledState();
        } else {
            alert('Failed to cancel: ' + (data.error || 'Unknown error'));
            if (cancelBtn) {
                cancelBtn.disabled = false;
                cancelBtn.textContent = 'Cancel Processing';
            }
        }
    })
    .catch(error => {
        alert('Failed to cancel processing');
        if (cancelBtn) {
            cancelBtn.disabled = false;
            cancelBtn.textContent = 'Cancel Processing';
        }
    });
}

function showCancelledState() {
    const mainContainer = document.getElementById('main-container');
    mainContainer.className = 'state-transition mx-auto';
    mainContainer.style.maxWidth = '960px';
    mainContainer.innerHTML = `
        <div id="cancelled-state" class="state-transition">
            <div class="text-center">
                <div class="w-16 h-16 bg-error/20 rounded-full flex items-center justify-center mx-auto mb-6">
                    <svg class="w-8 h-8 text-error" fill="currentColor" viewBox="0 0 24 24">
                        <path d="M12,2C17.53,2 22,6.47 22,12C22,17.53 17.53,22 12,22C6.47,22 2,17.53 2,12C2,6.47 6.47,2 12,2M15.59,7L12,10.59L8.41,7L7,8.41L10.59,12L7,15.59L8.41,17L12,13.41L15.59,17L17,15.59L13.41,12L17,8.41L15.59,7Z" />
                    </svg>
                </div>

                <h2 class="text-3xl font-bold mb-4 text-error">Processing Cancelled</h2>
                <p class="text-text-secondary mb-8">Your processing job has been cancelled.</p>

                <button onclick="uploadAnother()"
                        class="w-full btn-ghost"
                        style="padding: 0.875rem 1.5rem;">
                    Upload Another File
                </button>
            </div>
        </div>
    `;
}

// Presigned URL upload flow
async function uploadFileWithPresignedURL(file, preset, processingMode) {
    const presignedData = await getPresignedUploadURL(file);
    await uploadToS3(file, presignedData.upload_url, presignedData.content_type);
    await confirmUploadAndProcess(presignedData.file_id, file.name, preset, processingMode);
}

async function getPresignedUploadURL(file) {
    const params = new URLSearchParams({
        filename: file.name,
        filesize: file.size.toString()
    });

    const response = await fetch(`/api/presigned-upload?${params.toString()}`, {
        method: 'GET',
        credentials: 'include',
        headers: { 'Accept': 'application/json' }
    });

    if (!response.ok) {
        const error = await response.json();
        if (response.status === 402) {
            throw creditsError(error);
        }
        throw new Error(error.error || 'Failed to get upload URL');
    }

    return await response.json();
}

async function uploadToS3(file, uploadURL, contentType) {
    return new Promise((resolve, reject) => {
        const xhr = new XMLHttpRequest();
        let uploadStarted = false;
        let bytesUploaded = 0;

        xhr.upload.addEventListener('progress', (event) => {
            uploadStarted = true;
            bytesUploaded = event.loaded;
            if (event.lengthComputable) {
                const percentComplete = Math.round((event.loaded / event.total) * 100);
                updateUploadProgress(percentComplete);
            }
        });

        xhr.addEventListener('load', () => {
            if (xhr.status >= 200 && xhr.status < 300) {
                updateUploadProgress(100);
                resolve();
            } else {
                // Provide more specific error messages based on the failure
                let errorMessage = `Upload failed with status ${xhr.status}`;

                // Check if this might be a cloud storage issue
                if (!uploadStarted || bytesUploaded === 0) {
                    errorMessage = 'Unable to read the file. If you selected this file from cloud storage (Google Drive, Dropbox, OneDrive, etc.), please download it to your device first and try again.';
                } else if (xhr.status === 403) {
                    errorMessage = 'Upload permission denied. Please try again.';
                } else if (xhr.status >= 500) {
                    errorMessage = 'Server error during upload. Please try again in a moment.';
                }

                reject(new Error(errorMessage));
            }
        });

        xhr.addEventListener('error', () => {
            // Network errors often occur when trying to upload from cloud storage
            let errorMessage = 'Unable to upload the file. ';
            if (!uploadStarted || bytesUploaded === 0) {
                errorMessage += 'If you selected this file from cloud storage (Google Drive, Dropbox, OneDrive, etc.), please download it to your device first and try again.';
            } else {
                errorMessage += 'Please check your internet connection and try again.';
            }
            reject(new Error(errorMessage));
        });

        xhr.addEventListener('abort', () => reject(new Error('Upload cancelled')));

        xhr.open('PUT', uploadURL);
        xhr.setRequestHeader('Content-Type', contentType);

        try {
            xhr.send(file);
        } catch (e) {
            // This can happen when the file isn't actually available locally
            reject(new Error('Unable to read the file. If you selected this file from cloud storage (Google Drive, Dropbox, OneDrive, etc.), please download it to your device first and try again.'));
        }
    });
}

async function confirmUploadAndProcess(fileId, filename, preset, processingMode, url = '/api/confirm-upload') {
    const formData = new FormData();
    formData.append('file_id', fileId);
    formData.append('filename', filename);
    formData.append('preset', preset);
    formData.append('processing_mode', processingMode);

    formData.append('noise_reduction', noiseReductionEnabled ? 'true' : 'false');

    const response = await fetch(url, {
        method: 'POST',
        credentials: 'include',
        body: formData
    });

    if (!response.ok) {
        const data = await response.json().catch(() => ({}));
        if (response.status === 402) {
            throw creditsError(data);
        }
        throw new Error(data.error || 'Failed to confirm upload and start processing');
    }

    const html = await response.text();

    // The server answers some failures with an HTML error block and status 200.
    const errorBlock = new DOMParser().parseFromString(html, 'text/html').getElementById('error-state');
    if (errorBlock) {
        throw new Error(errorBlock.querySelector('p')?.textContent.trim() || 'Upload failed. Please try again.');
    }

    const template = document.getElementById('processing-template');
    const clone = template.content.cloneNode(true);
    const mainContainer = document.getElementById('main-container');
    mainContainer.innerHTML = '';
    mainContainer.className = 'state-transition mx-auto'; // Remove max-w-md for processing state but keep centered
    mainContainer.appendChild(clone);

    // Populate file information
    populateFileInfo(filename);

    const parser = new DOMParser();
    const doc = parser.parseFromString(html, 'text/html');
    const extractedFileId = doc.querySelector('[data-file-id]')?.getAttribute('data-file-id') || fileId;

    currentFileId = extractedFileId;
    progressSimulation.currentProgress = 0;
    progressSimulation.targetProgress = 0;
    animateProgress(1, 'Upload complete, queuing for processing...');
    startStatusPolling(extractedFileId);
}

function populateFileInfo(filename) {
    const fileNameDisplay = document.getElementById('file-name-display');
    const queueTypeBadge = document.getElementById('queue-type-badge');
    const extensionElement = document.getElementById('file-extension');

    if (fileNameDisplay) {
        // Remove extension from display name
        const nameWithoutExt = filename.substring(0, filename.lastIndexOf('.')) || filename;
        fileNameDisplay.textContent = nameWithoutExt;
    }

    // Populate extension from filename
    if (extensionElement) {
        const ext = filename.substring(filename.lastIndexOf('.') + 1).toUpperCase();
        if (ext) {
            extensionElement.textContent = ext;
        }
    }

    if (queueTypeBadge) {
        // Queue type based on user tier
        if (isPremiumUser) {
            queueTypeBadge.textContent = 'Fast Queue';
            queueTypeBadge.className = 'queue-badge queue-fast';
        } else {
            queueTypeBadge.textContent = 'Standard Queue';
            queueTypeBadge.className = 'queue-badge queue-precise';
        }
    }
}

function updateFileMetadataFromBackend(data) {
    // Update duration - only update if we have valid duration data
    const durationElement = document.getElementById('file-duration');
    if (durationElement && data.durationSeconds !== undefined && data.durationSeconds !== null) {
        const minutes = Math.floor(data.durationSeconds / 60);
        const seconds = data.durationSeconds % 60;

        // Format as "MM:SS" for better precision
        const formattedDuration = `${minutes}:${seconds.toString().padStart(2, '0')}`;
        durationElement.textContent = formattedDuration;
    }

    // Update extension from backend if available and not already set
    const extensionElement = document.getElementById('file-extension');
    if (data.format && extensionElement && extensionElement.textContent === '--') {
        extensionElement.textContent = data.format.toUpperCase();
    }

    // Show silence trim notice if silence was removed
    const silenceTrimNotice = document.getElementById('silence-trim-notice');
    if (data.silenceTrimmed && silenceTrimNotice) {
        silenceTrimNotice.classList.remove('hidden');
    }
}

function updateStatusBadge(status, progress) {
    const statusBadge = document.getElementById('status-badge');
    const processingCard = document.querySelector('.processing-card');

    if (!statusBadge) return;

    const roundedProgress = Math.round(progress);

    // Check if status is a processing state
    const processingStates = ['processing', 'downloading', 'fast_analyzing', 'precise_analyzing', 'normalizing', 'uploading'];
    const isProcessing = processingStates.includes(status);

    if (status === 'queued' || status === 'uploaded') {
        statusBadge.className = 'status-badge status-queued';
        statusBadge.innerHTML = `
            <svg class="w-4 h-4" fill="currentColor" viewBox="0 0 20 20">
                <path fill-rule="evenodd" d="M10 18a8 8 0 100-16 8 8 0 000 16zm1-12a1 1 0 10-2 0v4a1 1 0 00.293.707l2.828 2.829a1 1 0 101.415-1.415L11 9.586V6z"/>
            </svg>
            Queued
        `;
        if (processingCard) processingCard.classList.remove('processing', 'complete');
    } else if (isProcessing) {
        statusBadge.className = 'status-badge status-processing';
        statusBadge.innerHTML = `${roundedProgress}%`;
        if (processingCard) {
            processingCard.classList.add('processing');
            processingCard.classList.remove('complete');
        }
    } else if (status === 'completed') {
        statusBadge.className = 'status-badge status-complete';
        statusBadge.innerHTML = `
            <svg class="w-4 h-4" fill="currentColor" viewBox="0 0 20 20">
                <path fill-rule="evenodd" d="M10 18a8 8 0 100-16 8 8 0 000 16zm3.707-9.293a1 1 0 00-1.414-1.414L9 10.586 7.707 9.293a1 1 0 00-1.414 1.414l2 2a1 1 0 001.414 0l4-4z"/>
            </svg>
            Complete
        `;
        if (processingCard) {
            processingCard.classList.add('complete');
            processingCard.classList.remove('processing');
        }

        const progressBar = document.getElementById('progress-bar');
        if (progressBar) progressBar.classList.add('complete');
    }
}

function showUploadingState() {
    const mainContainer = document.getElementById('main-container');
    mainContainer.className = 'state-transition mx-auto';
    mainContainer.style.maxWidth = '960px';
    mainContainer.innerHTML = `
        <div id="uploading-state" class="state-transition">
            <div class="text-center">
                <div class="spinner mx-auto mb-6"></div>
                <h2 class="text-3xl font-bold mb-4 text-text-primary">Uploading Your File</h2>
                <p id="upload-status-text" class="text-text-secondary mb-8">Uploading to cloud storage...</p>

                <div class="bg-surface-container-high rounded-xl p-6 mb-6">
                    <div class="flex justify-between items-center mb-2">
                        <span class="text-sm text-text-tertiary label-sm">Upload Progress</span>
                        <span id="upload-progress-text" class="text-sm text-arctic font-semibold">0%</span>
                    </div>
                    <div class="w-full bg-surface-container-lowest rounded-full h-2">
                        <div id="upload-progress-bar" class="h-2 rounded-full transition-all duration-300" style="width: 0%; background: #4A8AC7;"></div>
                    </div>
                </div>

                <p class="text-text-tertiary text-sm">Large files may take a few moments to upload</p>
            </div>
        </div>
    `;
}

function updateUploadProgress(percent) {
    const progressBar = document.getElementById('upload-progress-bar');
    const progressText = document.getElementById('upload-progress-text');
    const statusText = document.getElementById('upload-status-text');

    if (progressBar) progressBar.style.width = `${percent}%`;
    if (progressText) progressText.textContent = `${percent}%`;
    if (statusText) {
        statusText.textContent = percent < 100 ? 'Uploading to cloud storage...' : 'Upload complete, preparing for processing...';
    }
}
