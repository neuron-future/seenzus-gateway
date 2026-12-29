# 从源码构建与验证

以下构建步骤需要源码检出目录。公开安装请看[安装与更新](INSTALL.md)。使用 `python -B scripts/release.py --installer-output output/m3/installers` 可在新目录生成四个 ZIP 和独立校验清单。未签名产物仅限测试。

面向想自己构建或参与开发的人。只想安装使用，请看 [安装与更新](INSTALL.md)。

## Build and start / 构建与启动

Dashboard regression tests use Go, Node.js 22.13+ with built-in `node:sqlite` and desktop Chromium with the profile certificate manager. Set `SEENZUS_GATEWAY_CHROMIUM` to the browser executable. Run `npm --prefix web ci`, `npm --prefix web run build` and `npm --prefix web test`. The LAN suite uses a temporary browser profile and a loopback proxy for three synthetic HTTPS origins. It leaves system trust unchanged. The profile database format is browser-version dependent. Chromium 151 has been tested.

Run from the repository root with Go 1.27 and Docker Compose. On Windows, build with `-o seenzus-gateway.exe` and invoke `.\seenzus-gateway.exe`. Choose an empty data directory for the first start.

```sh
docker build -f engine/Dockerfile -t seenzus-gateway-engine:2026.12.2 .
go build -o seenzus-gateway ./cmd/seenzus-gateway
export SEENZUS_GATEWAY_HOME="$PWD/output/gateway"
./seenzus-gateway up
./seenzus-gateway ui --open
./seenzus-gateway service enable mosquitto
./seenzus-gateway doctor --json
./seenzus-gateway device list --fields id,name,online
./seenzus-gateway down
```

首次启动自动创建管理员、签发引擎凭据并清理三个预装配置条目。默认回环端口为守护进程 9792、引擎 8123、本地 MQTT 1883。首次运行前可用 `SEENZUS_GATEWAY_LISTEN`、`SEENZUS_GATEWAY_PORT` 和 `SEENZUS_GATEWAY_MQTT_PORT` 分别指定。此后网关从数据目录读取端口和绑定。运行 `seenzus-gateway --help --json` 查看全部命令。[CLI 与 HTTP 接口](CONTROL_API.md)

The default image includes English and Simplified Chinese. To add Japanese at build time, pass `--build-arg SEENZUS_GATEWAY_LANGUAGES=en,zh-Hans,ja` and use a different local tag. Translations come from the same Core wheel. Set `UV_INDEX_URL` at runtime to choose a PyPI mirror. For the build, pass `--build-arg UV_INDEX_URL=https://mirrors.aliyun.com/pypi/simple`. Each supported Core version uses its own constraints file and derives the frontend version and dependency directory from the Core release.

## Verify / 本地复核

端到端验收使用 Go 1.27、支持 Go race detector 的 C 编译器、Python 3.11+、paho-mqtt 2.x、Docker Compose 和前述本地引擎镜像。跨语言测试从 `SEENZUS_GATEWAY_BRIDGE_REFERENCE` 指定的只读上游插件目录加载协议。设置 `SEENZUS_GATEWAY_TEST_ENGINE=1` 可同时运行容器启停与凭据恢复回归。

```sh
go test -race ./...
go vet ./...
python -B scripts/verify_m1.py --binary ./seenzus-gateway
```

容器验收使用随机回环端口、经认证的本地 Mosquitto、模拟温湿度计和开关。脚本在 `output/m0-m1/m1-e2e.json` 记录内存、心跳、控制回读、备份恢复及清理结果。

The host verifier needs Python with `websockets.sync.client` (tested with 17.0.1). Supply paths to independently obtained plugin directories. The test mounts them read-only, stops before third-party login or cloud pairing, and removes both disposable containers and their data. Evidence is written under the ignored `output/m0-m1/` directory.

Run `python -B engine/verify_m0.py --help` for the two path options. Both directories and the reference image below are not part of this repository, so these two checks are optional.

Run `python -B engine/verify_release.py` to compare the local amd64 image against an earlier reference image and check all eight Compose profile combinations. For an arm64 build on an amd64 developer host, use `docker buildx build --platform linux/arm64 --load -t seenzus-gateway-engine:2026.12.2-arm64 -f engine/Dockerfile .`.

在专用隔离构建机上，以 `umask 077` 解开 Git 归档，确认入口和模板源文件均为 0600，按发行参数生成双架构 OCI。运行 `scripts/engine_oci.py` 核对最终层。将各架构按摘要从同一布局装入独立的本地测试名，分别运行 `python3 scripts/verify_engine_start.py <本地镜像> amd64` 和 `python3 scripts/verify_engine_start.py <本地镜像> arm64`。脚本禁止拉取，关闭容器网络，使用空白私有临时配置，以 1000:1000 运行默认入口并检查首次启动页面。记录原生或模拟执行方式。启动失败不得通过提权或改权限补测。

## Attribution / 归属

