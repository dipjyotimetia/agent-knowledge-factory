// Edition toggle, table-of-contents highlight and the contents filter.
(function () {
  "use strict";
  var root = document.documentElement;

  function isEvening() {
    if (root.dataset.edition) return root.dataset.edition === "evening";
    return window.matchMedia("(prefers-color-scheme: dark)").matches;
  }

  var toggle = document.querySelector(".edition");
  if (toggle) {
    toggle.setAttribute("aria-pressed", String(isEvening()));
    toggle.addEventListener("click", function () {
      var next = isEvening() ? "morning" : "evening";
      root.dataset.edition = next;
      toggle.setAttribute("aria-pressed", String(next === "evening"));
      try { localStorage.setItem("akf-edition", next); } catch (e) {}
    });
  }

  // Highlight the section being read in the margin table of contents.
  var tocLinks = Array.prototype.slice.call(document.querySelectorAll(".margin .toc a"));
  if (tocLinks.length && "IntersectionObserver" in window) {
    var byId = {};
    tocLinks.forEach(function (a) { byId[decodeURIComponent(a.hash.slice(1))] = a; });
    var headings = tocLinks
      .map(function (a) { return document.getElementById(decodeURIComponent(a.hash.slice(1))); })
      .filter(Boolean);
    var observer = new IntersectionObserver(function (entries) {
      entries.forEach(function (e) {
        if (!e.isIntersecting) return;
        tocLinks.forEach(function (a) { a.classList.remove("is-active"); });
        var link = byId[e.target.id];
        if (link) link.classList.add("is-active");
      });
    }, { rootMargin: "-10% 0px -75% 0px" });
    headings.forEach(function (h) { observer.observe(h); });
  }

  // Filter the contents on the home page.
  var filter = document.getElementById("filter");
  if (filter) {
    var entries = Array.prototype.slice.call(document.querySelectorAll("[data-entry]"));
    var groups = Array.prototype.slice.call(document.querySelectorAll("[data-section]"));
    var empty = document.querySelector(".filter-empty");
    filter.addEventListener("input", function () {
      var q = filter.value.trim().toLowerCase();
      entries.forEach(function (li) {
        li.hidden = q !== "" && li.textContent.toLowerCase().indexOf(q) === -1;
      });
      var any = false;
      groups.forEach(function (g) {
        var visible = g.querySelectorAll("[data-entry]:not([hidden])").length > 0;
        g.hidden = !visible;
        any = any || visible;
      });
      if (empty) empty.textContent = any ? "" : "No page matches. Try a shorter word.";
    });
  }
})();
