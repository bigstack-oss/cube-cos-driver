# cube-cos-driver

[![License][License-Image]][License-Url] [![CI][CI-Image]][CI-Url] [![Release][Release-Image]][Release-Url] [![Slack][Slack-Image]][Slack-Url] [![Discord][Discord-Image]][Discord-Url] [![Docs][Docs-Image]][Docs-Url] [![Website][Website-Image]][Website-Url] [![Youtube][Youtube-Image]][Youtube-Url]

**Zero-touch installer for CubeCOS clusters.** It takes bare-metal servers, reached over their BMCs, to a finalized, health-checked cluster.

![Bare-metal servers go through cube-cos-driver and come out as a health-checked CubeCOS cluster](docs/images/overview.svg)

## Key capabilities of CubeDriver

CubeDriver reduces the setup time and effort for operators who deploy large clusters or repeat deployments across multiple sites. With CubeDriver, you can define cluster templates and apply them to servers at different sites.

With CubeDriver, you can:

- Deploy CubeCOS clusters end to end on bare-metal servers
- Define and export cluster snapshots
- Deploy enterprise modules built on CubeCOS

## How it works

The driver is a single, static Go binary that includes the web UI. It has no runtime dependencies and can operate in an air-gapped environment. A phone-home agent in the CubeCOS image does the work on each node.

1. **Inventory**: Register each server by its BMC. The driver reads the CPU, memory, network interface controllers (NICs), disks, and serial port (Redfish first, IPMI FRU as fallback). Inspect network boots to read a server's disk device names.
2. **Define**: Describe the cluster and its nodes. The driver generates one .snapshot configuration file per node.
3. **Assign**: Bind each node to a server, select its installation disk, and map its networks.
4. **Deploy**: Using IPMI, the driver sets each server to boot from the network and powers it on and off. The installer restores CubeCOS to the disk.
5. **Configure**: The agent checks in, synchronizes the clock, and runs a network preflight. After rebooting, it applies the cluster configuration.
6. **Finalize**: The driver will begin cluster initialization. You can check the progress in the UI.

```mermaid
flowchart LR
    op([Operator browser]) -->|web UI, REST| drv[cube-cos-driver]
    drv -->|sets default entry in grub.cfg| pxe[PXE server<br/>DHCP, TFTP, HTTP]
    subgraph node[Each server]
        bmc[BMC]
        agent[installer and<br/>phone-home-agent]
    end
    drv -->|IPMI, Redfish| bmc
    pxe -->|network boot, CubeCOS image| agent
    agent -->|check-in, snapshot, progress| drv
```

[Architecture](docs/architecture.md) for details.

## Getting started

This path runs the driver in Docker beside an existing PXE server. The other method is the CubeCOS pxeserver image; see [Installation](docs/installation.md).

### Prerequisites

- A Linux host with Docker that reaches every BMC (IPMI, Redfish). Booting servers must reach it over IPv4 on the install network.
- A PXE server on that network serving DHCP, TFTP and a CubeCOS PXE tree that includes the `phone-home-agent`. Mount the directory holding its `grub.cfg` read-write on the Docker host.
- The BMC address, user and password of every server, with IPMI over LAN enabled.

### Run

For a pinned version or an offline install, see [Installation](docs/installation.md).

```bash
docker run -d --name cube-cos-driver --restart unless-stopped \
  -e ADVERTISE=<host-ip>:3001 \
  -e PXE_ROOT=/pxe \
  -p 3001:3001 \
  -v /var/lib/cube-cos-driver:/var/lib/cube-cos-driver \
  -v <pxe-grub-dir>:/pxe \
  ghcr.io/bigstack-oss/cube-cos-driver:latest
```

`ADVERTISE` is the IPv4 address and port that booting servers use to call the driver. Allow that TCP port through the host firewall from the install network.

### Verify

```bash
curl -s http://<host-ip>:3001/api/v1/version      # {"version":"v<version>"}
curl -s http://<host-ip>:3001/api/v1/pxe/images   # {"images":[…]}; empty = check PXE_ROOT
```

### First deploy

Open `http://<host-ip>:3001/`.

1. On **Hardware**, use **Add machine** or **Import from file**. Wait for status `Ready`.
2. Tick the servers and press **Inspect selected**. This power-cycles them.
3. Back on the home page, press **Create cluster**, then **Add node** for each node.
4. Press **Assign server** on each node and pick its install disk.
5. Press **Save to server**, then **Deploy to cluster**.
6. Pick the boot image, check the node list, and press **Power on & deploy**.

See [Deployment](docs/deployment.md) for cancel, time limits and failures, and [Hardware inventory](docs/hardware-inventory.md) for BMC credentials and the encryption key.

To try the UI without hardware, run the driver with `--simulate` (or `-e SIMULATE=1`).

## Documentation

- [Installation](docs/installation.md): deployment methods, settings, offline install, upgrade
- [Deployment](docs/deployment.md)
- [Hardware inventory](docs/hardware-inventory.md)
- [Architecture](docs/architecture.md)
- [REST API](docs/api.md)
- [Roadmap](docs/roadmap.md)

To build from source, see [Building from source](CONTRIBUTING.md#building-from-source).

## Contributing

See the [contributor guide](CONTRIBUTING.md) and the [Code of Conduct](CODE_OF_CONDUCT.md).

Report security issues as described in the [security policy](SECURITY.md), not in a public issue.

## Support, Discussion, and Community

Join us at [Slack](https://bigstack-oss.slack.com/join/shared_invite/zt-2yalb3gmr-rETnY7SBxlgmBw7Gxac9tA#/) for community discussions and help.

For more community content and links, visit the [community FAQ](https://docs.bigstack.co/community/overview).

## License

Copyright (c) 2026 [Bigstack co., ltd](https://bigstack.co/)

Licensed under the Apache License, Version 2.0 (the "License"); you may not use this file except in compliance with the License. You may obtain a copy of the License at

[http://www.apache.org/licenses/LICENSE-2.0](http://www.apache.org/licenses/LICENSE-2.0)

Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the specific language governing permissions and limitations under the License.

[License-Url]: https://www.apache.org/licenses/LICENSE-2.0
[License-Image]: https://img.shields.io/badge/License-Apache2-blue.svg
[Slack-Image]: https://img.shields.io/discord/1372094838089977887?logo=Slack
[Slack-Url]: https://join.slack.com/t/cubecos/shared_invite/zt-2yalb3gmr-rETnY7SBxlgmBw7Gxac9tA
[Discord-Image]: https://img.shields.io/discord/1372094838089977887?logo=discord
[Discord-Url]: https://discord.gg/VuMX4UhEFG
[Docs-Image]: https://img.shields.io/badge/docs-view-green.svg?logo=docusaurus
[Docs-Url]: https://docs.bigstack.co
[Website-Image]: https://img.shields.io/badge/web-view-blue.svg
[Website-Url]: https://www.bigstack.co/
[Youtube-Image]: https://img.shields.io/badge/YouTube-view-red.svg?logo=youtube
[Youtube-Url]: https://www.youtube.com/@bigstacktech
[CI-Image]: https://github.com/bigstack-oss/cube-cos-driver/actions/workflows/ci.yml/badge.svg?branch=develop
[CI-Url]: https://github.com/bigstack-oss/cube-cos-driver/actions/workflows/ci.yml
[Release-Image]: https://img.shields.io/github/v/release/bigstack-oss/cube-cos-driver?include_prereleases&sort=semver
[Release-Url]: https://github.com/bigstack-oss/cube-cos-driver/releases
