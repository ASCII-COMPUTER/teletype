import assert from "node:assert/strict";
import { test } from "node:test";

import { Utf8Decoder, Utf8Encoder } from "./utf8.ts";

test("utf8 matches the platform's codec", () => {
  const enc = new Utf8Encoder();
  const dec = new Utf8Decoder();
  for (const s of ["", "hello", "héllo wörld", "日本語", "emoji 🚀 and 𝄞", "mixed \u0000 nul"]) {
    assert.deepEqual(enc.encode(s), new TextEncoder().encode(s), s);
    assert.equal(dec.decode(new TextEncoder().encode(s)), s);
  }
  // Malformed input decodes as the platform's does.
  for (const bad of [[0xff], [0xc3], [0xe6, 0x97], [0xed, 0xa0, 0x80], [0xf8, 0x88, 0x80, 0x80, 0x80], [0x61, 0x80, 0x62]]) {
    const b = new Uint8Array(bad);
    assert.equal(dec.decode(b), new TextDecoder().decode(b), String(bad));
  }
  assert.equal(dec.decode(new Uint8Array([0x68, 0x69]).buffer), "hi");
  assert.equal(dec.decode(), "");
});

test("utf8 decodes random bytes as the platform does", () => {
  const dec = new Utf8Decoder();
  const platform = new TextDecoder();
  let seed = 7;
  const rand = () => (seed = (seed * 1103515245 + 12345) & 0x7fffffff) & 0xff;
  for (let n = 0; n < 2000; n++) {
    const b = new Uint8Array(1 + (n % 12)).map(() => (rand() & 1 ? rand() : 0x80 | (rand() & 0x7f)));
    assert.equal(dec.decode(b), platform.decode(b), String([...b]));
  }
});
