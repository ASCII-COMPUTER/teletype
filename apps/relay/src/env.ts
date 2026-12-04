/** What the relay asks the control plane (apps/cloud's CloudService) about a connection. */
export type Admission =
  | { ok: true; role: "member" | "surface" | "guest" }
  | { ok: false; status: number; code: string; message: string };

/** The control plane, through a service binding. */
export interface CloudBinding {
  fetch(request: Request): Promise<Response>;
  admit(networkId: string, relayId: string): Promise<Admission>;
}

export interface Env {
  NETWORK: DurableObjectNamespace;
  /** The hosted control plane. A self-hosted relay has none and lets every node in. */
  CLOUD?: CloudBinding;
}
