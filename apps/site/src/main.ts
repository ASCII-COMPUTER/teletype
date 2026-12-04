import "./styles.css";

const root = document.documentElement;
root.classList.add("js");
const reducedMotion = matchMedia("(prefers-reduced-motion: reduce)").matches;

// --- Theme: follows the system until the visitor picks one. ---
const systemDark = matchMedia("(prefers-color-scheme: dark)");
function applyTheme() {
  const chosen = root.dataset.theme;
  root.toggleAttribute("data-dark", chosen ? chosen === "dark" : systemDark.matches);
}
applyTheme();
systemDark.addEventListener("change", applyTheme);
document.getElementById("theme")?.addEventListener("click", () => {
  const next = root.hasAttribute("data-dark") ? "light" : "dark";
  root.dataset.theme = next;
  try {
    localStorage.setItem("theme", next);
  } catch {
    // Storage blocked; the choice lasts for this page view.
  }
  applyTheme();
});

// --- Nav border once the page scrolls. ---
const nav = document.querySelector(".nav");
const onScroll = () => nav?.classList.toggle("scrolled", scrollY > 8);
addEventListener("scroll", onScroll, { passive: true });
onScroll();

// --- OS tabs: every install box switches together. ---
type OS = "unix" | "windows";
function setOS(os: OS) {
  for (const tab of document.querySelectorAll<HTMLButtonElement>("[data-os]")) {
    tab.setAttribute("aria-selected", String(tab.dataset.os === os));
  }
  for (const code of document.querySelectorAll<HTMLElement>("[data-cmd]")) {
    code.hidden = code.dataset.cmd !== os;
  }
}
for (const tab of document.querySelectorAll<HTMLButtonElement>("[data-os]")) {
  tab.addEventListener("click", () => setOS(tab.dataset.os as OS));
}
if (/Windows/i.test(navigator.userAgent)) setOS("windows");

// --- Copy buttons copy the visible command next to them. ---
for (const btn of document.querySelectorAll<HTMLButtonElement>(".copy")) {
  btn.addEventListener("click", async () => {
    const code = [...(btn.parentElement?.querySelectorAll("code") ?? [])].find((c) => !c.hidden);
    if (!code) return;
    try {
      await navigator.clipboard.writeText(code.textContent ?? "");
      btn.textContent = "Copied";
      btn.classList.add("done");
    } catch {
      btn.textContent = "Select it";
    }
    setTimeout(() => {
      btn.textContent = "Copy";
      btn.classList.remove("done");
    }, 1600);
  });
}

// --- Reveal sections as they scroll into view. ---
const reveals = document.querySelectorAll(".reveal");
if (reducedMotion || !("IntersectionObserver" in window)) {
  reveals.forEach((el) => el.classList.add("in"));
} else {
  const io = new IntersectionObserver(
    (entries) => {
      for (const e of entries) {
        if (!e.isIntersecting) continue;
        e.target.classList.add("in");
        io.unobserve(e.target);
      }
    },
    { rootMargin: "0px 0px -8% 0px" },
  );
  reveals.forEach((el) => io.observe(el));
}

// --- The hero terminal: a short, looping session. ---
// Each line is either typed (a command) or printed (output). Spans use the
// classes from styles.css: p = prompt, m = muted, a = accent, w = warning.
type Line = { cmd: string } | { out: string };
const script: Line[] = [
  { cmd: "teletype inbox" },
  { out: `<span class="w">▲</span> 3f2a91  <span class="m">@coder · workstation</span>  billing migration   <span class="w">needs approval</span>` },
  { out: `<span class="a">◌</span> 8c01d4  <span class="m">general · server</span>      e2e suite           working` },
  { out: `<span class="a">●</span> 51be07  <span class="m">@ops · laptop</span>         cache headers       done 2h ago` },
  { cmd: `teletype send --wait "@ops where does the staging api run?"` },
  { out: `<span class="a">@ops</span> On <b>server</b>, via docker compose, port 8080.` },
  { out: `<span class="m">     workstation deployed it 3h ago (billing migration).</span>` },
  { cmd: "teletype peers" },
  { out: `workstation  <span class="a">online</span>  <span class="m">direct</span>` },
  { out: `server       <span class="a">online</span>  <span class="m">relay</span>` },
  { out: `phone        <span class="a">paired</span>  <span class="m">approved 1 tool call</span>` },
];

const term = document.getElementById("term");
const PROMPT = `<span class="p">~/code/api $</span> `;
const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms));
const escape = (s: string) => s.replace(/&/g, "&amp;").replace(/</g, "&lt;").replace(/>/g, "&gt;");

function renderStatic() {
  if (!term) return;
  term.innerHTML = script.map((l) => ("cmd" in l ? PROMPT + escape(l.cmd) : l.out)).join("\n");
}

async function play() {
  if (!term) return;
  for (;;) {
    let html = "";
    for (const line of script) {
      if ("cmd" in line) {
        const before = html + (html ? "\n" : "") + PROMPT;
        for (let i = 0; i <= line.cmd.length; i++) {
          term.innerHTML = before + escape(line.cmd.slice(0, i)) + `<span class="cursor"></span>`;
          await sleep(28 + Math.random() * 40);
        }
        html = before + escape(line.cmd);
        await sleep(380);
      } else {
        html += "\n" + line.out;
        term.innerHTML = html;
        await sleep(110);
      }
    }
    term.innerHTML = html + "\n" + PROMPT + `<span class="cursor"></span>`;
    await sleep(5200);
  }
}

if (reducedMotion) renderStatic();
else void play();
