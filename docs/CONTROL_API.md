# seenzus-gateway control API

Run `seenzus-gateway --help --json` to enumerate verbs, positional arguments, write permissions and the response schema. `seenzus-gateway up` starts the local daemon on demand. `seenzus-gateway daemon` runs it in the foreground. `seenzus-gateway down` stops the managed containers and exits the daemon. Choose a dedicated directory with `SEENZUS_GATEWAY_HOME`. The default is `seenzus-gateway` under the current user's OS configuration directory.

## HTTP and authorization

Send JSON objects to `POST /v1/<group>/<action>`. Top-level commands use `/v1/<action>`. Parameterless reads also accept GET. For example, `POST /v1/device/list` accepts `{"fields":"id,name,online","limit":20}`. Pass the bearer token in the Authorization header. Responses include `X-seenzus-gateway-Exit` and a JSON object containing `ok`, `data` and, on failure, `error.code`, `error.message` and `error.suggestion`. A configuration flow can return continuation data alongside an error.

| Exit | Meaning |
|---|---|
| 0 | Operation completed |
| 1 | Runtime error |
| 2 | Invalid input |
| 3 | Authorization, confirmation or a human step is needed |
| 4 | Gateway or dependency unavailable, or deadline exceeded |

The daemon creates independent administrator and read-only bearer credentials in `private/daemon.json`. Keep the data directory accessible only to its operator. Give read-only clients the `read_only` credential. `--read-only` additionally restricts each CLI invocation. To run a read-only control surface, use `seenzus-gateway daemon --read-only`. A non-loopback listener requires `SEENZUS_GATEWAY_TLS_CERT` and `SEENZUS_GATEWAY_TLS_KEY` pointing to an operator-provided certificate and key. Remote CLI targets require HTTPS. Target addresses and selection are saved in `targets.json`, with each bearer in a separate protected file. Target management and foreground daemon startup run locally.

### Optional browser listener

The [private HTTPS dashboard](LAN_LOGIN.md) runs alongside a loopback control listener. Check `data.dashboard` in local status. The configured IP and port determine the accepted Host and HTTPS origin. The listener excludes CLI bearer endpoints, token login, tickets and loopback bootstrap. Its JSON POST endpoints `/api/web/owner-state`, `/api/web/owner-setup` and `/api/web/owner-login` require a matching Origin and `X-seenzus-gateway-Web: 1`. A host-approved setup establishes the fixed local account. Both login and setup return a session proof. The browser must present that origin-specific proof alongside the instance cookie. Cookies alone cannot isolate ports on the same host.

With automatic LAN certificates, `data.dashboard.lan_ca_sha256` and `lan_leaf_sha256` are uppercase SHA-256 digests of the DER certificates. On a direct loopback control socket with no configured public or callback proxy, `lan_trust_url` points to `GET /lan-trust` and `lan_ca_url` to `GET /lan-trust/ca.crt`. These read-only resources require no login and issue no session. The download contains only the public root certificate. Compare it against the trusted host terminal before installation. Neither route is available on the LAN listener or for an externally supplied identity.

During the renewal window, `lan_renewal` reports `read_only` or `failed` if renewal is blocked but the current automatic certificate is still valid. Once invalid, `lan` reports `invalid_identity` and the addresses and fingerprints for that identity are omitted. With a configured proxy use the host-only command `seenzus-gateway lan-ca --read-only --json` to obtain the public certificate as `data.ca_der_base64` and its digest as `data.ca_sha256`. Match it to the running instance's `lan_ca_sha256` before installation. The command has no HTTP or MCP equivalent.

## Host-only lifecycle

For a new headless gateway, `owner-prepare <new-absolute-directory>` runs in the trusted installation computer's terminal before boot. Transfer the generated approval file offline to one new data root. The device starts a 24-hour window at first initialization. Neither preparation nor code issuance is exposed over the network.

The local CLI offers `owner-code` only in an interactive host terminal, without flags, redirection or JSON output. It issues one five-minute setup approval and refuses an already claimed installation. It is unavailable over HTTP, remote targets and MCP.

The installation commands below are also host-only. Preview changes with `--dry-run`. Use `--json` for the usual envelope and `--yes` to apply changes. Missing uninstall confirmation returns exit 3.

* `seenzus-gateway install` supports Windows `--mode auto|task|service` and `--no-hosts`, Linux systemd `--scope user|system` and macOS launchd user scope. `seenzus-gateway uninstall` takes the same selection. Only an explicit `--purge-data` requests deletion of installer-owned data.
* `seenzus-gateway agent install --client codex|claude|agy|cursor|all` installs the shared skill and the stdio `seenzus-gateway mcp serve` command. Add `--read-only` to restrict tool access. Run `seenzus-gateway agent uninstall` with the same client selection before binary removal. Existing configuration is backed up locally. Protect backups like the originals.
* NAS deployment (`deploy/compose.full.yml`) is deferred. Use `seenzus-gateway auth wait ID --json` to wait for user input or completion after browser handoff.

