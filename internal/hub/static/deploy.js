(() => {
  "use strict";

  const RECENT_ADMIN_KEY = "stream_cab_recent_admin";

  const STEP_LABELS = {
    release: "Release Tag",
    apis: "Enable GCP APIs",
    firestore: "Firestore Database",
    registry: "Artifact Registry Mirror",
    storage: "Cloud Storage Bucket",
    secrets: "Secret Manager Keys",
    iam: "IAM Permissions",
    cloudrun: "Cloud Run Service",
    scheduler: "Nightly Auto-Update",
    directory: "Hub Directory Entry",
  };

  const state = {
    manualProject: false,
    oauthJSONRaw: "",
    deployResult: null,
    slugTouched: false,
    cfg: {},
  };

  const el = (id) => document.getElementById(id);

  function loadConfig() {
    const meta = document.querySelector('meta[name="stream-cab-hub-config"]');
    if (!meta) return {};
    try {
      return JSON.parse(meta.getAttribute("content") || "{}");
    } catch (_) {
      return {};
    }
  }

  function showError(msg) {
    const banner = el("error-banner");
    if (!msg) {
      banner.textContent = "";
      banner.classList.add("hidden");
      return;
    }
    banner.textContent = msg;
    banner.classList.remove("hidden");
  }

  function show(id, visible) {
    el(id).classList.toggle("hidden", !visible);
  }

  function copyText(text, btn) {
    if (!text) return;
    navigator.clipboard.writeText(text).then(() => {
      const orig = btn.textContent;
      btn.textContent = "Copied!";
      setTimeout(() => { btn.textContent = orig; }, 1400);
    }).catch(() => {});
  }

  function saveRecentAdmin(entry) {
    if (!entry || !entry.slug) return;
    try {
      const raw = localStorage.getItem(RECENT_ADMIN_KEY);
      const prev = raw ? JSON.parse(raw) : [];
      const list = Array.isArray(prev) ? prev.filter((item) => item && item.slug !== entry.slug) : [];
      list.unshift({
        slug: entry.slug,
        name: entry.name || entry.slug,
        api_url: entry.api_url || "",
      });
      localStorage.setItem(RECENT_ADMIN_KEY, JSON.stringify(list.slice(0, 20)));
    } catch (_) {}
  }

  function slugify(input) {
    return input
      .toLowerCase()
      .replace(/[^a-z0-9]+/g, "-")
      .replace(/^-+|-+$/g, "")
      .slice(0, 40);
  }

  function previewURLs(slug) {
    const usersBase = state.cfg.users_base_url || window.location.origin;
    const adminBase = state.cfg.admin_base_url || window.location.origin;
    const player = `${usersBase}/${slug}`;
    const admin = state.cfg.single_host ? `${adminBase}/admin/${slug}` : `${adminBase}/${slug}`;
    return { player, admin };
  }

  function renderSlugPreview(slug) {
    const preview = el("slug-preview");
    if (!slug) {
      preview.classList.add("hidden");
      return;
    }
    const { player, admin } = previewURLs(slug);
    el("preview-player-url").textContent = player;
    el("preview-admin-url").textContent = admin;
    preview.classList.remove("hidden");
  }

  function renderSlugPill(kind, text) {
    const pill = el("slug-status-pill");
    if (!text) {
      pill.textContent = "";
      pill.className = "pill hidden";
      return;
    }
    pill.textContent = text;
    pill.className = `pill ${kind}`;
  }

  let slugTimer = null;
  function scheduleSlugCheck() {
    clearTimeout(slugTimer);
    const slug = el("slug").value.trim().toLowerCase();
    renderSlugPreview(slug);
    if (!slug) {
      renderSlugPill("", "");
      return;
    }
    renderSlugPill("", "Checking…");
    slugTimer = setTimeout(async () => {
      try {
        const res = await fetch(`/api/directory/check?slug=${encodeURIComponent(slug)}`);
        if (!res.ok) {
          renderSlugPill("warn", "Could not verify availability");
          return;
        }
        const data = await res.json();
        if (el("slug").value.trim().toLowerCase() !== slug) return;
        if (data.available) {
          renderSlugPill("ok", "Available");
        } else if (data.owned_by_you) {
          renderSlugPill("warn", "Owned by you (will update)");
        } else {
          renderSlugPill("err", data.error || "Already taken");
        }
      } catch (_) {
        renderSlugPill("warn", "Could not verify availability");
      }
    }, 250);
  }

  function selectedProjectID() {
    if (state.manualProject) {
      return el("project-manual").value.trim().toLowerCase();
    }
    return el("project-select").value.trim().toLowerCase();
  }

  function renderBillingPill(status) {
    const pill = el("billing-pill");
    pill.replaceChildren();
    if (!status || !status.project_id) {
      pill.classList.add("hidden");
      return;
    }
    pill.classList.remove("hidden", "ok", "warn");
    if (status.billing_enabled === true) {
      pill.classList.add("ok");
      pill.textContent = "Billing enabled";
    } else if (status.billing_enabled === false) {
      pill.classList.add("warn");
      const msg = document.createTextNode("Billing disabled — ");
      const link = document.createElement("a");
      link.href = `https://console.cloud.google.com/billing/linkedaccount?project=${encodeURIComponent(status.project_id)}`;
      link.target = "_blank";
      link.rel = "noopener noreferrer";
      link.textContent = "Enable billing ↗";
      pill.append(msg, link);
    } else {
      pill.textContent = status.message || "Billing status unchecked";
    }
  }

  let billingTimer = null;
  function scheduleBillingCheck() {
    clearTimeout(billingTimer);
    const pid = selectedProjectID();
    if (!pid || pid.length < 6) {
      renderBillingPill(null);
      return;
    }
    billingTimer = setTimeout(async () => {
      try {
        const res = await fetch(`/api/billing?project_id=${encodeURIComponent(pid)}`);
        if (!res.ok) return;
        const data = await res.json();
        if (selectedProjectID() === pid) {
          renderBillingPill(data);
        }
      } catch (_) {}
    }, 300);
  }

  async function loadProjects() {
    const sel = el("project-select");
    sel.replaceChildren();
    const loading = document.createElement("option");
    loading.value = "";
    loading.textContent = "Loading projects…";
    sel.appendChild(loading);
    try {
      const res = await fetch("/api/projects");
      if (!res.ok) {
        setManualMode(true);
        showError("Could not list GCP projects automatically. Enter your Project ID manually below.");
        return;
      }
      const data = await res.json();
      const projects = data.projects || [];
      sel.replaceChildren();
      if (projects.length === 0) {
        setManualMode(true);
        return;
      }
      const placeholder = document.createElement("option");
      placeholder.value = "";
      placeholder.textContent = "Select a project…";
      sel.appendChild(placeholder);
      for (const p of projects) {
        const opt = document.createElement("option");
        opt.value = p.project_id;
        opt.textContent = p.name && p.name !== p.project_id
          ? `${p.name} (${p.project_id})`
          : p.project_id;
        sel.appendChild(opt);
      }
    } catch (_) {
      setManualMode(true);
    }
  }

  function setManualMode(manual) {
    state.manualProject = manual;
    show("project-select", !manual);
    show("refresh-projects-btn", !manual);
    show("project-manual", manual);
    el("toggle-manual-btn").textContent = manual
      ? "Choose from project list"
      : "Enter Project ID manually";
    scheduleBillingCheck();
  }

  function upsertProgressItem(ev) {
    const list = el("progress-list");
    let item = document.getElementById(`step-row-${ev.step}`);
    if (!item) {
      item = document.createElement("li");
      item.id = `step-row-${ev.step}`;
      const dot = document.createElement("span");
      dot.className = "status-dot";
      const body = document.createElement("div");
      const title = document.createElement("div");
      title.className = "step-title";
      title.textContent = STEP_LABELS[ev.step] || ev.step;
      const msg = document.createElement("div");
      msg.className = "step-msg";
      body.append(title, msg);
      item.append(dot, body);
      list.appendChild(item);
    }
    item.className = `progress-item ${ev.status || "running"}`;
    const msgEl = item.querySelector(".step-msg");
    if (msgEl) msgEl.textContent = ev.message || "";
  }

  function renderOriginsList(result) {
    const grid = el("origins-grid");
    grid.replaceChildren();
    const seen = new Set();
    const origins = [];
    for (const candidate of [state.cfg.users_base_url, state.cfg.admin_base_url, result.service_url || result.public_url]) {
      if (!candidate) continue;
      try {
        const origin = new URL(candidate).origin;
        if (!seen.has(origin)) {
          seen.add(origin);
          origins.push(origin);
        }
      } catch (_) {}
    }
    origins.forEach((origin, idx) => {
      const item = document.createElement("div");
      item.className = "uri-item";
      const label = document.createElement("span");
      label.className = "url-label";
      label.textContent = origins.length > 1
        ? `Authorized JavaScript origin ${idx + 1}`
        : "Authorized JavaScript origin";
      const row = document.createElement("div");
      row.className = "copy-row";
      const code = document.createElement("code");
      code.className = "mono";
      code.textContent = origin;
      const copyBtn = document.createElement("button");
      copyBtn.type = "button";
      copyBtn.className = "btn btn-secondary btn-sm";
      copyBtn.textContent = "Copy";
      copyBtn.addEventListener("click", () => copyText(origin, copyBtn));
      row.append(code, copyBtn);
      item.append(label, row);
      grid.appendChild(item);
    });
  }

  function renderComplete(result) {
    state.deployResult = result;
    show("step-complete", true);

    const playerURL = result.player_url || result.public_url;
    const adminURL = result.admin_url || result.public_url;
    const playerLink = el("player-url-link");
    playerLink.href = playerURL;
    playerLink.textContent = playerURL;
    el("backend-url-sub").textContent = `Cloud Run backend: ${result.service_url || result.public_url}`;

    el("consent-link").href = result.consent_url;
    el("create-oauth-link").href = result.create_oauth_url;
    el("callback-uri").textContent = result.callback_url;
    renderOriginsList(result);
    el("manage-arcade-btn").href = adminURL;

    if (result.slug) {
      saveRecentAdmin({
        slug: result.slug,
        name: result.arcade_name || result.slug,
        api_url: result.service_url || result.public_url,
      });
    }

    const badge = el("complete-badge");
    if (result.oauth_ready) {
      badge.textContent = "Complete";
      badge.classList.add("done");
      el("complete-title").textContent = "Your arcade is live!";
      show("oauth-setup-panel", false);
      show("all-done-panel", true);
    } else {
      badge.textContent = "Step 2 of 2";
      badge.classList.remove("done");
      el("complete-title").textContent = "Finish one-time Google OAuth setup";
      show("oauth-setup-panel", true);
      show("all-done-panel", false);
    }
  }

  async function handleDeploySubmit(e) {
    e.preventDefault();
    showError("");

    const projectID = selectedProjectID();
    if (!projectID) {
      showError("Please select or enter a GCP Project ID.");
      return;
    }
    const slug = el("slug").value.trim().toLowerCase();
    const arcadeName = el("arcade-name").value.trim();
    if (!slug || !arcadeName) {
      showError("Please enter both an Arcade Name and a URL Slug.");
      return;
    }

    const payload = {
      arcade_name: arcadeName,
      slug,
      project_id: projectID,
      region: el("region").value,
      service_name: el("service-name").value.trim(),
      admin_emails: el("admin-emails").value.trim(),
      timezone: el("timezone").value.trim(),
      title_prefix: el("title-prefix").value.trim(),
      auto_update: el("auto-update").checked,
    };

    const btn = el("deploy-btn");
    btn.disabled = true;
    el("progress-list").replaceChildren();
    show("step-progress", true);
    show("step-complete", false);

    try {
      const res = await fetch("/api/deploy", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(payload),
      });
      if (!res.ok) {
        const errData = await res.json().catch(() => ({}));
        showError(errData.error || `Deploy failed (HTTP ${res.status}).`);
        return;
      }

      const reader = res.body.getReader();
      const decoder = new TextDecoder();
      let buf = "";

      while (true) {
        const { value, done } = await reader.read();
        if (done) break;
        buf += decoder.decode(value, { stream: true });
        const chunks = buf.split("\n\n");
        buf = chunks.pop() || "";

        for (const chunk of chunks) {
          let eventName = "message";
          const dataLines = [];
          for (const line of chunk.split("\n")) {
            if (line.startsWith("event:")) {
              eventName = line.slice(6).trim();
            } else if (line.startsWith("data:")) {
              dataLines.push(line.slice(5).trim());
            }
          }
          if (dataLines.length === 0) continue;
          const parsed = JSON.parse(dataLines.join("\n"));
          if (eventName === "progress") {
            upsertProgressItem(parsed);
          } else if (eventName === "error") {
            showError(parsed.error || "Deployment failed.");
          } else if (eventName === "complete") {
            renderComplete(parsed);
          }
        }
      }
    } catch (err) {
      showError(`Connection interrupted during deploy: ${err.message}`);
    } finally {
      btn.disabled = false;
    }
  }

  function handleOAuthFile(file) {
    if (!file) return;
    const reader = new FileReader();
    reader.onload = () => {
      state.oauthJSONRaw = String(reader.result || "");
      el("dropzone").classList.add("loaded");
      el("dropzone-text").textContent = `Loaded ${file.name} — ready to save straight to Secret Manager`;
    };
    reader.readAsText(file);
  }

  async function handleOAuthSubmit(e) {
    e.preventDefault();
    showError("");
    const result = state.deployResult;
    if (!result) return;

    const clientID = el("oauth-client-id").value.trim();
    const clientSecret = el("oauth-client-secret").value.trim();
    if (!state.oauthJSONRaw && (!clientID || !clientSecret)) {
      showError("Drop client_secret_*.json or enter both Client ID and Client Secret.");
      return;
    }

    const btn = el("save-oauth-btn");
    btn.disabled = true;
    btn.textContent = "Saving to Secret Manager…";

    try {
      const res = await fetch("/api/oauth", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({
          project_id: result.project_id,
          region: result.region,
          service_name: result.service_name,
          public_url: result.public_url,
          oauth_json: state.oauthJSONRaw,
          client_id: clientID,
          client_secret: clientSecret,
        }),
      });
      const data = await res.json().catch(() => ({}));
      if (!res.ok) {
        showError(data.error || `Failed to save OAuth credentials (HTTP ${res.status}).`);
        return;
      }
      state.oauthJSONRaw = "";
      el("oauth-client-secret").value = "";
      result.oauth_ready = true;
      renderComplete(result);
    } catch (err) {
      showError(`Network error: ${err.message}`);
    } finally {
      btn.disabled = false;
      btn.textContent = "Save to Secret Manager & Finish";
    }
  }

  async function logout() {
    await fetch("/api/logout", { method: "POST" }).catch(() => {});
    window.location.href = "/deploy";
  }

  async function init() {
    state.cfg = loadConfig();
    const adminHome = state.cfg.single_host ? "/admin" : "/";
    el("home-link").href = adminHome;
    el("back-admin-btn").href = adminHome;
    el("footer-admin-home").href = adminHome;

    if (state.cfg.github_repo) {
      el("footer-repo").href = `https://github.com/${state.cfg.github_repo}`;
      el("daemon-cmd").textContent = `irm https://raw.githubusercontent.com/${state.cfg.github_repo}/main/scripts/install-daemon.ps1 | iex`;
    }

    const params = new URLSearchParams(window.location.search);
    if (params.get("auth_error")) {
      showError(`Google Sign-In failed (${params.get("auth_error")}). Please try again.`);
      window.history.replaceState({}, "", "/deploy");
    }

    try {
      const tz = Intl.DateTimeFormat().resolvedOptions().timeZone;
      if (tz) el("timezone").value = tz;
    } catch (_) {
      el("timezone").value = "America/New_York";
    }

    el("arcade-name").addEventListener("input", () => {
      if (!state.slugTouched) {
        el("slug").value = slugify(el("arcade-name").value);
        scheduleSlugCheck();
      }
    });
    el("slug").addEventListener("input", () => {
      state.slugTouched = el("slug").value.trim() !== "";
      scheduleSlugCheck();
    });

    el("refresh-projects-btn").addEventListener("click", loadProjects);
    el("toggle-manual-btn").addEventListener("click", () => setManualMode(!state.manualProject));
    el("project-select").addEventListener("change", scheduleBillingCheck);
    el("project-manual").addEventListener("input", scheduleBillingCheck);
    el("deploy-form").addEventListener("submit", handleDeploySubmit);
    el("oauth-form").addEventListener("submit", handleOAuthSubmit);
    el("logout-btn").addEventListener("click", logout);
    el("done-revoke-btn").addEventListener("click", logout);

    el("copy-player-url").addEventListener("click", (e) => copyText(el("player-url-link").textContent, e.currentTarget));
    el("copy-callback").addEventListener("click", (e) => copyText(el("callback-uri").textContent, e.currentTarget));
    el("copy-daemon-cmd").addEventListener("click", (e) => copyText(el("daemon-cmd").textContent, e.currentTarget));

    const dropzone = el("dropzone");
    const fileInput = el("json-file-input");
    dropzone.addEventListener("click", () => fileInput.click());
    dropzone.addEventListener("keydown", (e) => {
      if (e.key === "Enter" || e.key === " ") {
        e.preventDefault();
        fileInput.click();
      }
    });
    fileInput.addEventListener("change", () => {
      if (fileInput.files && fileInput.files[0]) handleOAuthFile(fileInput.files[0]);
    });
    dropzone.addEventListener("dragover", (e) => {
      e.preventDefault();
      dropzone.classList.add("dragover");
    });
    dropzone.addEventListener("dragleave", () => dropzone.classList.remove("dragover"));
    dropzone.addEventListener("drop", (e) => {
      e.preventDefault();
      dropzone.classList.remove("dragover");
      if (e.dataTransfer.files && e.dataTransfer.files[0]) handleOAuthFile(e.dataTransfer.files[0]);
    });

    const res = await fetch("/api/me");
    const me = await res.json();

    state.cfg.users_base_url = me.users_base_url || state.cfg.users_base_url;
    state.cfg.admin_base_url = me.admin_base_url || state.cfg.admin_base_url;
    if (typeof me.single_host === "boolean") state.cfg.single_host = me.single_host;

    if (me.version) {
      el("footer-version").textContent = `Stream Cab Hub ${me.version}`;
    }
    if (me.default_region) {
      const regionSel = el("region");
      if ([...regionSel.options].some((o) => o.value === me.default_region)) {
        regionSel.value = me.default_region;
      }
    }

    if (!me.oauth_configured) {
      show("hub-oauth-pending", true);
      show("signin-btn", false);
    }

    if (!me.authenticated) {
      show("step-signin", true);
      return;
    }

    show("step-signin", false);
    show("user-bar", true);
    show("step-config", true);

    el("user-name").textContent = me.name || me.email;
    el("user-email").textContent = me.email;
    if (me.picture) {
      el("user-avatar").src = me.picture;
      show("user-avatar", true);
    }
    if (!el("admin-emails").value && me.email) {
      el("admin-emails").value = me.email;
    }

    await loadProjects();
    if (me.last_deploy) {
      renderComplete(me.last_deploy);
    }
  }

  init().catch((err) => showError(`Failed to initialize deploy wizard: ${err.message}`));
})();
