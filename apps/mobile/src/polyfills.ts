// What @teletype/surface needs from the platform that React Native may lack: a CSPRNG
// for keys and handshakes (from expo-crypto), and TextEncoder/TextDecoder for UTF-8.
// Imported first, before anything that generates keys.

import { getRandomValues } from "expo-crypto";

import { Utf8Decoder, Utf8Encoder } from "./utf8.ts";

const g = globalThis as unknown as {
  crypto?: { getRandomValues?: unknown };
  TextEncoder?: unknown;
  TextDecoder?: unknown;
};

g.crypto ??= {};
g.crypto.getRandomValues ??= getRandomValues;

g.TextDecoder ??= Utf8Decoder;
g.TextEncoder ??= Utf8Encoder;
