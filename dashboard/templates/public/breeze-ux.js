/* Aurora presentation layer. Original dashboard.js, APIs, IDs and data are untouched.
   One shared timer; page setup is idempotent and follows SPA content replacement. */
(function () {
  "use strict";
  const $ = (id) => document.getElementById(id),
    dash = () => window.BreezeDash;
  const base = (document.body.dataset.basePath || "/dashboard").replace(
    /\/$/,
    "",
  );
  const api = (p) =>
    fetch(base + "/api/" + p, { credentials: "same-origin" })
      .then((r) => (r.ok ? r.json() : null))
      .catch(() => null);
  const text = (id, v) => {
    let e = $(id);
    if (e && e.textContent !== String(v)) e.textContent = v;
  };
  const number = (v, d = 0) =>
    Number.isFinite(Number(v))
      ? Number(v).toLocaleString(undefined, { maximumFractionDigits: d })
      : "—";
  const bytes = (v) => (v == null ? "—" : number(v / 1048576, 1) + " MB");
  const esc = (v) =>
    String(v ?? "").replace(
      /[&<>"']/g,
      (c) =>
        ({
          "&": "&amp;",
          "<": "&lt;",
          ">": "&gt;",
          '"': "&quot;",
          "'": "&#39;",
        })[c],
    );
  const titles = {
    overview: ["Overview", "live pulse", "Monitor"],
    requests: ["Live Requests", "every hit", "Monitor"],
    timeline: ["Timeline", "profiler", "Monitor"],
    performance: ["Performance", "runtime", "Monitor"],
    fleet: ["Fleet", "traces", "Monitor"],
    events: ["Events", "bus", "Monitor"],
    video: ["Video", "streaming", "Monitor"],
    routes: ["Routes", "explorer", "Develop"],
    api: ["API Explorer", "client", "Develop"],
    database: ["Database", "UserStore", "Develop"],
    queries: ["Queries", "ORM", "Develop"],
    cache: ["Cache", "monitor", "System"],
    queue: ["Queue", "jobs", "System"],
    scheduler: ["Scheduler", "cron", "System"],
    logs: ["Logs", "5 tabs", "System"],
    health: ["Health", "checks", "System"],
    architecture: ["Architecture", "graph", "System"],
  };
  const colors = [
    "#2dd4ff",
    "#2fe8a8",
    "#b07cff",
    "#ff6b8a",
    "#2fe8a8",
    "#ffc247",
    "#b07cff",
    "#2dd4ff",
  ];
  let users = null,
    traffic = null,
    diagnostics = null,
    lastPage = null,
    routeHistory = [],
    logHistory = [],
    lastTimeline = null,
    selectedSpan = 0,
    navSerial = 0;
  function toast(message) {
    let box = $("toasts");
    if (!box) return;
    let el = document.createElement("div");
    el.className = "toast";
    el.innerHTML =
      '<span class="toast-dot"></span><div>' + esc(message) + "</div>";
    box.append(el);
    let remove = () => el.remove();
    el.onclick = remove;
    setTimeout(remove, 4000);
  }
  function card(label, value, sub) {
    return (
      '<div class="kcard"><div class="lab">' +
      esc(label) +
      '</div><div class="val">' +
      esc(value) +
      '</div><div class="sub">' +
      esc(sub) +
      "</div></div>"
    );
  }
  function stats(id, markup, before) {
    if ($(id) || !before) return;
    let e = document.createElement("div");
    e.id = id;
    e.className = "kgrid";
    e.innerHTML = markup;
    before.before(e);
  }
  function graph(canvas, series, labels = false) {
    if (!canvas || !canvas.isConnected || canvas.clientWidth < 1) return;
    let rect = canvas.getBoundingClientRect(),
      w = rect.width,
      h = rect.height,
      dpr = devicePixelRatio || 1;
    canvas.width = w * dpr;
    canvas.height = h * dpr;
    let c = canvas.getContext("2d");
    c.scale(dpr, dpr);
    c.clearRect(0, 0, w, h);
    let all = series.flatMap((s) => s.values).filter(Number.isFinite);
    if (!all.length) return;
    let min = labels ? 0 : Math.min(...all),
      max = Math.max(...all);
    if (max <= min) max = min + 1;
    let pad = labels ? 22 : 3,
      hh = h - pad - 3;
    if (labels) {
      c.font = "9px monospace";
      c.fillStyle = "#6f6a95";
      for (let i = 0; i < 4; i++) {
        let y = 3 + (hh * i) / 3;
        c.strokeStyle = "rgba(167,163,199,.13)";
        c.beginPath();
        c.moveTo(0, y);
        c.lineTo(w, y);
        c.stroke();
        c.fillText(
          number(max - ((max - min) * i) / 3, max < 1 ? 3 : 1),
          4,
          y + 10,
        );
      }
    }
    for (let s of series) {
      if (!s.values.length) continue;
      let a = s.values;
      c.beginPath();
      a.forEach((v, i) => {
        let x = (i * w) / Math.max(1, a.length - 1),
          y = hh - ((v - min) / (max - min)) * hh + 3;
        i ? c.lineTo(x, y) : c.moveTo(x, y);
      });
      c.strokeStyle = s.color;
      c.lineWidth = labels ? 2 : 1.5;
      c.shadowColor = s.color;
      c.shadowBlur = labels ? 7 : 0;
      c.stroke();
      c.shadowBlur = 0;
      c.lineTo(w, h);
      c.lineTo(0, h);
      c.closePath();
      let grad = c.createLinearGradient(0, 0, 0, h);
      grad.addColorStop(0, s.color + "28");
      grad.addColorStop(1, s.color + "00");
      c.fillStyle = grad;
      c.fill();
    }
  }
  function bars(canvas, values, color, labels) {
    if (!canvas || !canvas.clientWidth) return;
    let w = canvas.clientWidth,
      h = canvas.clientHeight,
      d = devicePixelRatio || 1;
    canvas.width = w * d;
    canvas.height = h * d;
    let c = canvas.getContext("2d");
    c.scale(d, d);
    let max = Math.max(1, ...values),
      bw = w / Math.max(1, values.length);
    values.forEach((v, i) => {
      let bh = (v / max) * (h - 24);
      c.fillStyle = color;
      c.fillRect(i * bw + 3, h - 20 - bh, Math.max(1, bw - 6), bh);
      if (labels) {
        c.fillStyle = "#8a84b4";
        c.font = "9px monospace";
        c.fillText(
          labels[i].slice(0, 17),
          i * bw + 3,
          h - 4,
          Math.max(1, bw - 6),
        );
      }
    });
  }
  function count(k, v) {
    let a = document.querySelector('[data-nav="' + k + '"]');
    if (!a) return;
    let e = a.querySelector(".nav-count");
    if (!e) {
      e = document.createElement("span");
      e.className = "nav-count";
      a.append(e);
    }
    e.textContent = v;
  }
  function shell() {
    let nav = $("dashboard-nav");
    if (!nav || nav.dataset.aurora) return;
    nav.dataset.aurora = "1";
    const icons = [
      "◈",
      "⇄",
      "◔",
      "⚡",
      "🕸",
      "✦",
      "▶",
      "🛣",
      "🧪",
      "🗄",
      "⌕",
      "💾",
      "🧾",
      "⏰",
      "📝",
      "❤",
      "◩",
    ];
    Object.keys(titles).forEach((key, i) => {
      let el = nav.querySelector('[data-nav="' + key + '"]');
      if (!el) return;
      let ic = document.createElement("span");
      ic.className = "icon";
      ic.setAttribute("aria-hidden", "true");
      ic.textContent = icons[i];
      el.prepend(ic);
      if (key === "queries")
        el.querySelector("span:not(.icon)").textContent = "Queries";
    });
    // Reorder existing nodes, retaining all original hrefs and capability conditions.
    const develop = [...nav.querySelectorAll(".nav-section")].find(
      (e) => e.textContent === "Develop",
    );
    const system = [...nav.querySelectorAll(".nav-section")].find(
      (e) => e.textContent === "System",
    );
    [
      "overview",
      "requests",
      "timeline",
      "performance",
      "fleet",
      "events",
      "video",
    ].forEach((k) => {
      let e = nav.querySelector('[data-nav="' + k + '"]');
      if (e) nav.insertBefore(e, develop);
    });
    let q = nav.querySelector('[data-nav="queries"]');
    if (q) nav.insertBefore(q, system);
    count("timeline", "p95");
    count("logs", "5 tabs");
    for (let key of ["fleet", "video"])
      if (!nav.querySelector('[data-nav="' + key + '"]')) {
        let e = document.createElement("div");
        e.className = "nav-item disabled-nav";
        e.setAttribute("aria-disabled", "true");
        e.title =
          key === "fleet"
            ? "Requires FleetAggregatorURL in dashboard configuration"
            : "No video source is attached to this example";
        e.innerHTML =
          '<span class="icon">' +
          (key === "fleet" ? "🕸" : "▶") +
          "</span><span>" +
          titles[key][0] +
          '</span><span class="nav-count">off</span>';
        let ref =
          key === "fleet" ? nav.querySelector('[data-nav="events"]') : develop;
        nav.insertBefore(e, ref);
      }
  }
  function meta() {
    let d = dash();
    if (!d) return;
    let pg = d.S.page,
      t = titles[pg];
    if (!t) return;
    let el = $("page-title");
    if (el && !el.querySelector(".thin"))
      el.innerHTML =
        esc(t[0]) + ' <span class="thin">— ' + esc(t[1]) + "</span>";
    text("aurora-crumb", "BREEZE / " + t[2].toUpperCase());
    let m = d.S.snapshot?.metrics || {};
    text("aurora-rps", number(m.requests_per_sec ?? 0, 1) + " rps");
    text("hero-loops", "runtime · " + (m.num_cpu || "—") + " CPUs");
    let mode = $("aurora-mode");
    if (mode)
      mode.textContent = d.S.wsConnected
        ? "● REAL · dashboard-example"
        : "○ reconnecting";
    let hero = document.querySelector(".hero .badge");
    if (hero)
      hero.textContent = d.S.wsConnected
        ? "● connected to example"
        : "○ reconnecting";
  }
  function overview() {
    let d = dash(),
      box = $("overview-cards");
    if (!box || !d) return;
    if (box.dataset.built === "1" && !box.querySelector('[data-ov="users"]')) {
      let e = document.createElement("div");
      e.className = "card";
      e.dataset.ov = "users";
      e.innerHTML =
        '<div class="label">Users (Store)</div><div class="value">—</div><div class="delta">UserStore · real</div>';
      box.append(e);
    }
    let u = box.querySelector('[data-ov="users"] .value');
    if (u) u.textContent = users == null ? "—" : number(users);
    let keys = [
        "requests_today",
        "rps",
        "avg",
        "err",
        "goroutines",
        "heap",
        "cache",
        "users",
      ],
      fields = [
        "requests_today",
        "requests_per_sec",
        "avg_resp_time_ms",
        "error_rate",
        "goroutines",
        "heap_alloc",
        "cache_hit_ratio",
      ];
    keys.forEach((k, i) => {
      let e = box.querySelector('[data-ov="' + k + '"]');
      if (!e) return;
      let c = e.querySelector("canvas");
      if (!c) {
        c = document.createElement("canvas");
        c.className = "spark";
        c.setAttribute("aria-hidden", "true");
        e.append(c);
      }
      graph(c, [
        {
          values: d.S.history
            .slice(-60)
            .map((v) =>
              k === "users" ? users || 0 : Number(v[fields[i]]) || 0,
            ),
          color: colors[i],
        },
      ]);
      let sub = e.querySelector(".delta");
      if (sub && k !== "users") sub.textContent = "live · 1 Hz";
    });
  }
  function requestStats() {
    let b = $("aurora-request-stats");
    if (!b) return;
    let det =
      diagnostics?.subsystems?.find((s) => s.subsystem === "dashboard")
        ?.detail || {};
    let total = Number(traffic?.requests ?? det.requests_counted ?? 0),
      errs =
        Number(traffic?.client_errors || 0) +
        Number(traffic?.server_errors || 0);
    let success = total ? Math.max(0, (100 * (total - errs)) / total) : 0;
    let kept = dash()?.S.requests.length ?? 0;
    b.innerHTML =
      card("Kept records", number(kept), "in this browser · ring kept") +
      card("Counted (exact)", number(total), "atomic increment, no alloc") +
      card(
        "Not recorded",
        number(det.failures_not_kept ?? 0),
        "failure records not retained",
      ) +
      card(
        "Status mix (counted)",
        total ? "2xx/3xx " + number(success, 1) + "%" : "No traffic",
        "4xx " +
          number(traffic?.client_errors || 0) +
          " · 5xx " +
          number(traffic?.server_errors || 0),
      );
  }
  function performanceView() {
    let el = $("aurora-performance"),
      p = dash()?.S.perf;
    if (!el || !p) return;
    let c = p.current || {},
      h = p.history || [],
      rt = c.runtime_tuning || {};
    let vals = [
      number(c.goroutines),
      bytes(c.heap?.alloc),
      number((c.gc?.pause_ns || 0) / 1e6, 3) + " ms",
      number(c.cpu?.usage_pct || 0, 1) + "%",
    ];
    el.querySelectorAll("#perf-grid .val").forEach(
      (e, i) => (e.textContent = vals[i]),
    );
    el.querySelectorAll("#perf-grid .sub").forEach(
      (e) => (e.textContent = "live · 5 sec"),
    );
    let series = [
      [
        [h.map((x) => (x.heap_alloc || 0) / 1048576), "#b07cff"],
        [h.map((x) => (x.sys || 0) / 1048576), "#ffc247"],
      ],
      [
        [h.map((x) => (x.pause_ns || 0) / 1e6), "#ff6b8a"],
        [h.map((x) => x.cpu_usage || 0), "#2dd4ff"],
      ],
      [[h.map((x) => x.goroutines || 0), "#2fe8a8"]],
      [
        [h.map((x) => (x.mallocs || 0) / 1e6), "#b07cff"],
        [h.map((x) => (x.frees || 0) / 1e6), "#2dd4ff"],
      ],
    ];
    ["ch-heap", "ch-gc", "ch-gor2", "ch-malloc"].forEach((id, i) =>
      graph(
        $("aurora-" + id),
        series[i].map((s) => ({ values: s[0], color: s[1] })),
        true,
      ),
    );
    let hdr = el.querySelector(".phead h3");
    if (hdr)
      hdr.textContent = "Runtime · GOMAXPROCS " + (c.cpu?.gomaxprocs || "—");
    let tun = el.querySelector(".phead .pill");
    if (tun)
      tun.textContent =
        "GOMEMLIMIT " +
        (rt.gomemlimit > 0 ? bytes(rt.gomemlimit) : "no limit") +
        " · GOGC " +
        (rt.gogc ?? "—");
    let rows = [
      ["Goroutines", vals[0], number(c.cpu?.num_cpu) + " CPUs"],
      ["Heap Alloc", vals[1], "live bytes"],
      ["Heap Sys", bytes(c.heap?.sys), "Go heap reserved"],
      ["GC Count", number(c.gc?.num_gc), "GOGC " + (rt.gogc ?? "—")],
      ["GC Pause", vals[2], "last stop-the-world"],
      ["CPU", vals[3], "of one core"],
      ["Mallocs", number(c.heap?.mallocs), "total"],
      ["Frees", number(c.heap?.frees), "total"],
    ];
    let tb = $("perf-tbody");
    if (tb)
      tb.innerHTML = rows
        .map(
          (r) =>
            "<tr><td><b>" +
            esc(r[0]) +
            "</b></td><td>" +
            esc(r[1]) +
            "</td><td>—</td><td>" +
            esc(r[2]) +
            "</td></tr>",
        )
        .join("");
  }
  function timeline() {
    if (!$("aurora-tl-steps")) return;
    let d = dash(),
      ts = d?.S.timelines || [],
      id = d?.S._tlSelected;
    let t = ts.find((x) => x.id === id) || ts[0];
    if (!t) return;
    text("aurora-tl-name", t.method + " " + t.path);
    text("aurora-tl-duration", number((t.total_us || 0) / 1000, 3) + " ms");
    if (lastTimeline !== t.id) {
      lastTimeline = t.id;
      selectedSpan = 0;
      $("aurora-tl-steps").innerHTML = (t.steps || [])
        .map(
          (s, i) =>
            '<button type="button" class="tstep" data-span="' +
            i +
            '" style="display:block;width:100%;text-align:left"><div style="display:flex;gap:10px"><b class="mono">' +
            esc(s.name) +
            '</b><span class="mono" style="margin-left:auto">' +
            number((s.duration_us || 0) / 1000, 3) +
            " ms</span></div></button>",
        )
        .join("");
      $("aurora-tl-steps").onclick = (e) => {
        let b = e.target.closest("[data-span]");
        if (b) {
          selectedSpan = Number(b.dataset.span);
          text("aurora-span", JSON.stringify(t.steps[selectedSpan], null, 2));
        }
      };
      text("aurora-span", JSON.stringify(t.steps?.[0] || {}, null, 2));
    }
    bars(
      $("aurora-phase"),
      (t.steps || []).map((s) => (s.duration_us || 0) / 1000),
      "#7c7cff",
    );
  }
  function routes() {
    let tb = $("routes-tbody"),
      d = dash();
    if (!tb || !d) return;
    let rs = d.S.routes || [];
    let tr = tb.closest("table")?.querySelector("thead tr");
    if (tr && !tr.querySelector("[data-doc]")) {
      let th = document.createElement("th");
      th.dataset.doc = "1";
      th.textContent = "Doc";
      tr.insertBefore(th, tr.children[2]);
    }
    [...tb.children].forEach((row) => {
      if (row.cells.length !== 7) return;
      let r = rs.find(
        (r) =>
          r.method === row.cells[0].textContent.trim() &&
          r.pattern === row.cells[1].textContent.trim(),
      );
      if (!r) return;
      let td = document.createElement("td");
      td.innerHTML =
        '<span class="badge ' +
        (r.documented ? "b-green" : "b-amber") +
        '">' +
        (r.documented ? "DOC" : "UNDOC") +
        "</span>";
      row.insertBefore(td, row.cells[2]);
    });
    let top = rs
      .slice()
      .sort((a, b) => b.requests - a.requests)
      .slice(0, 6);
    bars(
      $("aurora-route-chart"),
      top.map((r) => r.requests || 0),
      "#7c7cff",
      top.map((r) => r.pattern),
    );
  }
  function logStats() {
    let el = $("aurora-log-stats");
    if (!el) return;
    let now = Date.now(),
      logs = dash()?.S.logs || {},
      all = Object.values(logs).flat();
    let minute = all.filter((x) => {
      let t = Date.parse(x.time || x.timestamp);
      return t >= now - 60000 && t <= now;
    }).length;
    let errors = [...(logs.error || []), ...(logs.panic || [])].filter((x) => {
      let t = Date.parse(x.time || x.timestamp);
      return t >= now - 3600000 && t <= now;
    }).length;
    logHistory.push(minute);
    if (logHistory.length > 40) logHistory.shift();
    el.innerHTML =
      card("Lines / min", number(minute), "retained ring · last 60s") +
      card("Errors (1h)", number(errors), "retained error + panic records") +
      '<div class="kcard"><div class="lab">Volume (live)</div><div class="val" style="font-size:18px">last 40 ticks</div><canvas id="aurora-log-volume" style="width:100%;height:26px"></canvas></div>';
    graph($("aurora-log-volume"), [{ values: logHistory, color: "#7c7cff" }]);
  }
  function apiLayout() {
    let S = dash()?.S,
      detail = $("api-detail");
    if (!S || !detail) return;
    if (S.apiRouteSel == null) {
      let idx = (S.apiRoutes || []).findIndex(
        (r) => r.method === "GET" && r.path === "/api/users",
      );
      let item = document.querySelector('#api-list [data-idx="' + idx + '"]');
      if (item) item.click();
    }
    let form = detail.querySelector(".api-form");
    if (!form) return;
    if (!form.querySelector(".aurora-api-heading")) {
      let head = document.createElement("div");
      head.className = "phead aurora-api-heading";
      let r = S.apiRoutes[S.apiRouteSel];
      head.innerHTML =
        "<h3>" +
        esc(r?.method) +
        " " +
        esc(r?.path) +
        '</h3><span class="badge b-blue">This service only</span>';
      form.prepend(head);
      let hint = document.createElement("p");
      hint.className = "footnote";
      hint.textContent =
        "Same-origin target only. Requests use the original API explorer and its redirect guard. No simulated fallback.";
      form.append(hint);
    }
    let response = detail.querySelector(".api-response");
    if (!response && !detail.querySelector(".aurora-api-empty")) {
      let empty = document.createElement("div");
      empty.className = "panel aurora-api-empty";
      empty.innerHTML =
        '<div class="phead"><h3>Response</h3></div><div class="tl-body"><pre class="code">Press Send to make a real request…</pre></div>';
      detail.append(empty);
    }
    let snippets = detail.querySelector(".snippets");
    if (snippets) form.append(snippets);
  }
  function architectureView() {
    let S = dash()?.S;
    if (!S || !$("aurora-arch-summary")) return;
    let packages = [
        "binding",
        "middlewares",
        "diag",
        "events",
        "workflow",
        "dashboard",
        "observability",
        "fleet",
        "video",
        "rpc",
        "scalar",
        "migrate",
        "client",
        "mcp",
      ],
      conns = S.arch?.connections || [],
      m = S.snapshot?.metrics || {};
    $("aurora-arch-summary").innerHTML =
      card("Core packages", number(packages.length), "source module packages") +
      card("Runtime CPUs", number(m.num_cpu), "reported by sampler") +
      card("Goroutines", number(m.goroutines), "live process") +
      card(
        "Connections (live)",
        number(conns.length) + " registered",
        conns.map((c) => c.id).join(" · "),
      );
    let modules = $("aurora-modules");
    if (modules && !modules.children.length)
      modules.innerHTML = packages
        .map((n) => '<span class="pill mono">◈ ' + n + "</span>")
        .join("");
    $("aurora-connections").innerHTML = conns
      .map(
        (c) =>
          '<tr><td class="mono">' +
          esc(c.id) +
          "</td><td>" +
          esc(c.name) +
          '</td><td><span class="badge b-vio">' +
          esc(c.type) +
          '</span></td><td class="mono">' +
          esc(c.driver) +
          '</td><td><span class="badge ' +
          (c.status === "connected" ? "b-green" : "b-amber") +
          '">' +
          esc(c.status) +
          "</span></td><td>" +
          esc(c.message) +
          "</td></tr>",
      )
      .join("");
  }
  const extraHistory = {
    pending: [],
    running: [],
    done: [],
    runs: [],
    health: [],
    lookups: [],
    misses: [],
  };
  function extraPanels() {
    let S = dash()?.S;
    if (!S) return;
    let pg = S.page;
    if (pg === "api") apiLayout();
    if (pg === "architecture") architectureView();
    let push = (k, v) => {
        extraHistory[k].push(Number(v) || 0);
        if (extraHistory[k].length > 60) extraHistory[k].shift();
      },
      line = (id, series) => graph($(id), series, true);
    if (pg === "queries") {
      let q = S.queries || [],
        recent = q.filter((x) => Date.parse(x.time) >= Date.now() - 60000),
        slow = q.filter((x) => x.duration_us > 100000),
        avg = q.length
          ? q.reduce((a, x) => a + (x.duration_us || 0), 0) / q.length / 1000
          : null;
      let e = $("aurora-query-stats");
      if (e)
        e.innerHTML =
          card(
            "Queries / min",
            number(recent.length),
            "retained statements · last 60s",
          ) +
          card("Slow >100ms", number(slow.length), "highlighted amber") +
          card(
            "Avg duration",
            avg == null ? "—" : number(avg, 2) + " ms",
            "retained statements",
          ) +
          '<div class="kcard"><div class="lab">Duration histogram</div><div class="val" style="font-size:14px">live</div><canvas id="aurora-query-hist" style="height:30px;width:100%"></canvas></div>';
      let bins = [0, 0, 0, 0, 0];
      q.forEach((x) => {
        let ms = (x.duration_us || 0) / 1000;
        bins[ms < 1 ? 0 : ms < 10 ? 1 : ms < 50 ? 2 : ms < 100 ? 3 : 4]++;
      });
      bars($("aurora-query-hist"), bins, "#b07cff");
    }
    if (pg === "queue") {
      let q = S.queue?.summary || {};
      push("pending", q.pending);
      push("running", q.running);
      push("done", q.completed);
      let completed = extraHistory.done;
      line("aurora-queue-throughput", [
        {
          values: completed.map((v, i) =>
            i ? Math.max(0, v - completed[i - 1]) * 60 : 0,
          ),
          color: "#2dd4ff",
        },
      ]);
      line("aurora-queue-depth", [
        { values: extraHistory.pending, color: "#2dd4ff" },
        { values: extraHistory.running, color: "#ffc247" },
      ]);
    }
    if (pg === "scheduler") {
      let ts = S.tasks || [],
        runs = ts.reduce((a, t) => a + (t.run_count || 0), 0),
        failures = ts.reduce((a, t) => a + (t.fail_count || 0), 0),
        e = $("aurora-scheduler-stats");
      if (e)
        e.innerHTML =
          card(
            "Scheduled tasks",
            number(ts.length),
            "registered with collector",
          ) +
          card(
            "Running",
            number(ts.filter((t) => t.status === "running").length),
            "current tasks",
          ) +
          card("Executions", number(runs), "cumulative registered runs") +
          card("Failures", number(failures), "cumulative registered failures");
      push("runs", runs);
      bars($("aurora-scheduler-exec"), extraHistory.runs, "#2fe8a8");
    }
    if (pg === "cache") {
      let c = S.cache || {},
        e = $("aurora-cache-summary");
      if (e)
        e.innerHTML =
          card(
            "Hit ratio",
            number((c.hit_rate || 0) * 100, 1) + "%",
            "lookups · not distinct keys",
          ) +
          card("Lookups", number(c.keys || 0), "exact counter from cache API") +
          card("Misses", number(c.misses || 0), "cumulative") +
          card("Driver", c.driver || "—", "real backend");
      push("lookups", c.keys);
      push("misses", c.misses);
      line("aurora-cache-activity", [
        { values: extraHistory.lookups, color: "#2dd4ff" },
        { values: extraHistory.misses, color: "#ffc247" },
      ]);
    }
    if (pg === "health") {
      let hs = S.health || [];
      push(
        "health",
        hs.length
          ? (hs.filter((h) =>
              ["ok", "healthy", "up", "green"].includes(
                String(h.status).toLowerCase(),
              ),
            ).length /
              hs.length) *
              100
          : 0,
      );
      bars($("aurora-health-history"), extraHistory.health, "#2fe8a8");
    }
    if (pg === "events") {
      let ev = S.events || [];
      bars(
        $("aurora-event-volume"),
        ev.slice(-40).map(() => 1),
        "#2dd4ff",
      );
      line("aurora-event-latency", [
        {
          values: ev.slice(-60).map((e) => (e.duration_us || 0) / 1000),
          color: "#b07cff",
        },
      ]);
      count("events", number(ev.length));
    }
  }
  function setup() {
    let d = dash(),
      app = $("breeze-app");
    if (!d || !app) return;
    let pg = d.S.page;
    if (!app.querySelector("[data-aurora-marker]")) {
      let e = document.createElement("span");
      e.hidden = true;
      e.dataset.auroraMarker = "1";
      app.append(e);
      lastPage = pg;
      navSerial++;
      lastTimeline = null;
      Object.values(extraHistory).forEach((a) => (a.length = 0));
      routeHistory = [];
      logHistory = [];
      if (pg === "requests") {
        let table = app.querySelector(".table-wrap");
        stats("aurora-request-stats", "", table);
        let chart = document.createElement("div");
        chart.className = "panel chart";
        chart.innerHTML =
          '<h4>Captured requests / second · this browser</h4><canvas id="aurora-request-chart" class="sm"></canvas>';
        table?.after(chart);
      }
      if (pg === "logs") {
        stats("aurora-log-stats", "", $("log-tabs"));
        let statsEl = $("aurora-log-stats");
        if (statsEl)
          statsEl.style.gridTemplateColumns = "repeat(3,minmax(0,1fr))";
      }
      if (pg === "routes") {
        let chart = document.createElement("div");
        chart.className = "panel chart";
        chart.innerHTML =
          '<h4>Requests per route (top 6)</h4><canvas id="aurora-route-chart"></canvas><p class="footnote">Exact cumulative counts from the real route registry. DOC/UNDOC reflects the registered API documentation.</p>';
        app.querySelector(".table-wrap")?.after(chart);
      }
      if (pg === "database") {
        let tries = 0;
        let choose = setInterval(() => {
          if (d.S.page !== pg || ++tries > 20) return clearInterval(choose);
          if (d.S.dbTable) return clearInterval(choose);
          let e = document.querySelector("#db-list .db-table-item");
          if (e) {
            e.click();
            clearInterval(choose);
          }
        }, 250);
      }
      let sample = $("aurora-tl-sample");
      if (sample)
        sample.onclick = async () => {
          sample.disabled = true;
          try {
            let r = await fetch("/api/users", { credentials: "same-origin" });
            if (!r.ok) throw Error("HTTP " + r.status);
            let timelines = await api("timeline?limit=50");
            if (Array.isArray(timelines)) d.S.timelines = timelines;
            lastTimeline = null;
            timeline();
            toast("Requested /api/users. Only recorded real spans are shown.");
          } catch (e) {
            toast("Sample request failed: " + e.message);
          } finally {
            sample.disabled = false;
          }
        };
    }
    meta();
  }
  async function poll() {
    if (poll.busy) return;
    poll.busy = true;
    let [t, db, diag, q, registered] = await Promise.all([
      api("traffic"),
      api("db/tables"),
      api("diagnostics"),
      api("queries?limit=200"),
      api("routes"),
    ]);
    traffic = t;
    diagnostics = diag;
    if (db?.tables) {
      let user = db.tables.find((t) => t.name === "users");
      users = typeof user?.rows === "number" ? user.rows : null;
      count("database", db.tables[0]?.name || "0");
    }
    if (t) count("requests", number(t.requests));
    if (Array.isArray(q)) count("queries", number(q.length));
    if (Array.isArray(registered)) count("routes", number(registered.length));
    overview();
    requestStats();
    poll.busy = false;
  }
  function update() {
    setup();
    extraPanels();
    let pg = dash()?.S.page;
    if (pg === "overview") overview();
    if (pg === "requests") {
      requestStats();
      let now = Date.now();
      let n = (dash()?.S.requests || []).filter((r) => {
        let t = Date.parse(r.time);
        return t >= now - 1000 && t <= now;
      }).length;
      routeHistory.push(n);
      if (routeHistory.length > 60) routeHistory.shift();
      bars($("aurora-request-chart"), routeHistory, "#2dd4ff");
    }
    if (pg === "performance") performanceView();
    if (pg === "timeline") timeline();
    if (pg === "routes") routes();
    if (pg === "logs") logStats();
  }
  function palette() {
    let pal = $("palette"),
      input = $("pal-in"),
      list = $("pal-list"),
      opener = $("open-palette"),
      lastFocus = null,
      selected = 0,
      items = [];
    if (!pal || !opener) return;
    function render() {
      items = Object.keys(titles).filter(
        (k) =>
          titles[k][0].toLowerCase().includes(input.value.toLowerCase()) &&
          document.querySelector('[data-nav="' + k + '"]'),
      );
      list.innerHTML = items
        .map(
          (k, i) =>
            '<button type="button" class="pi" data-p="' +
            k +
            '" aria-selected="' +
            (i === selected) +
            '">◈ &nbsp; ' +
            esc(titles[k][0]) +
            "</button>",
        )
        .join("");
    }
    function close() {
      pal.classList.remove("on");
      lastFocus?.focus();
    }
    function open() {
      lastFocus = document.activeElement;
      pal.classList.add("on");
      input.value = "";
      selected = 0;
      render();
      input.focus();
    }
    opener.onclick = open;
    opener.onkeydown = (e) => {
      if (e.key === "Enter" || e.key === " ") {
        e.preventDefault();
        open();
      }
    };
    input.oninput = () => {
      selected = 0;
      render();
    };
    input.onkeydown = (e) => {
      if (e.key === "ArrowDown" || e.key === "ArrowUp") {
        e.preventDefault();
        selected = Math.max(
          0,
          Math.min(
            items.length - 1,
            selected + (e.key === "ArrowDown" ? 1 : -1),
          ),
        );
        render();
      }
      if (e.key === "Enter" && items[selected])
        location.href = base + "/" + items[selected];
    };
    list.onclick = (e) => {
      let b = e.target.closest("[data-p]");
      if (b) location.href = base + "/" + b.dataset.p;
    };
    pal.onclick = (e) => {
      if (e.target === pal) close();
    };
    pal.onkeydown = (e) => {
      if (e.key === "Tab") {
        let els = [input, ...list.querySelectorAll("button")];
        let idx = els.indexOf(document.activeElement);
        if (e.shiftKey && idx === 0) {
          e.preventDefault();
          els.at(-1)?.focus();
        } else if (!e.shiftKey && idx === els.length - 1) {
          e.preventDefault();
          input.focus();
        }
      }
    };
    document.addEventListener("keydown", (e) => {
      if ((e.metaKey || e.ctrlKey) && e.key.toLowerCase() === "k") {
        e.preventDefault();
        pal.classList.contains("on") ? close() : open();
      }
      if (e.key === "Escape" && pal.classList.contains("on")) close();
    });
  }
  function boot() {
    shell();
    palette();
    setup();
    poll();
    update();
    setInterval(update, 1000);
    setInterval(poll, 5000);
    let probe = $("probe-btn");
    if (probe)
      probe.onclick = async () => {
        let t = await api("traffic");
        toast(
          t
            ? "Connected to real example · " +
                number(t.requests) +
                " counted requests"
            : "Backend probe failed. Check the example and session.",
        );
      };
  }
  if (document.readyState === "loading")
    document.addEventListener("DOMContentLoaded", boot, { once: true });
  else boot();
})();
