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

  // Inputs marked data-no-autofill start readonly so browsers do not
  // prefill saved credentials when the page loads. The first click or
  // focus unlocks typing; only then does the password manager offer its
  // saved entries, and a chosen entry is what actually fills the field.
  document.querySelectorAll("input[data-no-autofill]").forEach(function (el) {
    el.readOnly = true;
    el.setAttribute("data-locked", "1");
    var unlock = function () {
      if (el.getAttribute("data-locked") !== "1") return;
      el.removeAttribute("data-locked");
      el.readOnly = false;
    };
    el.addEventListener("focus", unlock);
    el.addEventListener("mousedown", unlock);
  });

  // Blog settings: load the selected theme's full stylesheet into the custom
  // CSS textarea as a starting template, and keep the "view theme CSS" link
  // pointing at the selected theme. The prefix before /themes/ is taken from
  // the page itself so it also works when the site is mounted under a path.
  document.querySelectorAll("[data-fill-theme-css]").forEach(function (btn) {
    var form = btn.closest("form");
    if (!form) return;
    var sel = form.querySelector('select[name="theme"]');
    var ta = form.querySelector('textarea[name="custom_css"]');
    var view = form.querySelector("[data-theme-css-link]");
    if (!sel || !ta) return;
    function themePrefix() {
      var link = document.querySelector('link[rel="stylesheet"][href*="/themes/"]');
      if (link) {
        return link.getAttribute("href").replace(/\/themes\/[^\/?#]+\.css.*$/, "");
      }
      var v = view && view.getAttribute("href") || "";
      return v.replace(/\/themes\/[^\/?#]+\.css.*$/, "");
    }
    function themeURL(theme) {
      return themePrefix() + "/themes/" + encodeURIComponent(theme) + ".css";
    }
    if (view) {
      sel.addEventListener("change", function () { view.setAttribute("href", themeURL(sel.value)); });
    }
    btn.addEventListener("click", function () {
      var ask = btn.getAttribute("data-confirm-text");
      if (ta.value.trim() && ask && !window.confirm(ask)) return;
      fetch(themeURL(sel.value), {credentials: "same-origin"})
        .then(function (r) { if (!r.ok) throw new Error(r.status); return r.text(); })
        .then(function (css) { ta.value = css.replace(/\s+$/, "") + "\n"; ta.focus(); })
        .catch(function () { window.alert(btn.getAttribute("data-fail-text") || "failed"); });
    });
  });

  // Reveal buttons for secret values (backup / restore keys).
  document.querySelectorAll("[data-toggle-secret]").forEach(function (btn) {
    btn.addEventListener("click", function () {
      var scope = btn.closest("td") || btn.parentElement || document;
      var code = scope.querySelector(".secret");
      if (!code) return;
      var full = code.getAttribute("data-secret") || "";
      code.textContent = code.textContent === "••••••••" ? full : "••••••••";
    });
  });
})();
