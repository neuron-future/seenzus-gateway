# seenzus Gateway

**Let your AI run your devices, whatever the brand.**

[简体中文](README.md) · English

Every brand of device comes with its own app. seenzus Gateway connects them to a machine you own and hands them to your AI. You say what you want, and it checks and controls the devices.

- **You connect, you authorize.** You choose which accounts to connect and can remove them at any time.
- **Runs on your machine.** Use a computer, NAS or mini PC. Device history stays on that machine for 7 days by default.
- **Works with the AI you already use.** Any MCP client can connect, including Codex, Claude Code and Cursor.
- **Free and open source.** Keep using it without an account.

Connect seenzus if you want control away from home, automations, or to share with other people.

## Before you start

> [!IMPORTANT]
> **Install and start Docker with Docker Compose on the machine first.** The installer checks for them but does not install them.

| You need | Details |
|---|---|
| System | Windows (x64), macOS (Apple silicon) or Linux (x64 or ARM64). A NAS must run Linux and support Docker Compose. |
| Docker | Docker Desktop works on a computer. On Linux, Docker Engine with the Compose plugin works. |
| Network | The first installation downloads components. |
| AI agent | It must be able to run commands on this machine and support MCP. |

## Let your AI install it

The first public package is still being prepared. Once it is released, send this message to your AI:

```text
Please install seenzus Gateway for me.
First read the README and SKILL.md at https://github.com/neuron-future/seenzus-gateway.
Check whether this computer meets the requirements, tell me what will change,
and wait for my approval before installing.
Then help me connect my first device.
When an account login is needed, give me the link to the local page.
Do not ask me to send you a password.
```

To do it yourself, see [installation and updates](docs/INSTALL.md) (in Chinese, with commands). To try it today, [build from source](docs/DEVELOPMENT.md).

## How it works

1. **Install.** Your AI checks the machine and explains the changes. It installs after you approve.
2. **Connect.** Tell your AI what you want to connect. It searches the available integrations and gives you a local page where you log in and authorize.
3. **Use.** Your AI reads device states and history through the gateway, controls devices when you ask, and reads the state again to confirm. Connect it as read-only if it should look but not touch.

The gateway does not include an AI model. Your own AI agent handles the conversation.

## FAQ

**Which brands are supported?**
Ask your AI to search for your device. If it shows up, you can try connecting it. Results vary by model and region, and we cannot promise that every device works.

**Can the AI unlock a door, open gas or set the air conditioner?**
No. The gateway stops an AI from unlocking locks, opening gas equipment and controlling air conditioners or heating equipment. Do these on the device or in its original app. An AI can still lock, switch off and read states.

> [!WARNING]
> **The gateway cannot recognize gas or heating equipment behind an ordinary socket or switch.** It goes by device type and name. If a socket called "Living room socket" feeds a heater, an AI can still switch it on. Keep such equipment off the gateway, or put a word like "heater" or "gas" in its name. An AI that can run commands on this computer has broad access, and the gateway cannot stop it from going around the gateway.

**Do I have to tell the AI my password?**
No. You log in on a local page. Keep passwords out of the conversation.

**Where are my logins stored?**
In the gateway's data directory on that machine, which is restricted to the system user who installed it. The files have no extra encryption, and backups contain them too. Protect both as you would a password.

**Where is my data?**
When you use the gateway on its own, device states and history stay on your machine. Your AI reads them when it looks at your devices and handles them in its own way. Some devices only work through their provider's cloud, and the provider still handles that part. The gateway checks for updates from time to time, and you can turn this off.

**What is synced when I connect seenzus?**
The name, manufacturer, model, area and current state of every connected device, plus the gateway's name, version, online status and local network address, are synced to your seenzus space. The 7 days of history on your machine are not uploaded. If you connect a new account from within seenzus, the login details you enter pass through seenzus to the gateway.

**Does it cost anything?**
The gateway is free and open source. Your AI agent may have its own costs.

**Can I use it without signing up?**
Yes. Viewing and basic control keep working.

**What if the computer is off?**
The gateway stops. To keep it running, install it on something that stays on, such as a NAS or mini PC.

## Documentation

| To do this | Read |
|---|---|
| Install, run as a service, use a NAS, update, uninstall | [Installation and updates](docs/INSTALL.md) (mostly Chinese) |
| Connect accounts, reauthorize, run companion services | [Integrations and companion services](docs/INTEGRATIONS.md) (Chinese) |
| Instructions for AI agents | [SKILL.md](SKILL.md) |
| Commands, HTTP API and MCP tools | [Control API](docs/CONTROL_API.md) |
| Design and signed updates | [Architecture](docs/ARCHITECTURE.md) (Chinese) |
| Build and test from source | [Development](docs/DEVELOPMENT.md) |

## Disclaimer

1. seenzus Gateway is an independent open-source project. It is not affiliated with, partnered with or endorsed by any device brand, platform or third-party open-source project. Names and trademarks belong to their respective owners.
2. You connect and authorize your own devices and accounts. Make sure you have the right to use them and follow the terms of the services involved.
3. Compatibility depends on the device model, your region and the service provider. Features may change or stop working when a provider changes its service.
4. Do not rely on it as the only means for security, medical, fire safety or other critical purposes. Keep the original manual controls for locks, gas and heating devices. The limits on AI go by device type and name and cannot recognize every device.
5. The software is provided as is, without warranty of any kind, express or implied. See [LICENSE](LICENSE) for the terms, and [NOTICE](NOTICE) and [THIRD_PARTY_NOTICES](THIRD_PARTY_NOTICES.txt) for third-party components and their licenses.

## License

Released under the Apache License 2.0. See [LICENSE](LICENSE). This project builds on other open-source work. [NOTICE](NOTICE) and [THIRD_PARTY_NOTICES](THIRD_PARTY_NOTICES.txt) give the attributions, license texts and how to get the corresponding source. It is not affiliated with or endorsed by those upstream projects. Third-party integrations you connect keep their own licenses.
