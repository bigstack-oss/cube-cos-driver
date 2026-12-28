# Architecture

cube-cos-driver is a zero-touch installer for CubeCOS clusters.

## How it works

1. Generate each node's config snapshot.
2. Inventory the bare metal over its BMC (see [hardware inventory](hardware-inventory.md)).
3. Drive the whole fleet from power-on to a finalized, health-checked cluster with no per-node console work (see [deployment](deployment.md)).

Generic provisioners hand you a booted OS and stop. The driver runs CubeCOS's own `snapshot_apply` → `set_ready` → `cluster check` all-ok.

The whole app ships as one static Go binary with the React SPA (built on [`cube-cos-ui`](https://github.com/bigstack-oss/cube-cos-ui)'s `@cube-frontend/ui-library`) embedded. It has no runtime dependencies, is air-gap friendly, and is small enough to embed in the CubeCOS **pxeserver** image alongside the `phone-home-agent` that runs on each node. For how to run it, see [installation](installation.md).

## Binaries

| Binary                 | Role                                           |
| ---------------------- | ---------------------------------------------- |
| `bin/cube-cos-driver`  | Server.                                        |
| `bin/phone-home-agent` | Runs on each node; ships in the CubeCOS image. |

## Repo layout

| Path                               | Contents                                                                                                                                                     |
| ---------------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------ |
| `cmd/cube-cos-driver`, `internal/` | Go server: REST API ([api.md](api.md)), snapshot generator (byte-parity with legacy; see `internal/generator/testdata/golden`), on-disk store, embedded SPA. |
| `web/`                             | The SPA (React 19 + TS + Vite + Tailwind + `@cube-frontend/ui-library`).                                                                                     |
| `external/cube-cos-ui`             | Git submodule providing the UI library/theme (consumed as source via the pnpm workspace).                                                                    |

## Storage layout

```bash
<data-dir>/<clusterShortId>/clusterDetail.json   # saved cluster definition
<data-dir>/<clusterShortId>/<hostname>.snapshot  # per-node zip
<data-dir>/<clusterShortId>.zip                  # whole-cluster bundle
<export-dir>/<hostname>.snapshot                 # flat copies (pxe mode)
```

The data directory also holds the hardware pool and the [key that encrypts BMC passwords](hardware-inventory.md#bmc-password-encryption). Keep it across upgrades.

## Snapshot format

A `.snapshot` is a zip of the following, exactly what `hex_config snapshot_apply` expects:

- `etc/policies/{cubesys,network,time}/*.yml`
- `etc/appliance/state/{sla_accepted,configured}`
- a `Comment` file

## Lineage

The driver began as v2 of the [`cube-snapshot-generator`](https://github.com/bigstack-oss/cube-snapshot-generator) (React + Carbon + Express). Snapshot generation stays byte-identical (golden tests capture the legacy YAML), and old `clusterDetail.json` exports import cleanly.
