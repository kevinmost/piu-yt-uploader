(() => {
  const brandTitle = document.getElementById("brand-title");
  const brandSubtitle = document.getElementById("brand-subtitle");
  const hubNavLink = document.getElementById("hub-nav-link");
  const alertBanner = document.getElementById("alert-banner");
  const signedOutView = document.getElementById("signed-out-view");
  const oauthPendingNotice = document.getElementById("oauth-pending-notice");
  const googleSigninBtn = document.getElementById("google-signin-btn");
  const signedInView = document.getElementById("signed-in-view");
  const userAvatar = document.getElementById("user-avatar");
  const userName = document.getElementById("user-name");
  const userEmail = document.getElementById("user-email");
  const manageCabsLink = document.getElementById("manage-cabs-link");
  const adminToggleBtn = document.getElementById("admin-toggle-btn");
  const logoutBtn = document.getElementById("logout-btn");
  const reconnectCard = document.getElementById("reconnect-card");
  const reconnectBtn = document.getElementById("reconnect-btn");
  const noAccessView = document.getElementById("no-access-view");
  const noAccessEmail = document.getElementById("no-access-email");
  const adminDeniedCard = document.getElementById("admin-denied-card");
  const adminDeniedEmail = document.getElementById("admin-denied-email");
  const adminDeniedPlayerLink = document.getElementById("admin-denied-player-link");
  const playerView = document.getElementById("player-view");
  const cabSelect = document.getElementById("cab-select");
  const cabStatusPill = document.getElementById("cab-status-pill");
  const cabStatusText = document.getElementById("cab-status-text");
  const triggerZone = document.getElementById("trigger-zone");
  const triggerBtn = document.getElementById("trigger-btn");
  const triggerLabel = document.getElementById("trigger-label");
  const triggerSub = document.getElementById("trigger-sub");
  const uploadsSection = document.getElementById("uploads-section");
  const jobsList = document.getElementById("jobs-list");
  const refreshBtn = document.getElementById("refresh-btn");
  const replaysEmpty = document.getElementById("replays-empty");
  const replaysList = document.getElementById("replays-list");

  // Admin elements
  const adminView = document.getElementById("admin-view");
  const adminRefreshBtn = document.getElementById("admin-refresh-btn");
  const adminLastUpdated = document.getElementById("admin-last-updated");
  const playerLinkCard = document.getElementById("player-link-card");
  const playerLinkCopyBtn = document.getElementById("player-link-copy-btn");
  const playerLinkURL = document.getElementById("player-link-url");
  const playerLinkFallback = document.getElementById("player-link-fallback");
  const serverVersionMeta = document.getElementById("server-version-meta");
  const checkUpdatesBtn = document.getElementById("check-updates-btn");
  const updateServerBtn = document.getElementById("update-server-btn");
  const serverUpdateStatus = document.getElementById("server-update-status");
  const tokenRevealCard = document.getElementById("token-reveal-card");
  const tokenRevealValue = document.getElementById("token-reveal-value");
  const tokenCopyBtn = document.getElementById("token-copy-btn");
  const createCabCard = document.getElementById("create-cab-card");
  const newCabID = document.getElementById("new-cab-id");
  const newCabName = document.getElementById("new-cab-name");
  const createCabBtn = document.getElementById("create-cab-btn");
  const adminCabsList = document.getElementById("admin-cabs-list");
  const adminUsersList = document.getElementById("admin-users-list");

  function trimTrailingSlash(url) {
    return String(url || "").trim().replace(/\/+$/, "");
  }

  function parseHubConfig() {
    const meta = document.querySelector('meta[name="stream-cab-hub"]');
    if (!meta) return null;
    const raw = meta.getAttribute("content") || "";
    if (!raw.trim()) return null;
    try {
      const cfg = JSON.parse(raw);
      const apiBase = trimTrailingSlash(cfg.api_base);
      if (!apiBase) return null;
      return {
        apiBase,
        arcadeSlug: String(cfg.arcade_slug || "").trim(),
        arcadeName: String(cfg.arcade_name || "").trim(),
        mode: cfg.mode === "admin" ? "admin" : "player",
        usersBaseURL: trimTrailingSlash(cfg.users_base_url),
        adminBaseURL: trimTrailingSlash(cfg.admin_base_url),
      };
    } catch (_) {
      return null;
    }
  }

  const hub = parseHubConfig();
  const isFederated = Boolean(hub && hub.apiBase);
  const apiBase = isFederated ? hub.apiBase : "";
  const tokenStorageKey = isFederated ? "stream_cab_token::" + apiBase : "";
  const selectedCabStorageKey = isFederated ? "stream_cab_selected_cab::" + apiBase : "stream_cab_selected_cab";

  function getStoredToken() {
    if (!isFederated) return "";
    try { return window.localStorage.getItem(tokenStorageKey) || ""; } catch (_) { return ""; }
  }

  function setStoredToken(tok) {
    if (!isFederated) return;
    try {
      if (tok) window.localStorage.setItem(tokenStorageKey, tok);
      else window.localStorage.removeItem(tokenStorageKey);
    } catch (_) {}
  }

  function loginURL() {
    if (!isFederated) return "/auth/google/login";
    const returnTo = window.location.origin + window.location.pathname;
    return apiBase + "/auth/google/login?return_to=" + encodeURIComponent(returnTo);
  }

  function playerArcadeURL() {
    if (!isFederated || !hub.usersBaseURL || !hub.arcadeSlug) return "";
    return hub.usersBaseURL + "/" + encodeURIComponent(hub.arcadeSlug);
  }

  function adminArcadeURL() {
    if (!isFederated || !hub.adminBaseURL || !hub.arcadeSlug) return "";
    if (hub.usersBaseURL && hub.adminBaseURL === hub.usersBaseURL) {
      return hub.adminBaseURL + "/admin/" + encodeURIComponent(hub.arcadeSlug);
    }
    return hub.adminBaseURL + "/" + encodeURIComponent(hub.arcadeSlug);
  }

  function mediaURL(signedOrRelative, fallbackPath) {
    const target = signedOrRelative || fallbackPath || "";
    if (!target) return "";
    if (/^https?:\/\//i.test(target)) return target;
    return apiBase + target;
  }

  function apiFetch(path, opts = {}) {
    const url = /^https?:\/\//i.test(path) ? path : apiBase + path;
    const headers = new Headers(opts.headers || {});
    if (isFederated) {
      const tok = getStoredToken();
      if (tok && !headers.has("Authorization")) {
        headers.set("Authorization", "Bearer " + tok);
      }
      return fetch(url, { ...opts, headers, credentials: "omit" });
    }
    return fetch(url, { ...opts, headers, credentials: "same-origin" });
  }

  function persistRecentArcade() {
    if (!isFederated) return;
    const key = hub.mode === "admin" ? "stream_cab_recent_admin" : "stream_cab_recent_player";
    try {
      const raw = window.localStorage.getItem(key);
      const list = raw ? JSON.parse(raw) : [];
      const arr = Array.isArray(list) ? list : [];
      const entry = {
        slug: hub.arcadeSlug,
        name: hub.arcadeName || hub.arcadeSlug || "Arcade",
        api_base: apiBase,
        lastVisited: new Date().toISOString(),
      };
      const filtered = arr.filter((item) => {
        if (!item || typeof item !== "object") return false;
        if (entry.slug && item.slug === entry.slug) return false;
        if (!entry.slug && item.api_base === entry.api_base) return false;
        return true;
      });
      filtered.unshift(entry);
      window.localStorage.setItem(key, JSON.stringify(filtered.slice(0, 12)));
    } catch (_) {}
  }

  function applyHubChrome() {
    const authHref = loginURL();
    googleSigninBtn.href = authHref;
    if (reconnectBtn) reconnectBtn.href = authHref;

    if (!isFederated) return;

    const displayName = hub.arcadeName || hub.arcadeSlug || "Stream Cab";
    if (brandTitle) brandTitle.textContent = displayName;
    if (brandSubtitle) {
      brandSubtitle.textContent =
        hub.mode === "admin" ? "Stream Cab · Admin Console" : "Stream Cab · Preview & upload replays";
    }
    document.title = displayName + (hub.mode === "admin" ? " Admin — Stream Cab" : " — Stream Cab");

    if (hubNavLink) {
      hubNavLink.href = "/";
      hubNavLink.textContent = hub.mode === "admin" ? "← All Arcades" : "Switch Arcade";
      hubNavLink.classList.remove("hidden");
    }

    if (hub.mode === "player" && manageCabsLink) {
      const admURL = adminArcadeURL();
      if (admURL) manageCabsLink.href = admURL;
    }

    if (hub.mode === "admin") {
      const pURL = playerArcadeURL();
      if (adminDeniedPlayerLink) adminDeniedPlayerLink.href = pURL || apiBase || "/";
      if (playerLinkCard) {
        const shownURL = pURL || apiBase;
        playerLinkURL.href = shownURL;
        playerLinkURL.textContent = shownURL;
        playerLinkFallback.textContent = pURL ? "Direct backend fallback: " + apiBase : "";
        playerLinkCard.classList.remove("hidden");
      }
    }

    persistRecentArcade();
  }

  async function consumeAuthCodeHash() {
    if (!isFederated) return;
    const hash = window.location.hash || "";
    if (!hash || !hash.includes("auth_code=")) return;
    const params = new URLSearchParams(hash.slice(1));
    const code = params.get("auth_code");
    if (!code) return;

    // Immediately strip auth_code from URL bar / history before exchanging.
    window.history.replaceState({}, "", window.location.pathname + window.location.search);

    try {
      const resp = await fetch(apiBase + "/api/auth/exchange", {
        method: "POST",
        credentials: "omit",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ code }),
      });
      const data = await resp.json().catch(() => ({}));
      if (!resp.ok || !data.session_token) {
        showAlert(data.error || "Could not complete sign-in. Please try again.");
        return;
      }
      setStoredToken(data.session_token);
    } catch (err) {
      showAlert("Network error completing sign-in: " + err.message);
    }
  }

  const state = {
    user: null,
    cabs: [],
    selectedCabID: "",
    replays: [],
    jobs: new Map(),
    uploadingReplayIDs: new Set(),
    showingAdmin: false,
    triggerBusy: false,
    pollTimer: null,
    adminPollTimer: null,
    adminCabCards: new Map(),
    adminUsersKey: "",
    serverVersion: "",
    desiredDaemonVersion: "",
    latestVersion: "",
    canSelfUpdate: false,
    versionChecked: false,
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
    params.delete("auth_error");
    const qs = params.toString();
    window.history.replaceState({}, "", window.location.pathname + (qs ? "?" + qs : "") + window.location.hash);
  }

  function formatBytes(n) {
    if (!n || n <= 0) return "0 MB";
    if (n >= 1024 * 1024 * 1024) return (n / (1024 * 1024 * 1024)).toFixed(2) + " GB";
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
    if (isToday) return "Today · " + timeStr;
    const dayStr = d.toLocaleDateString([], { weekday: "short", month: "short", day: "numeric" });
    return dayStr + " · " + timeStr;
  }

  function selectedCab() {
    return state.cabs.find((c) => c.id === state.selectedCabID) || null;
  }

  function updateCabBarUI() {
    const cab = selectedCab();
    if (!cab) return;

    cabStatusPill.classList.remove("obs-ready", "obs-warn", "obs-offline");
    if (!cab.online) {
      cabStatusPill.classList.add("obs-offline");
      cabStatusText.textContent = "Cab Offline · Showing synced replays";
    } else if (!cab.obs_connected) {
      cabStatusPill.classList.add("obs-warn");
      cabStatusText.textContent = "Cab Online · OBS disconnected";
    } else if (!cab.replay_buffer_active) {
      cabStatusPill.classList.add("obs-warn");
      cabStatusText.textContent = "Cab Online · OBS Replay Buffer OFF";
    } else {
      cabStatusPill.classList.add("obs-ready");
      cabStatusText.textContent = "Cab Online · OBS Replay Buffer Ready";
    }

    if (cab.can_trigger) {
      triggerZone.classList.remove("hidden");
      const canNow = cab.online && cab.obs_connected && cab.replay_buffer_active && !state.triggerBusy;
      triggerBtn.disabled = !canNow;
      if (state.triggerBusy) {
        triggerLabel.textContent = "Saving Replay on Cab…";
        triggerSub.textContent = "Waiting for OBS + 5-min time-lapse generation";
      } else if (!cab.online || !cab.obs_connected || !cab.replay_buffer_active) {
        triggerLabel.textContent = "Save Replay Now";
        triggerSub.textContent = "Waiting for cab daemon & OBS Replay Buffer";
      } else {
        triggerLabel.textContent = "Save Replay Now";
        triggerSub.textContent = "Triggers OBS Replay Buffer on " + cab.name;
      }
    } else {
      triggerZone.classList.add("hidden");
    }
  }

  function createPlayIcon() {
    const svgNS = "http://www.w3.org/2000/svg";
    const svg = document.createElementNS(svgNS, "svg");
    svg.setAttribute("viewBox", "0 0 24 24");
    svg.setAttribute("width", "22");
    svg.setAttribute("height", "22");
    const poly = document.createElementNS(svgNS, "polygon");
    poly.setAttribute("points", "6,4 20,12 6,20");
    poly.setAttribute("fill", "#ffffff");
    svg.appendChild(poly);
    return svg;
  }

  function openTimelapsePlayer(mediaWrap, cabID, replay) {
    mediaWrap.textContent = "";
    mediaWrap.style.cursor = "default";

    const video = document.createElement("video");
    video.className = "replay-video";
    video.controls = true;
    video.playsInline = true;
    video.muted = true;
    video.loop = true;
    video.autoplay = true;
    video.preload = "auto";
    if (replay.has_thumb) {
      video.poster = mediaURL(
        replay.thumb_url,
        "/api/cabs/" + encodeURIComponent(cabID) + "/replays/" + encodeURIComponent(replay.id) + "/thumb"
      );
    }
    video.src = mediaURL(
      replay.timelapse_url,
      "/api/cabs/" + encodeURIComponent(cabID) + "/replays/" + encodeURIComponent(replay.id) + "/timelapse"
    );
    mediaWrap.appendChild(video);
  }

  function renderReplays() {
    replaysList.textContent = "";
    const cab = selectedCab();
    if (!cab) return;

    if (!state.replays || state.replays.length === 0) {
      replaysEmpty.classList.remove("hidden");
      replaysEmpty.textContent =
        "No saved replays from the last 48 hours for " + cab.name + ". Press the cab's replay button after your set and it will sync here automatically.";
      return;
    }
    replaysEmpty.classList.add("hidden");

    for (const replay of state.replays) {
      const card = document.createElement("article");
      card.className = "replay-card";

      const mediaWrap = document.createElement("div");
      mediaWrap.className = "replay-media";

      if (replay.has_thumb) {
        const img = document.createElement("img");
        img.className = "replay-thumb";
        img.loading = "lazy";
        img.alt = "Replay thumbnail";
        img.src = mediaURL(
          replay.thumb_url,
          "/api/cabs/" + encodeURIComponent(cab.id) + "/replays/" + encodeURIComponent(replay.id) + "/thumb"
        );
        mediaWrap.appendChild(img);
      } else {
        const ph = document.createElement("div");
        ph.className = "replay-placeholder";
        ph.textContent = replay.has_timelapse ? "Tap to play 5-min time-lapse" : "Saved replay";
        mediaWrap.appendChild(ph);
      }

      if (replay.has_timelapse) {
        const overlay = document.createElement("div");
        overlay.className = "play-overlay";
        const circle = document.createElement("div");
        circle.className = "play-circle";
        circle.appendChild(createPlayIcon());
        overlay.appendChild(circle);
        mediaWrap.appendChild(overlay);

        const tlTag = document.createElement("span");
        tlTag.className = "tl-tag";
        tlTag.textContent = "5-min time-lapse";
        mediaWrap.appendChild(tlTag);

        mediaWrap.addEventListener("click", () => openTimelapsePlayer(mediaWrap, cab.id, replay), { once: true });
      } else {
        mediaWrap.style.cursor = "default";
      }

      if (replay.duration_sec > 0) {
        const dur = document.createElement("span");
        dur.className = "duration-tag";
        dur.textContent = formatDuration(replay.duration_sec);
        mediaWrap.appendChild(dur);
      }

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
      uploadBtn.disabled = (state.user && state.user.needs_reconnect) || busy;
      uploadBtn.textContent = busy ? "Queueing Upload…" : "Upload to My YouTube (Unlisted)";
      uploadBtn.addEventListener("click", () => uploadReplay(cab.id, replay.id));

      body.appendChild(header);
      body.appendChild(uploadBtn);
      card.appendChild(mediaWrap);
      card.appendChild(body);
      replaysList.appendChild(card);
    }
  }

  function badgeText(job) {
    switch (job.status) {
      case "queued": return "Queued";
      case "trimming": return "Trimming";
      case "uploading":
        if (job.bytes_total > 0) {
          return "Uploading " + Math.min(99, Math.round((job.bytes_uploaded / job.bytes_total) * 100)) + "%";
        }
        return "Uploading";
      case "done": return "Unlisted ✓";
      case "failed": return "Failed";
      default: return job.status;
    }
  }

  function hasActiveJobs() {
    for (const j of state.jobs.values()) {
      if (j.status === "queued" || j.status === "trimming" || j.status === "uploading") {
        return true;
      }
    }
    return false;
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
      if (job.cab_name) metaParts.push(job.cab_name);
      if (job.duration_sec > 0) metaParts.push(formatDuration(job.duration_sec));
      if (job.trimmed) metaParts.push("start-trimmed");
      if (job.bytes_total > 0) metaParts.push(formatBytes(job.bytes_total));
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
          fill.style.width = Math.min(100, Math.round((job.bytes_uploaded / job.bytes_total) * 100)) + "%";
        } else {
          fill.classList.add("indeterminate");
        }
        track.appendChild(fill);
        card.appendChild(track);

        const detail = document.createElement("div");
        detail.className = "job-detail";
        if (job.status === "uploading" && job.bytes_total > 0) {
          detail.textContent = formatBytes(job.bytes_uploaded) + " / " + formatBytes(job.bytes_total) + " — " + (job.status_detail || "Uploading…");
        } else {
          detail.textContent = job.status_detail || "Working…";
        }
        card.appendChild(detail);
      }

      if (job.status === "done" && job.youtube_video_id) {
        const actions = document.createElement("div");
        actions.className = "job-actions";

        const studio = document.createElement("a");
        studio.className = "btn btn-primary";
        studio.href = "https://studio.youtube.com/video/" + encodeURIComponent(job.youtube_video_id) + "/edit";
        studio.target = "_blank";
        studio.rel = "noopener noreferrer";
        studio.textContent = "Edit in YouTube Studio";

        const watch = document.createElement("a");
        watch.className = "btn btn-secondary";
        watch.href = "https://youtu.be/" + encodeURIComponent(job.youtube_video_id);
        watch.target = "_blank";
        watch.rel = "noopener noreferrer";
        watch.textContent = "Watch Unlisted";

        actions.appendChild(studio);
        actions.appendChild(watch);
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
          reconnect.href = loginURL();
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
        if (actions.childNodes.length > 0) card.appendChild(actions);
      }

      jobsList.appendChild(card);
    }

    ensureJobPolling();
  }

  function ensureJobPolling() {
    if (hasActiveJobs() && !state.pollTimer) {
      state.pollTimer = setInterval(() => {
        if (document.visibilityState === "visible") {
          refreshMeQuietly();
        }
      }, 2500);
    } else if (!hasActiveJobs() && state.pollTimer) {
      clearInterval(state.pollTimer);
      state.pollTimer = null;
    }
  }

  async function refreshMeQuietly() {
    try {
      const resp = await apiFetch("/api/me");
      if (!resp.ok) return;
      const data = await resp.json();
      if (!data.authenticated) return;
      state.cabs = data.cabs || [];
      state.jobs.clear();
      for (const j of data.jobs || []) state.jobs.set(j.id, j);
      if (state.cabs.length > 0) {
        if (!state.cabs.some((c) => c.id === state.selectedCabID)) {
          state.selectedCabID = state.cabs[0].id;
        }
        cabSelect.textContent = "";
        for (const c of state.cabs) {
          const opt = document.createElement("option");
          opt.value = c.id;
          opt.textContent = c.name;
          cabSelect.appendChild(opt);
        }
        cabSelect.value = state.selectedCabID;
        cabSelect.classList.toggle("hidden", state.cabs.length <= 1);
      } else {
        state.selectedCabID = "";
        cabSelect.textContent = "";
        cabSelect.classList.add("hidden");
      }
      updateCabBarUI();
      renderJobs();
    } catch (_) {}
  }

  async function loadReplaysForSelectedCab() {
    const cab = selectedCab();
    if (!cab) return;
    refreshBtn.disabled = true;
    try {
      const resp = await apiFetch("/api/cabs/" + encodeURIComponent(cab.id) + "/replays");
      if (!resp.ok) return;
      const data = await resp.json();
      if (data.cab) {
        const idx = state.cabs.findIndex((c) => c.id === data.cab.id);
        if (idx >= 0) state.cabs[idx] = data.cab;
      }
      state.replays = data.replays || [];
      updateCabBarUI();
      renderReplays();
    } finally {
      refreshBtn.disabled = false;
    }
  }

  async function loadInitialState() {
    try {
      const resp = await apiFetch("/api/me");
      if (!resp.ok) throw new Error("HTTP " + resp.status);
      const data = await resp.json();

      if (!data.authenticated) {
        if (isFederated && getStoredToken()) {
          setStoredToken("");
        }
        signedInView.classList.add("hidden");
        signedOutView.classList.remove("hidden");
        const configured = data.oauth_configured !== false;
        oauthPendingNotice.classList.toggle("hidden", configured);
        googleSigninBtn.classList.toggle("hidden", !configured);
        return;
      }

      signedOutView.classList.add("hidden");
      signedInView.classList.remove("hidden");

      state.user = data.user || {};
      userName.textContent = state.user.name || state.user.email || "Google User";
      userEmail.textContent = state.user.email || "";
      if (state.user.picture) {
        userAvatar.src = state.user.picture;
        userAvatar.classList.remove("hidden");
      } else {
        userAvatar.classList.add("hidden");
      }
      reconnectCard.classList.toggle("hidden", !state.user.needs_reconnect);

      if (isFederated) {
        adminToggleBtn.classList.add("hidden");
        if (hub.mode === "player" && manageCabsLink) {
          manageCabsLink.classList.toggle("hidden", !state.user.is_admin || !adminArcadeURL());
        }
      } else {
        adminToggleBtn.classList.toggle("hidden", !state.user.is_admin);
        if (manageCabsLink) manageCabsLink.classList.add("hidden");
      }

      state.cabs = data.cabs || [];
      state.jobs.clear();
      for (const j of data.jobs || []) state.jobs.set(j.id, j);

      if (isFederated && hub.mode === "admin") {
        playerView.classList.add("hidden");
        noAccessView.classList.add("hidden");
        if (state.user.is_admin) {
          if (adminDeniedCard) adminDeniedCard.classList.add("hidden");
          setAdminMode(true);
        } else {
          adminView.classList.add("hidden");
          if (adminDeniedEmail) adminDeniedEmail.textContent = state.user.email || "";
          if (adminDeniedCard) adminDeniedCard.classList.remove("hidden");
        }
        return;
      }

      if (adminDeniedCard) adminDeniedCard.classList.add("hidden");

      if (state.cabs.length === 0) {
        playerView.classList.add("hidden");
        noAccessEmail.textContent = state.user.email || "";
        noAccessView.classList.remove("hidden");
        if (!isFederated && state.user.is_admin) {
          setAdminMode(true);
        }
        return;
      }

      noAccessView.classList.add("hidden");
      playerView.classList.remove("hidden");

      const savedCab = window.localStorage.getItem(selectedCabStorageKey);
      if (savedCab && state.cabs.some((c) => c.id === savedCab)) {
        state.selectedCabID = savedCab;
      } else {
        state.selectedCabID = state.cabs[0].id;
      }

      cabSelect.textContent = "";
      for (const c of state.cabs) {
        const opt = document.createElement("option");
        opt.value = c.id;
        opt.textContent = c.name;
        cabSelect.appendChild(opt);
      }
      cabSelect.value = state.selectedCabID;
      cabSelect.classList.toggle("hidden", state.cabs.length <= 1);

      updateCabBarUI();
      renderJobs();
      await loadReplaysForSelectedCab();
    } catch (err) {
      showAlert("Could not load app state: " + err.message);
    }
  }

  async function uploadReplay(cabID, replayID) {
    showAlert("");
    state.uploadingReplayIDs.add(replayID);
    renderReplays();
    try {
      const resp = await apiFetch(
        "/api/cabs/" + encodeURIComponent(cabID) + "/replays/" + encodeURIComponent(replayID) + "/upload",
        { method: "POST" }
      );
      const data = await resp.json().catch(() => ({}));
      if (!resp.ok) {
        if (data.error_code === "reauth_required") reconnectCard.classList.remove("hidden");
        showAlert(data.error || "Failed to queue upload.");
        return;
      }
      if (data.job) {
        state.jobs.set(data.job.id, data.job);
        renderJobs();
        uploadsSection.scrollIntoView({ behavior: "smooth", block: "nearest" });
      }
    } catch (err) {
      showAlert("Network error: " + err.message);
    } finally {
      state.uploadingReplayIDs.delete(replayID);
      renderReplays();
    }
  }

  async function triggerSaveReplay() {
    const cab = selectedCab();
    if (!cab) return;
    showAlert("");
    state.triggerBusy = true;
    updateCabBarUI();
    try {
      const resp = await apiFetch("/api/cabs/" + encodeURIComponent(cab.id) + "/trigger-save", {
        method: "POST",
      });
      const data = await resp.json().catch(() => ({}));
      if (!resp.ok) {
        showAlert(data.error || "Could not trigger replay save.");
        state.triggerBusy = false;
        updateCabBarUI();
        return;
      }
      const cmdID = data.command && data.command.id;
      if (!cmdID) {
        state.triggerBusy = false;
        updateCabBarUI();
        return;
      }
      // Poll command completion up to 65 seconds.
      const deadline = Date.now() + 65000;
      while (Date.now() < deadline) {
        await new Promise((r) => setTimeout(r, 2000));
        const cResp = await apiFetch("/api/commands/" + encodeURIComponent(cmdID));
        if (!cResp.ok) break;
        const cData = await cResp.json();
        const st = cData.command && cData.command.status;
        if (st === "done") {
          await loadReplaysForSelectedCab();
          break;
        }
        if (st === "failed") {
          showAlert(cData.command.error_message || "Cab failed to save replay.");
          break;
        }
      }
    } catch (err) {
      showAlert("Error triggering save: " + err.message);
    } finally {
      state.triggerBusy = false;
      updateCabBarUI();
    }
  }

  async function retryJob(jobID, btn) {
    showAlert("");
    btn.disabled = true;
    btn.textContent = "Retrying…";
    try {
      const resp = await apiFetch("/api/jobs/" + encodeURIComponent(jobID) + "/retry", {
        method: "POST",
      });
      const data = await resp.json().catch(() => ({}));
      if (!resp.ok) {
        if (data.error_code === "reauth_required") reconnectCard.classList.remove("hidden");
        showAlert(data.error || "Retry failed.");
        btn.disabled = false;
        btn.textContent = "Retry Upload";
        return;
      }
      if (data.job) {
        state.jobs.set(data.job.id, data.job);
        renderJobs();
      }
    } catch (err) {
      showAlert("Network error: " + err.message);
      btn.disabled = false;
      btn.textContent = "Retry Upload";
    }
  }

  // --- Admin UI ---

  async function copyText(text) {
    if (navigator.clipboard && navigator.clipboard.writeText) {
      try {
        await navigator.clipboard.writeText(text);
        return true;
      } catch (_) {}
    }
    const ta = document.createElement("textarea");
    ta.value = text;
    ta.setAttribute("readonly", "");
    ta.style.position = "fixed";
    ta.style.opacity = "0";
    document.body.appendChild(ta);
    ta.select();
    let ok = false;
    try { ok = document.execCommand("copy"); } catch (_) {}
    ta.remove();
    return ok;
  }

  function formatSeenAgo(iso) {
    if (!iso) return "";
    const d = new Date(iso);
    if (Number.isNaN(d.getTime()) || d.getUTCFullYear() <= 1970) return "";
    const diffSec = Math.max(0, Math.floor((Date.now() - d.getTime()) / 1000));
    if (diffSec < 60) return diffSec + "s ago";
    if (diffSec < 3600) return Math.floor(diffSec / 60) + "m ago";
    if (diffSec < 86400) return Math.floor(diffSec / 3600) + "h ago";
    return Math.floor(diffSec / 86400) + "d ago";
  }

  function createHealthBadge(kind, label) {
    const badge = document.createElement("span");
    badge.className = "health-badge health-" + kind;
    const dot = document.createElement("span");
    dot.className = "hdot";
    dot.setAttribute("aria-hidden", "true");
    const txt = document.createElement("span");
    txt.textContent = label;
    badge.appendChild(dot);
    badge.appendChild(txt);
    return badge;
  }

  function updateAdminCardHealth(entry, cab) {
    entry.cab = cab;
    if (!entry.dirty) {
      entry.titleEl.textContent = (cab.name || cab.id) + " (" + cab.id + ")";
    }

    entry.healthBarEl.textContent = "";

    // 1. Daemon status badge (highlights lockstep version sync if server is tagged and cab differs)
    if (cab.online) {
      const seen = formatSeenAgo(cab.last_seen_at) || "0s ago";
      const desired = state.desiredDaemonVersion || "";
      const daemonVer = cab.daemon_version || "";
      if (desired && daemonVer !== desired) {
        const shownVer = daemonVer || "unknown";
        entry.healthBarEl.appendChild(
          createHealthBadge("warn", "Daemon " + shownVer + " → syncing to " + desired + " (" + seen + ")")
        );
      } else {
        const ver = daemonVer ? " · " + daemonVer : "";
        entry.healthBarEl.appendChild(
          createHealthBadge("ok", "Daemon Online (seen " + seen + ver + ")")
        );
      }
    } else {
      const seen = formatSeenAgo(cab.last_seen_at);
      entry.healthBarEl.appendChild(
        createHealthBadge("err", seen ? "Daemon Offline (last seen " + seen + ")" : "Daemon Offline (Never connected)")
      );
    }

    // 2. OBS badge
    if (cab.online && cab.obs_connected) {
      const obsVer = cab.obs_version ? " (" + cab.obs_version + ")" : "";
      entry.healthBarEl.appendChild(createHealthBadge("ok", "OBS Connected" + obsVer));
    } else {
      entry.healthBarEl.appendChild(createHealthBadge("err", "OBS Disconnected"));
    }

    // 3. Replay Buffer badge
    if (cab.online && cab.obs_connected && cab.replay_buffer_active) {
      entry.healthBarEl.appendChild(createHealthBadge("ok", "Replay Buffer Active"));
    } else {
      entry.healthBarEl.appendChild(createHealthBadge("warn", "Replay Buffer OFF"));
    }

    // 4. Synced replays count badge
    const count = Number(cab.recent_replays_count || 0);
    entry.healthBarEl.appendChild(
      createHealthBadge("info", count + (count === 1 ? " replay (48h)" : " replays (48h)"))
    );

    // Update Test Trigger button state (unless a test is currently running)
    if (!entry.testing) {
      const canTest = Boolean(cab.online && cab.obs_connected && cab.replay_buffer_active);
      entry.testBtn.disabled = !canTest;
      if (!canTest) {
        let reason = "OBS Replay Buffer is OFF";
        if (!cab.online) reason = "Daemon is offline";
        else if (!cab.obs_connected) reason = "OBS is disconnected";
        entry.testBtn.title = "Cannot test trigger: " + reason;
        entry.testHintEl.textContent = reason;
        entry.testHintEl.classList.remove("hidden");
      } else {
        entry.testBtn.title = "Send save_replay to daemon and verify OBS saves & syncs a replay";
        entry.testHintEl.textContent = "";
        entry.testHintEl.classList.add("hidden");
      }
    }
  }

  function setAdminTestResult(entry, kind, text) {
    entry.testResultEl.className = "admin-test-result test-" + kind;
    entry.testResultEl.textContent = text;
    entry.testResultEl.classList.remove("hidden");
  }

  async function runAdminTestTrigger(entry) {
    if (entry.testing) return;
    entry.testing = true;
    entry.testBtn.disabled = true;
    entry.testBtn.textContent = "Testing…";
    setAdminTestResult(entry, "pending", "Sending save_replay to daemon…");

    try {
      const resp = await apiFetch("/api/cabs/" + encodeURIComponent(entry.cab.id) + "/trigger-save", {
        method: "POST",
      });
      const data = await resp.json().catch(() => ({}));
      if (!resp.ok) {
        setAdminTestResult(entry, "err", "✗ Failed: " + (data.error || "HTTP " + resp.status));
        return;
      }
      const cmdID = data.command && data.command.id;
      if (!cmdID) {
        setAdminTestResult(entry, "err", "✗ Failed: Server did not return a command ID");
        return;
      }

      const deadline = Date.now() + 65000;
      let finished = false;
      while (Date.now() < deadline) {
        await new Promise((r) => setTimeout(r, 1500));
        const cResp = await apiFetch("/api/commands/" + encodeURIComponent(cmdID));
        if (!cResp.ok) {
          setAdminTestResult(entry, "err", "✗ Failed: Could not check command status (HTTP " + cResp.status + ")");
          finished = true;
          break;
        }
        const cData = await cResp.json().catch(() => ({}));
        const cmd = cData.command || {};
        if (cmd.status === "done") {
          const rid = cmd.result_replay_id ? " " + cmd.result_replay_id : "";
          setAdminTestResult(entry, "ok", "✓ Daemon triggered OBS & synced replay" + rid);
          finished = true;
          loadAdminOverview({ silent: true });
          break;
        }
        if (cmd.status === "failed") {
          setAdminTestResult(entry, "err", "✗ Failed: " + (cmd.error_message || "Cab failed to save replay"));
          finished = true;
          break;
        }
      }
      if (!finished) {
        setAdminTestResult(entry, "err", "✗ Failed: Timed out waiting for cab daemon");
      }
    } catch (err) {
      setAdminTestResult(entry, "err", "✗ Failed: " + err.message);
    } finally {
      entry.testing = false;
      entry.testBtn.textContent = "Test Trigger OBS Save";
      updateAdminCardHealth(entry, entry.cab);
    }
  }

  function buildAdminCabCard(cab) {
    const card = document.createElement("div");
    card.className = "card";
    card.dataset.cabId = cab.id;

    const titleEl = document.createElement("h3");
    titleEl.style.margin = "0 0 4px";
    titleEl.style.fontSize = "1rem";
    titleEl.textContent = (cab.name || cab.id) + " (" + cab.id + ")";
    card.appendChild(titleEl);

    const healthBarEl = document.createElement("div");
    healthBarEl.className = "health-bar";
    card.appendChild(healthBarEl);

    const testRow = document.createElement("div");
    testRow.className = "admin-test-row";

    const testBtn = document.createElement("button");
    testBtn.type = "button";
    testBtn.className = "btn btn-secondary btn-sm";
    testBtn.textContent = "Test Trigger OBS Save";

    const testHintEl = document.createElement("span");
    testHintEl.className = "admin-test-hint hidden";

    testRow.appendChild(testBtn);
    testRow.appendChild(testHintEl);
    card.appendChild(testRow);

    const testResultEl = document.createElement("div");
    testResultEl.className = "admin-test-result hidden";
    testResultEl.setAttribute("role", "status");
    card.appendChild(testResultEl);

    const nameLbl = document.createElement("label");
    nameLbl.className = "field-label";
    nameLbl.textContent = "Display Name";
    const nameInput = document.createElement("input");
    nameInput.className = "input";
    nameInput.value = cab.name || "";

    const allowLbl = document.createElement("label");
    allowLbl.className = "field-label";
    allowLbl.textContent = "View & Upload Allowlist (one Google email per line)";
    const allowTa = document.createElement("textarea");
    allowTa.className = "textarea";
    allowTa.value = (cab.allowed_emails || []).join("\n");

    const trigLbl = document.createElement("label");
    trigLbl.className = "field-label";
    trigLbl.textContent = "Remote Trigger Save Allowlist (separate allowlist — can trigger OBS SaveReplayBuffer)";
    const trigTa = document.createElement("textarea");
    trigTa.className = "textarea";
    trigTa.value = (cab.trigger_emails || []).join("\n");

    const admLbl = document.createElement("label");
    admLbl.className = "field-label";
    admLbl.textContent = "Cab Admins (can edit allowlists & rotate token)";
    const admTa = document.createElement("textarea");
    admTa.className = "textarea";
    admTa.value = (cab.admin_emails || []).join("\n");

    const entry = {
      card,
      titleEl,
      healthBarEl,
      testBtn,
      testHintEl,
      testResultEl,
      nameInput,
      allowTa,
      trigTa,
      admTa,
      dirty: false,
      testing: false,
      cab,
    };

    const markDirty = () => { entry.dirty = true; };
    nameInput.addEventListener("input", markDirty);
    allowTa.addEventListener("input", markDirty);
    trigTa.addEventListener("input", markDirty);
    admTa.addEventListener("input", markDirty);

    testBtn.addEventListener("click", () => runAdminTestTrigger(entry));

    const actions = document.createElement("div");
    actions.className = "admin-cab-actions";

    const saveBtn = document.createElement("button");
    saveBtn.type = "button";
    saveBtn.className = "btn btn-primary btn-sm";
    saveBtn.textContent = "Save Allowlists";
    saveBtn.addEventListener("click", async () => {
      showAlert("");
      saveBtn.disabled = true;
      saveBtn.textContent = "Saving…";
      const parseLines = (s) => s.split(/[\r\n,]+/).map((x) => x.trim()).filter(Boolean);
      try {
        const uResp = await apiFetch("/api/admin/cabs/" + encodeURIComponent(cab.id), {
          method: "PUT",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify({
            name: nameInput.value,
            allowed_emails: parseLines(allowTa.value),
            trigger_emails: parseLines(trigTa.value),
            admin_emails: parseLines(admTa.value),
          }),
        });
        const uData = await uResp.json().catch(() => ({}));
        if (uResp.ok) {
          entry.dirty = false;
          if (uData.cab) {
            nameInput.value = uData.cab.name || "";
            allowTa.value = (uData.cab.allowed_emails || []).join("\n");
            trigTa.value = (uData.cab.trigger_emails || []).join("\n");
            admTa.value = (uData.cab.admin_emails || []).join("\n");
            titleEl.textContent = (uData.cab.name || cab.id) + " (" + cab.id + ")";
          }
          saveBtn.textContent = "Saved ✓";
          refreshMeQuietly();
        } else {
          showAlert(uData.error || "Failed to update cab.");
          saveBtn.textContent = "Save Failed";
        }
      } catch (err) {
        showAlert("Network error saving cab: " + err.message);
        saveBtn.textContent = "Save Failed";
      } finally {
        saveBtn.disabled = false;
        setTimeout(() => { saveBtn.textContent = "Save Allowlists"; }, 1800);
      }
    });

    const rotBtn = document.createElement("button");
    rotBtn.type = "button";
    rotBtn.className = "btn btn-secondary btn-sm";
    rotBtn.textContent = "Rotate Cab Token";
    rotBtn.addEventListener("click", async () => {
      if (!window.confirm("Rotate daemon token for " + cab.id + "? The existing cab PC will disconnect until updated.")) return;
      const rResp = await apiFetch("/api/admin/cabs/" + encodeURIComponent(cab.id) + "/rotate-token", {
        method: "POST",
      });
      const rData = await rResp.json().catch(() => ({}));
      if (rResp.ok && rData.cab_token) {
        revealToken(rData.cab_token);
      } else {
        showAlert(rData.error || "Failed to rotate token");
      }
    });

    actions.appendChild(saveBtn);
    actions.appendChild(rotBtn);

    if (cab.can_delete) {
      const delBtn = document.createElement("button");
      delBtn.type = "button";
      delBtn.className = "btn btn-danger btn-sm";
      delBtn.textContent = "Delete Cab";
      delBtn.addEventListener("click", async () => {
        const displayName = entry.cab.name || cab.id;
        if (!window.confirm("Permanently delete cab \"" + displayName + "\" (" + cab.id + ")? Its synced replay metadata will be removed and its daemon token will stop working.")) {
          return;
        }
        showAlert("");
        delBtn.disabled = true;
        delBtn.textContent = "Deleting…";
        try {
          const dResp = await apiFetch("/api/admin/cabs/" + encodeURIComponent(cab.id), {
            method: "DELETE",
          });
          const dData = await dResp.json().catch(() => ({}));
          if (!dResp.ok) {
            showAlert(dData.error || "Failed to delete cab.");
            delBtn.disabled = false;
            delBtn.textContent = "Delete Cab";
            return;
          }
          card.remove();
          state.adminCabCards.delete(cab.id);
          await loadAdminOverview({ silent: true });
          await refreshMeQuietly();
        } catch (err) {
          showAlert("Network error deleting cab: " + err.message);
          delBtn.disabled = false;
          delBtn.textContent = "Delete Cab";
        }
      });
      actions.appendChild(delBtn);
    }

    card.appendChild(nameLbl);
    card.appendChild(nameInput);
    card.appendChild(allowLbl);
    card.appendChild(allowTa);
    card.appendChild(trigLbl);
    card.appendChild(trigTa);
    card.appendChild(admLbl);
    card.appendChild(admTa);
    card.appendChild(actions);

    updateAdminCardHealth(entry, cab);
    return entry;
  }

  function renderAdminUsers(users) {
    const key = JSON.stringify((users || []).map((u) => [u.email || "", u.name || ""]));
    if (key === state.adminUsersKey) return;
    state.adminUsersKey = key;

    adminUsersList.textContent = "";
    if (!users || users.length === 0) {
      adminUsersList.textContent = "No users have signed in yet.";
      return;
    }

    for (const u of users) {
      const row = document.createElement("div");
      row.className = "admin-user-row";

      const label = document.createElement("div");
      label.className = "admin-user-label";

      const emailSpan = document.createElement("span");
      emailSpan.className = "admin-user-email";
      emailSpan.textContent = u.email || "";
      label.appendChild(emailSpan);

      if (u.name) {
        const nameSpan = document.createElement("span");
        nameSpan.className = "admin-user-name";
        nameSpan.textContent = "(" + u.name + ")";
        label.appendChild(nameSpan);
      }

      const copyBtn = document.createElement("button");
      copyBtn.type = "button";
      copyBtn.className = "btn btn-ghost btn-xs";
      copyBtn.textContent = "Copy";
      copyBtn.title = "Copy " + (u.email || "");
      copyBtn.addEventListener("click", async () => {
        if (!u.email) return;
        await copyText(u.email);
        copyBtn.textContent = "Copied ✓";
        setTimeout(() => { copyBtn.textContent = "Copy"; }, 1500);
      });

      row.appendChild(label);
      row.appendChild(copyBtn);
      adminUsersList.appendChild(row);
    }
  }

  function startAdminPolling() {
    if (state.adminPollTimer) return;
    state.adminPollTimer = setInterval(() => {
      if (state.showingAdmin && document.visibilityState === "visible") {
        loadAdminOverview({ silent: true });
      }
    }, 5000);
  }

  function stopAdminPolling() {
    if (state.adminPollTimer) {
      clearInterval(state.adminPollTimer);
      state.adminPollTimer = null;
    }
  }

  function setAdminMode(on) {
    state.showingAdmin = on;
    adminToggleBtn.textContent = on ? "Back to Replays" : "Admin";
    adminView.classList.toggle("hidden", !on);
    if (on) {
      playerView.classList.add("hidden");
      noAccessView.classList.add("hidden");
      loadAdminOverview({ silent: false });
      startAdminPolling();
    } else {
      stopAdminPolling();
      if (state.cabs.length > 0) {
        noAccessView.classList.add("hidden");
        playerView.classList.remove("hidden");
        loadReplaysForSelectedCab();
      } else {
        playerView.classList.add("hidden");
        noAccessEmail.textContent = (state.user && state.user.email) || "";
        noAccessView.classList.remove("hidden");
      }
    }
  }

  function revealToken(token) {
    tokenRevealValue.textContent = token;
    tokenRevealCard.classList.remove("hidden");
    tokenRevealCard.scrollIntoView({ behavior: "smooth", block: "nearest" });
  }

  async function loadAdminOverview(opts = {}) {
    const { silent = false } = opts;
    if (!silent) {
      adminRefreshBtn.disabled = true;
      adminRefreshBtn.textContent = "Refreshing…";
    }
    try {
      const resp = await apiFetch("/api/admin/overview");
      if (!resp.ok) throw new Error("HTTP " + resp.status);
      const data = await resp.json();

      createCabCard.classList.toggle("hidden", !data.is_global_admin);

      if (typeof data.server_version === "string") state.serverVersion = data.server_version;
      if (typeof data.desired_daemon_version === "string") state.desiredDaemonVersion = data.desired_daemon_version;
      state.canSelfUpdate = Boolean(data.can_self_update);
      renderServerVersionCard();
      if (!state.versionChecked) {
        state.versionChecked = true;
        checkServerVersion(false);
      }

      const cabs = data.cabs || [];
      const seenIDs = new Set();

      // Remove empty placeholder if present and we have cabs
      const existingEmpty = adminCabsList.querySelector(".admin-cabs-empty");
      if (existingEmpty && cabs.length > 0) {
        existingEmpty.remove();
      }

      for (const cab of cabs) {
        seenIDs.add(cab.id);
        const existing = state.adminCabCards.get(cab.id);
        if (existing) {
          // Only update health badges, trigger state, and title; preserve user's unsaved form edits!
          updateAdminCardHealth(existing, cab);
        } else {
          const entry = buildAdminCabCard(cab);
          state.adminCabCards.set(cab.id, entry);
          adminCabsList.appendChild(entry.card);
        }
      }

      // Remove cards for deleted/removed cabs
      for (const [cabID, entry] of state.adminCabCards.entries()) {
        if (!seenIDs.has(cabID)) {
          entry.card.remove();
          state.adminCabCards.delete(cabID);
        }
      }

      if (cabs.length === 0 && !adminCabsList.querySelector(".admin-cabs-empty")) {
        const empty = document.createElement("div");
        empty.className = "card empty-card admin-cabs-empty";
        empty.textContent = "No cabs configured yet. Create your first cab above to generate a daemon token.";
        adminCabsList.appendChild(empty);
      }

      renderAdminUsers(data.recent_users || []);

      const nowStr = new Date().toLocaleTimeString([], { hour: "numeric", minute: "2-digit", second: "2-digit" });
      adminLastUpdated.textContent = "Updated " + nowStr + " · auto-refreshes every 5s";
    } catch (err) {
      if (!silent) {
        showAlert("Failed to load admin overview: " + err.message);
      }
    } finally {
      if (!silent) {
        adminRefreshBtn.disabled = false;
        adminRefreshBtn.textContent = "Refresh Status";
      }
    }
  }

  function setServerUpdateStatus(kind, text) {
    if (!text) {
      serverUpdateStatus.className = "admin-test-result hidden";
      serverUpdateStatus.textContent = "";
      return;
    }
    serverUpdateStatus.className = "admin-test-result test-" + kind;
    serverUpdateStatus.textContent = text;
    serverUpdateStatus.classList.remove("hidden");
  }

  function renderServerVersionCard() {
    const running = state.serverVersion || "unknown";
    const latest = state.latestVersion || "";
    const parts = ["Running " + running];
    if (latest) {
      if (latest === running) {
        parts.push("up to date");
      } else {
        parts.push("latest release: " + latest);
      }
    }
    if (state.desiredDaemonVersion) {
      parts.push("daemons sync to " + state.desiredDaemonVersion);
    }
    serverVersionMeta.textContent = parts.join(" · ");

    const showUpdate = Boolean(state.canSelfUpdate && latest && latest !== running);
    updateServerBtn.classList.toggle("hidden", !showUpdate);
    if (showUpdate) {
      updateServerBtn.textContent = "Update Server to " + latest;
    }
  }

  async function checkServerVersion(force) {
    checkUpdatesBtn.disabled = true;
    checkUpdatesBtn.textContent = "Checking…";
    if (force) setServerUpdateStatus("", "");
    try {
      const url = force ? "/api/admin/version?force=1" : "/api/admin/version";
      const resp = await apiFetch(url);
      const data = await resp.json().catch(() => ({}));
      if (!resp.ok) {
        if (force) setServerUpdateStatus("err", "✗ Could not check updates: " + (data.error || "HTTP " + resp.status));
        return;
      }
      if (typeof data.server_version === "string") state.serverVersion = data.server_version;
      if (typeof data.desired_daemon_version === "string") state.desiredDaemonVersion = data.desired_daemon_version;
      if (typeof data.latest_version === "string") state.latestVersion = data.latest_version;
      state.canSelfUpdate = Boolean(data.can_self_update);
      renderServerVersionCard();
      if (data.check_error) {
        if (force) setServerUpdateStatus("err", "✗ GitHub check failed: " + data.check_error);
      } else if (force) {
        if (data.update_available) {
          setServerUpdateStatus("pending", "Update available: " + data.latest_version + (state.canSelfUpdate ? " — click Update Server to roll out." : " — ask a global admin to update."));
        } else {
          setServerUpdateStatus("ok", "✓ Server is up to date (" + (data.server_version || "unknown") + ").");
        }
      }
    } catch (err) {
      if (force) setServerUpdateStatus("err", "✗ Network error: " + err.message);
    } finally {
      checkUpdatesBtn.disabled = false;
      checkUpdatesBtn.textContent = "Check for Updates";
    }
  }

  async function triggerServerUpdate() {
    const target = state.latestVersion;
    if (!target) return;
    if (!window.confirm("Update Cloud Run server from " + (state.serverVersion || "current") + " to " + target + "? Connected cab daemons will automatically sync to " + target + " after the new revision is live.")) {
      return;
    }
    updateServerBtn.disabled = true;
    updateServerBtn.textContent = "Updating…";
    setServerUpdateStatus("pending", "Rolling Cloud Run to " + target + "…");
    try {
      const resp = await apiFetch("/api/admin/server-update", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ tag: target }),
      });
      const data = await resp.json().catch(() => ({}));
      if (!resp.ok) {
        setServerUpdateStatus("err", "✗ Update failed: " + (data.error || "HTTP " + resp.status));
        return;
      }
      if (!data.updated) {
        setServerUpdateStatus("ok", "✓ Already running " + (data.to_version || target) + ".");
        return;
      }
      setServerUpdateStatus("ok", "✓ Rollout started for " + data.to_version + ". Refresh in ~30 seconds; cab daemons will sync automatically once it is live.");
    } catch (err) {
      setServerUpdateStatus("err", "✗ Network error: " + err.message);
    } finally {
      updateServerBtn.disabled = false;
      renderServerVersionCard();
    }
  }

  checkUpdatesBtn.addEventListener("click", () => checkServerVersion(true));
  updateServerBtn.addEventListener("click", triggerServerUpdate);

  adminRefreshBtn.addEventListener("click", () => {
    showAlert("");
    loadAdminOverview({ silent: false });
  });

  createCabBtn.addEventListener("click", async () => {
    showAlert("");
    const id = newCabID.value.trim().toLowerCase();
    const name = newCabName.value.trim();
    if (!id) {
      showAlert("Enter a Cab ID (e.g. main-cab-1).");
      return;
    }
    createCabBtn.disabled = true;
    try {
      const resp = await apiFetch("/api/admin/cabs", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ id, name }),
      });
      const data = await resp.json().catch(() => ({}));
      if (!resp.ok) {
        showAlert(data.error || "Failed to create cab.");
        return;
      }
      newCabID.value = "";
      newCabName.value = "";
      if (data.cab_token) revealToken(data.cab_token);
      await loadAdminOverview({ silent: true });
      await refreshMeQuietly();
    } finally {
      createCabBtn.disabled = false;
    }
  });

  tokenCopyBtn.addEventListener("click", async () => {
    await copyText(tokenRevealValue.textContent || "");
    tokenCopyBtn.textContent = "Copied ✓";
    setTimeout(() => { tokenCopyBtn.textContent = "Copy Token"; }, 1500);
  });

  if (playerLinkCopyBtn && playerLinkURL) {
    playerLinkCopyBtn.addEventListener("click", async () => {
      await copyText(playerLinkURL.textContent || "");
      playerLinkCopyBtn.textContent = "Copied ✓";
      setTimeout(() => { playerLinkCopyBtn.textContent = "Copy Link"; }, 1500);
    });
  }

  cabSelect.addEventListener("change", () => {
    state.selectedCabID = cabSelect.value;
    window.localStorage.setItem(selectedCabStorageKey, state.selectedCabID);
    updateCabBarUI();
    loadReplaysForSelectedCab();
  });

  adminToggleBtn.addEventListener("click", () => setAdminMode(!state.showingAdmin));
  refreshBtn.addEventListener("click", loadReplaysForSelectedCab);
  triggerBtn.addEventListener("click", triggerSaveReplay);
  logoutBtn.addEventListener("click", async () => {
    stopAdminPolling();
    try { await apiFetch("/auth/logout", { method: "POST" }); }
    finally {
      setStoredToken("");
      window.location.reload();
    }
  });

  (async () => {
    applyHubChrome();
    checkQueryAuthError();
    await consumeAuthCodeHash();
    await loadInitialState();
  })();
})();