## CLI workflows

To install a community integration over HTTP, first send its domain and repository or catalog entry to `POST /v1/integration/install` with `dry_run=true`. Show the operator the returned `license_text`, `license_url`, restriction notice, `download_source`, `integrity` and `archive_sha256`. On confirmation, repeat the request with `yes=true`, `approved_commit`, `approved_license_sha256` and **`approved_archive_sha256`** copied from the preview's `commit`, `license_sha256` and `archive_sha256`. All three approvals are required, including during [offline recovery](COMMUNITY.md#待激活安装的离线恢复). A change requires a fresh preview. The CLI and managed authorization sessions perform this exchange automatically. See [community sources](COMMUNITY.md) for the trust model and restart behavior.

```sh
seenzus-gateway integration search mqtt --limit 8
seenzus-gateway integration list
seenzus-gateway service enable mosquitto
seenzus-gateway device list --integration mqtt --fields id,name,online
seenzus-gateway device get DEVICE_ID
seenzus-gateway device history ENTITY_ID
seenzus-gateway device call ENTITY_ID switch.turn_on --dry-run
seenzus-gateway backup create
seenzus-gateway backup list
seenzus-gateway backup restore BACKUP_ID --dry-run
seenzus-gateway target add workshop https://gateway.example --stdin
```

Supply one JSON object via `--stdin` or `--data-file`. For target creation it contains `token`. For manual connector binding, use `seenzus-gateway connector bind seenzus --manual --stdin` with `broker`, `bridge_id`, `topic_root`, `username` and `password`. Broker schemes are `mqtt`, `mqtts`, `ws` and `wss`. Choose an encrypted scheme for credentials crossing the local machine. The Go process connects directly to the selected broker. The engine uses its own MQTT integration for device discovery. Use `seenzus-gateway unbind --target local` on the gateway host. The shortcut rejects an omitted or remote target. The full `seenzus-gateway connector unbind` command retains its target selection. Legacy bindings also require interactive confirmation or explicit `--yes` before removal. For ordinary legacy HTTP unbinding include `yes: true` after confirmation.

Device IDs identify physical devices. Entity IDs select an individual measurement or actuator. Device calls resolve members of the synchronized pool and check the service before dispatch. The default seven-day history comes from the engine recorder. Cold starts and reconnects synchronize registries asynchronously. Wait for `seenzus-gateway status` to report `data.pool.ready=true` before requesting devices. [Integration flows and companion services](INTEGRATIONS.md)

## Signed gateway updates

Use `seenzus-gateway status --section update` or `POST /v1/gateway/status` with `{"section":"update"}` for a summary. The `all` section includes it too. MCP exposes a read-only summary through `seenzus_gateway_get_status` with either section. No MCP tool can start a download, change the update policy or replace a binary.

Update operations use the running gateway. The table lists JSON fields for `POST /v1/update/<action>`. Only `status` accepts a read-only credential or a parameterless GET. All other actions require administrator access, including previews. The CLI supports `--json` and `--target`. Supply booleans and numbers as JSON values over HTTP.

| CLI | Body fields | Behavior |
|---|---|---|
| `seenzus-gateway update status` | None | Inspect cached status without contacting a release server. |
| `seenzus-gateway update check` | Optional `download` | Check the configured channel. Use `--download` to stage a native release manually when automatic download is off. |
| `seenzus-gateway update apply` | `dry_run` or `yes`, optional `version`, `engine` | Preview with `--dry-run`. To install, bind the approval to the intended version with `--version X.Y.Z --yes`. Use `--engine --yes` for an explicit engine-only operation. |
| `seenzus-gateway update dismiss X.Y.Z` | `version` | Suppress the notice for that version. |
| `seenzus-gateway update config` | Any subset of `enabled`, `channel`, `auto_download`, `auto_apply`, `check_interval_minutes` | Select `stable` or `beta` and an interval of 15–10080 minutes. For example, `seenzus-gateway update config --auto-download true --auto-apply false` keeps installation manual. |
| `seenzus-gateway update rollback` | `dry_run` or `yes` | Preview or restore the retained binary and receipt from the most recent committed update. |

