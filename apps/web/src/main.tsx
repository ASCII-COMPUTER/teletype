import { StrictMode } from "react";
import { createRoot } from "react-dom/client";
import { App } from "./App.tsx";
import { isSurface, loadHost } from "./surface/host.ts";
import "@fontsource-variable/inter";
import "@fontsource-variable/jetbrains-mono";
import "./styles.css";

const root = createRoot(document.getElementById("root")!);

if (isSurface()) {
  // The desktop app (or a surface build): pair, then reach nodes over the surface link.
  // Loaded only here, so the page a node serves doesn't carry the link's crypto.
  void Promise.all([loadHost(), import("./surface/SurfaceApp.tsx")]).then(([host, { SurfaceApp }]) =>
    root.render(
      <StrictMode>
        <SurfaceApp host={host} />
      </StrictMode>,
    ),
  );
} else {
  root.render(
    <StrictMode>
      <App />
    </StrictMode>,
  );
}
