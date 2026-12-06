(() => {
  const root = document.documentElement;
  const preference = window.matchMedia("(prefers-color-scheme: dark)");
  let selection;

  function readTheme() {
    try {
      const theme = localStorage.getItem("theme");
      selection = theme === "light" || theme === "dark" ? theme : undefined;
    } catch {}
  }

  function applyTheme() {
    const dark = (selection ?? (preference.matches ? "dark" : "light")) === "dark";
    root.classList.toggle("dark", dark);
    document.querySelector('meta[name="theme-color"]')?.setAttribute("content", dark ? "#0b0e13" : "#edf2f7");
    const toggle = document.getElementById("appearanceToggle");
    if (toggle) toggle.textContent = dark ? "浅色模式" : "深色模式";
  }

  readTheme();
  applyTheme();
  preference.addEventListener("change", applyTheme);
  window.addEventListener("storage", (event) => {
    if (event.key !== "theme" && event.key !== null) return;
    readTheme();
    applyTheme();
  });
  document.addEventListener("DOMContentLoaded", () => {
    applyTheme();
    document.getElementById("appearanceToggle")?.addEventListener("click", () => {
      selection = root.classList.contains("dark") ? "light" : "dark";
      try { localStorage.setItem("theme", selection); } catch {}
      applyTheme();
    });
  }, { once: true });
})();
