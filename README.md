<img src="assets/icon.svg" width="64" height="64" alt="">

# TELETYPE

An AI agent that runs on all your machines at once. Every machine runs the same headless
runtime; they link over an end-to-end encrypted overlay and share one knowledge base. Any
app (web, desktop, mobile, CLI) can drive any of them.

See [ARCHITECTURE.md](ARCHITECTURE.md) for the design.

> **Status:** early development. Nodes can pair and share a knowledge base over direct
> connections; agents are not built yet.

## Repository

| Path | What |
|---|---|
| `apps/runtime` | Go: the `teletype` binary (daemon + CLI) |
| `apps/web` | React web UI, embedded into the runtime |
| `apps/relay` | Cloudflare Worker + Durable Object WebSocket relay |
| `proto/` | Protobuf API definitions (source of truth) |
| `packages/proto` | Generated TypeScript (`@teletype/proto`) |

## Development

Install [mise](https://mise.jdx.dev), then:

```sh
mise install        # Go, Node, pnpm, buf at pinned versions
mise run setup      # JS dependencies
mise run check      # vet + typecheck everything
mise run test       # all tests
mise run build      # bin/teletype with the web UI embedded, plus the relay bundle
```

Run a dev node and the web UI:

```sh
mise run dev:runtime   # node API on http://127.0.0.1:7340, data in .teletype-dev/
mise run dev:web       # web UI on http://localhost:5173
```

Try the CLI against the running node:

```sh
teletype status
teletype kb add service.deployed '{"service":"api","host":"server","via":"docker compose"}'
teletype kb ls
```

Link two nodes so they share one knowledge base:

```sh
# on the first machine
teletype invite              # prints: teletype join tt-invite-…
# on the second machine
teletype join tt-invite-…
teletype peers               # members and their status
```

Each node listens for other nodes on port 7341 (`--peer-listen`). Connections are mutually
authenticated TLS pinned to node keys, and only members of the network are served.

After changing anything in `proto/`, run `mise run gen`. Generated code is committed.

> **Windows note:** Smart App Control blocks unsigned, locally built executables, which
> includes everything `go run`/`go test` produce. Install Go inside WSL2 and use
> `mise run test:wsl`, or turn Smart App Control off.

## License

[MIT](LICENSE)
