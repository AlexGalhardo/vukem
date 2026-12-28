import path from "node:path";
import { fileURLToPath } from "node:url";
import react from "@astrojs/react";
import tailwindcss from "@tailwindcss/vite";
import { defineConfig } from "astro/config";
import { site } from "./lib/site.ts";
import { withBase } from "./lib/site-path.ts";

const { origin, pathname } = new URL(site.url);

// Astro prefixes the base to the source of a redirect, not to its destination.
const redirects = {
  "/docs": "/docs/introduction/",
  "/docs/0.20": "/docs/0.20/introduction/",
  "/docs/finance-saas": "/docs/finance-saas-edition/",
};
const root = path.dirname(fileURLToPath(import.meta.url));

// Static HTML for GitHub Pages. The docs and old snapshot roots open their introductions.
export default defineConfig({
  site: origin,
  base: pathname,
  output: "static",
  outDir: "out",
  trailingSlash: "always",
  build: { format: "directory" },
  server: { port: 3000 },
  integrations: [react()],
  vite: {
    plugins: [tailwindcss()],
    resolve: {
      alias: { "@": root },
    },
  },
  redirects: Object.fromEntries(Object.entries(redirects).map(([from, to]) => [from, withBase(to, pathname)])),
});
