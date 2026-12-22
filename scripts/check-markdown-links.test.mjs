import assert from "node:assert/strict";
import { mkdirSync, mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import { test } from "node:test";
import { checkLinks, hasExactCase, slugify } from "./check-markdown-links.mjs";

function fixture(files) {
  const cwd = mkdtempSync(join(tmpdir(), "check-markdown-links-"));
  for (const [name, body] of Object.entries(files)) {
    const path = join(cwd, name);
    mkdirSync(join(path, ".."), { recursive: true });
    writeFileSync(path, body);
  }
  return cwd;
}

test("hasExactCase compares against on-disk names, not existsSync", (t) => {
  const cwd = fixture({ "target.md": "# Target\n", "sub/inner.md": "# Inner\n" });
  t.after(() => rmSync(cwd, { recursive: true, force: true }));

  assert.equal(hasExactCase(cwd, resolve(cwd, "target.md")), true);
  assert.equal(hasExactCase(cwd, resolve(cwd, "Target.md")), false);
  assert.equal(hasExactCase(cwd, resolve(cwd, "sub/inner.md")), true);
  assert.equal(hasExactCase(cwd, resolve(cwd, "Sub/inner.md")), false);
  assert.equal(hasExactCase(cwd, resolve(cwd, "sub/Inner.md")), false);
  // The repository root itself and targets outside it keep existsSync behaviour.
  assert.equal(hasExactCase(cwd, cwd), true);
});

test("checkLinks accepts exact-case links and rejects wrong-case ones", (t) => {
  const cwd = fixture({
    "target.md": "# Target\n\n## Same Name\n\n## Same Name\n",
    "a.md": [
      "[ok](target.md) [ok](target.md#same-name-1) [dir](sub)",
      "[bad](Target.md) [bad-anchor](target.md#same-name-2)",
      "[missing](nope.md) [same-file](#missing-heading)",
      "[external](https://example.com/nope) [mail](mailto:a@example.com)",
      "```",
      "[fenced](nope.md)",
      "```",
      "",
    ].join("\n"),
    "sub/inner.md": "# Inner\n",
  });
  t.after(() => rmSync(cwd, { recursive: true, force: true }));

  const { problems } = checkLinks(["a.md"], cwd);
  const text = problems.join("\n");
  assert.match(text, /a\.md:2: broken link: Target\.md/);
  assert.match(text, /broken anchor: target\.md#same-name-2/);
  assert.match(text, /broken link: nope\.md/);
  assert.match(text, /broken anchor: #missing-heading/);
  assert.doesNotMatch(text, /fenced|example\.com|mailto/);
  assert.equal(problems.length, 4);
});

test("checkLinks passes when every relative link resolves", (t) => {
  const cwd = fixture({
    "target.md": "# Target\n",
    "a.md": "[ok](target.md#target) [self](#heading)\n\n## Heading\n",
  });
  t.after(() => rmSync(cwd, { recursive: true, force: true }));

  assert.deepEqual(checkLinks(["a.md"], cwd).problems, []);
});

// The first three are anchors GitHub generated for headings in vercel/next.js
// and fsevents/fsevents.
test("slugify keeps <words> in code spans and drops real tags", () => {
  const anchors = {
    "Using `<video>` and `<iframe>`": "using-video-and-iframe",
    '`<link rel="preload">`': "link-relpreload",
    "`watch(id: string) => Promise<undefined>`": "watchid-string--promiseundefined",
    "``a ` <b>`` and <kbd>c</kbd>": "a--b-and-c",
    "Use <kbd>Ctrl</kbd> now": "use-ctrl-now",
    "a < b": "a--b",
    "an unclosed ` before <b>bold</b>": "an-unclosed--before-bold",
  };
  for (const [heading, anchor] of Object.entries(anchors)) {
    assert.equal(slugify(heading), anchor, heading);
  }
});

test("checkLinks resolves a link to a heading with <words> in code", (t) => {
  const cwd = fixture({
    "a.md": "[ok](#argon-checkout-branch) [bad](#argon-checkout-)\n\n## `argon checkout <branch>`\n",
  });
  t.after(() => rmSync(cwd, { recursive: true, force: true }));

  const { problems } = checkLinks(["a.md"], cwd);
  assert.equal(problems.length, 1);
  assert.match(problems[0], /broken anchor: #argon-checkout- /);
});
