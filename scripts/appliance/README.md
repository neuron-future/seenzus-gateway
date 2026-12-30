# Offline appliance core

The planning library has no USB transport, signer or production board entries.
Only the Linux initrd adapter opens a root disk for growth.
Run `python -B scripts/test_appliance.py` with Python 3.11+ and
cryptography. The tests create ordinary files and ephemeral signing fixtures.

## Host contracts

1. Call `payload.lock` with independently observed hardware and an operator-owned
   allowlist. The boot evidence digest identifies the approved inventory of
   firmware, loader, tool, offsets, electrical setup and protected regions.
   Never obtain policy, keys or device identity from the candidate image.
2. `payload.assemble` constructs the exact domain-separated signing bytes from a
   stable raw file and Seed. The root GUID comes from the boot configuration
   in GPT byte order. Supply the signed release index reference, both-platform
   inventory, selected manifest and exact archive described below. Local
   tag-only archives require explicit fixture mode on a nonproduction board.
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

## Offline release input

Keep the exact dual-platform OCI index blob produced by engine_oci.py, both
manifests, configs and compressed layers. Pack only those reachable blobs,
oci-layout and index.json as regular files in an uncompressed engine.oci.tar.
Generate index.json with `oci.wrapper(release_pin, index_size)`. This outer
descriptor adds a unique GHCR staging tag without rewriting the signed index.
Bind the whole tar hash into the signed image. A Docker save of a local tag
loses this contract. Supply the signed inventory headed by the same index
digest. Verify both platform graphs and the native ordered DiffIDs before load.