When `signing_key_configured` is false, the daemon rejects updates and reports `signing_key_unconfigured` unless another local error takes priority. Full status includes `current_version`, `channel`, `mode`, `state`, `latest_version`, `notes_url`, `notes_summary`, `checked_at`, `staged_sha256`, `dismissed_version`, `last_error` and `upgrade_hint` as applicable. Treat notes as untrusted display text. Only link to `https://github.com/neuron-future/seenzus-gateway-releases/releases` or its exact `/tag/vX.Y.Z` pages. The default stable manifest is `https://neuron-future.github.io/seenzus-gateway-releases/ota/stable/ota-manifest.json`. `available` indicates a newer release. Only `ready` confirms the native payload has been staged and verified. In `notify_only` mode display the deployment-specific `upgrade_hint` as text. Windows Task, Linux systemd and macOS launchd support one-click native OTA and automatic rollback. Windows Service and Docker/NAS only check the signed manifest. For Service, apply and rollback return `update_notify_only`. The Service hint preflights the new package and removes the old service without purging data before running `.\scripts\install.ps1 -Mode service` in administrator PowerShell from the verified release directory under Program Files. For containers use the original Compose project. A data path with an unsafe ancestor disables in-place updates and may report `unsafe_home`.

An accepted application may interrupt the connection. Poll `GET /api/v1/health` until `ready` is true and the expected version matches, then verify update status before reporting success. A `rolled_back` outcome means the previous gateway was restored. Investigate the failed version before attempting another upgrade. Update-source URLs and verification keys are outside this API.

## Backup and migration

Before stopping containers for a snapshot, the daemon records exactly which services are running. After an interrupted snapshot, restart `seenzus-gateway daemon` with the same data root. It restores that set, including a broker-only or fully stopped gateway, and removes unpublished archive fragments. The status field `runtime_recovery_pending` remains true until recovery finishes. An explicit `seenzus-gateway down` can supersede pending runtime recovery.

Before migrating a gateway, stop accepting new commands on the old gateway and create the final backup. An in-place restore keeps a separate local record of completed and pending device operations. A replacement host can recognize replays recorded up to its imported snapshot. Keep the old gateway offline after switching over.

For pairings with `unbind_supported: true`, `POST /v1/connector/unbind` removes the paired source from seenzus under the delegation granted at pairing. Confirm with `seenzus-gateway connector unbind --yes` or the dashboard. The App needs no second confirmation. An unconfirmed result (exit 4) leaves the binding saved. Check `unbind_state` for `unbind_revoking`, `unbind_offline` or `unbind_unverified`. The gateway checks progress after restart and reuses the original request key only if the service confirms it was never accepted. `insufficient_permission` (exit 3) stops automatic deletion attempts. Check the delegation and account permissions in seenzus.

Both normal and forced requests for these pairings require `bridge_id` and `binding_id` from authenticated loopback administrator status. The CLI and dashboard capture them before prompting. Each binding gets a random local `binding_id` (64 lowercase hex characters), distinct from the cloud generation. The first eligible status read saves one for an older binding. Read-only clients do not receive this ID. An authenticated administrator on a machine-wide installation can also read it over a same-port loopback tunnel when no public or callback origin is configured. This does not enable automatic login. A stale or mismatched confirmation returns `binding_changed` without changing the current binding.

An App removal, MQTT failure or restart triggers HTTPS verification against the original pairing endpoint. The gateway confirms the same generation, source detachment and credential revocation before clearing its binding. It saves a valid acknowledgement for later delivery and can pair again while delivery retries. If the terminal response omits both acknowledgement fields or supplies an expired pair, the gateway records completion without sending an acknowledgement. Partial or malformed fields and ordinary HTTP errors leave the binding in place.

If a preparation expires before the gateway learns the outcome, it can query the original pairing session using the original commit request. An authentication failure alone cannot discard the candidate. Restoring a backup involving a delegated binding or outstanding acknowledgements preserves the destination's current binding and acknowledgement queue. Pair the replacement host separately.

If seenzus is unreachable, preview `seenzus-gateway connector unbind --force --dry-run` and confirm with `seenzus-gateway connector unbind --force --yes`. The API accepts `force: true` alongside both IDs. The dashboard offers a separate local confirmation when `force_allowed` is true. This removes only local credentials (`local_only: true`). The gateway will not submit a delayed cloud deletion. A request already accepted by seenzus may finish independently. Check the source in the seenzus app and remove it manually if still present.

Legacy pairings retain broker cleanup. They accept optional preconditions and allow `{}` on the control API. The dashboard always sends both IDs. During explicit cleanup, MQTT 3.1.1 CONNACK 1 allows a retry with 3.1, and CONNACK 4 or 5 completes local retirement. Other failures return `cleanup_pending` (exit 4) and retry across restarts. Ordinary reconnect failures preserve the binding. Forcing local cleanup may leave retained catalog and presence records.

Create a snapshot while the daemon is running. The daemon quiesces its managed containers, archives durable data and restores the previous runtime state. `backup restore ID --dry-run` checks the archive. Use `--yes` to authorize replacement. Archives contain credentials in recoverable form and require the same access protections as the active gateway.

On a replacement machine, start `seenzus-gateway daemon` once under the destination account with an empty dedicated `SEENZUS_GATEWAY_HOME`. Transfer the archive and its `backups/.signing-key` into that initialized gateway's protected `backups/` directory through a trusted channel. Keep both readable only by the destination operator. List the imported snapshot, verify it with `backup restore ID --dry-run`, then restore it with `--yes`. An unprivileged Linux destination maps restored ownership to its local user and group. After a committed restore, the snapshot's desired engine state and enabled companion services determine which containers start. A rollback resumes the services that were running before restore.

