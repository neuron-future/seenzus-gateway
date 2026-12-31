# seenzus Gateway

**Use your AI assistant to check and control compatible devices across brands.**

[简体中文](README.md) · English

Every brand of device comes with its own app. seenzus Gateway connects them to a machine you own and hands them to your AI. You say what you want, and it checks and controls the devices. Support varies by model, region and service provider.

- **You connect, you authorize.** You choose which accounts to connect and can remove them at any time.
- **Runs on your machine.** Use a computer or mini PC. Device history stays on that machine for 7 days by default.
- **Use your own AI assistant.** Compatible MCP clients can connect.
- **Free to use.** Basic local use needs no seenzus account. Device makers or AI services may ask you to sign in.

The gateway cannot set timers, link devices or give control while you are away. For these, or to share with other people, you can connect seenzus: [China](https://app.seenzus.cn/?source=gateway) · [International](https://seenzus.ai/?source=gateway). This is optional.

## First installation (v0.4.1)

Check the version, platform and runtime on the [official releases page](https://github.com/neuron-future/seenzus-gateway-releases/releases/latest). The source repository retains [v0.3.2](https://github.com/neuron-future/seenzus-gateway/releases/tag/v0.3.2) for historical reference. If the latest release is older than v0.4.1, follow its own instructions. Already installed? See [Replacing a personal installation](docs/INSTALL.md#replacing-a-personal-installation).

| Your computer | What to download and open |
|---|---|
| Windows x64 | Choose the **native** package ending in `windows-amd64-setup.zip`. Extract everything and open `SeenzusGatewaySetup.exe`. Follow the prompts to enable WSL 2. If a restart is required, save your work, restart manually and sign back into the same account. |
| Apple silicon Mac | Choose the **native** package ending in `darwin-arm64-setup.zip`. Extract it and open `seenzus Gateway Installer.app`. Follow the virtualization prompts. |
| Linux x64 / ARM64 or an existing Docker setup | Choose the CLI ZIP for your platform. Start Docker and Compose and follow the [installation guide](docs/INSTALL.md). NAS deployment is deferred. |

Native installers use WSL 2 or Lima VZ and need no Docker installation. **Check the release notes for the runtime.** Docker-compatible installers can have the same filename. The first installation may need network access. Existing Docker data stays on its original runtime.

### Verify before opening

| Check | What to do |
|---|---|
| File integrity | Download the matching `.zip.sha256` for a desktop ZIP or the release’s external `SHA256SUMS.txt` for a CLI ZIP. Replace `FILE.zip` below with your filename. Compare all 64 hex digits on the matching line. Stop if the entry is missing or differs. |
| Signed distribution | Use an independently trusted release key to verify `distribution/v1` offline. It binds the list of four CLI ZIPs, the engine image reference, the OTA manifest and the Debian source checksums. Separate setup ZIPs are outside that list. See [offline verification](https://github.com/neuron-future/seenzus-gateway/blob/main/docs/DESKTOP_INSTALLER.md#offline-verification). |
| Publisher identity | For desktop setup ZIPs, also verify Windows code signing or macOS Developer ID signing and notarization. If macOS Gatekeeper or Windows SmartScreen cannot verify the developer, stop and independently verify the publisher or signature through a trusted channel. The download location and a matching checksum alone are insufficient. |

- Windows PowerShell — `Get-FileHash -Algorithm SHA256 .\FILE.zip`
- macOS — `shasum -a 256 FILE.zip`
- Linux — `sha256sum FILE.zip`

## Connect your first device

1. **Open the dashboard.** Wait for the health check. If the browser stays closed, open the local address shown by the installer, normally [127.0.0.1:9792](http://127.0.0.1:9792/). Independent use needs no seenzus account.
2. **Set up a local administrator if needed.** Run `seenzus-gateway owner-code` in an interactive terminal on the gateway computer and refresh the dashboard. Choose a username and a password of at least 12 characters. Enter the full 26-character Base32 code (A–Z, 2–7). A newly issued code replaces the old one and expires in five minutes. Keep it and your password out of chat.

   If the command is missing after a personal macOS installation, run `~/.local/bin/seenzus-gateway owner-code` and use the same path for other commands. If the desktop client cannot find the executable, set the MCP `command` to the absolute path printed by `echo "$HOME/.local/bin/seenzus-gateway"`. On Windows, fully quit and reopen both the terminal and the AI client after PATH changes.
3. **Choose your assistant’s permissions.** For Codex, run `seenzus-gateway mcp config --client codex --target local` on this computer. Merge the output into the client configuration and restart the client. Local MCP allows gateway configuration, onboarding and device control by default. For monitoring only, append `--read-only` before generating the configuration.
4. **Stay independent or connect seenzus.** For cloud pairing, tell your assistant to use China or International. Open the cloud link it returns, check the space and authorize. Reply “Authorization complete” to check binding, connectivity and the device catalog, or “Cancel” to stop. You can pair later.
5. **Add a device and check its state.** Search by brand, authorize locally and select a home. Ask your assistant for a light’s state, flip its switch by hand and check again.

**Xiaomi Home license scope**

Neither the gateway source tree nor its packages bundle the Xiaomi Home integration (`xiaomi_home`). The license covers the integration and related Xiaomi Home cloud APIs only for personal, noncommercial use of Home Assistant. Obtain separate written permission from the rights holder for use in other software, apps or web services, for commercial use or cloud services, or for any other use outside the license. You also need separate written permission to use Xiaomi-related names to promote software or hardware that uses the component. Read the [pinned upstream license](https://github.com/XiaoMi/ha_xiaomi_home/blob/75b3acb6325a3a8d295688b13904737d6738a6a5/LICENSE.md) and confirm your use is authorized before approving the download.

> [!WARNING]
> All connected devices use the same permission and service checks. The gateway applies no extra AI-specific restrictions. Write access can include unlocking doors and disarming alarms. Trust only selected clients and keep physical controls available.

## Let your assistant install the CLI package

For a first CLI installation, send these four lines to an assistant that can run commands on the gateway computer.

```text
Install seenzus Gateway on this computer for the first time using the stable CLI ZIP at https://github.com/neuron-future/seenzus-gateway-releases/releases/latest.
Verify the package and follow its SKILL.md. Stop if already installed. Let me choose my client and permissions.
Show me the download, file changes and ports. Once I approve, complete the installation and health checks.
Help me choose independent use or connect seenzus, then add my first device and verify its readings. I’ll authorize locally.
```

Keep the extracted directory. Your own assistant provides the AI model.

## FAQ

**What does the installation change?**
The personal installation starts at sign-in, creates a local data directory and runs the engine in the selected native runtime or Docker. If you choose an AI client, it also adds an entry to that client's configuration and a file with instructions. The web page and the engine open ports on this machine only. See [what the installation changes](docs/INSTALL.md#安装会改动什么) (in Chinese) for the files on each system. You can preview first, and uninstalling keeps your data by default.

**Which brands are supported?**
Ask your AI to search by brand or model, for example Midea. Choose an integration available in this release. Results vary by model and region, and we cannot promise that every device works.

**Can the AI unlock a door, open gas or set the air conditioner?**
Yes. An AI with write access can use supported device actions, including unlocking doors, opening gas equipment, changing the temperature and disarming alarms.

> [!WARNING]
> **Device names, types and the identity of the caller add no extra protection.** Use read-only credentials for monitoring. Give write access only to trusted users and agents.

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
4. Do not rely on it as the only means for security, medical, fire safety or other critical purposes. Keep the original manual controls for locks, gas and heating devices.
5. The software is provided as is, without warranty of any kind, express or implied. See [LICENSE](LICENSE) for the terms, and [NOTICE](NOTICE) and [THIRD_PARTY_NOTICES](THIRD_PARTY_NOTICES.txt) for third-party components and their licenses.

## Source and releases

The [source repository](https://github.com/neuron-future/seenzus-gateway) hosts code, three-platform CI, issues and pull requests. The [release repository](https://github.com/neuron-future/seenzus-gateway-releases/releases) provides official installers and corresponding engine source archives. It serves OTA manifests through GitHub Pages. See [contributing](https://github.com/neuron-future/seenzus-gateway/blob/main/CONTRIBUTING.md) and [private security reporting](https://github.com/neuron-future/seenzus-gateway/blob/main/SECURITY.md).

## License

Released under the Apache License 2.0. See [LICENSE](LICENSE). This project builds on other open-source work. [NOTICE](NOTICE) and [THIRD_PARTY_NOTICES](THIRD_PARTY_NOTICES.txt) give the attributions, license texts and how to get the corresponding source. It is not affiliated with or endorsed by those upstream projects. Third-party integrations you connect keep their own licenses.
