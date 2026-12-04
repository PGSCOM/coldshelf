// Applies a saved light or dark choice before the page paints, so it never
// flashes the other theme. Without a choice the system setting decides (CSS).
try {
  const saved = localStorage.getItem("coldshelf-theme");
  if (saved === "light" || saved === "dark") document.documentElement.dataset.theme = saved;
} catch {}
