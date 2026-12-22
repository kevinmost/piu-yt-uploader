(() => {
  "use strict";

  const STORAGE_KEY = "stream_cab_recent_player";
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

  function removeRecent(slug) {
    writeRecent(readRecent().filter((item) => item && item.slug !== slug));
    renderRecent(cfg);
  }

  function renderRecent(cfg) {
    const list = readRecent();
    const card = el("recent-card");
    const container = el("recent-list");
    container.replaceChildren();
    if (list.length === 0) {
      card.classList.add("hidden");
      return;
    }
    const host = (cfg && cfg.users_host) || window.location.host;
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
      slug.textContent = `${host}/${item.slug}`;
      meta.append(name, slug);

      const actions = document.createElement("div");
      actions.className = "recent-actions";
      const openBtn = document.createElement("a");
      openBtn.className = "btn btn-secondary btn-sm";
      openBtn.href = `/${encodeURIComponent(item.slug)}`;
      openBtn.textContent = "Open";
      const removeBtn = document.createElement("button");
      removeBtn.type = "button";
      removeBtn.className = "btn btn-ghost btn-sm";
      removeBtn.textContent = "Remove";
      removeBtn.addEventListener("click", () => removeRecent(item.slug));
      actions.append(openBtn, removeBtn);

      row.append(meta, actions);
      container.appendChild(row);
    }
    card.classList.remove("hidden");
  }

  el("host-prefix").textContent = `${cfg.users_host || window.location.host} /`;
  const adminLink = el("admin-link");
  if (cfg.single_host) {
    adminLink.href = "/admin";
  } else if (cfg.admin_base_url) {
    adminLink.href = cfg.admin_base_url;
  }

  renderRecent(cfg);

  el("slug-form").addEventListener("submit", async (e) => {
    e.preventDefault();
    showError("");
    const slug = el("slug-input").value.trim().toLowerCase();
    if (!slug) {
      showError("Enter an arcade slug to continue.");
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
      window.location.href = `/${encodeURIComponent(data.slug || slug)}`;
    } catch (_) {
      window.location.href = `/${encodeURIComponent(slug)}`;
    } finally {
      btn.disabled = false;
    }
  });
})();
