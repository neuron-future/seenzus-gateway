# Offline appliance core

This library has no block-device opener, USB transport, signer, or production
board entries. Run `python -B scripts/test_appliance.py` with Python 3.11+ and
cryptography. The tests create ordinary files and ephemeral signing fixtures.

## Host contracts

1. Call `payload.lock` with independently observed hardware and an operator-owned
   allowlist. The boot evidence digest identifies the approved inventory of
   firmware, loader, tool, offsets, electrical setup and protected regions.
   Never obtain policy, keys or device identity from the candidate image.
2. `payload.assemble` constructs the exact domain-separated signing bytes from a
   stable raw file and Seed. The root GUID comes from the boot configuration
   in GPT byte order. Supply a matching single-platform kit inventory as emitted
   by build_panther_x2.py. The signed mapping binds the OCI manifest, Docker
   archive, config, ordered uncompressed layer hashes and inventory.
3. `payload.verify` reconstructs those bytes and verifies the detached signature
   against an independently supplied Ed25519 key. The trusted release_check
   adapter must verify the base and release proof digests, same-version binary,
   approved OTA pin and actual embedded key, engine mapping and extraction of
   these exact inputs from the immutable image. Step 1 tests use a synthetic
   trust adapter. Do not enable production until the real adapter is reviewed.
4. `flash.flash_plan` takes read-only private regular-file snapshots, the
   independently pinned device/session and its full backup hash. Keep these
   snapshots immutable. Only conventional UEFI GPT 1.0 with 128-byte entries,
   adjacent aligned arrays (16 KiB to 1 MiB), 512 or 4096 byte sectors, and
   255/63 PMBR CHS translation is accepted. Unknown tail data dependencies,
   vendor layouts or missing backups require separate review. See
   [UEFI §5](https://uefi.org/specs/UEFI/2.10/05_GUID_Partition_Table_Format.html).
5. Review `plan.receipt()` and obtain separate approval before any transfer.
   All ranges are byte offsets and lengths. Keep one Attestor and a private,
   durable SQLite ledger per operator station. Use fresh independent snapshots
   for before, raw and final. Only a committed before permits the external
   executor to write the raw span. Only a successful raw comparison permits
   plan.patches in listed order. Flush and reopen through a verified read-only
   channel before each comparison. Re-enumerate and compare the exact device
   before each transfer. Stop on any failure. The ledger consumes the asset
   even on process death. There is no automatic retry or reset. A new operation
   requires supervised reconciliation. Backup retention and disposal of old
   user bytes outside approved intervals are separate operations.

## seenzus-firstboot

Call `firstboot.firstboot(host, verified, plan.final, journal)`. BootJournal
uses two distinct SQLite databases on private persistent storage available
before root mount. The mutex spans growth through readiness. The separate
completion field is a historical receipt. Check live health again on restart.

The platform host supplies independently parsed GPT, ext4 block size/count,
exclusive pre-mount growth and reread, trusted seed verification, offline
network isolation, machine-id persistence, unique hostname and missing host
keys with SSH disabled. It reports configured loopback before installation,
then actual listener and managed engine health via verify-panther-x2.sh and
doctor. Report uv lock metadata via no-follow stat of the protected path.
Space reports group incremental simultaneous peaks by actual filesystem ID,
including temporary layers, stage and runtime. The seed already occupies disk.

PantherKit supplies only the offline image and installation methods. Inject
a checked argv executor with a fixed local Docker context, no ambient proxy,
no network and an immutable /opt/seenzus. The host must reject partial or
unowned installations and report a binary digest only for a verified installed
service. The root-only disk stage is /var/lib/seenzus-firstboot/stage.
Pairing remains an attended local operation after readiness. No LAN listener
or invitation is created by this library. OS assembly, platform host, actual
signing, tool qualification and hardware recovery are separate steps.