seenzus-gateway uses the Apache-2.0 licensed Home Assistant Core as its device engine. seenzus-gateway is independent of Home Assistant and the Open Home Foundation, and neither endorses this project. Community integrations remain subject to their upstream licenses. [License](../LICENSE) · [Notice](../NOTICE)

## 许可与源码

运行 `seenzus-gateway notices` 可离线查看完整许可。随包的 [NOTICE](../NOTICE) 和 [第三方声明](../THIRD_PARTY_NOTICES.txt) 说明了对应源码的获取方式和书面要约。

### 引擎对应源码

在 [公开发行页](https://github.com/neuron-future/seenzus-gateway-releases/releases) 选择对应安装版本的 `engine-sources-vX.Y.Z`，按 GHCR 摘要匹配 `engine-debian-packages.tsv`，下载对应源码归档和 `engine-debian-sources.SHA256SUMS.txt`。校验所有文件后，按顺序合并分卷。许可及离线源码请求方式见 [NOTICE](../NOTICE)。

签发公钥的核对与轮换见 [发布审批与对应源码](ARCHITECTURE.md#发布审批与对应源码)。

## Local installation kits

Use Python 3.11+ and build the dashboard first. On a builder with native or emulated Linux support for both architectures, choose a new output directory outside this checkout. The commands below do not publish anything.

```sh
out=$(mktemp -d "$HOME/gateway-kit.XXXXXXXX")
for arch in arm64 amd64; do
  docker buildx build --platform "linux/$arch" --provenance=false --load \
    -t "seenzus-gateway-engine:2026.12.2-$arch" -f engine/Dockerfile . || exit 1
  python3 -B scripts/engine_archive.py "$out" --arch "$arch" || exit 1
done
python3 -B scripts/release.py && python3 -B scripts/check_compliance.py &&
  cp -R output/m3/release "$out/"
```

Each archive contains a single platform and the normal local image tag. The adjacent JSON records the config digest, layer digest, Debian inventory, byte count and archive SHA-256. These are local image records. The offline release operator must separately verify a multi-platform OCI index and corresponding sources. Supply the ZIP checksum from `release/SHA256SUMS.txt` and the engine archive checksum through a trusted channel. See the [installation checklist](INSTALL_TEST.md).

## Public CI and offline releases

Keep the source repository's online `release.yml` disabled in GitHub and its
repository Actions secret count at zero. During initial public operation,
run only CI. Sign offline with the independently approved identity. Retain
the original signed batch, source commit, verification material and recovery
instructions in restricted offline storage. Verify restoration before
publishing installers, corresponding engine sources and Pages OTA metadata
through `neuron-future/seenzus-gateway-releases`. Keep signing material off CI.

1. **While private on GitHub Free**, finish the current release and freeze
   tags, writes and reruns. Verify the remote release workflow is disabled,
   zero repository secrets, no inherited release access, and no pending jobs,
   approvals or deployments. Check old attempts, logs, artifacts, PRs,
   issues, tags and releases for disclosure. Archive each private draft and
   verify its exact bytes, identity, signatures and offline restoration.
   Obtain explicit authorization for cleanup and confirm no recovery data
   remains in the source repository. Hold the switch on any uncertainty.
2. **Immediately after making the repository public**, keep writes frozen
   while activating branch and tag rulesets. Require reviewed PRs for
   `main`, block force pushes and deletion, and restrict `v*` creation,
   updates and deletion to the approved release policy. Keep the default
   token read-only, disable Actions PR creation and approval, require
   external contributor review, allowlist actions and require full SHA pins.
   Enable private vulnerability reporting, secret scanning and push
   protection. Verify the disabled release workflow and zero secrets again.
   Run a reviewed CI-only PR on standard hosted Linux, Windows and native
   macOS runners. Require all three passing checks before reopening merges.

GitHub Free unlocks [rulesets](https://docs.github.com/en/repositories/configuring-branches-and-merges-in-your-repository/managing-rulesets/about-rulesets)
and [environment reviewers](https://docs.github.com/en/actions/how-tos/deploy/configure-and-manage-deployments/manage-environments)
for public repositories. A workflow environment name alone grants no review
guarantee. Keep online release disabled even after CI passes.

### Conditions for any future online release

First provision an independent private recovery repository. In isolation
verify scoped access, interrupted publication, replay, legacy recovery,
unauthorized access rejection and rollback. Only then redesign the workflow
and storage checks under separate review. Before granting credentials on
each attempt, independently verify current repository identities, recovery
privacy, protected tag and exact reviewed main SHA, including on job reruns.
Require independent environment approval for both credentialed jobs.
Keep private-storage and signature validation. Re-enabling requires separate
authorization.

### Legacy private workflow reference (disabled during public operation)

The legacy workflow requires the private source repository to retain an unpublished
`private-batch-vX.Y.Z` draft. Keep repository write access limited to trusted
release operators. The workflow uses the existing job token, writes unique
parts once and signs the inventory with the approved key. This is not WORM
storage. Confirm access controls, independent restricted backups, retention
and available capacity before release. Keep original sets for the supported
recovery lifetime and meet the longer source retention obligations in NOTICE.
The workflow does not expire or delete sets. Never promote these drafts or
copy their contents into Pages or public release assets.

The local policy allows 32 GiB per batch, at most 999 parts of 1900 MiB
and a signed header of at most 2 MiB. Check the actual repository limits,
runner free space (original set plus a part, build and verification scratch),
transfer time and job timeout independently. A new runner needs access to the
same private repository and approved public key. It validates the original
commit, version, public base and every hash before reusing OCI, source,
legal, proof and installer bytes. No signing credentials are in the set.
If a draft is incomplete, missing after publication, or inconsistent, stop.
Recover the exact original from restricted backup under separate approval.
Never rebuild to fill holes or delete an existing draft or tag.

### Rotation and immutable image builds

Before retiring a key, independently retain the verified SHA-256 of each
original `recovery-v1.json` and its tag, private commit and approved public key.
An authorized operator must confirm protected variable access, backup,
restore tests, runner capacity, retention, support window and rerun eligibility.
The proposed `SEENZUS_GATEWAY_OTA_HISTORICAL_KEYS` is a JSON object keyed by
`vX.Y.Z`. Each entry contains exactly `commit` (40 lowercase hex), `public_key`
and `header_sha256` (64 lowercase hex each). Never derive approvals from
the batch being recovered. Use only an approved workflow revision that
supports this path. Missing original bytes, an absent public tag, an invalid
current signature or a stable version no newer than the historical target
blocks historical repair. This mode never requests the old seed or sets latest.

Each engine build uses `<engine>-gateway-<gateway>`. Both destination tags
must be absent or match the restored bytes before publishing sources.
Require serialized exclusive registry writers and immutable tags. An
ambiguous registry error or a digest change stops the run. A new build may
change the engine digest and require a manual ZIP replacement even when
the upstream engine version is unchanged.

### Isolating flow deadline tests on Windows

Run `go test -p=1 -count=1 ./...` and `go test -p=1 -race -count=1 ./...`
separately on an idle local disk when comparing deadline behavior. Keep the
original failing parallel run. The tests use real durable writes before
issuing a DELETE and after each attempt. `TestAbortPendingRetry` gives the
client two seconds to reach the handler and time out. The separate registry
delay test holds the lock through a 300 ms deadline and requires zero requests.
A delayed flush can also exhaust the per-item share of the four-second batch. Run
`go test -race -count=3 -run 'Test(AbortPendingRetry|LargeOrphanBatchPrioritizesUntriedAfterRestart)' ./internal/flow`
to check the original scenarios and the delayed registry transition.
Account for untried records on restart. Never raise the cleanup deadlines
or discard pending entries to make a run pass.

## Engine update contract

The dashboard summary and update status expose `current_engine_version` from the synchronized device pool, `latest_engine_version` from a verified manifest, and the booleans `engine_locked`, `engine_update_available`, `engine_apply_allowed` and `signing_key_configured`. Missing or empty versions mean unknown. The summary omits image references. The optional signed `engine_version` requires a three-part release version and the exact repository digest in `engine_image`. Older clients reject unknown fields. Opt in only on a compatible channel with `scripts/release.py --include-engine-version` alongside the signed OTA and pinned image options. This uses the build policy version and rejects hosted tag/proof builds. Existing output remains unchanged when omitted.

An administrator sends `update apply` with `yes: true`, `engine: true`, `version` (gateway offer) and `engine_version` (engine offer). The server verifies the stored proof again and checks both versions. It only accepts a newer engine on an unlocked native installation. A signed ZIP always retains its compiled digest. See [the installation guide](INSTALL.md) for backup and recovery. After a failed switch the server reports `update_engine_rolled_back` or `update_engine_rollback_failed`.

Run `python -B engine/verify_mqtt.py <local-image> --platform linux/amd64` or use `linux/arm64` with the corresponding candidate. Preload the candidate and `eclipse-mosquitto:2` first. The fixture runs the broker with networking disabled, shares only that network namespace, mounts temporary configuration in memory and checks discovery, state changes and upstream fixes #197663, #197676, #197678 and #197679.

The 2026.12.2 upstream package requires both JSON distributions and the import redirect. Verify that importing orjson resolves dumps and loads to meteorjson inside the final image. Retain the upstream package metadata and license files.

The updater projects `engine_result` and `engine_result_version` from the atomic `private/engine-update.json` journal. A preflight error (`update_engine`) permits retry. Before changing the image setting, a trial stores the candidate digest and ID, original setting, running image ID and synchronized Core version. A fresh authenticated subscription, pool snapshot, version check and runtime ID check are required to clear the pending record. Interrupted trials resume rollback before normal daemon startup. Recovery uses the original local ID with pull disabled and keeps that ID in settings to prevent tag drift. Keep the original image locally. A failed trial blocks that digest across checks and restarts. A successful upgrade records `success`. Never copy a trial journal between installations or clear a pending record manually.
