(function () {
  "use strict";
  var choice="gruvbox-light", panels={};
  try { choice=localStorage.getItem("pellets-theme")||choice; panels=JSON.parse(localStorage.getItem("pellets-panels")||"{}"); } catch (_) {}
  var settings = JSON.parse(document.documentElement.dataset.settings || "{}");
  choice = settings.theme || choice;
  if(settings.navigation_visible !== undefined) panels.navigation = settings.navigation_visible === "true";
  if(choice==="system") choice=matchMedia("(prefers-color-scheme: dark)").matches?"dark":"light";
  if(!["gruvbox-light","gruvbox-dark","light","dark","icy"].includes(choice)) choice="gruvbox-light";
  document.documentElement.dataset.themeChoice=choice;
  document.documentElement.dataset.theme=choice;
  document.documentElement.classList.toggle("navigation-collapsed",panels.navigation===false);
}());
