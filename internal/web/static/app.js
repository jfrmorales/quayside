(function () {
  "use strict";

  // Relative times: <time datetime="..." data-rel>.
  function rel(iso, now) {
    var s = Math.round((now - Date.parse(iso)) / 1000);
    var future = s < 0;
    s = Math.abs(s);
    var u;
    if (s < 5) return "just now";
    if (s < 60) u = s + "s";
    else if (s < 3600) u = Math.floor(s / 60) + "m";
    else if (s < 86400) u = Math.floor(s / 3600) + "h " + Math.floor((s % 3600) / 60) + "m";
    else u = Math.floor(s / 86400) + "d " + Math.floor((s % 86400) / 3600) + "h";
    return future ? "in " + u : u + " ago";
  }
  function tick() {
    var now = Date.now();
    document.querySelectorAll("time[data-rel]").forEach(function (el) {
      var iso = el.getAttribute("datetime");
      if (iso) el.textContent = rel(iso, now);
    });
  }
  tick();
  setInterval(tick, 5000);

  // Auto-refresh with a pause toggle (remembered in localStorage).
  var secs = parseInt(document.body.getAttribute("data-refresh") || "0", 10);
  var toggle = document.getElementById("auto-refresh");
  if (secs > 0 && toggle) {
    var key = "quayside.autorefresh";
    var timer = null;
    var on = true;
    try { on = localStorage.getItem(key) !== "off"; } catch (e) {}
    toggle.checked = on;
    var arm = function () {
      clearTimeout(timer);
      if (toggle.checked) timer = setTimeout(function () { location.reload(); }, secs * 1000);
    };
    toggle.addEventListener("change", function () {
      try { localStorage.setItem(key, toggle.checked ? "on" : "off"); } catch (e) {}
      arm();
    });
    arm();
  }

  // Click a command to copy it.
  document.querySelectorAll("[data-copy]").forEach(function (el) {
    el.addEventListener("click", function () {
      var text = el.textContent.trim();
      var sel = window.getSelection();
      var r = document.createRange();
      r.selectNodeContents(el);
      sel.removeAllRanges();
      sel.addRange(r);
      if (navigator.clipboard && navigator.clipboard.writeText) {
        navigator.clipboard.writeText(text).then(function () {
          el.classList.add("copied");
          setTimeout(function () { el.classList.remove("copied"); }, 1200);
        }, function () {});
      }
    });
  });

  // Follow the log of a running deploy.
  var pre = document.getElementById("log");
  if (pre && pre.getAttribute("data-follow")) {
    var url = pre.getAttribute("data-follow");
    var offset = parseInt(pre.getAttribute("data-offset") || "0", 10);
    var steps = parseInt(pre.getAttribute("data-steps") || "0", 10);
    var limit = parseInt(pre.getAttribute("data-limit") || "0", 10);
    var status = document.getElementById("follow-status");
    var poll = function () {
      fetch(url + "?offset=" + offset, { cache: "no-store" }).then(function (resp) {
        if (!resp.ok) throw new Error("HTTP " + resp.status);
        var next = parseInt(resp.headers.get("X-Next-Offset") || String(offset), 10);
        var running = resp.headers.get("X-Deploy-Running") === "1";
        return resp.text().then(function (text) {
          return { text: text, next: next, running: running };
        });
      }).then(function (r) {
        if (r.text) {
          var atBottom = window.innerHeight + window.scrollY >= document.body.scrollHeight - 40;
          var lines = r.text.split("\n");
          if (lines[lines.length - 1] === "") lines.pop();
          lines.forEach(function (line) {
            var node;
            if (line.indexOf("==> ") === 0) {
              steps++;
              node = document.createElement("a");
              node.className = "step";
              node.id = "step-" + steps;
              node.href = "#step-" + steps;
            } else if (line.indexOf("WARNING:") === 0) {
              node = document.createElement("span");
              node.className = "warn";
            } else {
              node = document.createElement("span");
            }
            node.textContent = line;
            pre.appendChild(node);
            pre.appendChild(document.createTextNode("\n"));
          });
          if (atBottom) window.scrollTo(0, document.body.scrollHeight);
        }
        offset = r.next;
        if (!r.running) {
          if (status) status.textContent = "finished, reloading";
          setTimeout(function () { location.reload(); }, 500);
          return;
        }
        if (limit && offset >= limit) {
          if (status) status.textContent = "log size limit reached, no longer following";
          return;
        }
        setTimeout(poll, 2000);
      }).catch(function (e) {
        if (status) status.textContent = "follow failed: " + e.message + " (retrying)";
        setTimeout(poll, 5000);
      });
    };
    setTimeout(poll, 2000);
  }
})();
