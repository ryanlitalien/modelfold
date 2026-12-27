# Modelfold

A lightweight, single-binary 3D model vault written in Go with pure-Go SQLite (WAL + FTS5) and an embedded dark-mode web UI.

Designed for self-hosters who want a fast, low-memory (`~13 MiB` RSS) catalog for STL, 3MF, OBJ, STEP, and OpenSCAD files without running a full Rails/Sidekiq/Redis stack.

## Features

- **Single static binary (`CGO_ENABLED=0`)** — ~9 MiB executable with embedded web UI (`//go:embed`) and zero external runtime dependencies.
- **Tiny footprint** — typically ~12–20 MiB RAM at runtime with pure-Go SQLite (`modernc.org/sqlite`) in WAL mode.
- **In-place filesystem libraries** — indexes existing folders without copying or reorganizing your files; supports read-only libraries (ideal for rsynced CAD folders) alongside a writable default upload library.
- **Instant full-text search** — SQLite FTS5 across model names, notes, tags, and filenames.
- **Synchronous uploads & safe `.zip` unpacking** — streaming `multipart/form-data` uploads with zip-slip protection, size/file-count caps, automatic wrapper-folder stripping, and Thingiverse `README.txt` metadata extraction.
- **Incremental background scanner** — watches configured library roots on startup and on a configurable interval, where each model is a folder (files directly in a library root are skipped and reported in the log), ignoring build output folders (`out/`, `gcode/`), raw `.gcode`, `__MACOSX/`, dotfiles, and `datapackage.json`.
- **Read-only Manyfold migration** — `modelfold import-manyfold` imports libraries, models, files, tags, notes, preview selections, and original `public_id`s from an existing `manyfold.sqlite3` database without modifying Manyfold or touching model files.
- **Observability built in** — JSON `/healthz` and Prometheus `/metrics` endpoints.

## Quickstart

### Build

Requires Go 1.22+:

```bash
make test
make build
```

This produces a statically linked `modelfold` binary.

### Run

```bash
DB_PATH=/var/lib/modelfold/modelfold.db \
LISTEN_ADDR=0.0.0.0:3215 \
API_TOKENS="replace-with-a-strong-random-token" \
LIBRARIES="designs|My designs|/data/models/designs|ro;imports|Imports|/data/models/imports|default" \
./modelfold
```

Open `http://localhost:3215/` in your browser.

### Migrating from Manyfold (read-only)

Modelfold can import metadata from an existing Manyfold SQLite database while leaving Manyfold and your files untouched:

```bash
./modelfold import-manyfold \
  --manyfold-db /path/to/manyfold.sqlite3 \
  --db /var/lib/modelfold/modelfold.db \
  --designs /data/models/designs \
  --imports /data/models/imports
```

Original model and file `public_id`s are preserved so existing links continue to work.

## Configuration

All settings are configured via environment variables:

| Variable | Default | Description |
| --- | --- | --- |
| `DB_PATH` | `./modelfold.db` | Path to the SQLite database file |
| `LISTEN_ADDR` | `0.0.0.0:3215` | Comma-separated listen addresses |
| `API_TOKENS` | *(empty)* | Comma-separated Bearer tokens required for write endpoints (if empty, auth is disabled) |
| `REQUIRE_READ_AUTH` | `false` | Set `true` to also require Bearer auth on read endpoints |
| `LIBRARIES` | *(empty)* | Semicolon-separated `id\|Name\|/abs/path\|flags` (`flags`: `default`, `ro`) |
| `SCAN_INTERVAL` | `5m` | Periodic incremental scan interval (`0` to disable) |
| `MAX_UPLOAD_MB` | `512` | Maximum upload / extracted archive size in MiB |

See [`modelfold.service.example`](modelfold.service.example) for a `systemd --user` unit template.

## REST API

- `GET /healthz` — service health, catalog counts, and heap usage
- `GET /metrics` — Prometheus exposition (`modelfold_up`, `modelfold_models_total`, `modelfold_files_total`, `modelfold_bytes_total`, `modelfold_heap_bytes`)
- `GET /api/v1/libraries` — list configured libraries and model counts
- `GET /api/v1/tags` — list tags with counts
- `GET /api/v1/models?q=&tag=&library=&page=1&limit=50` — search and paginate models (returns files, tags, and preview URLs in a single response)
- `GET /api/v1/models/{id}` — get model detail
- `GET /api/v1/models/{id}/files/{fid}/raw` — stream raw model file or image (`Range`, `ETag`, `X-Content-Type-Options: nosniff`, sandbox CSP on active types)
- `POST /api/v1/models` *(auth)* — synchronous `multipart/form-data` upload (`file`, `name`, `tags`, `notes`, `source_url`, `library`)
- `POST /api/v1/models/{id}/files` *(auth)* — attach additional files to an existing model
- `PATCH /api/v1/models/{id}` *(auth)* — update `name`, `tags`, `notes`, `source_url`, `license`, `preview_file_id`
- `DELETE /api/v1/models/{id}` *(auth)* — soft-delete model (`?purge=1` removes files on disk for non-read-only libraries)
- `POST /api/v1/scan` *(auth)* — trigger an immediate incremental scan

## License

MIT — see [LICENSE](LICENSE).
