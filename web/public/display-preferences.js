(function () {
  try {
    var savedTheme = localStorage.getItem("nexus_v2_theme");
    if (savedTheme === "light") {
      document.documentElement.classList.remove("dark");
    } else {
      document.documentElement.classList.add("dark");
    }
    var savedScale = Number(localStorage.getItem("nexus_v2_font_scale") || "100");
    if (Number.isFinite(savedScale) && savedScale >= 85 && savedScale <= 135) {
      document.documentElement.style.setProperty("--nexus-font-scale", (savedScale / 100).toFixed(3));
      document.documentElement.dataset.fontScale = String(Math.round(savedScale));
    }
    var savedDensity = localStorage.getItem("nexus_v2_ui_density");
    if (savedDensity === "compact") {
      document.documentElement.setAttribute("data-density", "compact");
    } else {
      document.documentElement.removeAttribute("data-density");
    }
  } catch (e) {}
})();
