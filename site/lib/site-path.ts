import { withTrailingSlash } from "./trailing-slash.ts";

/** Prefixes a root-relative path with the base the site is served under ("/vukem/"); other URLs are returned as they are. */
export function withBase(href: string, base: string): string {
  if (!href.startsWith("/") || href.startsWith("//")) return href;
  return base.replace(/\/$/, "") + href;
}

/** Removes the base from a browser pathname, giving the path the navigation uses. */
export function withoutBase(pathname: string, base: string): string {
  const prefix = base.replace(/\/$/, "");
  if (prefix === "" || !(pathname === prefix || pathname.startsWith(`${prefix}/`))) return pathname;
  return pathname.slice(prefix.length) || "/";
}

/** The address an internal path is served at: under the base, with the trailing slash. */
export function sitePath(href: string): string {
  return withBase(withTrailingSlash(href), import.meta.env.BASE_URL);
}
