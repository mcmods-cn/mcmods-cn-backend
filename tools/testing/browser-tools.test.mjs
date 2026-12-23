import test from "node:test";
import assert from "node:assert/strict";
import { outsidePixels, textures } from "./export_multipart/slot-pixels.mjs";
import { mkdtemp, rm, stat, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { spawnSync } from "node:child_process";
import { fileURLToPath } from "node:url";

test("browser initialization failure releases the private backend fixture", async () => {
  const dir = await mkdtemp(join(tmpdir(), "ai-browser-"));
  try {
    await writeFile(join(dir, "runtime.json"), "invalid");
    const result = spawnSync(process.execPath, [fileURLToPath(new URL("./ai_configuration_browser.mjs", import.meta.url)), dir, dir]);
    assert.notEqual(result.status, 0);
    assert.equal((await stat(join(dir, "stop.flag"))).size, 0);
  } finally {
    await rm(dir, {recursive:true, force:true});
  }
});

test("outer pixel check distinguishes one-pixel smoothing from overflow", () => {
  const info = {width:16, height:16}, hit = {x:4, y:4, width:8, height:8};
  const shown = {info, data:Buffer.alloc(1024)}, hidden = {info, data:Buffer.alloc(1024)};
  shown.data[(5*16 + 3)*4] = 30;
  assert.equal(outsidePixels(shown,hidden,hit), 0);
  shown.data[(5*16 + 2)*4] = 30;
  assert.equal(outsidePixels(shown,hidden,hit), 1);
});

test("slot textures share one bounded archive pass", () => {
  let calls = 0;
  const open = size => textures(null, (_, {filter}) => {
    calls++;
    assert(filter({name:"x",originalSize:size}));
    return {x:Buffer.from([1])};
  }, new Set(["x"]));
  const original = open(1);
  assert.equal(original("x"),original("x"));
  assert.equal(calls,1);
  assert.throws(() => open(1e10));
});
