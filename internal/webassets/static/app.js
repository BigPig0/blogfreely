// Blogfreely front-end helpers. No dependencies.
(function () {
  "use strict";

  // Editor: live preview and Ctrl/Cmd+S.
  var form = document.getElementById("post-form");
  if (form) {
    var pane = document.getElementById("preview-pane");
    var btn = document.getElementById("preview-btn");
    var textarea = form.querySelector('textarea[name="content_md"]');
    var csrf = form.querySelector('input[name="csrf"]');
    var formAction = form.getAttribute("action") || "";
    var previewURL = formAction.indexOf("/admin") === 0 ? "/admin/preview" : "/me/preview";

    var preview = function () {
      if (!pane || !textarea) return;
      var body = new URLSearchParams();
      body.set("csrf", csrf ? csrf.value : "");
      body.set("content_md", textarea.value);
      pane.hidden = false;
      pane.textContent = "…";
      fetch(previewURL, {
        method: "POST",
        headers: { "Content-Type": "application/x-www-form-urlencoded", "X-CSRF-Token": csrf ? csrf.value : "" },
        body: body.toString(),
        credentials: "same-origin"
      })
        .then(function (r) { if (!r.ok) throw new Error(r.status); return r.json(); })
        .then(function (data) { pane.innerHTML = data.html || ""; })
        .catch(function () { pane.textContent = "Preview failed."; });
    };
    if (btn) btn.addEventListener("click", preview);
    form.addEventListener("keydown", function (e) {
      if ((e.metaKey || e.ctrlKey) && e.key.toLowerCase() === "s") {
        e.preventDefault();
        form.submit();
      }
    });
  }

  // Copy buttons.
  document.querySelectorAll("[data-copy]").forEach(function (el) {
    el.addEventListener("click", function () {
      var text = el.getAttribute("data-copy");
      var done = function () {
        var old = el.textContent;
        el.textContent = "✓";
        setTimeout(function () { el.textContent = old; }, 1200);
      };
      if (navigator.clipboard && navigator.clipboard.writeText) {
        navigator.clipboard.writeText(text).then(done, function () {});
      } else {
        var ta = document.createElement("textarea");
        ta.value = text;
        document.body.appendChild(ta);
        ta.select();
        try { document.execCommand("copy"); done(); } catch (e) {}
        document.body.removeChild(ta);
      }
    });
  });

  // Auto-resize comment textareas.
  document.querySelectorAll(".comment-form textarea").forEach(function (ta) {
    ta.addEventListener("input", function () {
      ta.style.height = "auto";
      ta.style.height = Math.min(ta.scrollHeight, 320) + "px";
    });
  });
})();
