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
  const exportBtn = document.getElementById("export-btn");
  const exportBtnLabel = document.getElementById("export-btn-label");
  const exportBtnSub = document.getElementById("export-btn-sub");
  const jobsEmpty = document.getElementById("jobs-empty");
  const jobsList = document.getElementById("jobs-list");

  const state = {
    authenticated: false,
    needsReconnect: false,
    obs: { connected: false, replay_buffer_active: false, saving: false, error: "" },
    exportPending: false,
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
    obsPill.classList.remove("obs-ready", "obs-saving", "obs-offline");

    if (!obs.connected) {
      obsPill.classList.add("obs-offline");
      obsText.textContent = "OBS Offline";
    } else if (obs.saving || state.exportPending) {
      obsPill.classList.add("obs-saving");
      obsText.textContent = "Saving replay from OBS…";
    } else if (!obs.replay_buffer_active) {
      obsPill.classList.add("obs-offline");
      obsText.textContent = "OBS Connected · Replay Buffer is OFF";
    } else {
      obsPill.classList.add("obs-ready");
      obsText.textContent = "OBS Ready · Replay Buffer Active";
    }

    const canExport =
      state.authenticated &&
      !state.needsReconnect &&
      !state.exportPending &&
      obs.connected &&
      obs.replay_buffer_active &&
      !obs.saving;

    exportBtn.disabled = !canExport;

    if (state.exportPending || obs.saving) {
      exportBtnLabel.textContent = "Saving Replay…";
      exportBtnSub.textContent = "Writing buffer on the arcade PC";
    } else if (!obs.connected) {
      exportBtnLabel.textContent = "OBS Disconnected";
      exportBtnSub.textContent = "Make sure OBS is running on the cab PC";
    } else if (!obs.replay_buffer_active) {
      exportBtnLabel.textContent = "Replay Buffer Off";
      exportBtnSub.textContent = "Start the Replay Buffer in OBS";
    } else {
      exportBtnLabel.textContent = "Export Replay";
      exportBtnSub.textContent = "Uploads last 15 min · Unlisted";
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
      jobsEmpty.classList.remove("hidden");
      return;
    }
    jobsEmpty.classList.add("hidden");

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
        } else if (msg.type === "job" && msg.data && msg.data.id) {
          state.jobs.set(msg.data.id, msg.data);
          renderJobs();
        }
      } catch (_) {
        // ignore malformed event
      }
    };

    es.onerror = () => {
      // Browser auto-reconnects EventSource; refresh snapshot after reconnect if needed.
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

      state.jobs.clear();
      for (const job of data.jobs || []) {
        state.jobs.set(job.id, job);
      }
      renderJobs();
      updateOBSUI();
      connectSSE();
    } catch (err) {
      showAlert("Could not connect to the uploader server: " + err.message);
    }
  }

  async function triggerExport() {
    showAlert("");
    state.exportPending = true;
    updateOBSUI();

    try {
      const resp = await fetch("/api/export", {
        method: "POST",
        credentials: "same-origin",
      });
      const data = await resp.json().catch(() => ({}));
      if (!resp.ok) {
        if (data.error_code === "reauth_required") {
          state.needsReconnect = true;
          reconnectCard.classList.remove("hidden");
        }
        showAlert(data.error || "Export failed (HTTP " + resp.status + ").");
        return;
      }
      if (data.job && data.job.id) {
        state.jobs.set(data.job.id, data.job);
        renderJobs();
      }
    } catch (err) {
      showAlert("Network error while requesting replay export: " + err.message);
    } finally {
      state.exportPending = false;
      updateOBSUI();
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

  exportBtn.addEventListener("click", triggerExport);
  logoutBtn.addEventListener("click", logout);

  checkQueryAuthError();
  loadInitialState();
})();
