# Installation

> **Security warning**
>
> - **The driver has no sign-in.** Anyone who reaches the port can power-cycle and re-image servers. Run the driver only on an isolated management network.
> - **A deploy erases the target servers.**

## Deployment methods

| Method                                                | What runs where                                                                                                                                           |
| ----------------------------------------------------- | --------------------------------------------------------------------------------------------------------------------------------------------------------- |
| **A. Docker container beside an existing PXE server** | The image holds only the driver and the `phone-home-agent`. DHCP, TFTP and the HTTP server for the CubeCOS image stay on your PXE server.                 |
| **B. CubeCOS pxeserver image**                        | One appliance serves DHCP, PXE and HTTP and runs the driver as `cube-cos-driver.service` on port 3001. See [pxeserver image mode](#pxeserver-image-mode). |

There is no all-in-one Docker image with DHCP, PXE and HTTP inside.

The whole app ships as one static Go binary with the web UI embedded. It has no runtime dependencies and is air-gap friendly. To run it without Docker, see [Running the binary directly](#running-the-binary-directly).

## Method A: Docker beside a PXE server

### Prerequisites

- A Linux host with Docker that reaches every server's BMC (IPMI, Redfish) and that the booting servers reach on the install network (IPv4).
- A PXE server on that network serving DHCP, TFTP and a CubeCOS PXE tree. The directory holding its `grub.cfg` must be mounted read-write on the Docker host (local path or NFS).
- BMC address, user and password of every server, with IPMI over LAN enabled.

### Get the image

`<tag>` is a release tag such as `v2.0.0-rc2`; `<version>` is the same without the leading `v`.

Online:

```bash
docker pull ghcr.io/bigstack-oss/cube-cos-driver:latest      # or :<version> to pin a release
```

Offline: download both files (`cube-cos-driver-<tag>.image.tar.gz` and `SHA256SUMS`) from the [release page](https://github.com/bigstack-oss/cube-cos-driver/releases) on a connected machine, copy them to the Docker host, then:

```bash
sha256sum -c SHA256SUMS --ignore-missing   # cube-cos-driver-<tag>.image.tar.gz: OK
docker load < cube-cos-driver-<tag>.image.tar.gz
```

The loaded image is named `cube-cos-driver:<tag>`. Nothing else is fetched at install or run time.

### Start the driver

```bash
docker run -d --name cube-cos-driver --restart unless-stopped \
  -e ADVERTISE=<host-ip>:3001 \
  -e PXE_ROOT=/pxe \
  -p 3001:3001 \
  -v /var/lib/cube-cos-driver:/var/lib/cube-cos-driver \
  -v <pxe-grub-dir>:/pxe \
  cube-cos-driver:<tag>      # or ghcr.io/bigstack-oss/cube-cos-driver:latest
```

| `docker run` setting                                   | Purpose                                                                                                                    |
| ------------------------------------------------------ | -------------------------------------------------------------------------------------------------------------------------- |
| `-p <port>:3001`                                       | The driver listens on 3001 in the container; publish it on any free host port. Set the same published port in `ADVERTISE`. |
| `-e ADVERTISE=<host-ip>:<port>`                        | The address the booting servers use to reach the driver. See [Settings](#settings).                                        |
| `-e PXE_ROOT=/pxe` with `-v <pxe-grub-dir>:/pxe`       | The PXE server's `grub.cfg` directory. See [Settings](#settings).                                                          |
| `-v /var/lib/cube-cos-driver:/var/lib/cube-cos-driver` | Data: clusters, snapshots, hardware pool and the key that encrypts BMC passwords. Keep it across upgrades.                 |

### Open the firewall

The booting servers call the driver on the `ADVERTISE` address and port. Allow that TCP port in from the install network on the host firewall. With firewalld:

```bash
firewall-cmd --permanent --add-port=<port>/tcp && firewall-cmd --reload
```

If the port is blocked, a deploy stays at `netbooting`: after 5 minutes the node shows what to check, and after 30 minutes it fails with `PXE_TIMEOUT`.

## pxeserver image mode

The CubeCOS pxeserver image (method B) runs the driver as `cube-cos-driver.service`. Boot the appliance and open `http://<pxeserver-ip>:3001/`.

The service runs the equivalent of this command, with `--pxe-root /var/ftpboot` added:

```bash
./bin/cube-cos-driver --port 3001 \
  --data-dir /var/lib/cube-cos-driver \
  --export-dir /var/ftpboot
```

`--export-dir` mirrors every generated `<hostname>.snapshot` flat into the pxeserver web root (lighttpd serves `/var/ftpboot` on `:80`), so on a node:

```text
# hex_cli > snapshot > pull > url
snapshot pull url <hostname>     # expands to http://192.168.1.150/<hostname>.snapshot
snapshot apply
```

The servers being installed call the driver on its `ADVERTISE` address and port (`--advertise <ip>:<port>`, here port 3001). That TCP port must be open to the install network on the host firewall. If it is not, a deploy stays at `netbooting`: after 5 minutes the node shows what to check, and after 30 minutes it fails with `PXE_TIMEOUT`.

## Settings

Each flag also has an env var.

| Flag                | Env var           | Default                                                                 | Purpose                                                                                                                                                   |
| ------------------- | ----------------- | ----------------------------------------------------------------------- | --------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `--port`            | `PORT`            | `3001`                                                                  | Listen port.                                                                                                                                              |
| `--data-dir`        | `DATA_DIR`        | `./storage/snapshot` (the Docker image sets `/var/lib/cube-cos-driver`) | Data directory. See [storage layout](architecture.md#storage-layout).                                                                                     |
| `--export-dir`      | `EXPORT_DIR`      | unset                                                                   | Flat `.snapshot` export directory (pxeserver: `/var/ftpboot`).                                                                                            |
| `--secret-key-file` | `SECRET_KEY_FILE` | `<data-dir>/.secret-key`                                                | File holding the key for BMC passwords. See [BMC passwords](hardware-inventory.md#bmc-password-encryption).                                               |
| `--simulate`        | `SIMULATE`        | off                                                                     | Simulate deploys with a fake executor and simulated BMC discovery (no real IPMI), for demos without hardware. Any non-empty `SIMULATE` value turns it on. |
| `--advertise`       | `ADVERTISE`       | unset                                                                   | `<host-ip>:<port>` the booting servers use to reach the driver: the host's IPv4 address on the install network and the published port. No hostnames.      |
| `--pxe-root`        | `PXE_ROOT`        | unset                                                                   | Directory holding the PXE server's `grub.cfg`. See [PXE_ROOT](#pxe_root).                                                                                 |
| `--enterprise-dir`  | `ENTERPRISE_DIR`  | `<data-dir>/enterprise`                                                 | Folder with the enterprise module install files. In Docker, mount it into the container if it lives elsewhere. Can be overridden in the UI.               |
| `--agent-binary`    | `AGENT_BINARY`    | `phone-home-agent` next to the driver binary, if present                | Packed `phone-home-agent` served for installer hot-update.                                                                                                |

Env only:

| Env var                    | Default | Purpose                                                                                                                                                                                                                            |
| -------------------------- | ------- | ---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `SNAPSHOT_SECRET_KEY`      | unset   | Supplies the BMC-password key instead of the auto-generated key file. Keep it the same across restarts: with another key the stored passwords are unreadable (see [BMC passwords](hardware-inventory.md#bmc-password-encryption)). |
| `DEPLOY_PREFLIGHT_TIMEOUT` | `30m`   | Time a node may stay in preflight with no progress before it fails.                                                                                                                                                                |
| `DEPLOY_RESTORE_TIMEOUT`   | `90m`   | Same, for restore.                                                                                                                                                                                                                 |
| `DEPLOY_REBOOT_TIMEOUT`    | `30m`   | Same, for reboot.                                                                                                                                                                                                                  |
| `DEPLOY_APPLY_TIMEOUT`     | `2h`    | Same, for apply.                                                                                                                                                                                                                   |
| `MANUAL_GATE`              | unset   | `1` holds non-master nodes after the master applies until the operator releases them. Ignored with `--simulate`.                                                                                                                   |

See [result and time limits](deployment.md#result-and-time-limits).

### PXE_ROOT

The driver lists the `grub.cfg` entries as boot images and, during a deploy, points the default at the picked one, then restores it.

`PXE_ROOT` is required to deploy to real servers. With it unset there is no image picker and a deploy is refused (HTTP 409 naming `PXE_ROOT`); only `--simulate` runs without it. A folder with no readable `grub.cfg` is reported in the start-up log and a deploy is refused the same way.

## Verify

```bash
curl -s http://<host-ip>:3001/api/v1/version      # {"version":"<tag>"}
curl -s http://<host-ip>:3001/api/v1/pxe/images   # {"images":[…]}; empty = check PXE_ROOT
```

Then open `http://<host-ip>:3001/`.

## Upgrade or remove

```bash
docker rm -f cube-cos-driver    # data stays in /var/lib/cube-cos-driver
```

To upgrade, get the new image and repeat the `docker run` with the same volumes. To remove completely, also delete the data directory and the image (`docker rmi`).

## Running the binary directly

`bin/cube-cos-driver` is the server; `bin/phone-home-agent` ships in the CubeCOS image. To build them, see [CONTRIBUTING.md](../CONTRIBUTING.md).

As a team service:

```bash
./bin/cube-cos-driver --port 3001 --data-dir /var/lib/cube-cos-driver
```

Open `http://<host>:3001/`. Clusters saved in the UI are generated and stored under `--data-dir`.

This command alone cannot deploy to real servers: set `--pxe-root` and `--advertise` (see [Settings](#settings)). For demos without hardware, run the server with `--simulate`.

## Next

- [Hardware inventory](hardware-inventory.md)
- [Deployment](deployment.md)
- [REST API](api.md)
