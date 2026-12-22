(() => {
  "use strict";

  const STORAGE_KEY = "stream_cab_recent_admin";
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

  function showStatus(msg) {
    const banner = el("status-banner");
    if (!msg) {
      banner.textContent = "";
      banner.classList.add("hidden");
      return;
    }
    banner.textContent = msg;
    banner.classList.remove("hidden");
  }

  function readRecent() {
    try {
      const raw = localStorage.getItem(STORAGE_KEY);
      const list = raw ? JSON.parse(raw) : [];
      return Array.isArray(list) ? list : [];
    } catch (_) {
      return [];
    }
  }

  function writeRecent(list) {
    try {
      localStorage.setItem(STORAGE_KEY, JSON.stringify(list.slice(0, 20)));
    } catch (_) {}
  }

  function upsertRecent(entry) {
    if (!entry || !entry.slug) return;
    const list = readRecent().filter((item) => item && item.slug !== entry.slug);
    list.unshift({ slug: entry.slug, name: entry.name || entry.slug, api_url: entry.api_url || "" });
    writeRecent(list);
  }

  const cfg = loadConfig();

  function managePath(slug) {
    const enc = encodeURIComponent(slug);
    return cfg.single_host ? `/admin/${enc}` : `/${enc}`;
  }

  function removeRecent(slug) {
    writeRecent(readRecent().filter((item) => item && item.slug !== slug));
    renderRecent();
  }

  function renderRecent() {
    const list = readRecent();
    const card = el("recent-card");
    const container = el("recent-list");
    container.replaceChildren();
    if (list.length === 0) {
      card.classList.add("hidden");
      return;
    }
    const prefix = cfg.single_host
      ? `${cfg.admin_host || window.location.host}/admin`
      : `${cfg.admin_host || window.location.host}`;
    for (const item of list) {
      if (!item || !item.slug) continue;
      const row = document.createElement("div");
      row.className = "recent-item";

      const meta = document.createElement("div");
      meta.className = "recent-meta";
      const name = document.createElement("div");
      name.className = "recent-name";
      name.textContent = item.name || item.slug;
      const slug = document.createElement("div");
      slug.className = "recent-slug";
      slug.textContent = `${prefix}/${item.slug}`;
      meta.append(name, slug);

      const actions = document.createElement("div");
      actions.className = "recent-actions";
      const manageBtn = document.createElement("a");
      manageBtn.className = "btn btn-secondary btn-sm";
      manageBtn.href = managePath(item.slug);
      manageBtn.textContent = "Manage";
      const removeBtn = document.createElement("button");
      removeBtn.type = "button";
      removeBtn.className = "btn btn-ghost btn-sm";
      removeBtn.textContent = "Remove";
      removeBtn.addEventListener("click", () => removeRecent(item.slug));
      actions.append(manageBtn, removeBtn);

      row.append(meta, actions);
      container.appendChild(row);
    }
    card.classList.remove("hidden");
  }

  const hostPrefix = cfg.single_host
    ? `${cfg.admin_host || window.location.host}/admin /`
    : `${cfg.admin_host || window.location.host} /`;
  el("host-prefix").textContent = hostPrefix;

  const playersLink = el("players-link");
  if (cfg.single_host) {
    playersLink.href = "/";
  } else if (cfg.users_base_url) {
    playersLink.href = cfg.users_base_url;
  }
  if (cfg.version) {
    el("footer-version").textContent = `Stream Cab Hub ${cfg.version}`;
  }

  renderRecent();

  el("slug-form").addEventListener("submit", async (e) => {
    e.preventDefault();
    showError("");
    const slug = el("slug-input").value.trim().toLowerCase();
    if (!slug) {
      showError("Enter an arcade slug to manage.");
      return;
    }
    const btn = el("open-slug-btn");
    btn.disabled = true;
    try {
      const res = await fetch(`/api/directory/${encodeURIComponent(slug)}`);
      const data = await res.json().catch(() => ({}));
      if (!res.ok) {
        showError(data.error || `No arcade found at /${slug}.`);
        return;
      }
      upsertRecent(data);
      window.location.href = managePath(data.slug || slug);
    } catch (_) {
      window.location.href = managePath(slug);
    } finally {
      btn.disabled = false;
    }
  });

  // Check if user already has an active /deploy session before showing the manual register form.
  // Never initiates OAuth or requests cloud-platform scope from Admin Home.
  const drawer = el("register-drawer");
  let authChecked = false;
  drawer.addEventListener("toggle", async () => {
    if (!drawer.open || authChecked) return;
    authChecked = true;
    try {
      const res = await fetch("/api/me");
      if (!res.ok) return;
      const me = await res.json();
      if (me.authenticated) {
        el("register-auth-hint").textContent = `Signed in as ${me.email}. Link an existing HTTPS backend below.`;
        el("register-form").classList.remove("hidden");
      }
    } catch (_) {}
  });

  el("register-form").addEventListener("submit", async (e) => {
    e.preventDefault();
    showError("");
    showStatus("");
    const btn = el("reg-submit-btn");
    btn.disabled = true;
    try {
      const res = await fetch("/api/directory", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({
          name: el("reg-name").value.trim(),
          slug: el("reg-slug").value.trim().toLowerCase(),
          api_url: el("reg-api-url").value.trim(),
        }),
      });
      const data = await res.json().catch(() => ({}));
      if (!res.ok) {
        showError(data.error || `Registration failed (HTTP ${res.status}).`);
        return;
      }
      upsertRecent({ slug: data.slug, name: data.name, api_url: data.api_url });
      renderRecent();
      showStatus(`Registered ${data.name} at ${data.player_url} (manage at ${data.admin_url}).`);
      el("register-form").reset();
    } catch (err) {
      showError(`Network error: ${err.message}`);
    } finally {
      btn.disabled = false;
    }
  });
})();