Older archives do not identify the source operating system. When an authenticated archive records the engine directory, its dependency directory and the 2026.12.2 Python 3.14 cache directory with Windows-style 0777 permissions and owner 0:0, Linux restores the two parent directories as 0700 and skips that version's cache. The engine recreates the cache on startup. Plan for access to the configured package source if integrations need additional dependencies. This conversion does not change permissions on unrelated snapshot entries.

Before replacing Linux system data, restore checks the staged components and retained files against daemon startup rules. A writable Windows file such as `engine/configuration.yaml` recorded as 0666 can therefore block replacement even after the cache is discarded. A successful dry run confirms archive authentication only.

For an offline import, keep the original installation and archive intact. Restore a trusted copy under a separate unprivileged account in an isolated, network-disabled environment without access to production containers. Keep services stopped. If the snapshot requires services to resume, use an isolated test host for that step and stop them before copying data. Review each required configuration and credential file and recreate it with approved ownership and private permissions in a fresh root-only directory. Regenerate deployment templates, omit caches and installer markers, and follow the [Linux system import review](INSTALL.md) before activation. Do not recursively change permissions or bypass the startup check.

### Device control identity and temperature

seenzus-gateway reserves all addressed entity IDs together and holds that reservation through state readback. Immediately before dispatch it reads current state, device registrations, config entries, active reauthentication flows and finally the entity registry. The selected registry record ID, device ID and third-party config entry must still match the original selection. The live projection must still meet the public pool policy and represent a direct entity. Changes or missing registry identity cause rejection before the service request.

seenzus-gateway uses the unmodified HA Core REST service API. Its entity selector accepts an `entity_id` and has no precondition for an entity registry record ID. An external rename or reassignment between the final registry reply and Core resolving the service request therefore remains possible. The local reservation serializes seenzus-gateway callers. State readback confirms the observed result and cannot undo a service already executed by Core.

For light control, `color_temp` is measured in mireds. seenzus-gateway sends `color_temp_kelvin = round(1000000 / color_temp)` and confirms the Kelvin state attribute within 1 K. Specify one temperature unit per request.

### Device service permissions

AI, Chat, automation and manual callers share device ownership and write access checks. The gateway applies no extra rules based on names, device classes, sibling entities, keywords or initiator metadata. Use a read-only credential when control is unnecessary.

The device service table covers 21 domains. Gas valves use `valve` services such as `valve.open_valve` with `device_class=gas` on the entity. Gas sensors provide readings only. Both `valve.set_valve_position` (`position`) and `climate.set_humidity` (`humidity`) require whole percentages from 0 to 100. Preview and execution reject fractional values.

The local API accepts one unambiguous target. MQTT service commands accept up to 64 explicit IDs in one domain. Each explicit target must belong to an authorized device and a loaded source. Recognized group membership fields disqualify a target. Arbitrary service paths, nested selectors, dynamic scripts, command payloads and templates are unavailable.

`scene.turn_on` triggers a scene defined by the upstream engine or bridge. The gateway verifies the scene entity's registry identity, device, source and visibility. It does not expand or validate the bridge's internal scene members. A bridge such as Lutron Caséta can omit the member list entirely. The ID limit applies only to explicit scene IDs. A scene can affect devices outside the pool, and its activation timestamp cannot confirm each member's state.

The MCP control tool accepts `fan_speed` for `vacuum.set_fan_speed`, `operation_mode` for `water_heater.set_operation_mode` or alongside `temperature` for `water_heater.set_temperature`, and `away_mode` (boolean or `"on"`/`"off"`) for `water_heater.set_away_mode`. Authenticated device HTTP and MQTT service requests can supply `code` for lock and alarm services. MCP rejects `code` over both HTTP and stdio. Never send a PIN through chat or MCP. If the device requires one, use its trusted operator interface.

