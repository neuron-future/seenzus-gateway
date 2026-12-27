# seenzus Gateway

**Use your AI assistant to check and control compatible devices across brands.**

[简体中文](README.md) · English

Every brand of device comes with its own app. seenzus Gateway connects them to a machine you own and hands them to your AI. You say what you want, and it checks and controls the devices. Support varies by model, region and service provider.

- **You connect, you authorize.** You choose which accounts to connect and can remove them at any time.
- **Runs on your machine.** Use a computer or mini PC. Device history stays on that machine for 7 days by default.
- **Use your own AI assistant.** Compatible MCP clients can connect.
- **Free to use.** Basic local use needs no seenzus account. Device makers or AI services may ask you to sign in.

The gateway cannot set timers, link devices or give control while you are away. For these, or to share with other people, you can connect seenzus: [China](https://app.seenzus.cn/?source=gateway) · [International](https://seenzus.ai/?source=gateway). This is optional.

## Before you start

> [!IMPORTANT]
> **Install and start Docker with Docker Compose on the machine first.** The installer checks for them but does not install them.

| You need | Details |
|---|---|
| System | Windows (x64), macOS (Apple silicon) or Linux (x64 or ARM64). NAS deployment is deferred. |
| Docker | Docker Desktop works on a computer. On Linux, Docker Engine with the Compose plugin works. |
| Network | The first installation downloads components. |
| AI agent | It must be able to run commands on this machine and support MCP. |

## Let your AI install it

Once the installer is available on the [releases page](https://github.com/neuron-future/seenzus-gateway-releases/releases), send this message to your AI.

```text
Please install seenzus Gateway for me.
Get the correct ZIP and SHA256SUMS.txt from the same stable vX.Y.Z release at https://github.com/neuron-future/seenzus-gateway-releases/releases.
Verify the ZIP before extracting it. Read the included README and SKILL.md.
For a first installation or a verified replacement without a retained local tag, only when the target package preview reports exactly “The pinned engine image is missing from this Docker daemon.” in error.message, check the platform and full reference against this machine and engine-image.txt. For replacements, first verify the old receipt, executable, original image and any managed container against the original ZIP. Check the target ZIP and independently confirm exact absence on the same healthy daemon as described in the replacement guide. Ask for confirmation before running the suggested anonymous docker pull as the same user on the same healthy Docker daemon, signed out of the registry. Repeat the original preview after the pull. On any other error stop installation, preserve the existing installation and images, and report the cause.
For replacements with or without a retained tag, manually confirm engine DNS and HTTPS dependency access for the full maintenance window before downtime and removal. If offline or uncertain, leave the installation, data and images intact. Follow the included maintenance guide for a Linux user service in a restart loop. Obtain explicit approval for extra downtime.

Check whether this computer meets the requirements, tell me what will change,
and wait for my approval before installing.
Then help me connect my first device.
When an account login is needed, give me the link to the local page.
Do not ask me to send you a password.
```

To do it yourself, see [installation and updates](docs/INSTALL.md) (in Chinese, with commands). Keep the extracted directory for uninstallation.

### Replacing a personal installation

Use a verified ZIP even for the same version if the old binary has no signing key or the signed update reports a changed engine digest. Read its release notes. Check the old receipt, account, mode, binary hash, agent options and backup. Keep the old ZIP and image.

For stock personal installations with a conflicting local build, use the original stock tag (repository `seenzus-gateway-engine`, version `2026.12.1`) as `<legacy-image>` and compare `docker image inspect --format '{{.Id}}' <legacy-image>` with an independent trusted original build or archive record. Use that full `sha256:` configuration ID as `<old-id>`. In the original Docker context, inspect the sole managed running container with `docker container inspect --format '{{.Image}}' <managed-container>`.

- **First retention** requires the running image to match the old ID. Use the table below.
- **Later replacements** require the original record, verified installation receipt `RollbackImage` and old tag ID to agree. Verify both ZIPs separately. Check the installed program against its receipt and the currently installed release ZIP. Its `engine-image.txt` gives the **current** official pin. Compare `docker image inspect --format '{{.Id}}' <current-pin>` with the running container's `.Image`. The target pin and old local ID cannot identify this container. Add `-CurrentPackage "<absolute extracted current ZIP directory>"` on Windows or `--current-package "<absolute extracted current ZIP directory>"` on Unix alongside the retention option in both target install commands.

Without a retained tag, check that the receipt has no RollbackImage and that `docker image ls --quiet --no-trunc seenzus-gateway-engine:2026.12.1` succeeds with no output. Verify the old program hash, install paths, mode, original image and any managed container against the old receipt and ZIP. Preview the verified target without retention flags. If the exact missing-image message above appears, use the independent checks below. Any other failure stops replacement. Keep the old data, receipt and images until both previews pass.

With a retained tag the preview deliberately omits the missing-image message. Check the identities above and Compose first. Use the complete target reference in the verified ZIP’s `engine-image.txt`. Run `docker info --format '{{.ID}} {{.OSType}}/{{.Architecture}}'` before and after `docker image inspect <reference>`. Require the same healthy daemon and matching Linux architecture. If present, verify the platform and RepoDigests and repeat the original preview. Only an exact `Error response from daemon: No such image: <reference>` or `Error: No such image: <reference>` with no other errors permits asking the user to approve an anonymous `docker pull --platform linux/amd64 <reference>` (use `linux/arm64` on Apple silicon and Linux ARM64). Keep the same user and daemon and repeat the preview with all original options. Stop on conflicts, access failures or uncertainty. Preserve the original receipt, container and images.


Omit both options when no conflicting local build exists. Never pass them to the uninstaller. Stop before uninstalling if any evidence is missing, settings or platform conflict, or the old templates differ from a complete stock LF or CRLF set. Keep the old image and tag intact. Follow `docs/INSTALL.md` inside the new ZIP and save the verified ZIP for the next replacement.

| Original mode | Preview from new ZIP | Preview from old ZIP |
|---|---|---|
| Windows task | `.\scripts\install.ps1 -Mode task -RetainLocalId <old-id> -DryRun` | `.\scripts\uninstall.ps1 -Mode task -DryRun` |
| macOS launchd or Linux user systemd | `sh scripts/install.sh --scope user --retain-local-id <old-id> --dry-run` | `sh scripts/uninstall.sh --scope user --dry-run` |

**Before downtime and again before removal**, with or without a retained tag, verify DNS and HTTPS access to the engine’s dependency index and package files from the target Docker environment throughout maintenance. A cached image and successful previews do not establish connectivity. This is a manual check. If offline or uncertain, postpone, leaving the original installation, receipt, data and images intact.

If the old Linux user service is in a restart loop or removal fails, stop retrying. Check the original account, executable and unit hashes, receipt, data ownership, sole user unit, image and any container against the original package and records. With a retained tag, keep the required unique running container. Stop and seek assistance if that evidence is unavailable. Only for a verified restart loop **without** retention, check the backup and both previews, explain the interruption and get explicit approval for extra downtime. Follow `docs/INSTALL.md` to stop only that user unit, verify inactivity and no running managed container, compare a restricted offline backup and repeat both previews. Stop on any uncertainty or further failure.

After all checks and approval, pause clients and writes. Use the old package with `-Yes` or `--yes` instead of the preview flag and keep data and original hosts options. Verify shutdown and a complete private offline backup of data and client configuration. Preview again and install with the original options and any required retention arguments. Then sign back in, restart clients and verify the receipt, executable hash, startup, original data, permissions, binding, image, `status --json`, `doctor --json`, `update status --json` and `signing_key_configured=true` for official releases.

On failure, preserve evidence and check registration before recovery. Do not restart a failing loop. If a new installation is registered, verify it and obtain approval before previewing and removing it without purging. Only after verified removal and shutdown, preview the original package before any approved reinstall. Preserve a known broken old image for recovery evidence without assuming it will work. Stop if state is uncertain. Restoring offline data needs separate approval. The retention option is unavailable for services and system installs.

## How it works

1. **Install.** Verify the package and Docker, preview, then approve installation. Sign back in to the computer, restart the client and check gateway health.
2. **Decide whether to link an account.** Skip seenzus account linking for local use. Link later for features such as remote access.
3. **Connect.** Select one device and complete any required authorization on the local page.
4. **Read back.** Ask your AI to list devices and read the sensor. Change the reading and check it again. Select read-only access for observation.

The gateway does not include an AI model. Your own AI agent handles the conversation.

## FAQ

**What does the installation change?**
It installs a gateway program that starts when you log in, creates a data directory, uses the verified, preloaded Docker image, and keeps one engine container running. If you choose an AI client, it also adds an entry to that client's configuration and a file with instructions. The web page and the engine open ports on this machine only. See [what the installation changes](docs/INSTALL.md#安装会改动什么) (in Chinese) for the files on each system. You can preview first, and uninstalling keeps your data by default.

**Which brands are supported?**
Ask your AI to search for your device. If it shows up, you can try connecting it. Results vary by model and region, and we cannot promise that every device works.

**Can the AI unlock a door, open gas or set the air conditioner?**
No. The gateway stops an AI from unlocking locks, opening gas equipment and controlling air conditioners or heating equipment. Do these on the device or in its original app. An AI can still lock, switch off and read states.

> [!WARNING]
> **The gateway cannot recognize gas or heating equipment behind an ordinary socket or switch.** It goes by device type and name. If a socket called "Living room socket" feeds a heater, an AI can still switch it on. Keep these sockets and switches off the gateway. Renaming them cannot guarantee protection. An AI that can run commands on this computer has broad access, and the gateway cannot stop it from going around the gateway.

**Do I have to tell the AI my password?**
No. You log in on a local page. Keep passwords out of the conversation.

**Where are my logins stored?**
In the gateway's data directory on that machine, which is restricted to the system user who installed it. The files have no extra encryption, and backups contain them too. Protect both as you would a password.

**Where is my data?**
When you use the gateway on its own, device states and history stay on your machine. Your AI reads them when it looks at your devices and handles them in its own way. Some devices only work through their provider's cloud, and the provider still handles that part. The gateway checks for updates from time to time, and you can turn this off.

**What is synced when I connect seenzus?**
Creating a pairing link sends the machine name, installation ID and software versions. Your connected space receives device and control IDs, names, manufacturer, model, area, states, readings and changes. It also receives account IDs and titles (possibly login names), command results, gateway and update status and, when direct access is active, the local network address. The page shows this list before you connect. The 7 days of history on your machine are not uploaded. If you connect a new account from within seenzus, the login details you enter pass through seenzus to the gateway.

**Does it cost anything?**
The gateway is free to use. Your AI agent may have its own costs.

**Can I use it without signing up?**
Yes. Basic local use needs no seenzus account, and viewing and basic control keep working. Device makers or AI services may ask you to sign in.

**What if the computer is off?**
The gateway stops. To keep it running, install it on something that stays on, such as a mini PC.

## Documentation

| To do this | Read |
|---|---|
| Pair a Panther X2 and check a trial installation | See `docs/X2_GUIDE.md` and `docs/X2_TRIAL.md` in the matching source revision. Both guides are in Chinese and are distributed separately from the installer. |
| Install, replace an unsigned installation of the same version, update, uninstall | [Installation and updates](docs/INSTALL.md) (mostly Chinese) |
| Connect accounts, reauthorize, run companion services | [Integrations and companion services](docs/INTEGRATIONS.md) (Chinese) |
| Instructions for AI agents | [SKILL.md](SKILL.md) |
| Commands, HTTP API and MCP tools | [Control API](docs/CONTROL_API.md) |
| Design and signed updates | [Architecture](docs/ARCHITECTURE.md) (Chinese) |

## Disclaimer

1. seenzus Gateway is an independent project. It is not affiliated with, partnered with or endorsed by any device brand, platform or third-party open-source project. Names and trademarks belong to their respective owners.
2. You connect and authorize your own devices and accounts. Make sure you have the right to use them and follow the terms of the services involved.
3. Compatibility depends on the device model, your region and the service provider. Features may change or stop working when a provider changes its service.
4. Do not rely on it as the only means for security, medical, fire safety or other critical purposes. Keep the original manual controls for locks, gas and heating devices. The limits on AI go by device type and name and cannot recognize every device.
5. The software is provided as is, without warranty of any kind, express or implied. See [LICENSE](LICENSE) for the terms, and [NOTICE](NOTICE) and [THIRD_PARTY_NOTICES](THIRD_PARTY_NOTICES.txt) for third-party components and their licenses.

## Source and releases

The [source repository](https://github.com/neuron-future/seenzus-gateway) hosts code, three-platform CI, issues and pull requests. The [release repository](https://github.com/neuron-future/seenzus-gateway-releases/releases) provides official installers and corresponding engine source archives. It serves OTA manifests through GitHub Pages. See [contributing](https://github.com/neuron-future/seenzus-gateway/blob/main/CONTRIBUTING.md) and [private security reporting](https://github.com/neuron-future/seenzus-gateway/blob/main/SECURITY.md).

## License

Released under the Apache License 2.0. See [LICENSE](LICENSE). This project builds on other open-source work. [NOTICE](NOTICE) and [THIRD_PARTY_NOTICES](THIRD_PARTY_NOTICES.txt) give the attributions, license texts and how to get the corresponding source. It is not affiliated with or endorsed by those upstream projects. Third-party integrations you connect keep their own licenses.
