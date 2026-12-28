// The address the site is published at. A path in it ("/vukem") becomes the Astro base,
// so moving to a custom domain only changes this line and the Pages setting.
export const site = {
  name: "Vukem",
  url: process.env.SITE_URL ?? "https://alexgalhardo.github.io/vukem",
  repo: "https://github.com/AlexGalhardo/vukem",
  editBase: "https://github.com/AlexGalhardo/vukem/edit/main/site/content",
} as const;
