// A UTF-8 TextEncoder and TextDecoder, for JavaScript engines without them. Decoding
// follows the WHATWG Encoding Standard, so malformed input gives the same U+FFFDs.

function bytesOf(input?: ArrayBuffer | ArrayBufferView): Uint8Array {
  if (!input) return new Uint8Array();
  if (input instanceof Uint8Array) return input;
  if (ArrayBuffer.isView(input)) return new Uint8Array(input.buffer, input.byteOffset, input.byteLength);
  return new Uint8Array(input);
}

export class Utf8Decoder {
  readonly encoding = "utf-8";

  decode(input?: ArrayBuffer | ArrayBufferView): string {
    const b = bytesOf(input);
    const out: number[] = [];
    let s = "";
    const flush = () => {
      s += String.fromCodePoint(...out);
      out.length = 0;
    };
    let cp = 0;
    let need = 0;
    let lower = 0x80;
    let upper = 0xbf;
    for (let i = 0; i < b.length; i++) {
      const c = b[i]!;
      if (need === 0) {
        if (c < 0x80) out.push(c);
        else if (c >= 0xc2 && c <= 0xdf) {
          need = 1;
          cp = c & 0x1f;
        } else if (c >= 0xe0 && c <= 0xef) {
          if (c === 0xe0) lower = 0xa0;
          if (c === 0xed) upper = 0x9f;
          need = 2;
          cp = c & 0x0f;
        } else if (c >= 0xf0 && c <= 0xf4) {
          if (c === 0xf0) lower = 0x90;
          if (c === 0xf4) upper = 0x8f;
          need = 3;
          cp = c & 0x07;
        } else out.push(0xfffd);
      } else if (c < lower || c > upper) {
        // The sequence broke off: one U+FFFD for it, and this byte starts afresh.
        need = 0;
        lower = 0x80;
        upper = 0xbf;
        out.push(0xfffd);
        i--;
      } else {
        lower = 0x80;
        upper = 0xbf;
        cp = (cp << 6) | (c & 0x3f);
        if (--need === 0) out.push(cp);
      }
      if (out.length > 4096) flush();
    }
    if (need > 0) out.push(0xfffd);
    flush();
    return s;
  }
}

export class Utf8Encoder {
  readonly encoding = "utf-8";

  encode(s = ""): Uint8Array {
    const out: number[] = [];
    for (const ch of s) {
      let cp = ch.codePointAt(0)!;
      if (cp >= 0xd800 && cp <= 0xdfff) cp = 0xfffd; // a lone surrogate
      if (cp < 0x80) out.push(cp);
      else if (cp < 0x800) out.push(0xc0 | (cp >> 6), 0x80 | (cp & 0x3f));
      else if (cp < 0x10000) out.push(0xe0 | (cp >> 12), 0x80 | ((cp >> 6) & 0x3f), 0x80 | (cp & 0x3f));
      else out.push(0xf0 | (cp >> 18), 0x80 | ((cp >> 12) & 0x3f), 0x80 | ((cp >> 6) & 0x3f), 0x80 | (cp & 0x3f));
    }
    return new Uint8Array(out);
  }
}
