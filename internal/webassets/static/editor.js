// Blogfreely writing editor: Toast UI Editor integration.
// Provides a WYSIWYG / Markdown switch, an emoji picker and direct image
// uploads into the media library.
(function () {
  "use strict";

  var form = document.getElementById("post-form");
  var container = document.getElementById("bf-editor");
  if (!form || !container || !window.toastui || !window.toastui.Editor) return;

  var hidden = form.querySelector('textarea[name="content_md"]');
  var csrfInput = form.querySelector('input[name="csrf"]');
  var csrf = csrfInput ? csrfInput.value : "";
  var uploadURL = container.getAttribute("data-upload-url") || "/me/upload?json=1";
  var uploadFailed = container.getAttribute("data-upload-failed") || "Image upload failed. Please try again.";
  var emojiLabel = container.getAttribute("data-emoji-label") || "Emoji";
  var placeholder = container.getAttribute("data-placeholder") || "";
  var lang = (document.documentElement.lang || "").toLowerCase().indexOf("zh") === 0 ? "zh-CN" : "en-US";

  function pageIsDark() {
    var nodes = [document.body, document.documentElement];
    for (var i = 0; i < nodes.length; i++) {
      var value = window.getComputedStyle(nodes[i]).backgroundColor || "";
      var match = /rgba?\((\d+),\s*(\d+),\s*(\d+)(?:,\s*([\d.]+))?/.exec(value);
      if (!match) continue;
      if (match[4] !== undefined && parseFloat(match[4]) === 0) continue;
      var r = parseInt(match[1], 10);
      var g = parseInt(match[2], 10);
      var b = parseInt(match[3], 10);
      return r * 0.2126 + g * 0.7152 + b * 0.0722 < 128;
    }
    return true;
  }

  function uploadImage(blob, callback) {
    var data = new FormData();
    data.append("file", blob, blob.name || "image");
    data.append("csrf", csrf);
    fetch(uploadURL, {
      method: "POST",
      headers: { "X-CSRF-Token": csrf },
      body: data,
      credentials: "same-origin"
    })
      .then(function (response) {
        if (!response.ok) throw new Error("upload");
        return response.json();
      })
      .then(function (result) {
        if (!result || !result.url) throw new Error("upload");
        callback(result.url, blob.name || "");
      })
      .catch(function () {
        window.alert(uploadFailed);
      });
  }

  var editor = new window.toastui.Editor({
    el: container,
    height: "540px",
    minHeight: "360px",
    initialEditType: "wysiwyg",
    previewStyle: "tab",
    initialValue: hidden ? hidden.value || "" : "",
    language: lang,
    theme: pageIsDark() ? "dark" : "light",
    usageStatistics: false,
    placeholder: placeholder,
    toolbarItems: [
      [
        "heading",
        "bold",
        "italic",
        "strike",
        "image",
        {
          name: "bfEmoji",
          className: "bf-toolbar-emoji",
          text: "😀",
          tooltip: emojiLabel,
          command: "bfEmoji"
        }
      ],
      ["quote", "ul", "ol", "task", "table", "link", "codeblock"]
    ],
    hooks: { addImageBlobHook: uploadImage }
  });

  if (hidden) {
    form.addEventListener("submit", function () {
      hidden.value = editor.getMarkdown();
    });
  }

  document.addEventListener(
    "keydown",
    function (event) {
      if ((event.metaKey || event.ctrlKey) && (event.key === "s" || event.key === "S")) {
        event.preventDefault();
        if (hidden) hidden.value = editor.getMarkdown();
        if (form.requestSubmit) form.requestSubmit();
        else form.submit();
      }
    },
    true
  );

  // ----- emoji picker -----

  var emojis = [
    "😀", "😃", "😄", "😁", "😆", "😅", "😂", "🤣", "😊", "😇",
    "🙂", "🙃", "😉", "😌", "😍", "🥰", "😘", "😗", "😙", "😚",
    "😋", "😛", "😝", "😜", "🤪", "🤨", "🧐", "🤓", "😎", "🥳",
    "🤩", "😏", "😒", "😞", "😔", "😟", "😕", "🙁", "☹️", "😣",
    "😖", "😫", "😩", "🥺", "😢", "😭", "😤", "😠", "😡", "🤬",
    "🤯", "😳", "🥵", "🥶", "😱", "😨", "😰", "😥", "😓", "🤗",
    "🤔", "🤭", "🤫", "🤥", "😶", "😐", "😑", "😬", "🙄", "😯",
    "😦", "😧", "😮", "😲", "🥱", "😴", "🤤", "😪", "😵", "🤐",
    "🥴", "🤢", "🤮", "🤧", "😷", "🤒", "🤕", "🤑", "🤠", "😈",
    "👿", "👹", "👺", "🤡", "💩", "👻", "💀", "☠️", "👽", "👾",
    "🤖", "🎃", "😺", "😸", "😹", "😻", "😼", "😽", "🙀", "😿",
    "😾", "👋", "🤚", "🖐️", "✋", "🖖", "👌", "🤌", "🤏", "✌️",
    "🤞", "🤟", "🤘", "🤙", "👈", "👉", "👆", "👇", "☝️", "👍",
    "👎", "✊", "👊", "🤛", "🤜", "👏", "🙌", "👐", "🤲", "🤝",
    "🙏", "💅", "🤳", "💪", "🦾", "🦵", "🦶", "👂", "👃", "🧠",
    "👀", "👁️", "👅", "👄", "💋", "❤️", "🧡", "💛", "💚", "💙",
    "💜", "🖤", "🤍", "🤎", "💔", "❣️", "💕", "💞", "💓", "💗",
    "💖", "💘", "💝", "💟", "💌", "💢", "💥", "💫", "💦", "💨",
    "🔥", "✨", "⭐", "🌟", "⚡", "☄️", "🌈", "☀️", "🌤️", "⛅",
    "🌥️", "☁️", "🌦️", "🌧️", "⛈️", "🌩️", "🌨️", "❄️", "☃️", "⛄",
    "🌊", "🍂", "🍁", "🍃", "🌿", "☘️", "🍀", "🍄", "🌾", "💐",
    "🌷", "🌹", "🥀", "🌺", "🌸", "🌼", "🌻", "🌍", "🌎", "🌏",
    "🐶", "🐱", "🐭", "🐹", "🐰", "🦊", "🐻", "🐼", "🐨", "🐯",
    "🦁", "🐮", "🐷", "🐸", "🐵", "🐔", "🐧", "🐦", "🐤", "🦆",
    "🦅", "🦉", "🐺", "🐗", "🐴", "🦄", "🐝", "🐛", "🦋", "🐌",
    "🐞", "🐜", "🐢", "🐍", "🦎", "🐙", "🦑", "🦐", "🦀", "🐠",
    "🐟", "🐬", "🐳", "🐋", "🦈", "🐊", "🐘", "🦒", "🐑", "🐕",
    "🐈", "🕊️", "🍏", "🍎", "🍐", "🍊", "🍋", "🍌", "🍉", "🍇",
    "🍓", "🫐", "🍈", "🍒", "🍑", "🥭", "🍍", "🥥", "🥝", "🍅",
    "🥑", "🥦", "🌽", "🥕", "🍠", "🥐", "🍞", "🥖", "🧀", "🥚",
    "🍳", "🥞", "🥓", "🍔", "🍟", "🍕", "🥪", "🌮", "🌯", "🥗",
    "🍝", "🍜", "🍲", "🍛", "🍣", "🍱", "🥟", "🍤", "🍚", "🍡",
    "🍦", "🍰", "🎂", "🍮", "🍭", "🍬", "🍫", "🍿", "🍩", "🍪",
    "☕", "🍵", "🥤", "🧋", "🍺", "🍻", "🥂", "🍷", "🥃", "🍸",
    "🍹", "🍾", "🧊", "⚽", "🏀", "🏈", "⚾", "🎾", "🏐", "🎱",
    "🏓", "🏸", "🏒", "🏏", "⛳", "🎣", "🥊", "🥋", "🛹", "🎿",
    "🏂", "🏋️", "🤸", "🤺", "🏇", "🧘", "🏄", "🏊", "🚴", "🏆",
    "🥇", "🥈", "🥉", "🏅", "🎖️", "🎗️", "🎫", "🎟️", "🎪", "🎭",
    "🎨", "🎬", "🎤", "🎧", "🎼", "🎹", "🥁", "🎷", "🎺", "🎸",
    "🎻", "🎲", "🎯", "🎳", "🎮", "🎰", "🧩", "🚗", "🚕", "🚙",
    "🚌", "🚎", "🏎️", "🚓", "🚑", "🚒", "🚐", "🚚", "🚛", "🚜",
    "🛴", "🚲", "🛵", "🏍️", "🚨", "🚔", "🚄", "🚅", "🚈", "🚂",
    "🚇", "🚉", "✈️", "🛫", "🛬", "🚀", "🛸", "🚁", "⛵", "🚤",
    "🚢", "⚓", "⛽", "🚧", "🚦", "🚥", "🗺️", "🗿", "🗽", "🗼",
    "🏰", "🏯", "🏟️", "🎡", "🎢", "🎠", "⛲", "🏖️", "🏝️", "🏜️",
    "🌋", "⛰️", "🏔️", "🏕️", "⛺", "🏠", "🏡", "🏢", "🏬", "🏥",
    "🏦", "🏨", "🏪", "🏫", "⛪", "🕌", "🕍", "🕋", "🌅", "🌄",
    "🌠", "🎇", "🎆", "🌇", "🌆", "🏙️", "🌃", "🌌", "🌉", "🌁",
    "⌚", "📱", "💻", "⌨️", "🖥️", "🖨️", "🖱️", "🕹️", "💽", "💾",
    "💿", "📀", "📷", "📸", "📹", "🎥", "📞", "☎️", "📟", "📺",
    "📻", "🎙️", "🧭", "⏱️", "⏲️", "⏰", "🕰️", "⌛", "⏳", "📡",
    "🔋", "🔌", "💡", "🔦", "🕯️", "🧯", "💰", "💳", "💎", "⚖️",
    "🔧", "🔨", "⚒️", "🛠️", "⛏️", "🔩", "⚙️", "🧱", "⛓️", "🧲",
    "🔫", "💣", "🧨", "🪓", "🔪", "🗡️", "⚔️", "🛡️", "🚬", "⚰️",
    "🏺", "🔮", "📿", "🧿", "⚗️", "🔭", "🔬", "🩹", "🩺", "💊",
    "💉", "🧬", "🦠", "🧫", "🧪", "🌡️", "🧹", "🧺", "🧻", "🚽",
    "🚿", "🛁", "🧼", "🪥", "🪒", "🧽", "🧴", "🛎️", "🔑", "🗝️",
    "🚪", "🪑", "🛋️", "🛏️", "🧸", "🖼️", "🪞", "🛍️", "🛒", "🎁",
    "🎈", "🎏", "🎀", "🪄", "🧧", "📦", "📫", "📬", "📭", "📮",
    "📜", "📄", "📊", "📈", "📉", "📅", "📇", "📋", "📁", "📂",
    "📰", "📓", "📔", "📒", "📕", "📗", "📘", "📙", "📚", "📖",
    "🔖", "🔗", "📎", "📐", "📏", "🧮", "📌", "📍", "✂️", "🖊️",
    "🖋️", "✒️", "🖌️", "🖍️", "📝", "✏️", "🔍", "🔎", "🔒", "🔓"
  ];

  var popover = null;

  function closeEmoji() {
    if (popover) popover.style.display = "none";
  }

  function insertEmoji(emoji) {
    editor.focus();
    editor.insertText(emoji);
    closeEmoji();
  }

  function findTrigger() {
    var nodes = container.querySelectorAll(".bf-toolbar-emoji");
    for (var i = 0; i < nodes.length; i++) {
      var rect = nodes[i].getBoundingClientRect();
      if (rect.width > 0 && rect.height > 0) return nodes[i];
    }
    return container.querySelector(".toastui-editor-toolbar .more") || container.querySelector(".toastui-editor-toolbar");
  }

  function openEmoji() {
    if (!popover) {
      popover = document.createElement("div");
      popover.className = "bf-emoji-popover";
      popover.setAttribute("role", "dialog");
      popover.setAttribute("aria-label", emojiLabel);
      emojis.forEach(function (emoji) {
        var button = document.createElement("button");
        button.type = "button";
        button.textContent = emoji;
        button.addEventListener("click", function (event) {
          event.preventDefault();
          insertEmoji(emoji);
        });
        popover.appendChild(button);
      });
      document.body.appendChild(popover);
    }

    var trigger = findTrigger();
    popover.style.display = "grid";
    var width = popover.offsetWidth;
    var height = popover.offsetHeight;
    var left = 8;
    var top = 8;
    if (trigger) {
      var rect = trigger.getBoundingClientRect();
      left = Math.min(rect.left, window.innerWidth - width - 8);
      top = rect.bottom + 6;
      if (top + height > window.innerHeight - 8) {
        top = Math.max(8, rect.top - height - 6);
      }
    }
    popover.style.left = Math.max(8, left) + "px";
    popover.style.top = top + "px";
  }

  function toggleEmoji() {
    if (popover && popover.style.display === "grid") {
      closeEmoji();
      return;
    }
    openEmoji();
  }

  editor.addCommand("markdown", "bfEmoji", toggleEmoji);
  editor.addCommand("wysiwyg", "bfEmoji", toggleEmoji);

  document.addEventListener("click", function (event) {
    if (!popover || popover.style.display !== "grid") return;
    if (popover.contains(event.target)) return;
    if (event.target.closest && event.target.closest(".bf-toolbar-emoji")) return;
    closeEmoji();
  });

  document.addEventListener("keydown", function (event) {
    if (event.key === "Escape") closeEmoji();
  });

  window.addEventListener("resize", closeEmoji);
  window.addEventListener("scroll", closeEmoji, true);
})();
