# REST API (v1)

Base path: `/api/v1`. There is no sign-in: anyone who reaches the port can call every route.

- `{id}` on a cluster route is the cluster **short id**, the last 12 characters of the cluster UUID. `{id}` on a machine route is the machine id returned by `POST /api/v1/machines`.
- Path parameters accept `A-Z a-z 0-9 . _ -` only; anything else is `400 {"message": "invalid <name>"}`.
- Errors are JSON `{"message": "..."}` with the status code listed per route. One route differs: `deploy/release/{hostname}` answers `{"error": "..."}`.
- An unknown path under `/api/` is `404 {"message": "no such endpoint"}`.
- A body that is not valid JSON is `400 {"message": "invalid JSON: ..."}` on every route that reads one. Two routes treat a bad body as empty instead: `POST .../deploy` (which then fails on the missing `confirm`) and `POST .../enterprise/cluster-info`.

## Service

| Route                 | Result                                                               |
| --------------------- | -------------------------------------------------------------------- |
| `GET /healthz`        | `200`, plain text `ok`.                                              |
| `GET /api/v1/version` | `200 {"version": "<build version>"}` (`dev` for an unstamped build). |

## Clusters

| Route                                                 | Result                                                                                                                                      |
| ----------------------------------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------- |
| `GET /api/v1/clusters`                                | `200`, list of `{id, name, nodes[]}`.                                                                                                       |
| `GET /api/v1/clusters/{id}`                           | `200`, the stored `clusterDetail`. `404` if unknown.                                                                                        |
| `PUT /api/v1/clusters/{id}`                           | Save and regenerate all snapshots. `200 {"message": "saved"}`.                                                                              |
| `DELETE /api/v1/clusters/{id}`                        | `204`. Removes the data dir, the zip and the exported snapshots, and clears the cluster's machine assignments. `404` if unknown.            |
| `GET /api/v1/clusters/{id}/download`                  | `200`, `application/zip` (`<clusterName>.zip`) holding `<id>/clusterDetail.json` and `<id>/<hostname>.snapshot` per node. `404` if unknown. |
| `GET /api/v1/clusters/{id}/nodes/{hostname}/download` | `200`, one node's `.snapshot` (`application/octet-stream`). `404` if unknown.                                                               |

```json
[
  {
    "id": "aabbccddee01",
    "name": "sky-lab",
    "nodes": ["cube-1", "cube-2", "cube-3"]
  }
]
```

### `PUT /api/v1/clusters/{id}`

Body is a `clusterDetail` document (see the fixtures under `internal/generator/testdata/fixtures/`).

| Status | When                                                                                                                                                                                                                                                                                                                             |
| ------ | -------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `200`  | Saved. Generation is atomic: on failure the stored version is untouched.                                                                                                                                                                                                                                                         |
| `400`  | Body is not valid JSON; `{id}` is not the last 12 characters of `clusterInfo.id`; the detail fails validation (unique hostnames, resolvable role interfaces, HA settings when `HA: true`, ...); or an enabled interface has an IP address and no usable netmask (`node <host>: interface <if>: invalid or missing netmask ...`). |
| `500`  | Snapshot generation or the write failed.                                                                                                                                                                                                                                                                                         |

