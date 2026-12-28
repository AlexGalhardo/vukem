import assert from "node:assert/strict";
import { test } from "node:test";
import { withBase, withoutBase } from "../lib/site-path.ts";

test("root-relative paths move under the base", () => {
  assert.equal(withBase("/", "/vukem/"), "/vukem/");
  assert.equal(withBase("/docs/mail/#x", "/vukem"), "/vukem/docs/mail/#x");
  assert.equal(withBase("/docs/mail/", "/"), "/docs/mail/");
});

test("other URLs keep their address", () => {
  for (const href of ["https://go.dev/", "//cdn.example/x", "#groups", "mailto:a@b.c", ""]) {
    assert.equal(withBase(href, "/vukem/"), href);
  }
});

test("the base is removed only as a whole segment", () => {
  assert.equal(withoutBase("/vukem/docs/mail", "/vukem/"), "/docs/mail");
  assert.equal(withoutBase("/vukem", "/vukem/"), "/");
  assert.equal(withoutBase("/vukem-video/docs", "/vukem/"), "/vukem-video/docs");
  assert.equal(withoutBase("/docs/mail", "/"), "/docs/mail");
});
