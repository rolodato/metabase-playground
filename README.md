# mbp

A CLI and web UI to deploy, manage, and inspect Metabase instances on your machine.

- **No Docker**: Metabase and the services it needs run as native processes.
- **Automatic downloads**: `mbp` downloads Java, PostgreSQL, and other dependencies when it needs them.
- **Ready to test**: SSO, email, embedding, HTTPS, and test accounts are set up out of the box, so you can try every feature that your token includes.
- **Git sync included**: Each instance syncs with its own local Git repo, so you can test [remote sync](https://www.metabase.com/docs/latest/data-modeling/semantic-layer/remote-sync) without a GitHub account or an access token.
- **Many versions at once**: Each instance has its own version, application database, and address, like `https://66.metabase.localhost`.
- **Built-in inspection**: See the logs, emails, traces, and outgoing HTTP requests of each instance.
- **Shortcuts for common tasks**: Look up Metabase releases with `mbp versions`, query an application database with `mbp pg sql`, log in as any test account with `mbp login`, or move content between instances with `mbp export` and `mbp import`.

## Quick start

You'll need a token for a Metabase [Pro or Enterprise plan](https://www.metabase.com/pricing). If you don't have a token, you can [run Metabase OSS](#run-metabase-oss) instead.

1. [Install `mbp`](#install-mbp).

2. Save your token:

   ```sh
   mbp token YOUR_TOKEN
   ```

3. Start the latest release of Metabase 66:

   ```sh
   mbp start 66
   ```

   The first start downloads about 1 GB.

4. Open your new Metabase, logged in as an admin:

   ```sh
   mbp login 66
   ```

When you're done, stop everything with `mbp down`. Your data will still be there the next time you start.

If your browser doesn't trust the certificate, see [Trust the HTTPS certificate](#trust-the-https-certificate).

## Install mbp

`mbp` runs on macOS, Linux, and Windows. On Linux, you'll also need `xz` (the `xz-utils` or `xz` package).

`mbp` uses the Java, Caddy, Mailpit, and Node.js on your `PATH` if it finds versions that work, and downloads the ones it needs otherwise.

### Install on macOS or Linux

```sh
curl -fsSL https://raw.githubusercontent.com/rolodato/metabase-playground/main/install.sh | sh
```

The script installs `mbp` in `~/.local/opt/mbp` and adds a symlink to `~/.local/bin`, which needs to be on your `PATH`.

### Install on Windows

In PowerShell, run:

```powershell
irm https://raw.githubusercontent.com/rolodato/metabase-playground/main/install.ps1 | iex
```

The script installs `mbp` in `%LOCALAPPDATA%\Programs\mbp` and adds that folder to your `PATH`.

### Update mbp

Run the install command again. On Windows, run `mbp down` first.

### Set up shell completion

`mbp` can complete commands, instance IDs, and versions. Run the line for your shell, then open a new terminal:

```sh
# fish
mbp completion fish > ~/.config/fish/completions/mbp.fish

# zsh
echo 'source <(mbp completion zsh)' >> ~/.zshrc

# bash, with the bash-completion package installed
echo 'source <(mbp completion bash)' >> ~/.bashrc
```

For PowerShell, add `mbp completion powershell | Out-String | Invoke-Expression` to your `$PROFILE`.

## Run multiple instances

The ID of an instance is a major version. To run the same major version more than once, add a suffix:

```sh
mbp start 65
mbp start 66
mbp start 66-2 v1.66.2
```

If you leave out the version, `mbp` picks one for you. If you've already downloaded a release of that major version, `mbp` uses the newest one you have. Otherwise, it downloads the latest release.

To see your instances, run `mbp ls`. To see which versions you can run, use `mbp versions --all`, or `mbp versions --all 66` for a single major version.

You can also manage your instances in a browser. To open the dashboard, run `mbp ui --open`.

### Run Metabase OSS

Open-source versions start with `v0` instead of `v1`, and don't need a token:

```sh
mbp start 66-3 v0.66.2
```

Metabase OSS doesn't support config files or JWT SSO, so `mbp login` won't work. Go to `https://66-3.metabase.localhost` and set up Metabase in your browser.

## Test an upgrade

To see which migrations an upgrade would run, without changing anything, add `--dry-run`:

```sh
mbp upgrade 65 v1.66.2 --dry-run
```

To upgrade, run the command without `--dry-run`. `mbp` shows you the migrations and asks before it continues, then backs up the application database and starts the new version. The instance keeps its ID, so 65 would now run Metabase 66.

To undo the upgrade, restore the backup:

```sh
mbp restore 65
```

> **You'll lose any changes you made after the upgrade.** Restoring replaces the application database with the backup.

You can also downgrade with `mbp upgrade`, but only to the previous major version that the instance ran.

## See what Metabase is doing

- **Email**: Mailpit catches every email that your instances send. Go to `https://mailpit.metabase.localhost`.
- **Outgoing requests**: Run `mbp mitm 66 on`, then go to `https://mitm.metabase.localhost` to see the HTTP requests that Metabase makes, with their headers and bodies.
- **Traces**: Run `mbp profile 66 on`, then go to `https://jaeger.metabase.localhost` to see API requests, background jobs, and the SQL they run.

Turning request capture or tracing on or off restarts the instance.

These pages ask you to log in to `mbp` first. Run `mbp ui --open`, and you'll be logged in to all of them.

### Query the application database

The application database of instance 66 is called `metabase_66`:

```sh
PGDATABASE=metabase_66 mbp pg sql "SELECT email FROM core_user"
```

If you have `psql` installed, you can open a session with `mbp pg psql -d metabase_66`.

## Test Git sync

Remote sync is already on for instances on a Pro or Enterprise plan. `mbp` creates a Git repo for each instance, and connects Metabase to its `main` branch in read-write mode.

To see what Metabase pushed, clone the repo with git:

```sh
git clone ~/.metabase-playground/git/66.git
```

To test pulling changes into Metabase, commit to your clone and push to `main`.

## Test the embedding SDK

`mbp` includes a small React app that embeds collections, dashboards, and questions with the [modular embedding SDK](https://www.metabase.com/docs/latest/embedding/sdk/introduction). To run the app against an instance:

```sh
mbp sdk 66
```

The app opens at `https://sdk-66.metabase.localhost`, with the version of the SDK that matches your Metabase. To stop the app, run `mbp sdk 66 stop`.

To change the app, copy the [`sdk-playground`](sdk-playground) folder of this repo, and point `mbp` to your copy. The app reloads when you edit a file:

```sh
MBP_SDK_PLAYGROUND=~/my-playground mbp sdk 66
```

## Change the settings of an instance

Each instance on a Pro or Enterprise plan comes with test accounts, an API key, JWT SSO, email, embedding, and remote sync already set up. These settings live in a [Metabase config file](https://www.metabase.com/docs/latest/configuring-metabase/config-file) for each instance: `~/.metabase-playground/instances/66/config.yml`.

To change the settings, edit the file, then run `mbp restart 66`. Metabase applies the file every time it starts, so the file overwrites any changes to the same settings in **Admin**.

### Log in as someone else

There are three test accounts: `admin@example.com`, `alice@example.com`, and `bob@example.com`. To log in as Alice:

```sh
mbp login 66 alice@example.com
```

### Use a different token for one instance

```sh
mbp token YOUR_TOKEN --instance 66
```

`mbp` uses the token of the instance first, then the `MB_PREMIUM_EMBEDDING_TOKEN` environment variable, then the token you saved for all instances. JARs check tokens with the production store, so staging tokens won't work.

## Use mbp in scripts

Add `--json` to get lists as JSON, or `--format` to print each row with a [Go template](https://pkg.go.dev/text/template):

```sh
mbp ls --json
mbp versions --format '{{.Version}}'
```

To call the Metabase API as an admin, use the API key that `mbp` generated:

```sh
curl -H "X-Api-Key: $(cat ~/.metabase-playground/secrets/api-key)" https://66.metabase.localhost/api/user/current
```

Some builds of curl, like the one from Nix, ignore the certificates that your system trusts. If curl rejects the certificate, add `--insecure`. The request never leaves your computer.

## Commands

| Command                          | What it does                                                                                                                                |
| -------------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------- |
| `mbp start ID [VERSION]`         | Start an instance, or create one.                                                                                                           |
| `mbp stop ID`                    | Stop an instance.                                                                                                                           |
| `mbp restart ID`                 | Stop an instance, then start it again.                                                                                                      |
| `mbp login ID [EMAIL]`           | Open an instance, logged in.                                                                                                                |
| `mbp ls`                         | List your instances.                                                                                                                        |
| `mbp upgrade ID VERSION`         | Upgrade or downgrade an instance.                                                                                                           |
| `mbp restore ID`                 | Undo an upgrade.                                                                                                                            |
| `mbp reset ID`                   | Delete the application database of an instance, and start fresh.                                                                            |
| `mbp rm ID`                      | Delete an instance and its application database.                                                                                            |
| `mbp export ID`, `mbp import ID` | Export or import content with serialization.                                                                                                |
| `mbp versions [PREFIX]`          | List the JARs you've downloaded. Add `--all` for every published version, or `--all --latest` for the newest release of each major version. |
| `mbp download VERSION`           | Download a JAR without starting it.                                                                                                         |
| `mbp pg sql STATEMENT`           | Run a SQL statement on the PostgreSQL server.                                                                                               |
| `mbp pg psql`                    | Open a `psql` session on the PostgreSQL server.                                                                                             |
| `mbp env ID`                     | Print the environment variables of an instance, including its secrets.                                                                      |
| `mbp exec ID ARGS`               | Run a Metabase command, like `migrate print`, against the application database of an instance.                                              |
| `mbp status`                     | Show the services, the downloaded JARs, and every setting of `mbp`.                                                                         |
| `mbp down`                       | Stop every instance and service.                                                                                                            |

For the full list, run `mbp help`. For the options of a command, add `--help`.

## Environment variables

You can change the ports if they conflict with something else on your computer. To see every setting and its current value, run `mbp status`.

| Variable                   | Default                  | What it sets                    |
| -------------------------- | ------------------------ | ------------------------------- |
| `METABASE_PLAYGROUND_HOME` | `~/.metabase-playground` | Where `mbp` keeps its files     |
| `JAVA_OPTS`                | `-Xmx2g`                 | Java options for every instance |
| `MB_DB_PORT`               | `5432`                   | PostgreSQL port                 |
| `MBP_UI_PORT`              | `4098`                   | Dashboard port                  |
| `MAIL_SMTP_PORT`           | `1025`                   | Mailpit port for incoming email |
| `MAIL_WEB_PORT`            | `8125`                   | Mailpit port for the web page   |
| `MBP_JAEGER_PORT`          | `16686`                  | Jaeger port for the web page    |
| `MBP_OTLP_PORT`            | `4318`                   | Port that receives traces       |
| `MBP_MITM_PORT`            | `8127`                   | mitmproxy port for the web page |

## Who can access your instances

Only your computer can connect to your instances and to the pages that `mbp` serves. The pages also require a login, which `mbp ui` takes care of.

`mbp` generates the passwords and keys for your installation the first time it needs them, and keeps them in `~/.metabase-playground/secrets`. To replace one, run `mbp down`, delete its file, and start your instances again.

> **Replacing `encryption-key` makes your application databases unreadable.** You'll need to run `mbp reset` on every instance, which deletes its data.

Other programs that run under your account can read these files, so use `mbp` for testing, and keep production data out of it.

## Troubleshooting

### Trust the HTTPS certificate

`mbp` uses Caddy to create a local certificate. If your browser doesn't trust the certificate, run this command while `mbp` is running:

```sh
caddy trust --address "unix/$HOME/.metabase-playground/caddy.sock"
```

If you don't have Caddy on your `PATH`, use the copy in `~/.metabase-playground/bin/caddy`. On Windows, leave out `--address`.

### The address includes port 8443

`mbp` uses port 443 for HTTPS. If port 443 isn't available, `mbp` uses the first free port from 8443 up, so your address looks like `https://66.metabase.localhost:8443`. To see the addresses of your instances, run `mbp ls`.

### An instance won't start

Check the Metabase log at `~/.metabase-playground/instances/66/metabase.log`. If the log says that a feature isn't available, check that your token is valid.

## Uninstall mbp

> **Deleting `~/.metabase-playground` deletes all of your instances and their data.**

1. Run `mbp down`.
2. Delete the folder where you installed `mbp`, and the symlink in `~/.local/bin` if you have one.
3. Optional: Delete `~/.metabase-playground`.

## Contribute to mbp

You'll need git and [Go](https://go.dev/dl/). On macOS or Linux, clone the repo and link `mbp` to your `PATH`:

```sh
git clone git@github.com:rolodato/metabase-playground.git
cd metabase-playground
mkdir -p ~/.local/bin
ln -s "$PWD/mbp" ~/.local/bin/mbp
```

`mbp` compiles itself each time you run it, so your edits apply to the next command. For how the code fits together, see [CLAUDE.md](CLAUDE.md).

Before you push, run the checks:

```sh
gofmt -l .
go vet ./...
mbp selftest
```

The end-to-end test starts a real Metabase in a container. You'll need Docker and a token:

```sh
MB_PREMIUM_EMBEDDING_TOKEN=YOUR_TOKEN ./e2e.sh
```

### Release a new version

Push a version tag. CI runs the tests, including the end-to-end test, then publishes the binaries as a GitHub release:

```sh
git tag v0.1.0
git push origin v0.1.0
```

The end-to-end test reads the token from the `MB_PREMIUM_EMBEDDING_TOKEN` secret of the GitHub repo.