Use a qualified Docker containerd image store. Its inspect ID must equal
the original index digest and its native platform must match the signed
config and layers. See [Moby image inspection](https://github.com/moby/moby/blob/master/daemon/containerd/image_inspect.go).
The adapter checks the staging tag and the actual digest reference, creates
the built-in tag from that reference, and checks it again. The installer
rechecks both references before setting SEENZUS_GATEWAY_INSTALL_ENGINE.
Missing RepoDigests, flattened archives or incompatible engines fail closed.
The binary independently enforces its embedded ReleaseEngine.

Before qualifying a host, start with an empty isolated ARM64 data root and
deny daemon egress throughout load, install and cold restart. Run the real
signed binary and ensure init and engine resolve the same pin with pull_policy
never. Repeat with missing image, changed local tag, wrong digest and wrong
architecture. Capture daemon events and require zero pulls. The local
Compose client regression uses a fake Docker HTTP endpoint only.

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
Space reports group incremental simultaneous peaks by actual filesystem ID.
Both space("import") and space("install") must freshly report docker,
containerd/snapshotter, stage and runtime, including on resume. Installation
still needs container and snapshot storage after tag verification. Report
only remaining incremental bytes and inodes for each phase. The library adds
one 3 GiB reserve per filesystem.

PantherKit supplies only the offline image and installation methods. Inject
a checked argv executor with a fixed local Docker context, no ambient proxy,
no network and an immutable /opt/seenzus. The host must reject partial or
unowned installations and report a binary digest only for a verified installed
service. The root-only disk stage is /var/lib/seenzus-firstboot/stage.
Pairing remains an attended local operation after readiness. No LAN listener
or invitation is created by this library. OS assembly, actual signing, tool
qualification and hardware recovery are separate steps.

## Linux image integration

These files are for an isolated appliance OS only. Never install the generator
on the build host. The production allowlist is empty. The Step 3 fixture lacks
the boot chain, initrd and trusted provisioning profile and cannot boot this path.

1. After external release verification, use `linux.encode_profile(verified,
   installer_sha256, unit_sha256)` with the Verified result, the exact kit
   installer hash and the expected system-scope gateway unit hash. Provision
   the resulting bytes and their lowercase SHA-256 separately from the raw
   disk in an authenticated initrd as /etc/seenzus-firstboot/verified.json
   and profile.sha256. The digest checks transport integrity. Trust depends
   on authenticating the initrd and the pre-flash verification, including
   board, boot chain, binary pins, partition layout and OCI inventory.
   Keep /run across switch-root. Boot with a single root=PARTUUID= argument
   using the lowercase canonical UUID. The flashing tool must have already
   relocated both GPT copies and verified readback before first power-on.
2. Both roots need Python 3.11+, scripts/appliance and engine_packages.py
   under /usr/lib/seenzus-firstboot and deploy/appliance/seenzus-firstboot
   as /usr/sbin/seenzus-firstboot (0755). Include blkid, blockdev,
   udevadm, dumpe2fs, e2fsck and resize2fs in initrd. Install and enable
   seenzus-grow.service **only in initrd** as required by sysroot.mount.
   Enable both RequiredBy links. The generated systemd-fsck-root.service
   waits for growth, including its pre-resize e2fsck. Status 1 permits
   resizing, reboot-required or other error bits stop the job. Exclude
   other growroot hooks and x-systemd.growfs from the initrd and root
   configuration. Verify the generated dependency graph before qualification.
   Check both GPTs and filesystem size every boot. Only the approved
   final partition can grow. A damaged GPT, busy device or failed readback
   requires supervised recovery. Never resume a raw flash automatically.
3. In the installed root enable seenzus-firstboot.service and install
   seenzus-pending (0755) in /usr/lib/systemd/system-generators. On a pending
   boot its transient masks keep the daemon, socket and gateway from racing
   identity creation. The adapter releases them with daemon-reload before
   starting Docker. During finalization /run/seenzus-finalizing releases
   the remaining network-online.target mask on daemon-reload. A failed
   reload leaves the durable completion file absent and can be retried.
   The system must keep physical links down and network managers disabled
   throughout initialization. The service IP filter only covers its own
   processes. Do not rely on it to isolate a separate Docker daemon.
4. Use the standard Docker socket, external containerd with default config
   and overlayfs snapshotter, no proxy, extra daemon arguments, remote
   contexts or custom snapshotter paths. Put Docker, containerd, runtime
   and staging on persistent filesystems with their mount units available.
   The v1 storage budget assumes the qualified 2026.12.2 archive. Requalify
   the incremental space estimates before changing engines. Include procps
   for the vendor Docker unit's /bin/kill reload command. Include ctr.
   Before both capacity checks, Docker must report the standard external
   endpoint. Verify its root peer, executable, argv, open metadata database,
   plugin exports and volume identities. Only the stock layout is supported,
   with no containerd config overrides except disabled_plugins = ["cri"].
   Configure log
   limits and daemon defaults in the image. The firstboot installation skips
   Panther host tuning. On amd64 it calls the verified native installer
   directly with the pinned engine.
5. Ship an empty machine-id, no host keys, ssh.service, ssh.socket and
   sshd.service masked, ssh-keygen and hostname installed. Keep the kit at
   /opt/seenzus with engine.oci.tar, platform.json, engine-debian-packages.tsv,
   seenzus-gateway and deploy/panther-x2/install-panther-x2.sh. Ship no
   gateway state, Docker images, ledger or completion file. The ledger lives
   in /var/lib/seenzus-firstboot. A committed completion can reconstruct
   /etc/seenzus-firstboot/complete after interruption. Subsequent activations
   skip installation. Use the separate gateway doctor for live status.

## Panther X2 preflight only

The observed targets share the Linux compatible list panther,x2, rockchip,rk3566.
TF is SD at fe2b0000.mmc (122138624 sectors), eMMC is MMC at fe310000.mmc
(61071360 sectors), each 512 bytes per sector. Both report removable=0.
Other capacities require their own review. U-Boot numbering differs from Linux.
A TF root was observed with U-Boot 2023.10 matching the eMMC version while
the card contains 2017.09. Neither independent boot path has been proven.

Use separate root PARTUUIDs, initrds and proofs per medium. Probe with blkid
only on the intended controller. The trusted initrd must enumerate all boot
media before growth and keep them stable through sysroot.mount. Require a
settled udev ID_PART_ENTRY_UUID for every partition, a globally unique root
and a matching /dev/disk/by-partuuid link. Missing or conflicting evidence
stops growth or handoff. Qualification requires
both a production Board and a reviewed PantherApproval for the same board
and exact geometry. Pin distinct inventory, independent cold boot and
MaskROM restore evidence digests only after hardware review. Both registries
are empty. A matching read-only observation cannot authorize an install.

## Noncommercial Xiaomi Home staging

Run scripts/build_panther_x2.py with --xiaomi-home-trial, --trial-input DIR
and --engine-ref REF. Only use previously verified offline inputs. Do not
use --skip-engine-export. Both modes require the ARM64 platform.json,
engine-debian-packages.tsv and a new output directory under output/m4.

* Kit: provide the Panther ARM64 engine tar.gz, single-platform inventory
  and config digest (sha256:...) as REF. Leave OTA_PUBLIC_KEY_HEX unset.
  Transfer only the complete five-file panther-x2-internal-only directory.
* Image inputs: also pass --appliance. Provide engine.oci.tar, dual-platform
  inventory, exact GHCR index reference as REF and the approved public
  OTA_PUBLIC_KEY_HEX. panther-x2-internal-appliance contains unsigned seed
  files only. It has no OS, boot chain or authenticated profile. Never
  submit a trial binary to the production signing path.

Neither command enables new connections by itself. Follow docs/X2_TRIAL.md.
Only after explicit noncommercial approval, on the dedicated fresh instance,
set SEENZUS_GATEWAY_XIAOMI_HOME_TRIAL to noncommercial:<install_id> at runtime.
Leave offer_deferred_integrations off. Never bake this value into an image.
The standard build offers Xiaomi Home after license approval. Both builds keep xiaomi_miio closed to new connections.
