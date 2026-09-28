---
topic: config-gui
type: codebase
last_compiled: 2026-07-14
source_count: 3
status: active
---

# config-gui

## Purpose [coverage: high -- 2 sources]
`mwb gui` serves a local, single-page web UI on `127.0.0.1:15199` for editing every config field, toggling bidirectional/edges/modifier, and starting/stopping/enabling the systemd user service -- a PowerToys-style alternative to hand-editing `config.toml`.

## Architecture [coverage: high -- 2 sources]
Key files:
- [gui.go](../../cmd/mwb/gui.go) -- `runGUI`: stdlib `net/http` mux, an embedded `web/index.html` (`//go:embed`), four JSON endpoints, and `xdg-open` to launch the browser. No JS framework, no new deps.
- `cmd/mwb/web/index.html` -- the embedded single page (vanilla `fetch`).

Dispatched from [main.go](../../cmd/mwb/main.go) when `os.Args[1] == "gui"`, before flag parsing.

## Talks To [coverage: high -- 2 sources]
- **[config](config.md)** (in-process) -- `config.Load`/`config.Save` for GET/POST `/api/config`.
- **`systemctl --user` / `journalctl --user`** (subprocess) -- service control and status/log tail.
- **[entrypoint](entrypoint.md)** -- shares the `defaultConfigPath()` notion.

## API Surface [coverage: high -- 1 source]
- `GET/POST /api/config` -- read (tolerant, no validation so a partial config renders) / validate+save.
- `GET /api/status` -- `is-active` + last 20 journal lines.
- `POST /api/service {action}` -- start|stop|restart|enable|disable.
- `GET /` -- the embedded HTML.

## Data [coverage: low -- 1 source]
Stateless server; the only persistence is `config.toml` via `config.Save`. Binds localhost only.

## Key Decisions [coverage: high -- 1 source]
- **Localhost-only is the trust boundary** -- single-user local tool; handlers shell `systemctl --user` as the invoking user, so no auth layer is added (documented as a `ponytail:` note in the code).
- **Tolerant GET** -- decodes TOML directly rather than via `config.Load`, so a missing/blank `host`/`key` still renders the form instead of erroring.
- **Stdlib `net/http` + `embed.FS`** -- no framework; the whole UI ships inside the single Go binary.

## Gotchas [coverage: medium -- 1 source]
- Saving writes `config.toml` but does **not** hot-reload the daemon -- you must restart the service (the GUI offers the button) to apply.
- Real-time connection state beyond `systemd active/inactive` + journal tail would need a daemon IPC endpoint -- out of scope (journal-tail is the ceiling).

## Sources
- [cmd/mwb/gui.go](../../cmd/mwb/gui.go)
- [cmd/mwb/main.go](../../cmd/mwb/main.go)
- [README.md](../../README.md)
