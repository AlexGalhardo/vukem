import type { ComponentProps } from "react";
import { sitePath } from "@/lib/site-path";

/** A plain anchor. The docs site is static HTML, so there is no client router; internal paths get
 * the base and the trailing slash the pages are served at, so a click never goes through a redirect. */
export function Link({ href, ...rest }: ComponentProps<"a">) {
  return <a href={href === undefined ? href : sitePath(href)} {...rest} />;
}
