# cube-cos-driver

**Zero-touch installer for CubeCOS clusters** — generate each node's config
snapshot, inventory the bare metal over its BMC, then drive the whole fleet
from power-on to a finalized, health-checked cluster with no per-node console
work. Generic provisioners hand you a booted OS and stop; the driver runs
CubeCOS's own `snapshot_apply` → `set_ready` → `cluster check` all-ok.

The whole app ships as **one static Go binary** with the React SPA (built on
[`cube-cos-ui`](https://github.com/bigstack-oss/cube-cos-ui)'s
`@cube-frontend/ui-library`) embedded — no runtime dependencies, air-gap
friendly, and small enough to embed in the CubeCOS **pxeserver** image
alongside the `phone-home-agent` that runs on each node.

It began as v2 of the
[`cube-snapshot-generator`](https://github.com/bigstack-oss/cube-snapshot-generator)
(React + Carbon + Express); snapshot generation stays byte-identical (golden
tests capture the legacy YAML) and old `clusterDetail.json` exports import
cleanly.

## Build

Requirements (build-time only): Go ≥ 1.24, Node ≥ 24.15, pnpm ≥ 10.33.

```bash
git clone --recurse-submodules https://github.com/bigstack-oss/cube-cos-driver.git
cd cube-cos-driver

# Node 24 + pnpm via nvm/corepack if needed:
#   nvm install 24 && corepack enable

make all        # build SPA → embed → bin/cube-cos-driver
make test       # go vet + go tests
bash scripts/smoke.sh   # full end-to-end check
```

## Run with Docker

Two deployment methods are supported:

- **A. Docker container beside an existing PXE server** (this section). The
  image holds only the driver and the `phone-home-agent`. DHCP, TFTP and the
  HTTP server for the CubeCOS image stay on your PXE server.
- **B. CubeCOS pxeserver image.** One appliance serves DHCP, PXE and HTTP and
  runs the driver as `cube-cos-driver.service` on port 3001 — see
  [pxeserver mode](#pxeserver-mode).

There is no all-in-one Docker image with DHCP, PXE and HTTP inside.

### Prerequisites

- A Linux host with Docker that reaches every server's BMC (IPMI, Redfish) and
  that the booting servers reach on the install network (IPv4).
- A PXE server on that network serving DHCP, TFTP and a CubeCOS PXE tree. The
  directory holding its `grub.cfg` must be mounted read-write on the Docker
  host (local path or NFS).
- BMC address, user and password of every server, with IPMI over LAN enabled.

### Get the image

`<tag>` is a release tag such as `v2.0.0-rc2`; `<version>` is the same without
the leading `v`.

Online:

```bash
docker pull ghcr.io/bigstack-oss/cube-cos-driver:<version>
```

Offline — download both files from the
[release page](https://github.com/bigstack-oss/cube-cos-driver/releases) on a
connected machine, copy them to the Docker host, then:

```bash
sha256sum -c SHA256SUMS --ignore-missing   # cube-cos-driver-<tag>.image.tar.gz: OK
docker load < cube-cos-driver-<tag>.image.tar.gz
```

The loaded image is named `cube-cos-driver:<tag>`. Nothing else is fetched at
install or run time.

### Start the driver

```bash
docker run -d --name cube-cos-driver --restart unless-stopped \
  -e ADVERTISE=<host-ip>:3001 \
  -e PXE_ROOT=/pxe \
  -p 3001:3001 \
  -v /var/lib/cube-cos-driver:/var/lib/cube-cos-driver \
  -v <pxe-grub-dir>:/pxe \
  cube-cos-driver:<tag>      # or ghcr.io/bigstack-oss/cube-cos-driver:<version>
```

| Setting | Purpose |
|---|---|
| `-p <port>:3001` | The driver listens on 3001 in the container; publish it on any free host port. |
| `ADVERTISE` | `<host-ip>:<port>` the booting servers use to reach the driver — the host's IPv4 address on the install network and the published port. No hostnames. |
| Host firewall | The booting servers call the driver on the `ADVERTISE` address and port. Allow that TCP port in from the install network on the host firewall (with firewalld: `firewall-cmd --permanent --add-port=<port>/tcp && firewall-cmd --reload`). If it is blocked, a deploy stays at `netbooting`: after 5 minutes the node shows what to check, and after 30 minutes it fails with `PXE_TIMEOUT`. |
| `PXE_ROOT` + `-v <pxe-grub-dir>:/pxe` | Directory holding the PXE server's `grub.cfg`. The driver lists its entries as boot images and, during a deploy, points the default at the picked one, then restores it. Required to deploy to real servers: with it unset there is no image picker and a deploy is refused (HTTP 409 naming `PXE_ROOT`); only `--simulate` runs without it. A folder with no readable `grub.cfg` is reported in the start-up log and a deploy is refused the same way. |
| `-v …:/var/lib/cube-cos-driver` | Data: clusters, snapshots, hardware pool and the key that encrypts BMC passwords. Keep it across upgrades. |
| `ENTERPRISE_DIR` (optional) | Folder with the enterprise module install files; default `<data-dir>/enterprise`. Mount it into the container if it lives elsewhere. |
| `SNAPSHOT_SECRET_KEY` (optional) | Supplies the BMC-password key instead of the auto-generated `<data-dir>/.secret-key`. Keep it the same across restarts: with another key the stored passwords are unreadable (see Hardware inventory). |
| `DEPLOY_PREFLIGHT_TIMEOUT`, `DEPLOY_RESTORE_TIMEOUT`, `DEPLOY_REBOOT_TIMEOUT`, `DEPLOY_APPLY_TIMEOUT` (optional) | Time a node may stay in one deploy step with no progress before it fails: default `30m`, `90m`, `30m`, `2h`. |

### Check it is up

```bash
curl -s http://<host-ip>:3001/api/v1/version      # {"version":"<tag>"}
curl -s http://<host-ip>:3001/api/v1/pxe/images   # {"images":[…]}; empty = check PXE_ROOT
```

Then open `http://<host-ip>:3001/`.

### Upgrade or remove

```bash
docker rm -f cube-cos-driver    # data stays in /var/lib/cube-cos-driver
```

To upgrade, get the new image and repeat the `docker run` with the same
volumes. To remove completely, also delete the data directory and the image
(`docker rmi`).

### Limits

- **No sign-in.** Anyone who reaches the port can power-cycle and re-image
  servers. Run the driver only on an isolated management network.
- A deploy erases the target servers.

## Run

### Team service

```bash
./bin/cube-cos-driver --port 3001 --data-dir /var/lib/cube-cos-driver
```

Open `http://<host>:3001/`. Clusters saved in the UI are generated and
stored under `--data-dir`.

### Deploy orchestration

When every node in a cluster has a server assigned, **Deploy to cluster** drives
each node's BMC over IPMI (sets network boot, then power-cycles), tracks imaging,
then the `phone-home-agent` on the freshly-imaged node checks in, syncs its
clock, runs a network preflight, and applies its appointed snapshot — reporting
progress live. Deploy is plan-first and confirm-gated (it powers real servers).

The network-boot setting is a persistent EFI boot flag, not a one-time one
(some BMC firmware ignores the one-time form). The driver sets the boot device
back to disk when a node finishes imaging, when the deploy is cancelled, and
when a node fails before imaging finished. Every boot-flag write first tells
the BMC to keep the flag valid until the next boot (boot option parameter 3);
by default a BMC drops the valid bit after 60 seconds and the next boot ignores
the flag. After a cancel or an early failure the driver reads the flags back 90
seconds later and writes again unless they read disk with the valid bit set (a
BMC also wipes a write that lands late in POST), up to four times; the driver
log has each attempt. If the reset cannot be confirmed, the node's message in
the deploy view says so, and the server may boot from the network until the
boot device is set on the BMC with the two raw commands the driver sends:
`ipmitool -I lanplus -H <bmc> -U <user> -P <password> raw 0x00 0x08 0x03 0x1f`
then `... raw 0x00 0x08 0x05 0xe0 0x08 0x00 0x00 0x00`.

**Cancel** stops the deploy at once and resets the boot device as above, in the
background. A driver restart during a deploy does the same reset at start-up
for the servers in the hardware pool. A cancelled deploy stays cancelled: the
driver removes the nodes' go records from their BMCs and answers a running
installer so that it holds and does not restore the disk. A driver restart does
the same for the nodes that had not begun to restore; a node that was already
restoring or later is left to finish. A node that was cancelled or failed is
final for that deploy: deploy the cluster again to install it.

**A cancel can come too late.** An installer that has already read its go
record no longer asks the driver, and a cancel does not reach it: the OS disk
is overwritten and the data disks are wiped. With the go records gone the
installer then waits at its reboot step and never boots the new system. The
driver shows this instead of a stopped node:

- A node cancelled in `restoring` or later gets `CANCELLED_TOO_LATE`, not
  `CANCELLED`. Its message says the restore had already started, that the
  disks are being overwritten and cannot be stopped from the driver, and to
  treat the server as wiped. Its progress shows preflight passed and restore
  running, then restore done once the installer reports it; the message then
  adds that the installer is waiting and will not boot the new system.
- A node cancelled in `preflight-ok` with its go to restore already written
  keeps `CANCELLED`, and its message says it may not have been stopped and to
  check the console. If its installer reports restore-done after all, the node
  becomes `CANCELLED_TOO_LATE`.
- The deployment card's result line names these nodes, the cancel dialog
  lists them before you confirm, and the driver log counts them apart from
  the stopped ones.
- A node the driver fails (`MASTER_FAILED`, a time limit) or finds after a
  restart in those states keeps its code and gets the same message, progress
  and fields (`stoppedIn`, `restoreAfterStop`).

In manual mode a node in `preflight-ok` has no go until **Next**, so a cancel
there stops it. An installer agent from an older image holds only through the
record removal. After a cancel, check the server console, or power the servers
off if their disks must not be written. Cancel does not
power the servers off: they stay on in whatever state they reached, and a server
that was being imaged may not boot. Power them off from the BMC if needed:
`ipmitool -I lanplus -H <bmc> -U <user> -P <password> chassis power off`.

**Result and time limits.** The deployment card shows the overall result:
running, failed, cancelled or done. A deploy is failed as soon as one node
fails. When the master fails, every node that was not done is failed with
`MASTER_FAILED` and a message naming the master, instead of waiting for it.
Once its installer has checked in, a node that makes no progress in one step
for longer than that step's limit fails with `PF_TIMEOUT` (preflight, 30
minutes), `RESTORE_TIMEOUT` (90 minutes), `REBOOT_TIMEOUT` (30 minutes) or
`APPLY_TIMEOUT` (2 hours). The limits are far above a normal install (about
32 minutes end to end for one node); raise one with its `DEPLOY_*_TIMEOUT`
variable for unusually slow hardware. A manual deploy is not timed while it
waits for **Next**. A failed node is final: fix the cause and deploy the
cluster again.

**Install disk.** The install disk is picked from the device names an
**Inspect** reads (`/dev/sda`). The installer ignores any other name, so
assigning a server and starting a deploy both refuse an empty install disk
and one that is not a device name, such as the BMC's `Solid State Disk
0:1:0`, and say which node, server and disk. When the server's inventory
names its disks by device (it had an Inspect), they also refuse a disk that
is not in the inventory or is smaller than 32 GiB. The 32 GiB is a floor
against a wrong pick such as a boot module; it is not the size an image
needs. For a server that only had a Fetch, the Hardware page shows `Inspect
needed` and the assign dialog lists the BMC's disks without offering one:
tick the server on the Hardware page and press **Inspect selected**, then
assign it. A device path stored earlier for such a server is kept and
accepted unchecked, since it cannot be matched to a BMC disk name. The deploy
plan shows the same problem the start would refuse. A deploy that is refused
for a disk assigned with an older driver needs the server assigned again.

**Redeploying some nodes** is API only: `POST /api/v1/clusters/{id}/deploy`
with `hostnames`. When the list leaves out the master, the nodes are not held
for it and apply against the cluster's running master; that master must be up
(see `docs/api.md`).

Two binaries are built (`make all`): `bin/cube-cos-driver` (server) and
`bin/phone-home-agent` (ships in the CubeCOS image). For demos without
hardware, run the server with `--simulate` to use a fake executor.

### Hardware inventory

The **Hardware** page (left nav) maintains a global pool of machines keyed by
their BMC (IPMI/Redfish). Add a machine with its BMC address / username /
password; the driver contacts the BMC and reads the hardware facts (CPU,
memory, NICs, disks, PCIe cards, serial) — Redfish first, IPMI FRU fallback —
before it saves. **Fetch** on a row reads them again; it keeps the disk list
of an earlier Inspect, because the BMC lists disks by its own names and the
install disk is picked by device name. **Import from file**
stores the rows without contacting the BMCs and then reads each server's
hardware in the background; the **Status** column shows `Reading hardware…`,
then `Ready`, or the reason the fetch failed. A server can be assigned to a
node only once it is `Ready`: without an inventory the driver could not
recognise the server when its installer checks in. The assign dialog lists
the servers that are not selectable, each with the reason. This is the
foundation for the zero-touch install roadmap (`docs/roadmap.md`): registered
hardware is later appointed to cluster nodes and driven over IPMI.

BMC passwords are **encrypted at rest** (AES-256-GCM). The key is resolved
from `SNAPSHOT_SECRET_KEY` (env) or `--secret-key-file`; if neither is set, a
key file is auto-generated at `<data-dir>/.secret-key` (0600). API responses
never return the password — only a `hasPassword` flag. Note the UI itself has
no authentication yet, so run it on a trusted/isolated management network.

Back the key up with the data directory. At start the driver tries the key on
the stored passwords. If they cannot be decrypted it logs one line that
starts with `ERROR secret key`, naming the servers and the cause (key file
missing, key file replaced, or `SNAPSHOT_SECRET_KEY` changed), and keeps
running: the servers show `BMC password unreadable` in the Status column, and
deploy, fetch and inspect for them answer `re-enter the BMC password for
server <label>`. When the key file is missing and passwords are stored, the
driver does not write a new one at start, so the original can be put back. To
recover, either restore the original key and restart the driver, or edit
each server and enter its BMC password again. The first password saved that
way writes a new key file; the other servers stay unreadable until theirs
is entered too.

### pxeserver mode

```bash
./bin/cube-cos-driver --port 3001 \
  --data-dir /var/lib/cube-cos-driver \
  --export-dir /var/ftpboot
```

`--export-dir` mirrors every generated `<hostname>.snapshot` flat into the
pxeserver web root (lighttpd serves `/var/ftpboot` on `:80`), so on a node:

```text
# hex_cli > snapshot > pull > url
snapshot pull url <hostname>     # expands to http://192.168.1.150/<hostname>.snapshot
snapshot apply
```

This is how the CubeCOS pxeserver image (deployment method B) runs the driver,
as `cube-cos-driver.service` with `--pxe-root /var/ftpboot` added: boot the
appliance and open `http://<pxeserver-ip>:3001/`.

The servers being installed call the driver on its `ADVERTISE` address and
port (`--advertise <ip>:<port>`, here port 3001). That TCP port must be open
to the install network on the host firewall. If it is not, a deploy stays at
`netbooting`: after 5 minutes the node shows what to check, and after 30
minutes it fails with `PXE_TIMEOUT`.

Every flag also has an env var: `PORT`, `DATA_DIR`, `EXPORT_DIR`,
`SECRET_KEY_FILE`, `SIMULATE`, `ADVERTISE`, `PXE_ROOT`, `ENTERPRISE_DIR`,
`AGENT_BINARY`. Env only: `SNAPSHOT_SECRET_KEY` and the four
`DEPLOY_*_TIMEOUT` step limits.

## Development

```bash
go run ./cmd/cube-cos-driver                # API on :3001
pnpm install && pnpm -C web dev               # Vite dev server, proxies /api → :3001
pnpm -C web test && pnpm -C web tsc           # web tests + typecheck
```

## Repo layout

- `cmd/cube-cos-driver`, `internal/` — Go server: REST API
  ([docs/api.md](docs/api.md)), snapshot generator (byte-parity with legacy;
  see `internal/generator/testdata/golden`), on-disk store, embedded SPA.
- `web/` — the SPA (React 19 + TS + Vite + Tailwind + `@cube-frontend/ui-library`).
- `external/cube-cos-ui` — git submodule providing the UI library/theme
  (consumed as source via the pnpm workspace).

### Bumping the cube-cos-ui submodule

```bash
git -C external/cube-cos-ui pull origin develop
# IMPORTANT: re-sync the catalog: block in pnpm-workspace.yaml with
# external/cube-cos-ui/pnpm-workspace.yaml (pnpm only reads the root file).
pnpm install && pnpm -C web build
git add external/cube-cos-ui pnpm-workspace.yaml pnpm-lock.yaml
git commit -s -m "chore: bump cube-cos-ui"
```

## Storage layout

```
<data-dir>/<clusterShortId>/clusterDetail.json   # saved cluster definition
<data-dir>/<clusterShortId>/<hostname>.snapshot  # per-node zip
<data-dir>/<clusterShortId>.zip                  # whole-cluster bundle
<export-dir>/<hostname>.snapshot                 # flat copies (pxe mode)
```

A `.snapshot` is a zip of `etc/policies/{cubesys,network,time}/*.yml`,
`etc/appliance/state/{sla_accepted,configured}`, and a `Comment` file —
exactly what `hex_config snapshot_apply` expects.
