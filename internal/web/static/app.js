(() => {
  const obsPill = document.getElementById("obs-pill");
  const obsText = document.getElementById("obs-text");
  const alertBanner = document.getElementById("alert-banner");
  const signedOutView = document.getElementById("signed-out-view");
  const signedInView = document.getElementById("signed-in-view");
  const userAvatar = document.getElementById("user-avatar");
  const userName = document.getElementById("user-name");
  const userEmail = document.getElementById("user-email");
  const logoutBtn = document.getElementById("logout-btn");
  const reconnectCard = document.getElementById("reconnect-card");
  const refreshBtn = document.getElementById("refresh-btn");
  const replaysEmpty = document.getElementById("replays-empty");
  const replaysList = document.getElementById("replays-list");
  const uploadsSection = document.getElementById("uploads-section");
  const jobsList = document.getElementById("jobs-list");

  const state = {
    authenticated: false,
    needsReconnect: false,
    replayDirReady: false,
    obs: { connected: false, replay_buffer_active: false, error: "" },
    replays: [],
    uploadingReplayIDs: new Set(),
    jobs: new Map(), // id -> job
    eventSource: null,
  };

  function showAlert(msg) {
    if (!msg) {
      alertBanner.classList.add("hidden");
      alertBanner.textContent = "";
      return;
    }
    alertBanner.textContent = msg;
    alertBanner.classList.remove("hidden");
  }

  function checkQueryAuthError() {
    const params = new URLSearchParams(window.location.search);
    const err = params.get("auth_error");
    if (!err) return;
    const messages = {
      access_denied: "Google sign-in was canceled.",
      expired_state: "Login session expired — please tap Sign in with Google again.",
      invalid_state: "Login verification failed — please try signing in again.",
      exchange_failed: "Could not complete Google sign-in. Check the server OAuth config.",
    };
    showAlert(messages[err] || "Sign-in failed (" + err + "). Please try again.");
    window.history.replaceState({}, "", "/");
  }

  function updateOBSUI() {
    const obs = state.obs || {};
    obsPill.classList.remove("obs-ready", "obs-warn", "obs-offline");

    if (obs.connected && obs.replay_buffer_active) {
      obsPill.classList.add("obs-ready");
      obsText.textContent = "OBS Ready · Press cab button to save a replay";
    } else if (obs.connected) {
      obsPill.classList.add("obs-warn");
      obsText.textContent = "OBS Connected · Replay Buffer is OFF";
    } else {
      obsPill.classList.add("obs-offline");
      obsText.textContent = "OBS Offline · Showing saved replays";
    }
  }

  function formatBytes(n) {
    if (!n || n <= 0) return "0 MB";
    if (n >= 1024 * 1024 * 1024) {
      return (n / (1024 * 1024 * 1024)).toFixed(2) + " GB";
    }
    return (n / (1024 * 1024)).toFixed(1) + " MB";
  }

  function formatDuration(sec) {
    if (!sec || sec <= 0) return "";
    const total = Math.round(sec);
    const m = Math.floor(total / 60);
    const s = total % 60;
    return m + ":" + String(s).padStart(2, "0");
  }

  function formatRelativeTime(iso) {
    const d = new Date(iso);
    const diffSec = Math.max(0, Math.floor((Date.now() - d.getTime()) / 1000));
    if (diffSec < 60) return "just now";
    if (diffSec < 3600) return Math.floor(diffSec / 60) + "m ago";
    if (diffSec < 86400) return Math.floor(diffSec / 3600) + "h ago";
    return Math.floor(diffSec / 86400) + "d ago";
  }

  function formatRecordedAt(iso) {
    const d = new Date(iso);
    const now = new Date();
    const isToday =
      d.getFullYear() === now.getFullYear() &&
      d.getMonth() === now.getMonth() &&
      d.getDate() === now.getDate();

    const timeStr = d.toLocaleTimeString([], { hour: "numeric", minute: "2-digit" });
    if (isToday) {
      return "Today · " + timeStr;
    }
    const dayStr = d.toLocaleDateString([], { weekday: "short", month: "short", day: "numeric" });
    return dayStr + " · " + timeStr;
  }

  function createPlayIcon() {
    const svgNS = "http://www.w3.org/2000/svg";
    const svg = document.createElementNS(svgNS, "svg");
    svg.setAttribute("viewBox", "0 0 24 24");
    svg.setAttribute("width", "24");
    svg.setAttribute("height", "24");
    const poly = document.createElementNS(svgNS, "polygon");
    poly.setAttribute("points", "6,4 20,12 6,20");
    poly.setAttribute("fill", "#ffffff");
    svg.appendChild(poly);
    return svg;
  }

  function openInlinePreview(mediaWrap, replay) {
    mediaWrap.textContent = "";
    mediaWrap.style.cursor = "default";

    const loading = document.createElement("div");
    loading.className = "replay-loading";
    loading.textContent = "Loading preview…";

    const video = document.createElement("video");
    video.className = "replay-video";
    video.controls = true;
    video.playsInline = true;
    video.autoplay = true;
    video.preload = "auto";
    video.src = "/api/replays/" + encodeURIComponent(replay.id) + "/video";

    video.addEventListener("loadeddata", () => loading.remove(), { once: true });
    video.addEventListener("canplay", () => loading.remove(), { once: true });
    video.addEventListener("error", () => {
      loading.textContent = "Preview failed to load in this browser.";
    }, { once: true });

    mediaWrap.appendChild(video);
    mediaWrap.appendChild(loading);
  }

  function renderReplays() {
    replaysList.textContent = "";

    if (!state.replays || state.replays.length === 0) {
      replaysEmpty.classList.remove("hidden");
      if (!state.replayDirReady) {
        replaysEmpty.textContent =
          "Replay folder not detected yet. Start OBS on the cab PC (or set replay_dir in config.json) and tap Refresh.";
      } else {
        replaysEmpty.textContent =
          "No saved replays from the last 48 hours. Press the physical replay button at the cab after your set — it will appear here automatically.";
      }
      return;
    }

    replaysEmpty.classList.add("hidden");

    for (const replay of state.replays) {
      const card = document.createElement("article");
      card.className = "replay-card";

      const mediaWrap = document.createElement("div");
      mediaWrap.className = "replay-media";
      mediaWrap.title = "Tap to preview video";

      if (replay.has_thumb) {
        const img = document.createElement("img");
        img.className = "replay-thumb";
        img.loading = "lazy";
        img.alt = "Replay thumbnail";
        img.src = "/api/replays/" + encodeURIComponent(replay.id) + "/thumb";
        img.addEventListener("error", () => {
          img.remove();
          const ph = document.createElement("div");
          ph.className = "replay-placeholder";
          ph.textContent = "Tap to preview video";
          mediaWrap.insertBefore(ph, mediaWrap.firstChild);
        }, { once: true });
        mediaWrap.appendChild(img);
      } else {
        const ph = document.createElement("div");
        ph.className = "replay-placeholder";
        ph.textContent = "Tap to preview video";
        mediaWrap.appendChild(ph);
      }

      const overlay = document.createElement("div");
      overlay.className = "play-overlay";
      const circle = document.createElement("div");
      circle.className = "play-circle";
      circle.appendChild(createPlayIcon());
      overlay.appendChild(circle);
      mediaWrap.appendChild(overlay);

      if (replay.duration_sec > 0) {
        const dur = document.createElement("span");
        dur.className = "duration-tag";
        dur.textContent = formatDuration(replay.duration_sec);
        mediaWrap.appendChild(dur);
      }

      mediaWrap.addEventListener("click", () => openInlinePreview(mediaWrap, replay), { once: true });

      const body = document.createElement("div");
      body.className = "replay-body";

      const header = document.createElement("div");
      header.className = "replay-header";

      const timeEl = document.createElement("div");
      timeEl.className = "replay-time";
      timeEl.textContent = formatRecordedAt(replay.recorded_at);

      const metaEl = document.createElement("div");
      metaEl.className = "replay-meta";
      metaEl.textContent = formatRelativeTime(replay.recorded_at) + " · " + formatBytes(replay.size_bytes);

      header.appendChild(timeEl);
      header.appendChild(metaEl);

      const uploadBtn = document.createElement("button");
      uploadBtn.type = "button";
      uploadBtn.className = "btn btn-upload";
      const busy = state.uploadingReplayIDs.has(replay.id);
      uploadBtn.disabled = state.needsReconnect || busy;
      uploadBtn.textContent = busy ? "Queueing Upload…" : "Upload to My YouTube (Unlisted)";
      uploadBtn.addEventListener("click", () => uploadReplay(replay.id));

      body.appendChild(header);
      body.appendChild(uploadBtn);

      card.appendChild(mediaWrap);
      card.appendChild(body);
      replaysList.appendChild(card);
    }
  }

  function badgeText(job) {
    switch (job.status) {
      case "queued":
        return "Queued";
      case "trimming":
        return "Trimming";
      case "uploading":
        if (job.bytes_total > 0) {
          const pct = Math.min(99, Math.round((job.bytes_uploaded / job.bytes_total) * 100));
          return "Uploading " + pct + "%";
        }
        return "Uploading";
      case "done":
        return "Unlisted ✓";
      case "failed":
        return "Failed";
      default:
        return job.status;
    }
  }

  function renderJobs() {
    const sorted = Array.from(state.jobs.values()).sort(
      (a, b) => new Date(b.created_at).getTime() - new Date(a.created_at).getTime()
    );

    jobsList.textContent = "";
    if (sorted.length === 0) {
      uploadsSection.classList.add("hidden");
      return;
    }
    uploadsSection.classList.remove("hidden");

    for (const job of sorted) {
      const card = document.createElement("article");
      card.className = "job-card";

      const top = document.createElement("div");
      top.className = "job-top";

      const titleWrap = document.createElement("div");
      const titleEl = document.createElement("div");
      titleEl.className = "job-title";
      titleEl.textContent = job.title;
      titleWrap.appendChild(titleEl);

      const metaParts = [];
      if (job.duration_sec > 0) {
        metaParts.push(formatDuration(job.duration_sec));
      }
      if (job.trimmed) {
        metaParts.push("start-trimmed");
      }
      if (job.bytes_total > 0) {
        metaParts.push(formatBytes(job.bytes_total));
      }
      if (metaParts.length > 0) {
        const metaEl = document.createElement("div");
        metaEl.className = "job-meta";
        metaEl.textContent = metaParts.join(" · ");
        titleWrap.appendChild(metaEl);
      }

      const badge = document.createElement("span");
      badge.className = "badge badge-" + job.status;
      badge.textContent = badgeText(job);

      top.appendChild(titleWrap);
      top.appendChild(badge);
      card.appendChild(top);

      if (job.status === "queued" || job.status === "trimming" || job.status === "uploading") {
        const track = document.createElement("div");
        track.className = "progress-track";
        const fill = document.createElement("div");
        fill.className = "progress-fill";

        if (job.status === "uploading" && job.bytes_total > 0) {
          const pct = Math.min(100, Math.round((job.bytes_uploaded / job.bytes_total) * 100));
          fill.style.width = pct + "%";
        } else {
          fill.classList.add("indeterminate");
        }
        track.appendChild(fill);
        card.appendChild(track);

        const detail = document.createElement("div");
        detail.className = "job-detail";
        if (job.status === "uploading" && job.bytes_total > 0) {
          detail.textContent =
            formatBytes(job.bytes_uploaded) + " / " + formatBytes(job.bytes_total) + " — " + (job.status_detail || "Uploading…");
        } else {
          detail.textContent = job.status_detail || "Working…";
        }
        card.appendChild(detail);
      }

      if (job.status === "done" && job.youtube_video_id) {
        const actions = document.createElement("div");
        actions.className = "job-actions";

        const studioLink = document.createElement("a");
        studioLink.className = "btn btn-primary";
        studioLink.href = "https://studio.youtube.com/video/" + encodeURIComponent(job.youtube_video_id) + "/edit";
        studioLink.target = "_blank";
        studioLink.rel = "noopener noreferrer";
        studioLink.textContent = "Edit in YouTube Studio";

        const watchLink = document.createElement("a");
        watchLink.className = "btn btn-secondary";
        watchLink.href = "https://youtu.be/" + encodeURIComponent(job.youtube_video_id);
        watchLink.target = "_blank";
        watchLink.rel = "noopener noreferrer";
        watchLink.textContent = "Watch Unlisted";

        actions.appendChild(studioLink);
        actions.appendChild(watchLink);
        card.appendChild(actions);
      }

      if (job.status === "failed") {
        const errBox = document.createElement("div");
        errBox.className = "job-error";
        errBox.textContent = job.error_message || "Upload failed.";
        card.appendChild(errBox);

        const actions = document.createElement("div");
        actions.className = "job-actions";

        if (job.error_code === "reauth_required" || job.error_code === "authError" || job.error_code === "forbidden") {
          const reconnect = document.createElement("a");
          reconnect.className = "btn btn-primary";
          reconnect.href = "/auth/google/login";
          reconnect.textContent = "Reconnect Google";
          actions.appendChild(reconnect);
        }

        if (job.can_retry) {
          const retryBtn = document.createElement("button");
          retryBtn.type = "button";
          retryBtn.className = "btn btn-secondary";
          retryBtn.textContent = "Retry Upload";
          retryBtn.addEventListener("click", () => retryJob(job.id, retryBtn));
          actions.appendChild(retryBtn);
        }

        if (actions.childNodes.length > 0) {
          card.appendChild(actions);
        }
      }

      jobsList.appendChild(card);
    }
  }

  async function refreshReplays() {
    refreshBtn.disabled = true;
    try {
      const resp = await fetch("/api/replays", { credentials: "same-origin" });
      if (!resp.ok) return;
      const data = await resp.json();
      state.replayDirReady = Boolean(data.replay_dir_ready);
      state.replays = data.replays || [];
      renderReplays();
    } finally {
      refreshBtn.disabled = false;
    }
  }

  function connectSSE() {
    if (state.eventSource) {
      state.eventSource.close();
      state.eventSource = null;
    }
    const es = new EventSource("/api/events");
    state.eventSource = es;

    es.onmessage = (ev) => {
      try {
        const msg = JSON.parse(ev.data);
        if (msg.type === "obs_status") {
          state.obs = msg.data;
          updateOBSUI();
        } else if (msg.type === "replays_changed") {
          refreshReplays();
        } else if (msg.type === "job" && msg.data && msg.data.id) {
          state.jobs.set(msg.data.id, msg.data);
          renderJobs();
        }
      } catch (_) {
        // ignore malformed event
      }
    };
  }

  async function loadInitialState() {
    try {
      const resp = await fetch("/api/me", { credentials: "same-origin" });
      if (!resp.ok) throw new Error("Server returned HTTP " + resp.status);
      const data = await resp.json();

      state.authenticated = Boolean(data.authenticated);
      state.obs = data.obs || state.obs;

      if (!state.authenticated) {
        signedInView.classList.add("hidden");
        signedOutView.classList.remove("hidden");
        updateOBSUI();
        return;
      }

      signedOutView.classList.add("hidden");
      signedInView.classList.remove("hidden");

      const u = data.user || {};
      userName.textContent = u.name || u.email || "Google User";
      userEmail.textContent = u.email || "";
      if (u.picture) {
        userAvatar.src = u.picture;
        userAvatar.classList.remove("hidden");
      } else {
        userAvatar.classList.add("hidden");
      }

      state.needsReconnect = Boolean(u.needs_reconnect);
      reconnectCard.classList.toggle("hidden", !state.needsReconnect);

      state.replayDirReady = Boolean(data.replay_dir_ready);
      state.replays = data.replays || [];

      state.jobs.clear();
      for (const job of data.jobs || []) {
        state.jobs.set(job.id, job);
      }

      updateOBSUI();
      renderJobs();
      renderReplays();
      connectSSE();
    } catch (err) {
      showAlert("Could not connect to the uploader server: " + err.message);
    }
  }

  async function uploadReplay(replayID) {
    showAlert("");
    state.uploadingReplayIDs.add(replayID);
    renderReplays();

    try {
      const resp = await fetch("/api/replays/" + encodeURIComponent(replayID) + "/upload", {
        method: "POST",
        credentials: "same-origin",
      });
      const data = await resp.json().catch(() => ({}));
      if (!resp.ok) {
        if (data.error_code === "reauth_required") {
          state.needsReconnect = true;
          reconnectCard.classList.remove("hidden");
        }
        showAlert(data.error || "Could not start upload (HTTP " + resp.status + ").");
        return;
      }
      if (data.job && data.job.id) {
        state.jobs.set(data.job.id, data.job);
        renderJobs();
        uploadsSection.scrollIntoView({ behavior: "smooth", block: "nearest" });
      }
    } catch (err) {
      showAlert("Network error while starting upload: " + err.message);
    } finally {
      state.uploadingReplayIDs.delete(replayID);
      renderReplays();
    }
  }

  async function retryJob(jobID, btn) {
    showAlert("");
    btn.disabled = true;
    btn.textContent = "Retrying…";
    try {
      const resp = await fetch("/api/jobs/" + encodeURIComponent(jobID) + "/retry", {
        method: "POST",
        credentials: "same-origin",
      });
      const data = await resp.json().catch(() => ({}));
      if (!resp.ok) {
        if (data.error_code === "reauth_required") {
          state.needsReconnect = true;
          reconnectCard.classList.remove("hidden");
        }
        showAlert(data.error || "Retry failed (HTTP " + resp.status + ").");
        btn.disabled = false;
        btn.textContent = "Retry Upload";
        return;
      }
      if (data.job && data.job.id) {
        state.jobs.set(data.job.id, data.job);
        renderJobs();
      }
    } catch (err) {
      showAlert("Network error while retrying upload: " + err.message);
      btn.disabled = false;
      btn.textContent = "Retry Upload";
    }
  }

  async function logout() {
    try {
      await fetch("/auth/logout", { method: "POST", credentials: "same-origin" });
    } finally {
      if (state.eventSource) {
        state.eventSource.close();
        state.eventSource = null;
      }
      window.location.reload();
    }
  }

  refreshBtn.addEventListener("click", refreshReplays);
  logoutBtn.addEventListener("click", logout);

  checkQueryAuthError();
  loadInitialState();
})();
