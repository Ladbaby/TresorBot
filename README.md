<div align="center">

# TresorBot


<img src="internal/api/web/logo.png" alt="TresorBot: a smiling alpaca mascot wearing a blue scarf" width="240">

</div>

Open source Grok Bot/OpenAI dots/Meta Muse alternative.
Connect all your existing agents running on any machine together, instead of inventing yet another agent.
Define fleet of bots each with dedicated memory, that mimic you to implement the task for you.

- **Sun** keeps your bots, tasks and Markdown memory, and provides the web dashboard.
- **Earth** runs bots on a machine with Pi installed. Run Earth on each machine you want to use.

> Project status: Not ready for everyday usage yet.

## Start

You need a running [Tresor gateway](https://github.com/Ladbaby/Tresor). 

### Install prebuilt binaries

Choose `sun`, `earth`, or `both`. Install Sun on your main machine and Earth wherever bots will run.

**Linux/macOS:**

```sh
curl -fsSL https://raw.githubusercontent.com/Ladbaby/TresorBot/main/setup.sh | bash
# Or pick the role up front:
curl -fsSL https://raw.githubusercontent.com/Ladbaby/TresorBot/main/setup.sh | bash -s -- sun
# Or include pre-releases:
curl -fsSL https://raw.githubusercontent.com/Ladbaby/TresorBot/main/setup.sh | bash -s -- earth --prerelease
# Or pin a version and Earth adapters:
curl -fsSL https://raw.githubusercontent.com/Ladbaby/TresorBot/main/setup.sh | TRESORBOT_VERSION=v0.1.0 bash -s -- both
curl -fsSL https://raw.githubusercontent.com/Ladbaby/TresorBot/main/setup.sh | bash -s -- earth --adapters pi
# Skip every prompt (for scripts):
curl -fsSL https://raw.githubusercontent.com/Ladbaby/TresorBot/main/setup.sh | TRESORBOT_NONINTERACTIVE=true bash -s -- earth
```

**Windows PowerShell:**

```powershell
Invoke-WebRequest https://raw.githubusercontent.com/Ladbaby/TresorBot/main/setup.ps1 -OutFile setup.ps1
.\setup.ps1
# Or: .\setup.ps1 -Role Sun
# Or: .\setup.ps1 -Role Earth -Prerelease -Adapters pi,claude-code
# Or: .\setup.ps1 -Role Both -Version v0.1.0
```

The installers verify downloads, back up replaced binaries, and preserve existing configs. Binaries go in `~/.local/bin`; configs go in `~/.config/tresorbot`. 

### Build from source

Alternatively, you can build the binaries yourself.
With Go installed, build from this folder:

```sh
go build -o tresorbot-sun ./cmd/tresorbot-sun
go build -o tresorbot-earth ./cmd/tresorbot-earth
```

Commands below use Linux/macOS syntax. On Windows, add `.exe` to binary names and use `.\` instead of `./` in PowerShell.

### Configure and start

If you used an installer, the admin password is already set, Earth adapters are already installed unless you chose otherwise, and the installer prints the startup commands.
Edit the configs under `~/.config/tresorbot` and start the services. 
Then open the dashboards: Sun at **http://127.0.0.1:11520** (**Settings → Connect Tresor**) and, on each Earth machine, **http://127.0.0.1:11521** (**Connect to Sun**).

---

Else, for a source build, follow these steps:

1. Copy `sun.example.yaml` to `sun.yaml`, and set at least the admin password.
2. Start Sun: `./tresorbot-sun --config sun.yaml`.
3. Open **http://127.0.0.1:11520**, go to **Settings**, and use the **Connect Tresor** card. See [Connect Tresor](#connect-tresor).
4. Copy `earth.example.yaml` to `earth.yaml` and set its admin password.
5. Install the agent you want on that Earth (only what you need):
   ```bash
   ./tresorbot-earth agent install <bundle-url> [--sha256 <digest>]
   ./tresorbot-earth agent list
   ```
   Bundles and their digests are on the [TresorBot-agents releases page](https://github.com/Ladbaby/TresorBot-agents/releases). Each adapter keeps its own settings in `~/.tresorbot/agents/<name>/config.json`.
6. Start Earth: `./tresorbot-earth --config earth.yaml`.
7. Open Earth's own dashboard at **http://127.0.0.1:11521** and use the **Connect to Sun** card.
8. Earth automatically creates and uses **`~/.tresorbot/workspace`** on its machine. To change it, use Earth's dashboard at **http://127.0.0.1:11521**. In Sun's **Bots** tab, create `bot/personal`, select the Earth, and choose the adapter you installed.


### Run as user-space systemd services (Linux)

You can run TresorBot as user services—no `sudo` needed, and they start on login. 
Finish configuring each component first and stop any copy running in your terminal.

> In the `.service` file below, be careful to include all the environment variables in your `~/.bashrc` (or `~/.zshrc`), such that things like node path, api key, and default permission mode can be correctly read.

```bash
role=sun # Change to earth on a runner machine.
mkdir -p ~/.config/systemd/user
cat > ~/.config/systemd/user/tresorbot-$role.service <<EOF
[Unit]
Description=TresorBot $role

[Service]
Type=simple
ExecStart="%h/.local/bin/tresorbot-$role" --config "%h/.config/tresorbot/$role.yaml"
WorkingDirectory=%h/.config/tresorbot
Environment="PATH=%h/.local/bin:/usr/local/bin:/usr/bin:/bin"
Restart=on-failure
RestartSec=5

[Install]
WantedBy=default.target
EOF

systemctl --user daemon-reload
systemctl --user enable --now tresorbot-$role.service
systemctl --user status tresorbot-$role.service

# Follow logs, restart after config changes, or stop:
journalctl --user -u tresorbot-$role.service -f
# systemctl --user restart tresorbot-$role.service
# systemctl --user stop tresorbot-$role.service
```

To start at boot and keep running after logout, enable lingering once: `sudo loginctl enable-linger "$USER"`.

#### Run as global-space systemd services (Linux)

Alternatively, install units under `/etc/systemd/system`.
Run these commands as the account that owns the installed binaries and configs.

> In the `.service` file below, be careful to include all the environment variables in your `~/.bashrc` (or `~/.zshrc`), such that things like node path, api key, and default permission mode can be correctly read.

```bash
role=earth # Change to sun for Sun; repeat for both if needed.
service_user=$(id -un)
service_home=$HOME
sudo tee /etc/systemd/system/tresorbot-$role.service >/dev/null <<EOF
[Unit]
Description=TresorBot $role
Wants=network-online.target
After=network-online.target

[Service]
Type=simple
User=$service_user
Environment="HOME=$service_home"
Environment="PATH=$service_home/.local/bin:$service_home/.pi/agent/bin:/usr/local/bin:/usr/bin:/bin"
ExecStart="$service_home/.local/bin/tresorbot-$role" --config "$service_home/.config/tresorbot/$role.yaml"
WorkingDirectory=$service_home/.config/tresorbot
Restart=on-failure
RestartSec=5

[Install]
WantedBy=multi-user.target
EOF

sudo systemctl daemon-reload
sudo systemctl enable --now tresorbot-$role.service
sudo systemctl status tresorbot-$role.service --no-pager

# Follow logs, restart after config changes, or stop:
sudo journalctl -u tresorbot-$role.service -f
# sudo systemctl restart tresorbot-$role.service
# sudo systemctl stop tresorbot-$role.service
```

If Node is installed through nvm, add the directory containing `node` to the unit's `PATH`. Earth runs its agent host with the `node` it finds there.

## Connect Tresor

The dashboard does this for you: **Settings → Connect Tresor** asks for Tresor's address and admin password, and does everything in this section, live, without a restart.

If you prefer to write the configuration yourself, the same thing can still be done by hand. Sun's side is the `integration_token`, `gateway_control_token` and `gateway_url` keys in `sun.yaml`. On Tresor's side, install the bridge from the sibling plugin repository:

```sh
tresor plugin install ../Tresor-plugins/tresorbot-bridge --config config.yaml
```

and add a rule to Tresor's `rules` list, replacing both token placeholders with the values in `sun.yaml`:

```yaml
- id: bot-chat
  name: Bot chat
  pattern_path: /v1/chat/completions
  match_format: [openai]
  is_enabled: true
  pipeline_config:
    - id: bot-bridge
      plugin_id: tresorbot/bridge
      config:
        sun_url: http://127.0.0.1:11520
        service_token: replace-with-service-token
        control_token: replace-with-control-token
```

A hand-edited rule needs a Tresor restart.

In your chat client, select `bot/personal` through Tresor. Text messages and supplied chat history are supported; client-provided tools, images and extra request options are not currently supported. Replies arrive when the bot finishes, rather than token by token.

## Use your bots

- **Contacts:** add permitted recipients in a bot's Contacts section. Permission is one-way; a reply does not require the reverse contact.
- **Messages:** `TresorBotContactsList` discovers recipients; `TresorBotSendMessage` sends to a bot and waits for its reply. Each message starts fresh work for the recipient. Ongoing chats, group channels and external app forwarding are not available yet.
- **Memory:** bots can list, read and save their private Markdown. Shared memory is readable by bots; shared writes require the bot's permission checkbox. In the dashboard, choose a scope and save explicitly. A conflicting edit keeps your draft instead of overwriting it.
- **Needs attention:** work starts by talking to a bot, so the dashboard reports only what did not finish. Closing a chat does not cancel its work. Cancelling a sender also cancels work it started in other bots; completed file changes are not undone.

## If work is interrupted

Reconnect Earth and open **Needs attention** in Sun. Acknowledge it if you want to keep it in view, or dismiss it once you have dealt with it.

Before choosing **Abandon**, confirm the old work and any programs it started have stopped. **Retry** starts new work and may repeat earlier actions. Never retry uncertain work blindly. Revoking a runner blocks its connection but does not prove its programs stopped.

Back up Sun's database and memory folder together. Keep Earth's database and state folder when restarting it.