If the detail carries `clusterConfig.setReady` and no set-ready input is stored for the cluster yet, the save seeds it (see [Set-ready](#set-ready)).

```bash
curl -X PUT -H 'Content-Type: application/json' \
  --data @clusterDetail.json http://localhost:3001/api/v1/clusters/aabbccddee01
```

## Machines (hardware inventory)

A global pool of machines keyed by their BMC. Passwords are stored encrypted and never returned; responses carry `hasPassword` instead.

A machine in a response:

```json
{
  "id": "96dc0e883c770fc3",
  "label": "cube-1",
  "bmc": { "address": "10.0.0.11", "username": "admin", "cipher": 17 },
  "hasPassword": true,
  "inventory": {
    "fetchedAt": "2026-12-24T05:31:08Z",
    "source": "redfish",
    "manufacturer": "...",
    "model": "...",
    "serial": "...",
    "cpuModel": "...",
    "cpuCount": 2,
    "cpuCores": 32,
    "memoryBytes": 137438953472,
    "nics": [
      {
        "name": "eth0",
        "mac": "02:00:00:00:00:01",
        "speedMbps": 10000,
        "up": true
      }
    ],
    "disks": [
      {
        "name": "sda",
        "model": "...",
        "sizeBytes": 515396075520,
        "type": "SSD"
      }
    ],
    "cards": [{ "slot": "...", "name": "...", "type": "..." }]
  },
  "fetchState": "ok",
  "fetchError": "",
  "assignment": {
    "clusterId": "aabbccddee01",
    "hostname": "cube-1",
    "osDisk": "sda"
  },
  "assignments": [
    { "clusterId": "aabbccddee01", "hostname": "cube-1", "osDisk": "sda" }
  ]
}
```

`assignment` is the first entry of `assignments`, kept for older clients.

`passwordUnreadable: true` marks a machine whose stored password the driver's current key cannot decrypt (key file missing or replaced, or `SNAPSHOT_SECRET_KEY` changed); it is omitted otherwise. For such a machine the deploy plan, deploy start, fetch, inspect and a `PUT` without `bmc.password` answer `409` with `re-enter the BMC password for server
<label>: ...`. A `PUT` with `bmc.password` stores the new password and clears
the flag.

`fetchState` is `idle`, `fetching`, `ok` or `error`. `inventory.source` is `redfish`, `ipmi`, `inspect` (reported by an inspect boot) or `simulated`. `bmc.cipher` pins the IPMI cipher suite; it is omitted when `0` (try all). NICs may also carry `pciAddr`, `pciVendor` and `carrier`; disks `tran` and `osEligible`.

A result replaces the stored inventory; a field the result leaves empty keeps its stored value. The disk list is also kept when the stored one names disks by device (an Inspect) and the result lists them by BMC names (a fetch): the install disk is picked by device name. Only another Inspect replaces such a list.

| Route                                     | Result                                                                     |
| ----------------------------------------- | -------------------------------------------------------------------------- |
| `GET /api/v1/machines`                    | `200`, list of machines.                                                   |
| `POST /api/v1/machines`                   | Create. `201` with the machine.                                            |
| `GET /api/v1/machines/{id}`               | `200`, or `404`.                                                           |
| `PUT /api/v1/machines/{id}`               | Update. `200` with the machine, or `404`.                                  |
| `DELETE /api/v1/machines/{id}`            | `204`, or `404`.                                                           |
| `POST /api/v1/machines/{id}/fetch`        | Start hardware discovery. `202`, or `404`.                                 |
| `PUT /api/v1/machines/{id}/assignment`    | Bind to a cluster node. `200` with the machine.                            |
| `DELETE /api/v1/machines/{id}/assignment` | Clear **all** of the machine's bindings. `200` with the machine, or `404`. |
| `POST /api/v1/machines/import`            | Bulk create from a file.                                                   |
| `GET /api/v1/machines/import/template`    | `200`, `text/csv` template (`machines-template.csv`).                      |
| `POST /api/v1/machines/inspect`           | Start an inspect boot. See [Inspect](#inspect).                            |
| `GET /api/v1/machines/inspect`            | Inspect progress.                                                          |
| `POST /api/v1/machines/inventory-report`  | Called by the inspect agent.                                               |

### `POST /api/v1/machines` and `PUT /api/v1/machines/{id}`

Body: `{"label": "...", "bmc": {"address": "...", "username": "...", "password": "...", "cipher": 0}}`. `address` may be `host` or `host:port`. On `PUT`, omit `bmc.password` (or send `null`) to keep the stored password.

Both calls contact the BMC before saving (up to 240 s) and store the inventory they read.

| Status        | When                                                                                     |
| ------------- | ---------------------------------------------------------------------------------------- |
| `201` / `200` | Created / updated.                                                                       |
| `400`         | Invalid JSON; `label` or `bmc.address` missing (create); or the store rejects the input. |
| `404`         | Unknown machine (`PUT`).                                                                 |
| `409`         | `PUT` without `bmc.password` for a machine whose stored password is unreadable.          |
| `502`         | The BMC could not be reached or refused the credentials.                                 |

### `POST /api/v1/machines/{id}/fetch`

Asynchronous hardware discovery over the BMC (Redfish first, IPMI FRU fallback). `202 {"message": "fetch started"}`; progress shows in `fetchState`. A second call while one is running is `202 {"message": "fetch already in progress"}`. `409` when the stored password is unreadable.

### `PUT /api/v1/machines/{id}/assignment`

Body `{"clusterId": "...", "hostname": "...", "osDisk": "..."}`. Any other machine bound to the same node is unbound. A machine may hold bindings in more than one cluster. `404` for an unknown machine. The cluster and hostname are not checked against stored clusters.

`400`, with a message that names the node, the server and the disk, when:

- `clusterId` or `hostname` is missing;
- the machine has no inventory yet (`... has no hardware inventory — fetch its hardware first`): its installer's check-in could never be matched;
- `osDisk` is empty;
- `osDisk` is not a device name: a path under `/dev/` or a kernel name such as `sda` or `nvme0n1`. A BMC disk name (`Physical Disk 0:1:3`) is refused with `install disk "<osDisk>" of server <label> is not a device name such as /dev/sda — run Inspect on the server, then assign it again and pick the disk`: the installer would ignore it and install on the first eligible local disk;
- the inventory names its disks by device (`/dev/sda`, `nvme0n1`: an Inspect inventory) and `osDisk` is not one of them. Names match with or without `/dev/` and without regard to case;
- that disk is smaller than 32 GiB. This is a floor against a wrong pick, not the size an image needs; a disk of unknown size passes.

An inventory that lists disks by BMC names only (a Redfish fetch with no Inspect), or lists no disks, cannot be matched to a device path. Any device name is then accepted and the last two checks are not made. The disk list decides, not `inventory.source`: a later fetch changes `source`. `osDisk` is stored as given; the installer's check-in is answered with the device path (`sda` becomes `/dev/sda`), the only form the installer uses.

### `POST /api/v1/machines/import`

Multipart upload (`file` field, at most 8 MiB in memory) of an `.xlsx` or `.csv` with header columns `label, bmc_address, bmc_username, bmc_password`. `200 {"created": N, "fetching": N, "errors": [{"row": R, "message": "..."}]}` (`errors` is `[]` when there are none). `400` for a missing `file` field, another file type, or an unreadable file.

Rows are stored without contacting the BMC, so a wrong address or password is not an import error. The driver then reads the hardware of each created machine in the background, four at a time, as `POST .../fetch` does: `fetchState` is `fetching`, then `ok` with an `inventory`, or `error` with the reason in `fetchError`. A machine cannot be assigned until it has an inventory; fetch it again after fixing its entry.

## Deploy

Drives a fully assigned cluster's nodes through network boot, preflight, restore (imaging), reboot and the snapshot apply.

| Route                                                           | Result                                               |
| --------------------------------------------------------------- | ---------------------------------------------------- |
| `GET /api/v1/clusters/{id}/deploy/plan`                         | Dry run.                                             |
| `POST /api/v1/clusters/{id}/deploy`                             | Start.                                               |
| `GET /api/v1/clusters/{id}/deploy`                              | Status. `404` when the cluster has no deploy record. |
| `POST /api/v1/clusters/{id}/deploy/cancel`                      | Cancel.                                              |
| `POST /api/v1/clusters/{id}/deploy/step/next`                   | Manual mode: authorize the next step.                |
| `POST /api/v1/clusters/{id}/deploy/preflight/rekick/{hostname}` | Re-run one node's preflight.                         |
| `POST /api/v1/clusters/{id}/deploy/release/{hostname}`          | Release one node's apply gate.                       |
| `GET /api/v1/pxe/images`                                        | Images the deploy and inspect can boot.              |

### `GET /api/v1/clusters/{id}/deploy/plan`

```json
{
  "allAssigned": true,
  "nodes": [
    {
      "hostname": "cube-1",
      "assigned": true,
      "machineLabel": "cube-1",
      "bmcAddress": "10.0.0.11",
      "osDisk": "sda",
      "macs": ["02:00:00:00:00:01"],
      "conflict": "",
      "problem": ""
    }
  ]
}
```

`conflict` names another cluster whose running deploy already uses this node's machine; it is omitted when there is none. `problem` is why the start would refuse this node's install disk, in the words of the start's refusal (`install disk "/dev/sdz" is not in the inventory of server <label> — assign the server again`); it is omitted when there is none. `200` when every node is assigned, `409` with the same body when not, `404` for an unknown cluster.

### `POST /api/v1/clusters/{id}/deploy`

```json
{
  "confirm": true,
  "hostnames": ["cube-2", "cube-3"],
  "manual": false,
  "image": "",
  "optOutRepair": false,
  "simulateAirgap": false
}
```

| Field            | Meaning                                                                                                                                            |
| ---------------- | -------------------------------------------------------------------------------------------------------------------------------------------------- |
| `confirm`        | Required, must be `true`.                                                                                                                          |
| `hostnames`      | Optional subset of the cluster's nodes. Default: all. See below for a subset without the master.                                                   |
| `manual`         | Step-by-step deploy: each phase waits for `deploy/step/next`.                                                                                      |
| `image`          | PXE menu entry to boot (a `name` from `GET /api/v1/pxe/images`). Empty boots the current default. Ignored under `--simulate` without `--pxe-root`. |
| `optOutRepair`   | Validation aid: the node agent leaves the marker that turns cluster auto-repair off.                                                               |
| `simulateAirgap` | Validation aid: the node agent blocks internet egress for the whole install.                                                                       |

| Status | When                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                   |
| ------ | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------ |
| `202`  | Started; the body is the status document below. A running deploy of the same cluster is replaced, also while its servers are still booting from the network: the PXE default it holds is given back first.                                                                                                                                                                                                                                                                                                                                             |
| `400`  | `confirm` is not `true`; `hostnames` matches no node; a node has an enabled interface with an IP address and no usable netmask; or a node's install disk fails the check of the assignment route (`deploy refused: node <host>: ...`, the `problem` of that node in the plan), for example an assignment stored by an older driver.                                                                                                                                                                                                                    |
| `404`  | Unknown cluster.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                       |
| `409`  | A node has no machine assigned; a machine's stored BMC password is unreadable (`deploy refused: re-enter the BMC password for server <label>: ...`); a node's machine is in another cluster's running deploy; the driver has no PXE folder (`deploy refused: PXE_ROOT is not set ...`, not under `--simulate`); the PXE folder has no readable `grub.cfg` (`deploy refused: PXE_ROOT has no readable grub.cfg ...`); or the shared PXE default is held by another cluster's deploy or an inspect (`PXE default is busy ...`). Nothing is power-cycled. |
| `500`  | The deploy could not start for another reason, for example an `image` that is not a menu entry (`no menuentry ...`).                                                                                                                                                                                                                                                                                                                                                                                                                                   |

A `400` or `409` refusal other than a missing `confirm` writes one line to the driver log: `deploy refused: cluster <id>
[node <host>]: <reason>`.

**A subset without the master.** The master is the first control node. When `hostnames` leaves it out (the example above, to redeploy `cube-2` and `cube-3`), the run has no master to wait for: its nodes get their apply gate at start and apply as soon as they have rebooted, and in manual mode step 4 (apply master) is complete at once. The cluster's master must already be installed and running; the driver cannot check that. If it is not, the nodes fail at apply (`APPLY_FAILED`, or `APPLY_TIMEOUT` after the apply limit). `set_ready` is not run again.

### `GET /api/v1/clusters/{id}/deploy`

```json
{
  "clusterId": "aabbccddee01",
  "startedAt": "2026-12-24T05:31:04Z",
  "status": "running",
  "master": "cube-1",
  "nodes": {
    "cube-1": {
      "hostname": "cube-1",
      "machineId": "96dc0e883c770fc3",
      "state": "preflight-ok",
      "message": "",
      "errCode": "",
      "preflight": [
        { "target": "gateway 10.0.0.254", "ok": true, "detail": "" }
      ],
      "installerPreflight": {
        "carrierOk": true,
        "clockSkewSec": 0.5,
        "passed": true,
        "matrix": [{ "target": "gateway", "ok": true }],
        "reportedAt": "2026-12-24T05:31:08Z"
      },
      "rekickSeq": 0,
      "gates": [1, 2, 3],
      "gateAck": [1, 2],
      "selAnchor": 0,
      "updatedAt": "2026-12-24T05:31:08Z",
      "light1": "green",
      "light2": "off",
      "phase": "preflight-net",
      "progress": [
        { "name": "preflight", "status": "done" },
        { "name": "restore", "status": "pending" },
        { "name": "reboot", "status": "pending" },
        { "name": "apply", "status": "pending" },
        { "name": "set-ready", "status": "pending" }
      ]
    }
  },
  "verifyTargets": ["10.0.0.1", "10.0.0.2", "10.0.0.3"],
  "clusterReady": false,
  "verify": [{ "target": "reach 10.0.0.1", "ok": true }],
  "setReadyDone": false,
  "manual": true,
  "manualStep": 1,
  "canAdvance": false,
  "optOutRepair": false,
  "simulateAirgap": false
}
```

Deploy fields:

| Field                            | Meaning                                                                                                                                                                                                                                                                                                                                                                       |
| -------------------------------- | ----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `status`                         | Overall result, derived from the nodes: `running`; `failed` as soon as a node is in `error` (the cluster can no longer complete; other nodes may still be working); `cancelled` after a cancel; `done` when every node is `done`. `cluster set_ready` is tracked apart, in `setReadyDone`.                                                                                    |
| `statusReason`                   | With `failed` or `cancelled`: the node and code behind it, for example `master cube-1 failed (APPLY_FAILED): ...`. It ends with the nodes whose restore the stop did not reach, by `restoreAfterStop`: `cancelled by the operator — restore not stopped, still running on cube-1; disks already overwritten on cube-2; may not have been stopped: cube-3`. Omitted otherwise. |
| `master`                         | The node that applies first; the others wait for it.                                                                                                                                                                                                                                                                                                                          |
| `verifyTargets`                  | Control addresses checked from the driver once every node is `done`.                                                                                                                                                                                                                                                                                                          |
| `clusterReady`, `verify`         | Result of that check. `verify` is absent until it has run.                                                                                                                                                                                                                                                                                                                    |
| `setReadyDone`                   | The master reported that `cluster set_ready` finished.                                                                                                                                                                                                                                                                                                                        |
| `manual`, `manualStep`           | Manual mode and its step: 1 preflight, 2 restore, 3 reboot, 4 apply master, 5 apply the rest, 6 set-ready. `manualStep` is omitted in automatic mode.                                                                                                                                                                                                                         |
| `canAdvance`                     | Manual mode: the current step is complete, so `deploy/step/next` will be accepted.                                                                                                                                                                                                                                                                                            |
| `optOutRepair`, `simulateAirgap` | Echo of the start request; omitted when `false`.                                                                                                                                                                                                                                                                                                                              |

Node fields:

| Field                | Meaning                                                                                                                                                                                                                                                                                                                                                                                               |
| -------------------- | ----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `state`              | See the state list below.                                                                                                                                                                                                                                                                                                                                                                             |
| `message`, `errCode` | Set on `error`. `errCode` is also set while a preflight is failing. Omitted when empty.                                                                                                                                                                                                                                                                                                               |
| `failedIn`           | With `MASTER_FAILED`: the state the node was in when the master failed.                                                                                                                                                                                                                                                                                                                               |
| `stoppedIn`          | The state the node was in when the driver stopped it: a cancel, `MASTER_FAILED`, a time limit, or a driver restart. Omitted for a node that failed on its own report.                                                                                                                                                                                                                                 |
| `restoreAfterStop`   | Set when the stop did not, or may not, keep the server's disks from being overwritten. `running`: stopped in `restoring`, the installer goes on. `done`: the restore had finished before the stop, or the installer reported restore-done after it. `possible`: stopped in `preflight-ok` with the go to restore already written; the installer may have read it. Omitted when the stop came in time. |
| `preflight`          | Checks the OS-phase agent reported with `agents/report`.                                                                                                                                                                                                                                                                                                                                              |
| `installerPreflight` | The installer's network preflight: link carrier, clock skew and the ping matrix.                                                                                                                                                                                                                                                                                                                      |
| `rekickSeq`          | Counts preflight re-runs asked for this node.                                                                                                                                                                                                                                                                                                                                                         |
| `gates`, `gateAck`   | Gate stages authorized for the node (1 restore, 2 reboot, 3 apply, 4 set-ready) and those confirmed readable on its BMC.                                                                                                                                                                                                                                                                              |
| `selAnchor`          | The BMC event-log record this deploy counts from.                                                                                                                                                                                                                                                                                                                                                     |
| `light1`, `light2`   | `off`, `yellow`, `green` or `red`: the network preflight gate and the apply gate.                                                                                                                                                                                                                                                                                                                     |
| `phase`              | `boot`, `preflight-net`, `time`, `wait-for-master`, `applying`, `done` or `error`.                                                                                                                                                                                                                                                                                                                    |
| `progress`           | Cells `preflight`, `restore`, `reboot`, `apply`, plus `set-ready` on the master; each `pending`, `active`, `done` or `error`. A node stopped in `restoring` shows `preflight` `done` and `restore` `active`, then `restore` `done` once its installer reports restore-done (`RESTORE_TIMEOUT` keeps `restore` `error` until then).                                                                    |

Empty optional fields are omitted from the response.

**Node states**, in order:

| State                | Meaning                                                           |
| -------------------- | ----------------------------------------------------------------- |
| `pending`            | Waiting for its staggered start.                                  |
| `bmc-preflight`      | Checking that the BMC answers.                                    |
| `set-boot-pxe`       | Setting the network-boot flag.                                    |
| `power-cycle`        | Power-cycling the server.                                         |
| `netbooting`         | Waiting for the installer to boot and check in.                   |
| `preflighting`       | Installer is configuring the network and running the ping matrix. |
| `preflight-ok`       | Preflight passed; waiting for the restore gate.                   |
| `restoring`          | Imaging the OS disk.                                              |
| `rebooting`          | Restore finished; booting the installed OS.                       |
| `checked-in`         | Installed agent checked in; waiting for the apply gate.           |
| `waiting-controller` | A non-master node waiting for the master to finish.               |
| `applying`           | Applying the snapshot.                                            |
| `applied`            | Apply finished.                                                   |
| `done`               | Finished.                                                         |
| `error`              | Failed or cancelled; see `errCode`.                               |

`imaging`, `imaged` and `net-preflight` are legacy states. `imaging` and `imaged` still appear when the driver sees the install media being fetched from the PXE server before the installer checks in, and under `--simulate`.

**Error codes** (`errCode`):

| Code                 | Meaning                                                                                                                                                                                                               |
| -------------------- | --------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `BMC_UNREACHABLE`    | The BMC did not answer over IPMI.                                                                                                                                                                                     |
| `BMC_AUTH`           | The BMC refused the credentials.                                                                                                                                                                                      |
| `BMC_BOOTDEV`        | Setting the network-boot flag failed.                                                                                                                                                                                 |
| `BMC_POWER`          | Power on or power cycle failed.                                                                                                                                                                                       |
| `PXE_NO_LEASE`       | No DHCP lease seen for the node's MACs.                                                                                                                                                                               |
| `PXE_TIMEOUT`        | The installer never checked in (30 minutes). The message names the driver's advertised address and says what to check. A node still `netbooting` after 5 minutes carries the same advice in `message`, with no error. |
| `PF_CARRIER`         | A bond member has no link.                                                                                                                                                                                            |
| `PF_PING`            | A peer or the gateway is unreachable.                                                                                                                                                                                 |
| `PF_CLOCK_SKEW`      | Clock skew is over the limit (5 s).                                                                                                                                                                                   |
| `PF_TOPOLOGY`        | The bond, VLAN or address could not be configured.                                                                                                                                                                    |
| `PF_TIMEOUT`         | No progress in preflight within its limit (30 minutes): the node stayed in `preflighting` or `preflight-ok`.                                                                                                          |
| `RESTORE_TIMEOUT`    | No progress in `restoring` within its limit (90 minutes).                                                                                                                                                             |
| `REBOOT_TIMEOUT`     | The installed OS did not check in within the limit after the restore (30 minutes in `rebooting`).                                                                                                                     |
| `APPLY_DOWNLOAD`     | The snapshot could not be fetched.                                                                                                                                                                                    |
| `APPLY_FAILED`       | The snapshot apply failed.                                                                                                                                                                                            |
| `APPLY_TIMEOUT`      | No progress within the apply limit (2 hours): in `applying`, or in `checked-in` / `waiting-controller` once nothing holds the node.                                                                                   |
| `MASTER_FAILED`      | The master is in `error`, so this node cannot join the cluster. Set on every node that was not yet `done`; the message names the master and its code.                                                                 |
| `CANCELLED`          | The deploy was cancelled and the node was stopped. With `restoreAfterStop: possible` it may not have been; see the cancel limits.                                                                                     |
| `CANCELLED_TOO_LATE` | The deploy was cancelled after this node's restore had started or finished. The node is final like any cancelled node, but the server's disks are overwritten: treat it as wiped.                                     |
| `DRIVER_RESTARTED`   | The driver restarted while the deploy was running. The deploy is not resumed.                                                                                                                                         |
| `INTERNAL`           | Driver error.                                                                                                                                                                                                         |

**Time limits.** After the installer's first check-in each step has a limit with no progress, meaning no change of state: preflight 30 minutes, restore 90 minutes, reboot 30 minutes, apply 2 hours. They are sized well above a normal install (about 32 minutes end to end for one node) and can be changed with the environment variables `DEPLOY_PREFLIGHT_TIMEOUT`, `DEPLOY_RESTORE_TIMEOUT`, `DEPLOY_REBOOT_TIMEOUT` and `DEPLOY_APPLY_TIMEOUT` (a duration such as `90m` or `3h`); `--simulate` uses 1 minute for each. A legacy `imaged` node whose installer never checks in fails with `PXE_TIMEOUT` after 30 minutes. Not timed: a node waiting for the master (the master's limits cover it), and in manual mode a node waiting for `deploy/step/next`. A preflight re-run (`deploy/preflight/rekick`) starts the preflight limit again; without one, a node whose preflight keeps failing is failed when the limit ends.

A node the driver fails this way, or with `MASTER_FAILED`, is final like any other failed node. If it had not begun to restore, its gate records are removed from its BMC as on a cancel, so it does not go on to restore; a node that was already restoring or later keeps its records, finishes what it was doing, and gets no apply gate. Its `stoppedIn` and `restoreAfterStop` say so, and its `message` ends as described under the cancel limits.

### `POST /api/v1/clusters/{id}/deploy/cancel`

Stops the driver's work on the deploy and marks every node that is not `done` or `error` as `error` with `errCode: CANCELLED`, or `CANCELLED_TOO_LATE` for a node in `restoring` or later. `200 {"message": "cancelled"}` at once, also when the cluster has no deploy.

A cancelled or failed node is final for that deploy. No report or request from the node changes it, gives it a green light or writes it a gate; a preflight report is answered with `"stop": true`, a check-in with `"appointed": false`, and `step/next` with `409`. The driver also removes the node's gate records from its BMC, so an installer that had already checked in does not go on to restore. If the BMC does not confirm that, the node's `message` says so and to power the server off. Only a new deploy starts the node again.

Limits. An installer that has already read its go record when the cancel arrives no longer asks the driver and still restores: the OS disk is overwritten and the data disks are wiped. Its go records are removed like those of any cancelled node, so after the restore it waits at its reboot step and never boots the new system. The node is still final; the deploy document says what happened to the server:

| Node state at the cancel                                                                                  | `errCode`            | `restoreAfterStop` | `message` after `deploy cancelled by operator`                                                                                                             |
| --------------------------------------------------------------------------------------------------------- | -------------------- | ------------------ | ---------------------------------------------------------------------------------------------------------------------------------------------------------- |
| before `preflight-ok`, or `preflight-ok` with no restore gate in `gates` (manual mode before `step/next`) | `CANCELLED`          | omitted            | nothing                                                                                                                                                    |
| `preflight-ok` with the restore gate in `gates`                                                           | `CANCELLED`          | `possible`         | `; this server already had its go to restore and may not have been stopped — check its console`                                                            |
| `restoring`                                                                                               | `CANCELLED_TOO_LATE` | `running`          | `; the restore had already started on this server: its disks are being overwritten and that cannot be stopped from the driver — treat the server as wiped` |
| `rebooting` or later                                                                                      | `CANCELLED_TOO_LATE` | `done`             | `; the restore had already finished on this server: its disks have been overwritten — treat the server as wiped`                                           |

The driver shows `restoring` once the installer has asked for its green light with the restore gate readable on its BMC, and the installer reads the gate right after that request. In `preflight-ok` the gate may be written but not read yet, so the removal can still win: the driver cannot tell and says so.

When the installer of a `running` or `possible` node reports restore-done (in band, or in the BMC event log while the driver still reads it), the node stays `error`, `restoreAfterStop` becomes `done`, a `CANCELLED` node becomes `CANCELLED_TOO_LATE`, and `message` gains `; the restore has now finished: the installer is now waiting and will not boot the new system`. The request is answered with `"proceed": false`. A restore-done for any other stopped node changes nothing.

The driver log line of a cancel counts the three groups: `... cancelled by operator: 2 node(s) stopped, 1 already restoring or later (not stopped), 0 with the go to restore (may not be stopped), ...`.

After a cancel, check the server console, or power the servers off if in doubt. An installer agent from an older image does not know `stop` and holds only through the record removal. A node that failed is final for that deploy as well; a new deploy is needed to install it.

A driver restart ends a deploy the same way (`DRIVER_RESTARTED`). At start-up the driver removes the go records of the nodes that had not begun to restore. A node that was restoring or later keeps its records and may finish by itself; its `message` says it was already installing when the driver restarted, and `stoppedIn`, `restoreAfterStop` and the end of `message` follow the table above. Because such a node, like one failed with `MASTER_FAILED` or a time limit, keeps its go records, a later restore-done adds `: the server keeps its go records and goes on to boot the new system` instead.

The servers stay powered on. For each node that was already set to boot from the network and whose installed system is not up yet, the driver then sets the boot device back to disk on the BMC, in the background. It reads the boot flags back 90 seconds after the write and writes again unless they read disk with the valid bit set, up to four times, and stops when a newer deploy or inspect takes the server. If the reset is not confirmed, the node's `message` gains `boot device could not be confirmed on disk (...) — set it on the BMC before the next power-on`. A node that fails on its own in the same window gets the same reset.

### After a driver restart

A deploy does not survive a restart of the driver. At start-up every node that was not `done` or `error` becomes `error` with `errCode: DRIVER_RESTARTED` and the message `interrupted by a driver restart — the deploy was not resumed; start it again`. If the stopped driver had switched the PXE default for a boot, `grub.cfg` is put back and the lock is removed. A node that was set to boot from the network gets the boot-device reset described under cancel, with the BMC details of its assigned server; without them its `message` says the boot device could not be confirmed.

`GET .../deploy` still returns the record. `deploy/step/next` and `deploy/preflight/rekick/{hostname}` answer `409` (`no active deploy ...`), and cancel answers `200` without changing the record. Start the deploy again with `POST .../deploy`.

### `POST /api/v1/clusters/{id}/deploy/step/next`

Manual mode only. `200 {"message": "advanced", "manualStep": N}`. `409` when there is no deploy in memory for the cluster, the deploy is not manual, or the current step is not complete (`canAdvance` is `false`). At the last step it returns `200` with the unchanged step.

### `POST /api/v1/clusters/{id}/deploy/preflight/rekick/{hostname}`

Asks the node's installer to redo its preflight from check-in, without a reboot; use it after fixing the cluster configuration. `200 {"message": "preflight re-run requested", "rekickSeq": N}`. `409` when there is no deploy in memory, the node is not part of it, or the node is not in `netbooting`, `preflighting` or `preflight-ok`.

### `POST /api/v1/clusters/{id}/deploy/release/{hostname}`

Writes the apply gate to one node's BMC so that node applies (one-by-one deploys). `200 {"message": "released", "hostname": "..."}`. Failures are `400 {"error": "..."}`: the node is not in the deploy, the node is in `error`, the driver has no BMC gate writer (`--simulate`), or the BMC write failed. Not needed for a subset deploy without the master, whose nodes are not held.

### `GET /api/v1/pxe/images`

`200 {"images": [{"name": "<menu entry>", "default": true}]}`. The list is empty when the driver runs without `--pxe-root` or the folder has no readable `grub.cfg`; a deploy is then refused with `409` (see the start route).

## Set-ready

The last step of a deploy: the master runs `cluster set_ready` with this input.

| Route                                  | Result                                                                                               |
| -------------------------------------- | ---------------------------------------------------------------------------------------------------- |
| `POST /api/v1/clusters/{id}/set-ready` | Store the input. `200 {"ok": true}`; `400` for invalid JSON.                                         |
| `GET /api/v1/clusters/{id}/set-ready`  | `200` with the stored input and its result. Always answers, with zero values when nothing is stored. |

```json
{
  "createExternal": true,
  "cidr": "10.0.0.0/24",
  "gateway": "10.0.0.1",
  "ipRange": "10.0.0.10-10.0.0.20"
}
```

`cidr`, `gateway` and `ipRange` describe the shared external network and are dropped when `createExternal` is `false`. A submit clears any earlier result, and the input is also written into the cluster definition (`clusterConfig.setReady`).

`GET` adds `trigger`, `ready` and `message`. `trigger` is `true` only after a submit, once every node of the deploy is `done` and, in manual mode, the deploy has reached step 6. `ready` and `message` are the master's result.

## Inspect

An inspect boots machines into the installer only to report their hardware; it never writes a disk.

### `POST /api/v1/machines/inspect`

Body `{"ids": ["<machine id>", ...], "image": ""}`. `image` is as for a deploy. Unknown ids are skipped.

| Status | When                                                                                                                                                                                                                                                                                   |
| ------ | -------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `202`  | `{"started": N}`. The machines are power-cycled.                                                                                                                                                                                                                                       |
| `400`  | Invalid JSON, or none of the ids is a known machine.                                                                                                                                                                                                                                   |
| `409`  | The PXE default could not be switched: held by a deploy or another inspect (`PXE default is busy ...`), the PXE folder has no readable `grub.cfg`, or `image` is not a menu entry. Without `--pxe-root` an inspect is not refused; it boots whatever the PXE server offers by default. |

### `GET /api/v1/machines/inspect`

`200`, list of `{machineId, label, state, message, updatedAt}`. `state` is `booting`, `reported` or `error`. A machine that does not report within 15 minutes becomes `error`.

### `POST /api/v1/machines/inventory-report`

Called by the inspect agent. Body `{serial, macs[], manufacturer, model, cpuModel, cpuCount, memoryBytes, nics[], disks[], cards[]}`. The machine is matched by serial, then by NIC MAC, against inventory already stored. `200 {"matched": true}` stores the inventory and marks the inspect `reported`; `200 {"matched": false}` when nothing matches. `400` for invalid JSON.

## Agent routes

Called by `phone-home-agent` on the nodes, not by operators. The installer phase runs before the disk is imaged; the OS phase runs on the installed system. Routes that take `{macs, serial}` match the node by NIC MAC, then by board serial, against assigned machines.

| Route                                      | Phase     | Request                                                            | Response (`200`)                                                                                                                |
| ------------------------------------------ | --------- | ------------------------------------------------------------------ | ------------------------------------------------------------------------------------------------------------------------------- |
| `POST /api/v1/agents/preflight/checkin`    | installer | `{macs, serial}`                                                   | `{appointed, clusterId, hostname, serverTimeUTC, bundle, snapshotUrl, isMaster, optOutRepair, simulateAirgap, osDisk, inspect}` |
| `POST /api/v1/agents/preflight/report`     | installer | `{clusterId, hostname, carrierOk, clockSkewSec, matrix[], passed}` | `{message, rekickSeq, stop}`; `stop: true` = the node's run was cancelled or failed, do not restore                             |
| `POST /api/v1/agents/preflight/greenlight` | installer | `{clusterId, hostname}`                                            | `{clear}`                                                                                                                       |
| `POST /api/v1/agents/restore-done`         | installer | `{macs, serial}`                                                   | `{ok, proceed}`                                                                                                                 |
| `GET /api/v1/agents/binary`                | installer |                                                                    | The agent binary the driver ships (`application/octet-stream`).                                                                 |
| `GET /api/v1/agents/binary.sha256`         | installer |                                                                    | Its SHA-256, hex, plain text.                                                                                                   |
| `POST /api/v1/agents/apply-started`        | OS        | `{macs, serial}`                                                   | `{ok, proceed, isMaster, optOutRepair}`                                                                                         |
| `POST /api/v1/agents/wait-master`          | OS        | `{macs, serial}`                                                   | `{ok}`                                                                                                                          |
| `POST /api/v1/agents/checkin`              | OS        | `{macs, serial}`                                                   | `{appointed, hold, clusterId, hostname, snapshotUrl, serverTimeUTC, preflight: {gateway, dns[], server, peers[]}}`              |
| `POST /api/v1/agents/report`               | OS        | `{clusterId, hostname, state, message, preflight[]}`               | `{message}`                                                                                                                     |
| `POST /api/v1/agents/applied`              | OS        | `{clusterId, hostname, isMaster, macs, serial}`                    | `{ok}`                                                                                                                          |
| `POST /api/v1/agents/apply-failed`         | OS        | `{clusterId, hostname, message, macs, serial}`                     | `{ok}`                                                                                                                          |
| `POST /api/v1/agents/ready`                | OS        | `{clusterId, hostname, ok, message}`                               | `{ok}`                                                                                                                          |

- A node that matches no assigned machine, or whose cluster has no running deploy, gets `200` with `appointed: false` (check-ins) or `ok: false` (`restore-done`, `apply-started`, `wait-master`). It is never told to image itself outside a running deploy.
- `preflight/checkin` answers `inspect: true` for a machine in an inspect boot.
- `preflight/report`, `preflight/greenlight` and `report` return `400` when `clusterId` or `hostname` is missing. Invalid JSON is `400` on every route.
- `report` sets the node's `state` as given.
- `applied` and `apply-failed` prefer the MAC or serial match over the `clusterId` and `hostname` in the body.
- `binary` and `binary.sha256` return `404` when the driver has no agent binary beside it (or at `--agent-bin`).

## Enterprise modules

Installs and uninstalls the enterprise modules on a deployed cluster over SSH. `module` is `appfw`, `cmp` or `advisor`. The install document and its `params` use Go field names (`ClusterID`, `Params.Project`), not camelCase.

| Route                                                                | Result                                                                                                           |
| -------------------------------------------------------------------- | ---------------------------------------------------------------------------------------------------------------- |
| `GET /api/v1/enterprise/artifacts`                                   | `200 {"AppFW": [], "CMP": [], "Advisor": []}`: file names found under the images folder.                         |
| `GET /api/v1/enterprise/dir`                                         | `200 {imageDir, mounted, appfwCount, cmpCount, advisorCount}`.                                                   |
| `PUT /api/v1/enterprise/dir`                                         | Body `{"imageDir": "/abs/path"}`. `200` with the same document; `400` when the path is empty or not a directory. |
| `GET /api/v1/enterprise/matrix`                                      | `200`, list of support manifests (`name`, `match`, `appfw`, `import`, `modules`, ...).                           |
| `GET /api/v1/enterprise/installs`                                    | `200`, list of all install records.                                                                              |
| `GET /api/v1/enterprise/step-stats`                                  | `200 {"stepDurations": {...}}`: past step durations, for progress estimates.                                     |
| `POST /api/v1/clusters/{id}/enterprise/cluster-info`                 | Query the cluster before an install.                                                                             |
| `POST /api/v1/clusters/{id}/enterprise/install`                      | Start an install.                                                                                                |
| `POST /api/v1/clusters/{id}/enterprise/uninstall`                    | Start an uninstall.                                                                                              |
| `GET /api/v1/clusters/{id}/enterprise/install?module=<m>`            | `200` with the install record; `404` when there is none.                                                         |
| `POST /api/v1/clusters/{id}/enterprise/install/step/next?module=<m>` | Manual mode: run the next step. `200` with the record; `409` when there is no record or it is not manual.        |
| `POST /api/v1/clusters/{id}/enterprise/install/cancel?module=<m>`    | `202 {"message": "cancelled"}`, also when nothing is running.                                                    |

The target is the cluster's virtual IP, or its first management IP. Send `vip` to target an address directly; `{id}` is then only the key the record is stored under. An empty `password` uses the cluster's default.

### `POST /api/v1/clusters/{id}/enterprise/cluster-info`

Body `{"password": "", "vip": "", "framework": ""}`, all optional. `200 {projects[], networks[], airgapSupported, suggestedLBIP, suggestedStorage, version, manifest, manifests[], manifestOSImage, suggestedAdvisorPool[], suggestedAdvisorLBIP}`. `404` unknown cluster (without `vip`), `400` when the cluster has no address to connect to, `502` when the cluster query fails.

### `POST /api/v1/clusters/{id}/enterprise/install`

```json
{
  "module": "cmp",
  "params": { "Project": "appfw", "AppFile": "cube-portal-x.pigz" },
  "manual": false,
  "simulateAirgap": false,
  "password": "",
  "manifest": "",
  "lab": false,
  "vip": "",
  "providerKey": ""
}
```

`params` fields: `Project`, `Framework`, `PublicNet`, `MgmtNet`, `LBIP`, `OSImage`, `ExtpackFile`, `FsImage`, `LBImage`, `AppFile`, `StorageBackend`, and for the Advisor `AdvisorFile`, `AdvisorLBIP`, `AdvisorPool`, `AdvisorBaseURL`, `AdvisorProviderURL`, `AdvisorProviderModel`, `AdvisorUpdates` (`Enabled`, `Storage`, `StorageClass`, `HostPath`, `QuotaGiB`). `Project` and `Framework` default to each other. `providerKey` is used for the run and never stored in the record. `lab` turns support-matrix refusals into warnings.

Checks that the first step (preflight) cannot make are not passed silently:

- An Advisor install is refused (`State: "error"`, the step's `Err` ends with `(tick Lab install to override)`) when its bundle signature cannot be checked: no manifest matches the cluster's version, or the matching manifest has no trust key. With `lab: true` it goes on.
- Every skipped check is added to the record's `Warnings` and printed in the preflight output with `⚠`: the Advisor signature under `lab`, `support matrix not checked: no support-matrix manifest matches this cluster's version (...)` for CubeCMP, and `integrity of <file> not checked: no
<file>.md5 beside it` for each staged file without an `.md5`. A file with
  an `.md5` that does not match still fails the install.

| Status | When                                                                                                                                                                                                                                                                                                                 |
| ------ | -------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `202`  | Started; the body is the install record.                                                                                                                                                                                                                                                                             |
| `400`  | Invalid JSON; unknown `module`; a required parameter is missing (`Project`; `OSImage` for `appfw`; `AppFile` for `cmp`; `AdvisorFile` and `AdvisorLBIP` for `advisor`); `AdvisorUpdates` is invalid; unknown `manifest`; the support matrix refuses the module or file; or the cluster has no address to connect to. |
| `404`  | Unknown cluster (without `vip`).                                                                                                                                                                                                                                                                                     |
| `409`  | The run could not start: an install or uninstall is already running for this cluster and module, the SSH connection to the cluster failed, or the record could not be saved.                                                                                                                                         |
| `500`  | The provider key could not be staged.                                                                                                                                                                                                                                                                                |

The install record:

```json
{
  "ClusterID": "aabbccddee01",
  "Module": "cmp",
  "Op": "install",
  "Host": "10.0.0.100",
  "StartedAt": "...",
  "Manual": false,
  "ManualStep": 0,
  "SimulateAirgap": false,
  "Params": { "Project": "appfw" },
  "Steps": [
    {
      "Name": "...",
      "Title": "...",
      "State": "done",
      "Output": "...",
      "Err": "",
      "StartedAt": "...",
      "FinishedAt": "..."
    }
  ],
  "Current": 0,
  "State": "running",
  "Portal": "",
  "Warnings": [
    "integrity of cube-portal-x.pigz not checked: no cube-portal-x.pigz.md5 beside it"
  ],
  "Manifest": "v3.2.0",
  "Lab": false
}
```

`State` is `running`, `done`, `error` or `cancelled`. A step `State` is `pending`, `active`, `done`, `error` or `skipped`.

### `POST /api/v1/clusters/{id}/enterprise/uninstall`

Body `{"module": "...", "params": {...}, "manual": false, "password": "", "vip": ""}`. `params.Project` defaults to `appfw`. Same status codes as an install, without the required-parameter and manifest checks. The record has `Op: "uninstall"`.

## Host file browser

Used by the UI to pick the enterprise images folder on the driver host.

| Route                           | Result                                                                                                                                                  |
| ------------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `GET /api/v1/fs/dirs?path=/abs` | `200 {path, parent, dirs[]}`; `path` defaults to `/`. `400` when the path is not absolute or cannot be read.                                            |
| `GET /api/v1/fs/devices`        | `200 {"devices": [{name, size, fstype, label, mountpoint, removable}]}`. `500` when `lsblk` fails.                                                      |
| `POST /api/v1/fs/mount`         | Body `{"device": "/dev/sdb1"}`. `200 {"mountpoint": "..."}`. `400` when the device is not a `/dev/` path or does not exist; `502` when the mount fails. |

## Node-side pull (pxeserver mode)

Not part of this API: with `--export-dir /var/ftpboot`, flat `<hostname>.snapshot` files are served by the pxeserver's lighttpd at `http://<pxeserver-ip>/<hostname>.snapshot`, which is what the CubeCOS CLI's `snapshot pull url <hostname>` fetches by default.
