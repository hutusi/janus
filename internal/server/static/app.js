// The dashboard's only script. The pages are complete without it: it keeps
// durations ticking between refreshes.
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

  serverNow = Number(document.querySelector("main").dataset.now);
  anchor = performance.now();
  tick();
  setInterval(tick, 1000);
})();
