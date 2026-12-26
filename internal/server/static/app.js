// The dashboard's only script. The pages are complete without it. With it, times
// are local, durations tick, and a page with an active run updates in place instead of
// reloading, so the scroll position, open logs and selected text survive.
(function () {
  "use strict";

  // Mirrors formatDuration in ui.go. Keep the formats identical, or the text
  // flickers whenever the server's rendering replaces the script's.
  function formatDuration(ms) {
    var s = Math.max(0, Math.floor(ms / 1000));
    var h = Math.floor(s / 3600), m = Math.floor((s % 3600) / 60), sec = s % 60;
    return h > 0 ? h + "h " + m + "m " + sec + "s" : m > 0 ? m + "m " + sec + "s" : sec + "s";
  }

  // Elapsed time is anchored to two server timestamps (the page's render time
  // minus data-started, epoch milliseconds) and advanced by the monotonic
  // performance.now(), so a wrong client clock can't distort it.
  var serverNow = 0, anchor = 0;

  function tick() {
    var elapsed = performance.now() - anchor;
    document.querySelectorAll(".elapsed[data-started]").forEach(function (el) {
      el.textContent = formatDuration(serverNow - Number(el.dataset.started) + elapsed);
    });
  }

  function pad(n) { return String(n).padStart(2, "0"); }

  // Show times in the reader's time zone; the server renders them in UTC.
  function localTimes(root) {
    root.querySelectorAll("time[datetime]").forEach(function (el) {
      var t = new Date(el.dateTime);
      el.title = t.toString();
      el.textContent = t.getFullYear() + "-" + pad(t.getMonth() + 1) + "-" + pad(t.getDate()) +
        " " + pad(t.getHours()) + ":" + pad(t.getMinutes()) + ":" + pad(t.getSeconds());
    });
  }

  function currentMain() { return document.querySelector("main"); }

  // Logs the reader opened or closed by hand: their choice outlives the server's
  // opinion of which logs matter. A click also covers the keyboard, and fires
  // before the browser toggles the element.
  var chosen = new Map();
  document.addEventListener("click", function (e) {
    var summary = e.target.closest("summary");
    if (summary) chosen.set(summary.parentElement.id, !summary.parentElement.open);
  });

  function atBottom(el) { return el.scrollTop + el.clientHeight >= el.scrollHeight - 4; }

  // A log's end is the part worth seeing first when it failed or is still going.
  function showEnds(root) {
    root.querySelectorAll("details[open] > .log").forEach(function (log) {
      log.scrollTop = log.scrollHeight;
    });
  }

  // selectorFor finds a focusable element's counterpart in the next rendering.
  // Without it, someone tabbing through a live page is thrown back to the top
  // every few seconds.
  function selectorFor(el) {
    if (el.tagName === "A") return 'a[href="' + CSS.escape(el.getAttribute("href")) + '"]';
    var step = el.closest("details");
    return step && "#" + CSS.escape(step.id) + " > " + (el.tagName === "SUMMARY" ? "summary" : ".log");
  }

  // swap replaces the page's content with a newer rendering of it.
  function swap(next) {
    var main = currentMain(), x = window.scrollX, y = window.scrollY;
    var focused = main.contains(document.activeElement) && selectorFor(document.activeElement);
    var logs = new Map();
    main.querySelectorAll("details").forEach(function (d) {
      var log = d.querySelector(".log");
      logs.set(d.id, { open: d.open, top: log ? log.scrollTop : 0, follow: !log || atBottom(log) });
    });

    localTimes(next);
    main.replaceWith(next);
    next.querySelectorAll("details").forEach(function (d) {
      var was = logs.get(d.id);
      // Never close a log under someone reading it: a step that finishes would
      // otherwise fold up because the server no longer opens it.
      if (chosen.has(d.id)) d.open = chosen.get(d.id);
      else if (was && was.open) d.open = true;
      var log = d.querySelector(".log");
      if (log && d.open) log.scrollTop = was && was.open && !was.follow ? was.top : log.scrollHeight;
    });
    var again = focused && next.querySelector(focused);
    if (again) again.focus({ preventScroll: true });
    window.scrollTo(x, y);
    start();
  }

  function selecting() {
    var s = window.getSelection();
    return s && !s.isCollapsed && currentMain().contains(s.anchorNode);
  }

  var timer = 0, failures = 0, busy = false;

  // schedule queues the next refresh when the server asked for one, backing off
  // while it can't be reached.
  function schedule() {
    clearTimeout(timer);
    var every = Number(currentMain().dataset.refresh) * 1000;
    if (every) timer = setTimeout(refresh, Math.min(every * Math.pow(2, failures), 60000));
  }

  // assets names the static files a page uses. Their URLs contain a hash of their
  // content, so they change when an upgrade changes the files.
  function assets(doc) {
    var files = doc.querySelectorAll('link[href^="/static/"], script[src^="/static/"]');
    return Array.from(files, function (el) {
      return el.getAttribute("href") || el.getAttribute("src");
    }).join(" ");
  }

  function refresh() {
    // A hidden tab has no reader; visibilitychange picks it up again.
    if (document.hidden || busy) return;
    if (selecting()) return schedule();
    clearTimeout(timer);
    busy = true;
    var abort = new AbortController();
    var timeout = setTimeout(function () { abort.abort(); }, 15000);
    fetch(location.href, { cache: "no-store", signal: abort.signal }).then(function (res) {
      // The run was pruned, or the proxy wants a login: retrying won't help, and
      // a real load shows the reader which it is.
      if (res.status === 401 || res.status === 403 || res.status === 404) return location.reload();
      if (!res.ok) throw new Error("HTTP " + res.status);
      return res.text();
    }).then(function (html) {
      if (html === undefined) return;
      var doc = new DOMParser().parseFromString(html, "text/html");
      var next = doc.querySelector("main[data-now]");
      // Something else answered (a proxy's login page), or Janus was upgraded and
      // this script or stylesheet is outdated. Only a real load can sort that out.
      if (!next || assets(doc) !== ownAssets) return location.reload();
      failures = 0;
      document.title = doc.title;
      if (selecting()) return schedule(); // a selection begun during the fetch
      swap(document.adoptNode(next));
    }).catch(function () {
      failures++;
      schedule();
    }).finally(function () {
      clearTimeout(timeout);
      busy = false;
      // Otherwise a page that lost its server shows "running" forever.
      document.documentElement.classList.toggle("offline", failures > 1);
    });
  }

  function start() {
    serverNow = Number(currentMain().dataset.now);
    anchor = performance.now();
    tick();
    schedule();
  }

  var ownAssets = assets(document);
  document.addEventListener("visibilitychange", function () {
    if (!document.hidden && currentMain().dataset.refresh) refresh();
  });
  setInterval(tick, 1000);
  localTimes(document);
  showEnds(document);
  start();
})();
