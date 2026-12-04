#!/usr/bin/env node
// Builds TELETYPE release archives:
//
//   node scripts/release.mjs [--version v0.1.0] [--targets linux/amd64,windows/amd64] [--out dist/release]
//
// For each target it cross-compiles the runtime (web UI embedded, cgo off), adds the
// windowless teletypew.exe on Windows and the bundled harness-host, and writes
// teletype_<os>_<arch>.tar.gz (.zip on Windows). Then checksums.txt, and the install
// scripts next to them, ready to upload as one GitHub release.
// Needs Go, Node and pnpm (`mise install`), with `pnpm install` done.
import { execFileSync } from "node:child_process";
import { createHash } from "node:crypto";
import { chmodSync, cpSync, mkdirSync, readFileSync, readdirSync, rmSync, statSync, writeFileSync } from "node:fs";
import { dirname, join, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import { crc32, deflateRawSync, gzipSync } from "node:zlib";

const root = resolve(dirname(fileURLToPath(import.meta.url)), "..");
const ALL = ["linux/amd64", "linux/arm64", "darwin/amd64", "darwin/arm64", "windows/amd64", "windows/arm64"];

function arg(name, def) {
  const i = process.argv.indexOf(`--${name}`);
  return i > 0 && process.argv[i + 1] ? process.argv[i + 1] : def;
}

function sh(cmd, args, opts = {}) {
  console.log(`$ ${cmd} ${args.join(" ")}`);
  execFileSync(cmd, args, { stdio: "inherit", cwd: root, ...opts });
}

function gitVersion() {
  try {
    return execFileSync("git", ["describe", "--tags", "--exact-match"], { cwd: root, stdio: ["ignore", "pipe", "ignore"] }).toString().trim();
  } catch {
    return "";
  }
}

const version = arg("version", process.env.RELEASE_VERSION || gitVersion());
if (!/^v\d+\.\d+\.\d+(-[0-9A-Za-z.-]+)?$/.test(version)) {
  console.error(`release: need a version like v0.1.0 (got ${JSON.stringify(version)}); pass --version or tag the commit`);
  process.exit(2);
}
const targets = arg("targets", ALL.join(",")).split(",").map((t) => t.trim()).filter(Boolean);
for (const t of targets) {
  if (!ALL.includes(t)) {
    console.error(`release: unknown target ${t}; known: ${ALL.join(", ")}`);
    process.exit(2);
  }
}
const out = resolve(root, arg("out", "dist/release"));
const stage = join(out, ".stage");
rmSync(out, { recursive: true, force: true });
mkdirSync(stage, { recursive: true });

// 1. The web UI, embedded into the runtime.
sh("pnpm", ["--filter", "@teletype/web", "build"]);
const embed = join(root, "apps/runtime/internal/webui/dist");
rmSync(embed, { recursive: true, force: true });
cpSync(join(root, "apps/web/dist"), embed, { recursive: true });
writeFileSync(join(embed, ".gitkeep"), "");

// 2. harness-host as one file (it runs with the user's node).
const host = join(stage, "teletype-harness-host.mjs");
sh("pnpm", ["--filter", "@teletype/harness-host", "run", "bundle", host]);

// 3. The runtime for every target.
const ldflags = `-s -w -X github.com/ascii-computer/teletype/apps/runtime/internal/version.Version=${version}`;
const sums = [];
for (const target of targets) {
  const [goos, goarch] = target.split("/");
  const dir = join(stage, `${goos}_${goarch}`);
  mkdirSync(dir, { recursive: true });
  const env = { ...process.env, GOOS: goos, GOARCH: goarch, CGO_ENABLED: "0" };
  const exe = goos === "windows" ? "teletype.exe" : "teletype";
  sh("go", ["build", "-trimpath", "-ldflags", ldflags, "-o", join(dir, exe), "./apps/runtime/cmd/teletype"], { env });
  if (goos === "windows") {
    // Same program without a console window, for running in the background.
    sh("go", ["build", "-trimpath", "-ldflags", `${ldflags} -H=windowsgui`, "-o", join(dir, "teletypew.exe"), "./apps/runtime/cmd/teletype"], { env });
  }
  cpSync(host, join(dir, "teletype-harness-host.mjs"));

  const files = readdirSync(dir).sort().map((name) => ({ name, data: readFileSync(join(dir, name)), mode: name.endsWith(".mjs") ? 0o644 : 0o755 }));
  const name = goos === "windows" ? `teletype_${goos}_${goarch}.zip` : `teletype_${goos}_${goarch}.tar.gz`;
  const archive = goos === "windows" ? zip(files) : targz(files);
  writeFileSync(join(out, name), archive);
  sums.push(`${createHash("sha256").update(archive).digest("hex")}  ${name}`);
  console.log(`  ${name}  ${(archive.length / 1e6).toFixed(1)} MB`);
}

// 4. Checksums and the install scripts.
writeFileSync(join(out, "checksums.txt"), sums.join("\n") + "\n");
for (const s of ["install.sh", "install.ps1"]) {
  cpSync(join(root, "scripts", s), join(out, s));
}
chmodSync(join(out, "install.sh"), 0o755);
rmSync(stage, { recursive: true, force: true });
console.log(`\n${version}: ${readdirSync(out).length} files in ${out}`);
for (const f of readdirSync(out)) console.log(`  ${f.padEnd(32)} ${statSync(join(out, f)).size} bytes`);

// --- Archives, written by hand so the script needs nothing beyond Node. ---

function targz(files) {
  const mtime = Math.floor(Date.now() / 1000);
  const blocks = [];
  for (const f of files) {
    const h = Buffer.alloc(512);
    const field = (s, off, len) => h.write(s, off, len, "ascii");
    const octal = (n, off, len) => field(n.toString(8).padStart(len - 1, "0") + "\0", off, len);
    field(f.name, 0, 100);
    octal(f.mode, 100, 8);
    octal(0, 108, 8);
    octal(0, 116, 8);
    octal(f.data.length, 124, 12);
    octal(mtime, 136, 12);
    field("        ", 148, 8); // checksum placeholder
    field("0", 156, 1);
    field("ustar\0", 257, 6);
    field("00", 263, 2);
    field("root", 265, 32);
    field("root", 297, 32);
    let sum = 0;
    for (const b of h) sum += b;
    field(sum.toString(8).padStart(6, "0") + "\0 ", 148, 8);
    blocks.push(h, f.data, Buffer.alloc((512 - (f.data.length % 512)) % 512));
  }
  blocks.push(Buffer.alloc(1024));
  return gzipSync(Buffer.concat(blocks), { level: 9 });
}

function zip(files) {
  const d = new Date();
  const time = (d.getHours() << 11) | (d.getMinutes() << 5) | Math.floor(d.getSeconds() / 2);
  const date = ((d.getFullYear() - 1980) << 9) | ((d.getMonth() + 1) << 5) | d.getDate();
  const locals = [];
  const central = [];
  let offset = 0;
  for (const f of files) {
    const name = Buffer.from(f.name);
    const body = deflateRawSync(f.data, { level: 9 });
    const crc = crc32(f.data);
    const local = Buffer.alloc(30);
    local.writeUInt32LE(0x04034b50, 0);
    local.writeUInt16LE(20, 4);
    local.writeUInt16LE(0, 6);
    local.writeUInt16LE(8, 8);
    local.writeUInt16LE(time, 10);
    local.writeUInt16LE(date, 12);
    local.writeUInt32LE(crc, 14);
    local.writeUInt32LE(body.length, 18);
    local.writeUInt32LE(f.data.length, 22);
    local.writeUInt16LE(name.length, 26);
    local.writeUInt16LE(0, 28);
    const cd = Buffer.alloc(46);
    cd.writeUInt32LE(0x02014b50, 0);
    cd.writeUInt16LE((3 << 8) | 20, 4); // made by Unix, so the mode below counts
    cd.writeUInt16LE(20, 6);
    cd.writeUInt16LE(0, 8);
    cd.writeUInt16LE(8, 10);
    cd.writeUInt16LE(time, 12);
    cd.writeUInt16LE(date, 14);
    cd.writeUInt32LE(crc, 16);
    cd.writeUInt32LE(body.length, 20);
    cd.writeUInt32LE(f.data.length, 24);
    cd.writeUInt16LE(name.length, 28);
    cd.writeUInt32LE(((0o100000 | f.mode) << 16) >>> 0, 38);
    cd.writeUInt32LE(offset, 42);
    locals.push(local, name, body);
    central.push(cd, name);
    offset += local.length + name.length + body.length;
  }
  const cdBuf = Buffer.concat(central);
  const end = Buffer.alloc(22);
  end.writeUInt32LE(0x06054b50, 0);
  end.writeUInt16LE(files.length, 8);
  end.writeUInt16LE(files.length, 10);
  end.writeUInt32LE(cdBuf.length, 12);
  end.writeUInt32LE(offset, 16);
  return Buffer.concat([...locals, cdBuf, end]);
}
