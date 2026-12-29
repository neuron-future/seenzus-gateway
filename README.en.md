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

For a new installation, send this to your own AI agent. For an existing installation, read [Replacing a personal installation](docs/INSTALL.md#replacing-a-personal-installation). After a restart, just say “Continue setting up seenzus Gateway”.

```text
Help me install seenzus Gateway on this computer. Check the platform, Docker and prior installations. Stop if already installed. Ask which MCP client I use and whether it should have configuration or read-only access.
Resolve https://github.com/neuron-future/seenzus-gateway-releases/releases/latest to one stable tag. Read its release notes. Stop if it is still v0.3.2. Verify the platform ZIP against SHA256SUMS.txt from that tag before extraction. Read the bundled instructions, run a dry run, explain the changes and wait for my approval.
After I sign back in and restart the client, I’ll say “Continue setting up seenzus Gateway” (继续设置 seenzus Gateway). Check target, access and health over MCP without reinstalling. Once ready, ask once: “Use Gateway independently or connect seenzus?”
Help me add my first device. Send me to the local page for authorization or read-only setup. Never request passwords. When I say “Done”, check new devices, state, unit and timestamp. Read again after I change the reading and tell me whether it actually changed.
```

Keep the extracted directory. See [Installation and updates](docs/INSTALL.md) for download, image or readiness failures. If latest still resolves to v0.3.2, pause new installations until a verified fix for the engine startup problem is available.

## How it works

1. **Install.** Verify the package and Docker, preview, then approve installation. Sign back in to the computer, restart the client and check gateway health.
2. **Decide whether to link an account.** Independent use needs no account or dashboard password setup. You can still connect seenzus later.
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
