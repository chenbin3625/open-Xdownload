(function () {
  try {
    var pref = localStorage.getItem("open-xdownload-theme");
    var dark =
      pref === "dark" ||
      (pref !== "light" &&
        typeof window.matchMedia === "function" &&
        window.matchMedia("(prefers-color-scheme: dark)").matches);
    document.documentElement.style.colorScheme = dark ? "dark" : "light";
    var meta = document.querySelector('meta[name="theme-color"]');
    if (meta) meta.setAttribute("content", dark ? "#16161a" : "#ffffff");
    if (dark && document.body) {
      document.body.setAttribute("theme-mode", "dark");
    }
  } catch (_) {}
})();