For example, `climate.set_temperature` accepts `{"temperature":17,"hvac_mode":"cool"}`. Device capabilities, operating limits and required codes are enforced by the engine or the device. A preview validates the service and parameters against the current pool without dispatching a request. See [device permissions](ARCHITECTURE.md#设备控制权限) and [connector commands](GATEWAY_INTEGRATIONS.md#本人操作标记).

### MCP and browser authorization

`seenzus-gateway mcp serve` uses newline-delimited JSON-RPC over stdio. The same tools are available at the daemon's authenticated `/mcp` endpoint. The dashboard offers `seenzus-gateway mcp config --client codex --target local` in both **Add via agent** and **MCP setup**. Run it on the gateway host to generate local stdio settings for configuration, device setup and control. Append `--read-only` for observation. See the [agent guide](../SKILL.md) for other clients. Backup restore is available to an operator in the CLI and dashboard.

| Access | MCP tools |
| --- | --- |
| Read status and discover integrations | `seenzus_gateway_get_status`, `seenzus_gateway_search_integrations` |
| Read devices and measurements | `seenzus_gateway_list_devices`, `seenzus_gateway_get_device`, `seenzus_gateway_get_device_history` |
| Control devices and configure services | `seenzus_gateway_control_device`, `seenzus_gateway_set_service` |
| Authorize integrations and configure seenzus | `seenzus_gateway_connect_integration`, `seenzus_gateway_configure_connector` |
| Remove an integration (operator only) | `seenzus_gateway_remove_integration` |

A personal `agent install` registers `mcp serve --target local` even when the active CLI target is remote. The readiness probe `seenzus-gateway doctor --require-ready` always selects local and rejects any other explicit target. Use ordinary `doctor --target NAME` for remote diagnostics.

Status reports `target_mode` as `local` or `remote` without exposing endpoint addresses or credentials. Local installation requires `local`. Stop if that field is absent or the target is unexpected. Named remote and environment-bound stdio connections are marked remote. Only an authenticated administrator on a verified direct loopback connection can configure via MCP. Forwarded requests, proxy configurations and non-loopback sources are read-only even with administrator credentials.

Start or resume setup with `seenzus_gateway_get_status` and `{"section":"all"}`. Verify the target, managed engine, ready pool and absence of recovery. Only `access_mode=configurable` permits configuration. Treat `read_only` or an absent or unknown value as read-only. Never infer permissions from tool discovery or test a write.

The `setup_state` field can be `not_ready`, `unknown`, `choose`, `resume`, `independent` or `bound`. Ask once about independent use or connecting seenzus only for `choose` with no prior intent. Record independent use with `seenzus_gateway_configure_connector` action `dismiss` and recheck `connector.setup_choice`. Read-only users can make this choice on the authenticated loopback dashboard and return to the chat. Explicit binding remains available. Action `unbind` hands off to that dashboard or the operator’s trusted terminal (`seenzus-gateway unbind --target local`, an alias for `connector unbind`). MCP does not perform removal.

If control times out or the result is unknown, inspect current state and timestamp before reporting. Never automatically resend. If an older gateway reports `manual_action_required`, relay its message and stop.

The first nine tools are available by default, subject to credential permissions. Removal requires the gateway operator's credential, `--allow-destructive` and explicit user confirmation for the selected account.

Open the dashboard with `seenzus-gateway ui --open`, or use `seenzus-gateway ui` to print its URL. For a personal installation with the default listener, opening the loopback address establishes an operator session after the browser posts to `/api/web/local-bootstrap`. This trusts users and processes on the gateway machine. Linux system units, Windows services and NAS installations disable this bootstrap. Run `seenzus-gateway ui` as the machine operator using the service data directory to issue a short-lived link. Keep the listener private. If you publish it through a reverse proxy, configure `SEENZUS_GATEWAY_PUBLIC_URL=https://gateway.example` so that even requests forwarded to loopback require credentials. Non-loopback listeners require TLS.

For remote access, the CLI uses the selected gateway operator credential to request a 90-second, single-use link. Open it privately. The browser removes the ticket from the URL fragment and exchanges it at `/api/web/ticket-login`. Use `seenzus-gateway ui --read-only` for a read-only session. A host-only HttpOnly cookie and a separate session proof authorize subsequent same-origin browser requests. The sign-in page also accepts a gateway credential under its advanced option. Signing out invalidates that session.

When `--open` needs a ticket, seenzus-gateway launches a short-lived local HTML file in the owner's restricted `SEENZUS_GATEWAY_HOME/browser-handoff/` directory. The system launcher receives a file path. The page replaces itself with the gateway URL, and a cleanup helper removes the file after 90 seconds. Gateway backups exclude this directory.

Installed accounts request their icons from `GET /api/web/icon/{domain}` using the browser session and proof. seenzus-gateway checks the component's local icon and logo, then its seven-day disk cache, then the official Home Assistant brands CDN. The gateway can serve stale cached images offline. The dashboard uses initials when no supported raster image is available.

Operators can issue and revoke named, optionally expiring Agent credentials in the access panel. Copy the token at issuance. The local runtime store retains its hash and scope outside the snapshot swap so restoring a backup cannot revive revoked credentials. The read-only scope allows the five read tools. The admin scope also allows the four write tools. Operator browser login uses the local gateway identity.

The connection tool returns `input_required` for a verified non-sensitive step or `action_required` with an expiring `auth_url` for a browser step. Only the initiating identity can poll or submit a conversation step. Submit `session_id`, `step_id`, `revision` and `data` to `POST /v1/auth/submit` with the operator CLI, or use `seenzus_gateway_connect_integration` with `operation: "submit"`. Display the translated labels to the user and submit the corresponding opaque option values. Use the exact step and revision returned by the gateway. Private credentials, consent and provider callbacks belong on the gateway page.

seenzus-gateway stores the host's initial locale as `language` in `config.json`. The standard engine includes Simplified Chinese and English. Existing gateways without this setting acquire a default at initialization. The gateway supplies the language at onboarding and synchronizes the engine's preferred language at startup. An individual connection can request `language` explicitly. For each field, seenzus-gateway uses the localized engine resources, falls back to English and finally supplies a readable label.

For the gateway-hosted `--out-of-band` seenzus flow, the administrator chooses the service in a claimed browser session. A phone can authorize the short pairing link on mobile data. Keep the initiating browser session open until the gateway confirms the binding.

### Pre-binding App discovery

The [dashboard](LAN_LOGIN.md) issues an authenticated `connector bind` Web command with `kind=seenzus`, `mode=lan`, `operation=discover`, `environment=cn` or `global` and `expected_invitation_id`. Pass an empty ID for an idle gateway or the current ID to replace that invitation. The trusted installer on loopback can approve before enrollment when local bootstrap is allowed. An enrolled gateway requires a local owner session. A pending setup, read-only session, agent credential or existing binding cannot open this window. The gateway checks authority and the durable binding again before storing a claim.

Cancelling or replacing an active discovery window requires the same installer or owner approval, including during App authorization. The configured `SEENZUS_GATEWAY_PAIR_LAN_IP` takes precedence. Otherwise a direct IPv4 management connection selects its local socket address. When the host has multiple eligible addresses and no preference, `discover` returns `status=select_interface` and `lan_addresses` without creating or replacing an invitation. Repeat the request with the selected `lan_ip` and the same `expected_invitation_id`. The gateway rechecks both.

Only this action publishes `_seenzus-gw._tcp.local.` on the selected private IPv4 interface. SRV points at the actual TLS claim port. Both the instance and the host label rotate with the invitation. TXT contains exactly `v=1` and `rid=<random window ID>`. A browse result conveys no authority or binding status. The response reports `advertising=false` when multicast setup fails or the advertiser exits during the window. The pinned invitation still works by IP if TCP is reachable.

The gateway emits `seenzus://pair?mode=lan&code=…` for this window. The base64url JSON extends the LAN invitation below with `rid` and `environment`. Match the selected record against the private invitation. Connect to the invitation address over TLS 1.3 and verify the SHA-256 digest of the DER leaf certificate against `cert_sha256` before sending any data. Never use DNS to obtain a token, pin or replacement endpoint. Support for this link and UI requires a compatible mobile build.

For a ticket with `rid`, submit `POST /api/pair/claim` as JSON with exactly `claim_token`, `rid`, `environment` from the private ticket and a fresh `request_id` (32 random bytes encoded as 64 lowercase hex characters). Do not submit MQTT credentials. The first valid request stops discovery and reserves a single Device Flow session on the selected production service. The response contains only `authorization_url` and `expires_at`. Open that service's pairing page, sign in and confirm the gateway and destination space. Only the verified cloud exchange and deferred commit establish the binding. Keep the link, code and response private.

The invitation expires after five minutes at most. Cancellation, replacement, expiry, shutdown and binding stop advertising. For a lost response, resend identical fields including the same request ID to receive the original result during authorization and up to 60 seconds after preparation within the original deadline while that binding remains current. Other submissions fail. The receipt cannot change a binding and is lost on restart. Ordinary LAN and relay invitations and X2 provisioning with `claimHash` do not opt into discovery.

### Pair a seenzus client

The dashboard offers the cn and global production services. Run `seenzus-gateway connector bind seenzus --mode relay --environment cn`. These dashboard presets control what the UI displays. The authenticated operator API retains its existing custom-origin support. To use a private pairing service from a trusted CLI, specify `--environment custom --api-base <URL>`. A trusted local CLI can set `SEENZUS_GATEWAY_CUSTOM_ENVIRONMENT=my-lab` for that command to label the local binding. The default is `custom`. Use 1–32 lowercase ASCII letters, digits or hyphens. Production labels are reserved for their matching origins. Use the local loopback listener without a configured proxy or machine gateway. Remote, browser and MCP callers cannot set this override. Keep the invitation private. It expires at the earlier of the cloud deadline and ten minutes. For explicit LAN pairing use `seenzus-gateway connector bind seenzus --mode lan`.

The API base must have an ASCII hostname. Use the canonical ASCII Punycode form for internationalized domain names.

Device and callback flows first send the local label when creating a session. Only a named custom origin returning HTTP 400 with `pairing_origin_mismatch` triggers one retry at the same endpoint with the same state and `environment=custom`. The retry must confirm `protocolVersion=2` and `environment=custom`. Every V2 session response, callback and pasted link must match the label sent on the successful attempt. Only a legacy callback flow that succeeds on the first attempt may omit the environment or return a null environment in the session response. Status, the saved binding and trust checks keep the original local label. The `cn` and `global` origins never retry with `custom`, including when the URL specifies port `443` explicitly.

On LAN, the app decodes the base64url JSON in `<scheme>://pair?mode=lan&code=…`. It connects to the invitation's HTTPS address using TLS 1.3 and verifies that the SHA-256 digest of the peer's DER leaf certificate exactly matches `cert_sha256` **before sending credentials**. Use the advertised port. It serves only `POST /api/pair/claim`. The app sends one JSON object containing `claim_token`, `environment`, `source` (id, name, type) and `mqtt` (scheme, host, port, bridgeId, username, password, optional topicRoot and path). Non-loopback brokers with credentials require encrypted transport. A valid claim consumes the invitation and closes its listener. To select a particular interface, set `SEENZUS_GATEWAY_PAIR_LAN_IP` to its private IPv4 or Tailscale address before starting the daemon.

An operator-issued LAN invitation can complete the binding on receipt. With an MCP-issued LAN invitation, inspect the proposed broker, bridge and topic in the dashboard or from a separate operator terminal.

```sh
seenzus-gateway connector bind seenzus --mode lan --operation inspect
seenzus-gateway connector bind seenzus --mode lan --operation approve --approval-id <id>
```

Use `reject` to discard the proposal. The approval ID identifies that specific candidate. The scanner sends MQTT credentials directly to seenzus-gateway. An Agent may initiate a relay invitation for a trusted preset. MCP never contacts a supplied custom address. Revoking the initiating Agent's access prevents pending invitations from establishing a binding.

Relay pairing uses Device Flow. Open the QR link on a phone or in a browser. seenzus-gateway polls the same service, validates the single-use authorization and prepares a private candidate. Sync starts only after the server confirms the commit. During an outage, `pending_commit` remains true until confirmation, rejection or expiry. Direct relay commits survive restarts. A claimed browser authorization (`--out-of-band`) requires its original session to stay active. If authorization expires or the result is lost, generate a fresh invitation. Only select `--callback-scope local` or `--callback-scope lan` when explicitly using the legacy callback flow.

### Suggesting seenzus

Connecting seenzus is optional. If the pool was empty before setup, the first session result that reports a new device adds a one-time `suggestion` with a `message` and `links` to its session result. `seenzus-gateway connector status` reports `suggest: false` once the gateway is bound or the user has declined. Record a refusal with `seenzus-gateway connector dismiss`, or with `seenzus_gateway_configure_connector` and `action: "dismiss"`. Local control does not depend on it.

### Deferred integrations

A release can hold back integrations. Search leaves them out. A query that names one returns the error code `integration_unavailable`, or `warnings` (MCP `note`) next to the remaining matches. Connecting or installing one returns the same code with HTTP 400 and CLI exit code 2. Existing entries still list, control, reauthorize and remove as before. The legacy `offer_deferred_integrations` setting cannot enable new connections. Setting it to true also disables the scoped Xiaomi Home trial. No API, browser, MCP or remote call can change this setting, and restoring a backup keeps the current value. See `internal/availability` for the list.

The standard build offers `xiaomi_home` independently of `xiaomi_miio`, which remains deferred. For Xiaomi Home, a fresh preview retrieves only the pinned license from GitHub. The preview reports the expected catalog digest and source. The managed gateway fetches the archive after explicit approval, verifies it and checks the installed tree against its approval receipt on each new connection. The separate trial build still requires its installation-specific opt-in.

### Login with a callback

The login card lets the user select a region and review the pinned installation license on first install. Once accepted, seenzus-gateway supplies the validated language, redirect and network defaults. After login, the initiating Agent receives household choices with their device counts. The browser can close as soon as the handoff appears.

The callback receiver is temporary. It checks the exact hostname, port, path, state and single-use request before forwarding to the local engine. The callback bind variable defined in `internal/adapter` accepts `loopback` for an existing loopback mapping or an isolated local test. That setting binds 127.0.0.1:8123 and does not advertise a name. In automatic mode, a verified local name and a free listener are needed. A proxy's synthetic 198.18.0.0/15 address alone cannot establish ownership. When automatic delivery is unavailable, paste the new page's address into the original gateway page. Keep that address out of chat and logs.

On a standard Windows installation, automatic delivery requires the callback name to resolve to this machine through a verified local assignment. A locally assigned hostname can use Bonjour on Windows or macOS, or Avahi on Linux. On a Windows PC without an existing assignment, use the paste field on the original login page.

The pairing `<scheme>` is the fixed v2 ASCII identifier (hex 6d 6f 74 65) defined by `v2Namespace` in `internal/connector/seenzus/gateway.go`.

### Custom gateway management

#### Linux system installations

For a gateway rooted at `/var/lib/seenzus-gateway`, a system administrator can name an exact HTTPS origin for **new relay pairings**. The feature is off by default. Create `/etc/seenzus-gateway-origins.conf` as a root-owned regular file with mode `0600` and one hard link. For example, in a root shell, on first installation only:

```sh
(umask 077 && set -C && printf '%s\n' 'https://relay.example.test my-lab' > /etc/seenzus-gateway-origins.conf)
```

Use one whitespace-separated origin and label per line. Blank lines are allowed. The origin covers **every path** on that service, so use a dedicated hostname you control. Use an ASCII DNS name, IPv4 or bracketed IPv6, with an optional decimal port (1–65535, no leading zeros). Host case and the default HTTPS port 443 are normalized. Omit paths, trailing slashes, user information, queries, fragments and wildcards. Production origins and the labels `cn`, `global` and `custom` are reserved. Labels must match `^[a-z0-9-]{1,32}$`. A malformed line, duplicate origin, file over 16 KiB, symlink, unsafe ownership or permissions disables the entire map. The daemon also requires a root-owned `/etc` without group or other write access.

The daemon trusts its process root and mount namespace. In that namespace, `/`, `/etc` and the file must share one mount. Separate mounts and bind mounts, including read-only mounts of the same filesystem, disable mapping. Both lookups require Linux `openat2` with `RESOLVE_BENEATH | RESOLVE_NO_SYMLINKS | RESOLVE_NO_XDEV`. If the kernel or sandbox denies that operation, mapping stays off. Check the service's mount layout before deployment.

To enable management, the administrator must separately approve the label. On a managed Linux installation, create `/etc/seenzus-gateway-trusted-environments.conf` with the same ownership, permissions, link, size and mount constraints as the origin file. The daemon reads it directly. **Do not edit the managed unit or add a systemd drop-in.** The installer rejects unit overrides. For first creation only, in a root shell:

```sh
(umask 077 && set -C && printf '%s\n' 'my-lab' > /etc/seenzus-gateway-trusted-environments.conf)
```

Use one comma-separated line of distinct custom labels, with no spaces, comments or variable assignment. A single final LF is optional. Empty files disable custom trust. An invalid entry, duplicate, reserved label, unsafe file or failed path check disables all custom trust, even if the process environment would allow a label. When the file and `SEENZUS_GATEWAY_TRUSTED_CUSTOM_ENVIRONMENTS` are both configured, a label must pass both lists. A verified absent file preserves the environment-only policy. Personal installations and Windows ignore the file.

Restart `seenzus-gateway.service` after policy changes. For an existing installation the unit and receipt format are unchanged. To replace a different binary with the installer, back up the data, uninstall the previous version without `--purge-data`, then install the new version. If a prior override exists, have the administrator review and migrate it first, remove that override and reload systemd. Installation and removal leave administrator policy files in place. Check them before reinstalling.

In a private administrator terminal, omit any caller override:

```sh
env -u SEENZUS_GATEWAY_CUSTOM_ENVIRONMENT SEENZUS_GATEWAY_HOME=/var/lib/seenzus-gateway \
  seenzus-gateway connector bind seenzus --target local --mode relay --operation start \
  --environment custom --api-base https://relay.example.test/api/seenzus
```

Check that the invitation reports `my-lab` before authorizing it. An unmatched origin stays generic. The daemon rejects caller-supplied labels and refuses HTTP redirects during pairing. Both Device Flow and legacy callback invitations must match the mapped origin using the same HTTPS normalization, including equivalent IPv6 addresses and explicit or omitted port 443. Manual MQTT and LAN claims cannot use this map.

For labels present in the active map, only a committed `web_pair` with a trusted label and a live MQTT over TLS or WSS session advertises `integration_pairing`. Offline presence and MQTT wills omit all three integration pairing flags for these labels. Unmapped labels retain the previous offline behavior, including existing trusted bindings on Windows and installations with no usable policy.

The local label survives restarts. Changing the map does not rename or revoke existing bindings. To withdraw management trust, remove the label from all configured trust lists and restart the service. Keep an empty trust file to deny all custom labels if a process variable might still grant trust. To change an existing binding's label, use normal unbind and pair again after verifying the new policy.

#### Trust list

Pairing a relay does not grant V2 management rights. The generic `custom` label is always isolated. For managed Linux installations use the file above. For other installations set `SEENZUS_GATEWAY_TRUSTED_CUSTOM_ENVIRONMENTS=my-lab` in the local daemon process environment and restart it. Each comma-separated label must match `^[a-z0-9-]{1,32}$`. Empty lists, malformed entries and the catch-all label disable custom trust. Only approve labels whose relay and broker you control. Trust applies to every binding with that label. MCP, browser and remote callers cannot change this list. Unlisted labels omit `integration_pairing` and receive HTTP 403 for management and LAN grants. All TLS, binding and session checks still apply.
