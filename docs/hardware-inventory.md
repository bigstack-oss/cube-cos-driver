# Hardware inventory

The **Hardware** page (left nav) maintains a global pool of machines keyed by their BMC (IPMI/Redfish). This is the foundation for the zero-touch install [roadmap](roadmap.md): registered hardware is appointed to cluster nodes and driven over IPMI (see [deployment](deployment.md)).

## Adding and reading servers

| Action               | Behaviour                                                                                                                                                                                                     |
| -------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| **Add**              | Enter the BMC address, username and password. The driver contacts the BMC and reads the hardware facts (CPU, memory, NICs, disks, PCIe cards, serial), Redfish first with IPMI FRU fallback, before it saves. |
| **Fetch** (on a row) | Reads the facts again. It keeps the disk list of an earlier Inspect, because the BMC lists disks by its own names and the install disk is picked by device name.                                              |
| **Inspect selected** | Network-boots and **power-cycles** the server into the installer's inventory mode, which reads the disks by device name. Picking picking an [install disk](deployment.md#install-disk) needs that.            |
| **Import from file** | Stores the rows without contacting the BMCs, then reads each server's hardware in the background.                                                                                                             |

After an import, the **Status** column shows `Reading hardware…`, then `Ready`, or the reason the fetch failed.

A server can be assigned to a node only once it is `Ready`: without an inventory the driver could not recognise the server when its installer checks in. The assign dialog lists the servers that are not selectable, each with the reason.

## BMC password encryption

BMC passwords are **encrypted at rest** (AES-256-GCM). The key is resolved in this order:

1. `SNAPSHOT_SECRET_KEY` (env).
2. The file named by `--secret-key-file` (`SECRET_KEY_FILE`), by default `<data-dir>/.secret-key`.
3. If neither holds a key, a key file is auto-generated (0600).

API responses never return the password, only a `hasPassword` flag.

> **The UI has no authentication yet.** Run the driver on a trusted, isolated management network.

## Key backup and recovery

**Back the key up with the data directory.**

At start the driver tries the key on the stored passwords. If they cannot be decrypted:

- It logs one line that starts with `ERROR secret key`, naming the servers and the cause (key file missing, key file replaced, or `SNAPSHOT_SECRET_KEY` changed), and keeps running.
- The servers show `BMC password unreadable` in the Status column.
- Plan, deploy, fetch and inspect are refused for them; the answer is `re-enter the BMC password for server <label>`.

When the key file is missing and passwords are stored, the driver does not write a new one at start, so the original can be put back.

To recover, do one of these:

- Restore the original key and restart the driver.
- Edit each server and enter its BMC password again. The first password saved that way writes a new key file; the other servers stay unreadable until theirs is entered too.
