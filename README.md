# mbp - Metabase Playground

A CLI and web UI to deploy, manage, and inspect Metabase instances on your machine for testing.

- **No Docker**: Metabase and the services it needs run as native processes.
- **Automatic downloads**: `mbp` downloads Java, PostgreSQL, and other dependencies when it needs them.
- **Ready to test**: SSO, email, embedding, HTTPS, and test accounts are set up out of the box, so you can try every feature that your token includes.
- **Git sync included**: Each instance syncs with its own local Git repo, so you can test [remote sync](https://www.metabase.com/docs/latest/data-modeling/semantic-layer/remote-sync) without a GitHub account or an access token.
- **Many versions at once**: Each instance has its own version, application database, and address, like `https://default.mbp.localhost`.
- **Built-in inspection**: See the logs, emails, traces, and outgoing HTTP requests of each instance.
- **Shortcuts for common tasks**: Look up Metabase releases with `mbp versions`, query an application database with `mbp sql`, log in as any test account with `mbp login`, or move content between instances with `mbp export` and `mbp import`.

## Quick start

You'll need a token for a Metabase [Pro or Enterprise plan](https://www.metabase.com/pricing). If you don't have a token, you can [start without one](#start-without-a-token) or [run Metabase OSS](#run-metabase-oss).

1. [Install `mbp`](#install-mbp).

2. Save your token:

   ```sh
   mbp token YOUR_TOKEN
   ```

3. Start the latest release of Metabase:

   ```sh
   mbp start latest
   ```

   The first start downloads about 1 GB.

4. Open your new Metabase, logged in as an admin:

   ```sh
   mbp login
   ```

When you're done, stop everything with `mbp down`. Your data will still be there the next time you start.

If your browser doesn't trust the certificate, see [Trust the HTTPS certificate](#trust-the-https-certificate).

## Install mbp

### Install on macOS

With [Homebrew](https://brew.sh):

```sh
brew tap rolodato/mbp https://github.com/rolodato/metabase-playground && brew install --HEAD rolodato/mbp/mbp
```

Homebrew builds `mbp` from the latest commit on `main`. To update, run `mbp down`, then `brew upgrade --fetch-HEAD mbp`.

### Install on Linux, or without Homebrew

```sh
curl -fsSL https://raw.githubusercontent.com/rolodato/metabase-playground/main/install.sh | sh
```

The script installs `mbp` in `~/.local/opt/mbp` and adds a symlink to `~/.local/bin`. If `mbp` isn't on your `PATH` after that, the script also adds a symlink to `/usr/local/bin`, and `sudo` might ask for your password.

### Install on Windows

In PowerShell, run:

```powershell
irm https://raw.githubusercontent.com/rolodato/metabase-playground/main/install.ps1 | iex
```

The script installs `mbp` in `%LOCALAPPDATA%\Programs\mbp` and adds that folder to your `PATH`.

### Set up shell completion

`mbp` can complete commands, instance names, and versions. Run the line for your shell, then open a new terminal:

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

Every command works on an instance called `default`. To work on another instance, pass its name with `--name`, or `-n` for short:

```sh
mbp start 65 -n old
mbp login -n old
mbp stop -n old
```

The name is part of the address: `https://old.mbp.localhost`. A name can have up to 54 lowercase letters, numbers, and hyphens.

To run several commands on the same instance, set `MBP_INSTANCE`:

```sh
export MBP_INSTANCE=old
```

To see your instances, run `mbp ls`. You can also manage them in a browser: to open the dashboard, run `mbp ui --open`.

### Choose a version

`mbp start` creates the instance if it doesn't exist yet. The version can be:

- `latest`: the latest release of Metabase Enterprise.
- `lts`: the latest Metabase Enterprise release with [long-term support](https://www.metabase.com/version-support).
- A major version, like `66`, or the start of a release, like `66.2`.
- An exact release, like `v1.66.2`.
- The URL of a [Metabase pull request](#run-a-pull-request).

To start an existing instance without giving its version, run `mbp restart`.

To move an existing instance to another version, [upgrade it](#test-an-upgrade).

To see which versions you can run, use `mbp versions --all`, or `mbp versions --all 66` for a single major version.

### Start without a token

Metabase Enterprise starts without a token, but `mbp` can't set up SSO, email, or the test accounts, so `mbp login` won't work. Go to the address of the instance and set up Metabase in your browser.

To add a token later, save it and restart the instance:

```sh
mbp token YOUR_TOKEN
mbp restart
```

`mbp` then sets up everything, and turns off password login. To log in to an account you created before, use `mbp login you@example.com`. Save the token with `mbp token`, not in Metabase's admin settings, because `mbp` doesn't see a token you save there.

### Run Metabase OSS

Add `--oss`, or use `latest-oss`, `lts-oss`, or a version that starts with `v0` instead of `v1`, like `v0.66`. You don't need a token:

```sh
mbp start latest --oss -n oss
```

Metabase OSS doesn't support config files or JWT SSO, so `mbp login` won't work. Go to `https://oss.mbp.localhost` and set up Metabase in your browser.

### Run a pull request

To try a Metabase pull request, use its URL as the version:

```sh
mbp start https://github.com/metabase/metabase/pull/12345
mbp login -n pr-12345
```

`mbp` downloads the Enterprise JAR that Metabase's CI built for the newest commit, and creates an instance called `pr-12345`. For Metabase OSS, add `--oss`: the instance is then called `pr-12345-oss`. To choose another name, add `-n NAME` or set `MBP_INSTANCE`. The JAR contains the pull request merged into its base branch, as it was when CI ran. CI doesn't build a JAR for every pull request, for example when only the docs change, and deletes old ones.

GitHub only lets you download CI builds when you're logged in. If git can already log in to `https://github.com`, there's nothing to set up: `mbp` asks git's credential helper for the token. SSH keys don't work for this. If git has no login:

- With the [GitHub CLI](https://cli.github.com), run `gh auth login`, then `gh auth setup-git`.
- Without it, [create a classic token](https://github.com/settings/tokens) with the `repo` scope, and set `GH_TOKEN` or `GITHUB_TOKEN`.

After a new commit, run the same `mbp start` command again. It prints the `mbp upgrade` command that moves the instance to the new build.

> A pull request can contain anyone's code, and it runs under your account. Check who wrote it first.

## Test an upgrade

To see which migrations an upgrade would run, without changing anything, add `--dry-run`:

```sh
mbp upgrade 66 --dry-run
```

To upgrade, run the command without `--dry-run`. `mbp` shows you the migrations and asks before it continues, then backs up the application database and starts the new version.

To undo the upgrade, restore the backup:

```sh
mbp restore
```

> **You'll lose any changes you made after the upgrade.** Restoring replaces the application database with the backup.

You can also downgrade with `mbp upgrade`, but only to the previous major version that the instance ran.

## See what Metabase is doing

- **Email**: Mailpit catches every email that your instances send. Go to `https://mailpit.mbp.localhost`.
- **Outgoing requests**: Run `mbp mitm on`, then go to `https://mitm.mbp.localhost` to see the HTTP requests that Metabase makes, with their headers and bodies.
- **Traces**: Run `mbp profile on`, then go to `https://jaeger.mbp.localhost` to see API requests, background jobs, and the SQL they run.

Turning request capture or tracing on or off restarts the instance.

These pages ask you to log in to `mbp` first. Run `mbp ui --open`, and you'll be logged in to all of them.

### Query the application database

```sh
mbp sql "SELECT email FROM core_user"
```

If you have `psql` installed, you can open a session with `mbp pg psql -d metabase_default`. The name of each application database is `metabase_` and the name of the instance, with underscores in place of hyphens.

## Set environment variables on an instance

Instances, and the services that `mbp` starts, don't get the environment variables of your shell. To set one, add `-e` when you start or restart an instance:

```sh
mbp start 66 -n pool -e MB_JDBC_DATA_WAREHOUSE_MAX_CONNECTION_POOL_SIZE=1
mbp restart -e MB_JDBC_DATA_WAREHOUSE_MAX_CONNECTION_POOL_SIZE=1
```

`mbp` keeps the variable for every later start of that instance. To remove it, run `mbp restart -e NAME=`. To keep a secret out of your shell history, use `-e NAME` without a value, and `mbp` takes the value from your shell.

## Test Git sync

Remote sync is already on for instances on a Pro or Enterprise plan. `mbp` creates a Git repo for each instance, and connects Metabase to its `main` branch in read-write mode.

To see what Metabase pushed, clone the repo with git:

```sh
git clone ~/.metabase-playground/git/default.git
```

To test pulling changes into Metabase, commit to your clone and push to `main`.

## Test the embedding SDK

`mbp` includes a small React app that embeds collections, dashboards, and questions with the [modular embedding SDK](https://www.metabase.com/docs/latest/embedding/sdk/introduction). To run the app against an instance:

```sh
mbp sdk
```

The app opens at `https://sdk-default.mbp.localhost`, with the version of the SDK that matches your Metabase. To stop the app, run `mbp sdk stop`.

To change the app, copy the [`sdk-playground`](sdk-playground) folder of this repo, and point `mbp` to your copy. The app reloads when you edit a file:

```sh
MBP_SDK_PLAYGROUND=~/my-playground mbp sdk
```

## Change the settings of an instance

Each instance on a Pro or Enterprise plan comes with test accounts, an API key, JWT SSO, email, embedding, and remote sync already set up. These settings live in a [Metabase config file](https://www.metabase.com/docs/latest/configuring-metabase/config-file) for each instance: `~/.metabase-playground/instances/default/config.yml`.

To change the settings, edit the file, then run `mbp restart`. Metabase applies the file every time it starts, so the file overwrites any changes to the same settings in **Admin**.

### Log in as someone else

There are three test accounts: `admin@example.com`, `alice@example.com`, and `bob@example.com`. To log in as Alice:

```sh
mbp login alice@example.com
```

### Use a different token for one instance

```sh
mbp token YOUR_TOKEN -n old
```

`mbp` uses the token of the instance first, then the token you saved for all instances. JARs check tokens with the production store, so staging tokens won't work.

## Use mbp in scripts

Add `--json` to get lists as JSON, or `--format` to print each row with a [Go template](https://pkg.go.dev/text/template):

```sh
mbp ls --json
mbp versions --format '{{.Version}}'
```

To call the Metabase API as an admin, use the API key that `mbp` generated:

```sh
curl -H "X-Api-Key: $(cat ~/.metabase-playground/secrets/api-key)" https://default.mbp.localhost/api/user/current
```

Some builds of curl, like the one from Nix, ignore the certificates that your system trusts. If curl rejects the certificate, add `--insecure`. The request never leaves your computer.

## Commands

Commands that work on an instance use `default`, unless you add `-n NAME`.

| Command                    | What it does                                                                                                                                |
| -------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------- |
| `mbp start VERSION`        | Start an instance, or create one.                                                                                                           |
| `mbp stop`                 | Stop an instance.                                                                                                                           |
| `mbp restart`              | Stop an instance, then start it again.                                                                                                      |
| `mbp login [EMAIL]`        | Open an instance, logged in.                                                                                                                |
| `mbp ls`                   | List your instances.                                                                                                                        |
| `mbp upgrade VERSION`      | Upgrade or downgrade an instance.                                                                                                           |
| `mbp restore`              | Undo an upgrade.                                                                                                                            |
| `mbp reset`                | Delete the application database of an instance, and start fresh.                                                                            |
| `mbp rm`                   | Delete an instance and its application database.                                                                                            |
| `mbp export`, `mbp import` | Export or import content with serialization.                                                                                                |
| `mbp versions [PREFIX]`    | List the JARs you've downloaded. Add `--all` for every published version, or `--all --latest` for the newest release of each major version. |
| `mbp download VERSION`     | Download a JAR without starting it.                                                                                                         |
| `mbp sql STATEMENT`        | Run a SQL statement on the application database of an instance.                                                                             |
| `mbp pg psql`              | Open a `psql` session on the PostgreSQL server.                                                                                             |
| `mbp env`                  | Print the environment variables of an instance, including its secrets.                                                                      |
| `mbp exec ARGS`            | Run a Metabase command, like `migrate print`, against the application database of an instance.                                              |
| `mbp status`               | Show the services, the downloaded JARs, and every setting of `mbp`.                                                                         |
| `mbp down`                 | Stop every instance and service.                                                                                                            |

For the full list, run `mbp help`. For the options of a command, add `--help`.

## Environment variables

You can change the ports if they conflict with something else on your computer. To see every setting and its current value, run `mbp status`.

| Variable                   | Default                  | What it sets                    |
| -------------------------- | ------------------------ | ------------------------------- |
| `MBP_INSTANCE`             | `default`                | Instance that commands work on  |
| `METABASE_PLAYGROUND_HOME` | `~/.metabase-playground` | Where `mbp` keeps its files     |
| `JAVA_OPTS`                | `-Xmx2g`                 | Java options for every instance |
| `MB_DB_PORT`               | `5432`                   | PostgreSQL port                 |
| `MBP_UI_PORT`              | `4098`                   | Dashboard port                  |
| `MAIL_SMTP_PORT`           | `1025`                   | Mailpit port for incoming email |
| `MAIL_WEB_PORT`            | `8125`                   | Mailpit port for the web page   |
| `MBP_JAEGER_PORT`          | `16686`                  | Jaeger port for the web page    |
| `MBP_OTLP_PORT`            | `4318`                   | Port that receives traces       |
| `MBP_MITM_PORT`            | `8127`                   | mitmproxy port for the web page |
| `GH_TOKEN`, `GITHUB_TOKEN` | the login that git has   | Token to run a pull request     |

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

`mbp` uses port 443 for HTTPS. If port 443 isn't available, `mbp` uses the first free port from 8443 up, so your address looks like `https://default.mbp.localhost:8443`. To see the addresses of your instances, run `mbp ls`.

### An instance won't start

Check the Metabase log at `~/.metabase-playground/instances/default/metabase.log`. If the log says that a feature isn't available, check that your token is valid.

## Uninstall mbp

> **Deleting `~/.metabase-playground` deletes all of your instances and their data.**

1. Run `mbp down`.
2. If you installed with Homebrew, run `brew uninstall mbp && brew untap rolodato/mbp`. Otherwise, delete the folder where you installed `mbp`, and its symlinks in `~/.local/bin` and `/usr/local/bin` if you have them.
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

The end-to-end test starts a real Metabase in a container. You'll need Docker:

```sh
./e2e.sh
```

### Release a new version

Push a version tag. CI runs the tests, including the end-to-end test, then publishes the binaries as a GitHub release:

```sh
git tag v0.1.0
git push origin v0.1.0
```
