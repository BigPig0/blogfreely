// Blogfreely front-end helpers. No dependencies.
(function () {
  "use strict";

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

  // Forms with data-confirm ask before submitting. Inline onsubmit handlers
  // are blocked by the Content-Security-Policy.
  document.addEventListener("submit", function (event) {
    var form = event.target;
    if (!form || !form.getAttribute) return;
    var message = form.getAttribute("data-confirm");
    if (message && !window.confirm(message)) {
      event.preventDefault();
    }
  }, true);

  // Auto-resize comment textareas.
  document.querySelectorAll(".comment-form textarea").forEach(function (ta) {
    ta.addEventListener("input", function () {
      ta.style.height = "auto";
      ta.style.height = Math.min(ta.scrollHeight, 320) + "px";
    });
  });
})();
