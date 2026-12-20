// THORChain Developer Docs: builds the "On this page" column from the
// page's h2/h3 headings and highlights the section being read.
// No dependencies; safe to remove if you no longer want the column.
(function () {
  "use strict";

  function init() {
    var aside = document.querySelector(".tc-pagetoc");
    var nav = document.querySelector(".tc-pagetoc-nav");
    var main = document.querySelector("#content main");
    if (!aside || !nav || !main) return;

    // Headings that sit inside callouts or folded blocks are skipped.
    var headings = Array.prototype.filter.call(
      main.querySelectorAll("h2[id], h3[id]"),
      function (h) {
        return !h.closest(".admonition, details");
      },
    );

    if (headings.length < 2) {
      aside.classList.add("is-empty");
      return;
    }

    var links = headings.map(function (h) {
      var a = document.createElement("a");
      a.href = "#" + h.id;
      a.textContent = h.textContent.trim();
      a.className = h.tagName === "H3" ? "tc-h3" : "tc-h2";
      nav.appendChild(a);
      return a;
    });

    var offset = 140; // header height plus breathing room
    var ticking = false;
    var last = -1;
    // A long list scrolls inside this box (thorchain.css)
    var box = aside.querySelector(".tc-pagetoc-inner");

    function update() {
      ticking = false;
      var current = 0;
      for (var i = 0; i < headings.length; i++) {
        if (headings[i].getBoundingClientRect().top - offset <= 0) current = i;
      }
      var atBottom =
        window.innerHeight + window.scrollY >= document.body.scrollHeight - 4;
      if (atBottom) current = headings.length - 1;
      links.forEach(function (a, i) {
        a.classList.toggle("active", i === current);
      });
      // Keep the active entry in view, only when it changes so the reader
      // can still scroll the list. Not scrollIntoView: that scrolls the page too.
      if (current === last || !box) return;
      last = current;
      if (box.scrollHeight <= box.clientHeight) return;
      var b = box.getBoundingClientRect();
      var r = links[current].getBoundingClientRect();
      var pad = 24;
      if (current === 0) {
        box.scrollTop = 0; // with the "On this page" title
      } else if (r.top < b.top + pad) {
        box.scrollTop -= b.top + pad - r.top;
      } else if (r.bottom > b.bottom - pad) {
        box.scrollTop += r.bottom - (b.bottom - pad);
      }
    }

    window.addEventListener(
      "scroll",
      function () {
        if (!ticking) {
          ticking = true;
          window.requestAnimationFrame(update);
        }
      },
      { passive: true },
    );
    update();
  }

  // The round Menu button in the header opens and closes the docs sidebar.
  function initMenu() {
    var btn = document.querySelector(".tc-menu");
    var toggle = document.getElementById("sidebar-toggle");
    if (!btn || !toggle) return;
    btn.addEventListener("click", function () {
      toggle.click();
    });
    // Its label and state follow the checkbox that shows the sidebar
    var anchor = document.getElementById("sidebar-toggle-anchor");
    if (!anchor) return;
    function sync() {
      btn.setAttribute("aria-expanded", anchor.checked ? "true" : "false");
      btn.setAttribute(
        "aria-label",
        anchor.checked ? "Close the menu" : "Open the menu",
      );
    }
    anchor.addEventListener("change", sync);
    sync();
  }

  // The search launcher in the header opens mdBook's own search: it clicks
  // the stock #search-toggle, so searcher.js does everything else.
  function initSearchLauncher() {
    var btn = document.querySelector(".tc-search-launcher");
    var toggle = document.getElementById("search-toggle");
    if (!btn || !toggle) return;
    btn.addEventListener("click", function () {
      toggle.click();
    });
    // The close X (#search-toggle while search is open) closes the way Esc does,
    // so ?search= leaves the URL too (mdBook's icon handler keeps it, and a reload
    // would reopen search). The last term stays in the bar, selected, as after Esc.
    // The launcher's toggle.click() runs while search is closed and passes through.
    var wrap = document.getElementById("search-wrapper");
    if (!wrap) return;
    wrap.addEventListener(
      "click",
      function (e) {
        if (wrap.classList.contains("hidden") || !toggle.contains(e.target))
          return;
        e.stopPropagation();
        document.dispatchEvent(
          new KeyboardEvent("keydown", { key: "Escape", bubbles: true }),
        );
      },
      true,
    );
  }

  // Below 1080px the header grows if its content wraps (text zoom, fallback
  // font), so publish its real height for the page offset, sidebar and dropdowns.
  function initHeaderHeight() {
    var header = document.querySelector(".tc-header");
    if (!header || typeof window.ResizeObserver !== "function") return;
    var root = document.documentElement;
    var last = 0;
    function update() {
      var h = Math.ceil(header.getBoundingClientRect().height);
      if (h > 0 && h !== last) {
        // 0 while hidden (print)
        last = h;
        root.style.setProperty("--tc-header-height", h + "px");
      }
    }
    new window.ResizeObserver(update).observe(header, { box: "border-box" });
    update();
  }

  // The sun / moon button flips between Light and Dark by clicking mdBook's own
  // theme buttons, so book.js and mermaid-init.js handle the switch as usual.
  function initThemeSwitch() {
    var btn = document.querySelector(".tc-theme-switch");
    if (!btn) return;
    btn.addEventListener("click", function () {
      var cl = document.documentElement.classList;
      var dark =
        cl.contains("coal") || cl.contains("navy") || cl.contains("ayu");
      var target = document.getElementById(dark ? "light" : "coal");
      if (target) target.click();
    });
  }

  if (document.readyState === "loading") {
    document.addEventListener("DOMContentLoaded", initHeaderHeight);
    document.addEventListener("DOMContentLoaded", initMenu);
    document.addEventListener("DOMContentLoaded", initSearchLauncher);
    document.addEventListener("DOMContentLoaded", init);
    document.addEventListener("DOMContentLoaded", initThemeSwitch);
  } else {
    initHeaderHeight();
    initMenu();
    initSearchLauncher();
    init();
    initThemeSwitch();
  }
})();
