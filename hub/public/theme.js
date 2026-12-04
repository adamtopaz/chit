// This device's theme, applied before the page draws, so it doesn't flash:
// data-theme on <html> (none follows the device's light or dark), and the
// browser's and phone's bars in the theme's colour. app.js changes it.
(function () {
  var colors = { light: "#ffffff", dark: "#1d2027", paper: "#fffcf5", midnight: "#131c31", forest: "#17211c" };
  var t = null;
  try {
    t = localStorage.getItem("chit-theme");
  } catch (e) {}
  if (!colors[t]) return;
  document.documentElement.dataset.theme = t;
  var metas = document.querySelectorAll('meta[name="theme-color"]');
  for (var i = 0; i < metas.length; i++) {
    metas[i].setAttribute("content", colors[t]);
    metas[i].removeAttribute("media");
  }
})();
