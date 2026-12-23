# mbp

Run several versioned Metabase instances on your computer, without Docker. Each one is at
`https://<id>.metabase.localhost`, with Postgres, mail, tracing, SSO login and an SDK playground.

## Install

### From a release

You need git (on Linux, also `xz`: package `xz-utils` or `xz`). You do not need Go.

macOS and Linux:

```sh
curl -fsSL https://raw.githubusercontent.com/rolodato/metabase-playground/main/install.sh | sh
```

Windows, in PowerShell:

```powershell
irm https://raw.githubusercontent.com/rolodato/metabase-playground/main/install.ps1 | iex
```

To update, run the same line again (on Windows, after `mbp down`). The files go to `~/.local/opt/mbp`, with a symlink in
`~/.local/bin`; on Windows, to `%LOCALAPPDATA%\Programs\mbp`, which the script adds to your `PATH`. To uninstall, run
`mbp down` and delete them. The state is in `~/.metabase-playground`.

### From source

You need [Go](https://go.dev/dl/) (the version in `go.mod`, or 1.21+, which downloads it) and git. On Linux you also need
`xz` (package `xz-utils` or `xz`).

```sh
git clone git@github.com:rolodato/metabase-playground.git
cd metabase-playground
mkdir -p ~/.local/bin
ln -s "$PWD/mbp" ~/.local/bin/mbp   # ~/.local/bin must be on your PATH
mbp selftest                        # prints "ok"
```

To update, run `git pull`. The next `mbp` command uses the new code.

macOS is the platform in daily use. CI tests a real instance on Linux and Windows before each release. On
Windows, use the release: the `mbp` launcher of a source checkout is a shell script.

### Shell completion

Completes commands, flags, instance ids, downloaded versions and backups. Run the line for your shell once, then
open a new shell:

```sh
mbp completion fish > ~/.config/fish/completions/mbp.fish
echo 'source <(mbp completion zsh)' >> ~/.zshrc     # after compinit
echo 'source <(mbp completion bash)' >> ~/.bashrc   # needs the bash-completion package
```

On Windows, add `mbp completion powershell | Out-String | Invoke-Expression` to your `$PROFILE`.

## Use

```sh
mbp token <token>   # save your premium token, once
mbp start 66        # download the newest Metabase 66 and start it
mbp login 66        # open it, logged in as the admin
mbp ui              # print a login URL for the dashboard (--open opens it)
mbp mitm 66 on      # show its outbound HTTP requests at https://mitm.metabase.localhost
mbp ls              # list the instances
mbp down            # stop everything
mbp help
```

The first start downloads what is missing (Java, Caddy, Postgres, mailpit, the Metabase jar): about 1 GB. Caddy uses
its own certificate authority. If the browser does not trust it, run `caddy trust` (or the one in
`~/.metabase-playground/bin/caddy/`) while `mbp` runs, with
`--address "unix/$HOME/.metabase-playground/caddy.sock"`.

Enterprise jars (`v1.*`) need a Metabase premium token, and do not start without one. Metabase checks it with the
production store, so a staging token does not work. `mbp token <token> --instance 66` saves one for instance 66 only.
The order is: the instance's token, `MB_PREMIUM_EMBEDDING_TOKEN`, the token for all instances. OSS jars (`v0.*`) need none.

All state is in `~/.metabase-playground`.

## Security

Only this computer can connect. The dashboard, mailpit, Jaeger, the captured requests and the test SSO login need a token; `mbp ui` prints a one-time URL that logs your browser
in. The credentials are generated for each installation, in `~/.metabase-playground/secrets`:

| File | Use |
|---|---|
| `token` | the dashboard API: `curl -H "Authorization: Bearer $(cat ~/.metabase-playground/secrets/token)" http://localhost:4098/api/state` |
| `api-key` | the admin API key of every instance (`X-Api-Key`) |
| `password` | the password of `admin@example.com`, `alice@example.com` and `bob@example.com` (password login is off: set `enable-password-login: true` in an instance's config to use it) |
| `jwt` | the key that signs SSO logins |
| `postgres` | the password of the Postgres superuser `metabase` |
| `premium-token` | your premium token (not generated; `mbp token` writes it) |
| `encryption-key` | encrypts the secrets in the application databases; with a new key, `mbp reset` every instance |

To replace one, run `mbp down`, delete the file, and start again.

Postgres is at `localhost:5432` and needs the password on every connection. `mbp pg psql` (needs `psql`) and
`mbp pg sql '<statement>'` log in for you.

This does not protect against a program that runs as your user and can read these files. While the SDK playground runs, its backend signs a login for its test user for anyone who asks.

## Release

Every push runs the format check, `go vet` and `mbp selftest`. To publish binaries, push a tag. CI then also runs the
end-to-end test (`e2e.sh`), and publishes only if it passes. The test needs the repository secret
`MB_PREMIUM_EMBEDDING_TOKEN`:

```sh
git tag v0.1.0 && git push origin v0.1.0
```

To run the end-to-end test without a release, use `gh workflow run ci.yml`, or `./e2e.sh` on your computer (needs Docker, and
`MB_PREMIUM_EMBEDDING_TOKEN` in the environment).
