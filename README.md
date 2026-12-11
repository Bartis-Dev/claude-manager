# claude-manager

A small resident program that keeps one [Claude Code](https://claude.com/claude-code) Remote Control server running on your machine, so you can reach it from the Claude app or claude.ai at any time. It runs on Windows, Linux and macOS.

By default it does three things:

- Runs `claude remote-control --spawn same-dir --chrome --name manager` in your working folder (with Claude in Chrome on for its sessions) and restarts it when it exits. On Linux and macOS the server runs in its own process group, on Windows inside a job object, so it never outlives the manager.
- Updates itself from GitHub Releases (checksum verified, with rollback if the new build does not come up).
- Offers a local control endpoint on `127.0.0.1` for `status`, `restart` and `update`.

Two optional jobs exist for a specific kind of setup, an encrypted backup of folders to Cloudflare R2 and a daily export of a "brain" service. They stay off unless you configure them, see [Optional features](#optional-features).

## Requirements

- Claude Code installed and signed in, with Remote Control available for your account.
- Run `claude remote-control` once in a terminal and answer its "Enable Remote Control?" question. A background start fails until that was answered.
- Linux: systemd (user instance) for `install`. macOS: a logged-in user session for `install`.

## Install

Download the asset for your platform from the Releases page of this repository and make it executable.

| Platform | Asset |
|---|---|
| Windows (x64) | `claude-manager-windows-amd64.exe` |
| Linux (x64, arm64) | `claude-manager-linux-amd64`, `claude-manager-linux-arm64` |
| macOS (Intel, Apple silicon) | `claude-manager-darwin-amd64`, `claude-manager-darwin-arm64` |

Verify it against `SHA256SUMS` from the same release, then run `./claude-manager install` (on Windows `.\claude-manager-windows-amd64.exe install`). To build from source instead: `go build -o claude-manager ./cmd/claude-manager` (Go version in `go.mod`).

| OS | `install` copies the binary to | and registers |
|---|---|---|
| Windows | `%LOCALAPPDATA%\Programs\claude-manager\claude-manager.exe` | scheduled task `claude-manager` (logon, plus a one-minute repeat as watchdog). Ends the calling session, then starts the task. The task runs with highest privileges, so Claude Code and every Remote Control session run as administrator; run `install` from an elevated shell. |
| Linux | `~/.local/bin/claude-manager` | systemd user unit `~/.config/systemd/user/claude-manager.service` (`Restart=always`), enabled and started. |
| macOS | `~/Library/Application Support/claude-manager/bin/claude-manager` | LaunchAgent `~/Library/LaunchAgents/claude-manager.plist` (`RunAtLoad`, `KeepAlive`), loaded with `launchctl bootstrap`. |

The Linux unit and the macOS agent get the `PATH` of the shell you ran `install` from, so they find `claude` wherever it lives. Install again after moving `claude`.

On a headless Linux server the user manager stops at logout. Keep it running with `sudo loginctl enable-linger $USER` (`install` prints this when linger is off).

To try it without installing: `claude-manager run` in a terminal.

## Configuration

Nothing needs configuring. To change something, create `config.json` (all keys optional). An environment variable always wins over the file, the file over the default.

| OS | `config.json` | State | Logs |
|---|---|---|---|
| Windows | `%LOCALAPPDATA%\claude-manager\config.json` | `%LOCALAPPDATA%\claude-manager` | `<state>\logs` |
| Linux | `$XDG_CONFIG_HOME` or `~/.config`, then `claude-manager/config.json` | `$XDG_STATE_HOME` or `~/.local/state`, then `claude-manager` | `<state>/logs` |
| macOS | `~/Library/Application Support/claude-manager/config.json` | `~/Library/Application Support/claude-manager` | `~/Library/Logs/claude-manager` |

State holds `control.json` (port and token of the control endpoint), `update-pending` and `skipped-tags`. Logs: `manager-<date>.log` (kept 30 days) and `remote-control.out.log` / `.err.log` (the server's output, replaced at every start).

An unknown key (at any level), invalid JSON or an invalid value stops the program with an error instead of being ignored. The file may start with a UTF-8 byte order mark. In JSON, write Windows paths with doubled backslashes or with forward slashes.

### General keys

| config.json key | Env var | Default | Meaning |
|---|---|---|---|
| `projects` | `CM_PROJECTS` | your home folder | Folder the Remote Control server serves (`same-dir`). |
| `claude` | `CM_CLAUDE` | `claude` on `PATH`, then `~/.local/bin`, `~/.claude/local`, `/opt/homebrew/bin`, `/usr/local/bin` (Windows: the npm install if present) | Path of the `claude` executable. |
| `log_dir` | `CM_LOGDIR` | see table | Log folder. |
| (none) | `CM_STATEDIR` | see table | State folder. On Windows and macOS it also moves `config.json`. |
| (none) | `CM_CONFIG` | see table | Explicit path of `config.json`. |
| `update` | `CM_UPDATE` | `true` | `false` turns off the hourly update check and `claude-manager update`. |
| `update_repo` | `CM_UPDATE_REPO` | `Bartis-Dev/claude-manager` | `owner/name` of the repository whose releases to follow. |
| (none) | `CM_GITHUB_TOKEN` | none | Token for a private release repository. Without it requests are anonymous, which works for public repositories. |
| `update_token_secret` | (none) | none | Name of a Bitwarden secret that holds that token (needs the Bitwarden keys below). `CM_GITHUB_TOKEN` wins. |

### Bitwarden keys

The optional jobs and `update_token_secret` read their secrets from one project of [Bitwarden Secrets Manager](https://bitwarden.com/products/secrets-manager/) through the `bws` CLI. The program never writes a secret value to a log, a file or a command line: values only live in the environment of the `rclone` process and in one HTTP header.

| config.json key | Env var | Default | Meaning |
|---|---|---|---|
| `bws_token_file` | `CM_BWS_TOKEN_FILE` | none | File that holds a machine account access token. |
| `bws_project_id` | (none) | none | ID of the Bitwarden project that holds the secrets. |
| `bws_server_url` | (none) | `https://vault.bitwarden.com` | Use `https://vault.bitwarden.eu` for an EU account. |

### Mirror keys (`mirror` object)

Present means on; `"enabled": false` keeps the settings but turns it off. `CM_MIRROR=0` / `CM_MIRROR=1` override the file. Enabling it without every required key is a startup error.

| key | Required | Default | Meaning |
|---|---|---|---|
| `enabled` | no | `true` | Switch. |
| `account_id_secret` | yes | | Bitwarden secret holding the Cloudflare account ID (used for the R2 endpoint `https://<id>.r2.cloudflarestorage.com`). |
| `access_key_id_secret` | yes | | Secret holding the R2 access key ID. |
| `secret_access_key_secret` | yes | | Secret holding the R2 secret access key. |
| `crypt_password_secret` | yes | | Secret holding the rclone crypt password (plain, not obscured). |
| `crypt_salt_secret` | yes | | Secret holding the rclone crypt salt (`password2`, plain). |
| `bucket_path` | yes | | `bucket` or `bucket/prefix`: where the encrypted data lives. |
| `retention_days` | no | `30` | Backup folders older than this many days are purged. |
| `sets` | yes, at least one | | List of folders to mirror, see below. |

Each entry of `sets`: `source` (folder to copy), `name` (destination folder name inside the crypt remote and in the backup path; letters, digits, `.`, `_`, `-`; unique) and `filter` (path of an [rclone filter file](https://rclone.org/filtering/) used with `--filter-from`, must exist).

### Export keys (`export` object)

Present means on; `"enabled": false` turns it off; `CM_EXPORT=0` / `CM_EXPORT=1` override. Enabling it without the required keys is a startup error.

| key | Required | Default | Meaning |
|---|---|---|---|
| `enabled` | no | `true` | Switch. |
| `url` | yes | | Base URL of the service, must start with `https://`. The program requests `<url>/export`. |
| `key_secret` | yes | | Bitwarden secret holding the bearer key. |
| `dir` | yes | | Folder for the dumps. |
| `user_agent` | no | `claude-manager` | `User-Agent` header of the request. |
| `hour` | no | `12` | Local hour (0 to 23) of the daily run. It also runs at start when the weekday's file is missing or older than local midnight. |

### Example

```json
{
  "projects": "/home/me/work",
  "claude": "/opt/claude/bin/claude",
  "bws_token_file": "/home/me/.config/bws-token",
  "bws_project_id": "<bitwarden project id>",
  "bws_server_url": "https://vault.bitwarden.eu",
  "mirror": {
    "account_id_secret": "r2-account-id",
    "access_key_id_secret": "r2-access-key-id",
    "secret_access_key_secret": "r2-secret-access-key",
    "crypt_password_secret": "rclone-crypt-password",
    "crypt_salt_secret": "rclone-crypt-salt",
    "bucket_path": "my-bucket/mirror",
    "retention_days": 30,
    "sets": [
      { "source": "/home/me/work", "name": "work", "filter": "/home/me/.config/claude-manager/work.filter" },
      { "source": "/home/me/.claude", "name": "dot-claude", "filter": "/home/me/.config/claude-manager/dot-claude.filter" }
    ]
  },
  "export": {
    "url": "https://brain.example.com",
    "key_secret": "brain-export-key",
    "dir": "/home/me/brain-export"
  }
}
```

A filter file for the `work` set could look like this (first matching rule wins, everything not excluded is copied):

```
- node_modules/**
- .venv/**
- *.local.json
```

## Optional features

These run only when configured, and nothing in them is needed for Remote Control. They need the `bws` CLI (and for the mirror `rclone`) on `PATH`.

- **Encrypted R2 mirror** (`mirror`): every 15 minutes `rclone sync` copies each set to an rclone crypt remote on top of a Cloudflare R2 bucket. Files that change or disappear are moved to `backup/<set>/<date>` and purged after `retention_days`. Before every run a guard lists the bucket both raw and decrypted; if there is data but nothing decrypts, the crypt key is wrong and the run aborts (exit 3) instead of uploading under a second key. The R2 token should be scoped to the one bucket. Setup: create the bucket and an R2 API token, generate a crypt password and salt (use long random values), store the five values in the Bitwarden project, create a machine account with read access to that project and put its access token in `bws_token_file`. Try it with `claude-manager mirror --dry-run`. Do not change the password or salt of an existing mirror: the data stays unreadable without them.
- **Brain export** (`export`): once a day the program requests `<url>/export` with `Authorization: Bearer <key>` and writes the JSON answer to `<dir>/brain-<weekday>.json` (seven files, each replaced weekly). It expects `{"tables": {"notes": [...], ...}}` and refuses an answer without notes, so an empty reply never overwrites a good file. Redirects are never followed, so the key cannot leave the configured host.
- **Update token from Bitwarden** (`update_token_secret`): for a private release repository.

## Commands

| Command | Does |
|---|---|
| `claude-manager run` | The resident process (what the service manager starts). |
| `claude-manager status` | Version, server start time, last mirror and export, pending update. |
| `claude-manager restart` | Updates Claude Code, then restarts the server. Ends every Remote Control chat, including the calling one. |
| `claude-manager update [--check]` | Installs a newer release now (restarts the server), or only reports it. |
| `claude-manager mirror [--dry-run]` | One mirror run in the foreground (needs `mirror` configured). |
| `claude-manager export` | One export in the foreground (needs `export` configured). |
| `claude-manager install` | Per-user install, see above. |
| `claude-manager uninstall` | Removes what `install` created. |
| `claude-manager version` | Release tag. |

## Updates

Every hour the manager checks the latest release, downloads the asset for its own OS and CPU (`claude-manager-<os>-<arch>`), checks it against `SHA256SUMS` and runs its `version` before swapping it in. It then exits and the service manager starts the new build (systemd and launchd restart immediately, Windows within a minute). The new build counts as good once the server has run 60 seconds and the endpoint answers; otherwise the previous binary is restored and the release is skipped. A new build that cannot load your `config.json` is rolled back too. Every update restarts the Remote Control server and ends open chats.

## Uninstall

`claude-manager uninstall`. On Linux and macOS this stops the service and deletes the unit or agent and the installed binary. On Windows it ends and deletes the scheduled task (from an elevated shell); delete `%LOCALAPPDATA%\Programs\claude-manager` yourself. Config, state and logs are left in place on every OS.

## Not covered

Windows on ARM has no release asset (no self-update there; build from source). macOS builds are cross-compiled and unit-tested, the launchd path has not been run on a real Mac by the author yet.

## License

[MIT](LICENSE)
