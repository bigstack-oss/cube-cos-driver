# Deployment

> **A deploy erases the target servers.** The driver has no sign-in; run it only on an isolated management network.

## Flow

When every node in a cluster has a server assigned (see [hardware inventory](hardware-inventory.md)), **Deploy to cluster** drives each node as follows, reporting progress live:

1. The driver sets network boot on each node's BMC over IPMI, then power-cycles.
2. It tracks imaging.
3. The `phone-home-agent` on the freshly imaged node checks in.
4. The agent syncs its clock, runs a network preflight, and applies its appointed snapshot.

Deploy is plan-first and confirm-gated, because it powers real servers.

It needs `PXE_ROOT` and a reachable `ADVERTISE` address; see [installation](installation.md#settings).

## Boot-flag handling

The network-boot setting is a persistent EFI boot flag, not a one-time one (some BMC firmware ignores the one-time form). The driver sets the boot device back to disk:

- when a node finishes imaging,
- when the deploy is cancelled, and
- when a node fails before imaging finished.

Every boot-flag write first tells the BMC to keep the flag valid until the next boot (boot option parameter 3). By default a BMC drops the valid bit after 60 seconds and the next boot ignores the flag.

After a cancel or an early failure the driver reads the flags back 90 seconds later and writes again unless they read disk with the valid bit set (a BMC also wipes a write that lands late in POST), up to four times. The driver log has each attempt.

If the reset cannot be confirmed, the node's message in the deploy view says so, and the server may boot from the network until the boot device is set on the BMC with the two raw commands the driver sends:

```bash
ipmitool -I lanplus -H <bmc> -U <user> -P <password> raw 0x00 0x08 0x03 0x1f
ipmitool -I lanplus -H <bmc> -U <user> -P <password> raw 0x00 0x08 0x05 0xe0 0x08 0x00 0x00 0x00
```

## Cancel

**Cancel** stops the deploy at once and resets the boot device as above, in the background. A driver restart during a deploy does the same reset at start-up for the servers in the hardware pool.

A cancelled deploy stays cancelled: the driver removes the nodes' go records from their BMCs and answers a running installer so that it holds and does not restore the disk. A driver restart does the same for the nodes that had not begun to restore; a node that was already restoring or later is left to finish.

A node that was cancelled or failed is final for that deploy: deploy the cluster again to install it.

In manual mode a node in `preflight-ok` has no go until **Next**, so a cancel there stops it. An installer agent from an older image holds only through the record removal.

> **After a cancel, check the server console, or power the servers off if their disks must not be written.**

Cancel does not power the servers off. They stay on in whatever state they reached, and a server that was being imaged may not boot. Power them off from the BMC if needed:

```bash
ipmitool -I lanplus -H <bmc> -U <user> -P <password> chassis power off
```

### A cancel can come too late

An installer that has already read its go record no longer asks the driver, and a cancel does not reach it: **the OS disk is overwritten and the data disks are wiped.** With the go records gone the installer then waits at its reboot step and never boots the new system. The driver shows this instead of a stopped node:

| Node state at cancel                                  | What the driver reports                                                                                                                                                                                                                                                                                                                                                                            |
| ----------------------------------------------------- | -------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `restoring` or later                                  | `CANCELLED_TOO_LATE`, not `CANCELLED`. The message says the restore had already started, that the disks are being overwritten and cannot be stopped from the driver, and to treat the server as wiped. Progress shows preflight passed and restore running, then restore done once the installer reports it; the message then adds that the installer is waiting and will not boot the new system. |
| `preflight-ok` with its go to restore already written | Keeps `CANCELLED`. The message says it may not have been stopped and to check the console. If its installer reports restore-done after all, the node becomes `CANCELLED_TOO_LATE`.                                                                                                                                                                                                                 |

- The deployment card's result line names these nodes, the cancel dialog lists them before you confirm, and the driver log counts them apart from the stopped ones.
- A node the driver fails (`MASTER_FAILED`, a time limit) or finds after a restart in those states keeps its code and gets the same message, progress and fields (`stoppedIn`, `restoreAfterStop`).

## Result and time limits

The deployment card shows the overall result: running, failed, cancelled or done. A deploy is failed as soon as one node fails. When the master fails, every node that was not done is failed with `MASTER_FAILED` and a message naming the master, instead of waiting for it.

Once its installer has checked in, a node that makes no progress in one step for longer than that step's limit fails:

| Code              | Step      | Limit      | Override                   |
| ----------------- | --------- | ---------- | -------------------------- |
| `PF_TIMEOUT`      | preflight | 30 minutes | `DEPLOY_PREFLIGHT_TIMEOUT` |
| `RESTORE_TIMEOUT` | restore   | 90 minutes | `DEPLOY_RESTORE_TIMEOUT`   |
| `REBOOT_TIMEOUT`  | reboot    | 30 minutes | `DEPLOY_REBOOT_TIMEOUT`    |
| `APPLY_TIMEOUT`   | apply     | 2 hours    | `DEPLOY_APPLY_TIMEOUT`     |

The limits are far above a normal install (about 32 minutes end to end for one node); raise one for unusually slow hardware. A manual deploy is not timed while it waits for **Next**. A failed node is final: fix the cause and deploy the cluster again.

Before check-in, a node stuck at `netbooting` shows what to check after 5 minutes and fails with `PXE_TIMEOUT` after 30 minutes. A blocked `ADVERTISE` port causes this; see [installation](installation.md#open-the-firewall).

## Install disk

The install disk is picked from the device names an **Inspect** reads (`/dev/sda`). The installer ignores any other name.

Assigning a server and starting a deploy both refuse:

- an empty install disk;
- one that is not a device name, such as the BMC's `Solid State Disk 0:1:0`;
- when the server's inventory names its disks by device (it had an Inspect), a disk that is not in the inventory or is smaller than 32 GiB.

The refusal says which node, server and disk. The 32 GiB is a floor against a wrong pick such as a boot module; it is not the size an image needs.

For a server that only had a Fetch, the Hardware page shows `Inspect needed` and the assign dialog lists the BMC's disks without offering one: tick the server on the Hardware page and press **Inspect selected**, then assign it. A device path stored earlier for such a server is kept and accepted unchecked, since it cannot be matched to a BMC disk name.

The deploy plan shows the same problem the start would refuse. A deploy that is refused for a disk assigned with an older driver needs the server assigned again.

## Redeploying some nodes

API only: `POST /api/v1/clusters/{id}/deploy` with `hostnames`. When the list leaves out the master, the nodes are not held for it and apply against the cluster's running master; that master must be up (see [REST API](api.md)).
