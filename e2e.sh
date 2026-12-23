#!/bin/sh
# End-to-end test: install mbp on an empty box, start an OSS instance, set it up through Caddy,
# run a query on Postgres, stop everything. OSS, so it needs no premium token; it does not test config.yml and SSO.
#
#	./e2e.sh [version]          in a new Linux container (Debian + Go + git + xz); needs Docker
#	./e2e.sh --here [version]   on this machine: CI on Windows (Git Bash). All state is in a temp dir,
#	                            but the ports are mbp's own, so it refuses to run next to a running mbp
#	E2E_CACHE= ./e2e.sh         nothing cached: every download is part of the test
#
# Only downloads (jars, runtimes, Go modules and build cache) survive between container runs, in the
# docker volume (or directory) $E2E_CACHE; --here keeps jars and runtimes in $E2E_DOWNLOADS, if set. The container publishes no port, so it can run next to the host's mbp.
set -eu
src=$(cd "$(dirname "$0")" && pwd)
here=
[ "${1-}" != --here ] || { here=1; shift; }
version=${1:-v0.66.2}

if [ -z "$here" ]; then
	cache=${E2E_CACHE-mbp-e2e-cache}
	# an empty $cache makes "/cache" an anonymous volume, which --rm deletes.
	# Postgres refuses to run as root, hence the user; mbp unpacks it with `tar -xJ`, which needs xz.
	exec docker run --rm --init -v "$src:/src:ro" -v "${cache:+$cache:}/cache" golang:1.27-trixie sh -euc '
		{ apt-get update && apt-get install -y --no-install-recommends xz-utils; } >/tmp/apt.log 2>&1 || { cat /tmp/apt.log; exit 1; }
		useradd -m dev
		mkdir -p /cache/jars /cache/bin
		find /cache/jars /cache/bin -maxdepth 1 -name "*.part" -delete # left by an interrupted run
		chown dev /cache /cache/jars /cache/bin
		export HOME=/home/dev GOMODCACHE=/cache/gomod GOCACHE=/cache/gobuild E2E_DOWNLOADS=/cache
		cd
		exec setpriv --reuid=dev --regid=dev --init-groups /src/e2e.sh --here "$1"' sh "$version"
fi

# mbp takes a listener on the instance's port for the instance, so it would test (and then stop) yours
if curl -s -o /dev/null http://127.0.0.1:4098/; then
	echo "mbp is running on this machine; stop it first (mbp down)" >&2
	exit 1
fi

tmp=$(mktemp -d)
case $(uname -s) in
MINGW* | MSYS*) windows=1 tmp=$(cygpath -m "$tmp") ;; # C:/..., for mbp and what it starts
*) windows= ;;
esac
id=default
state=$tmp/state
export METABASE_PLAYGROUND_HOME="$state" XDG_DATA_HOME="$tmp/data" # Caddy's CA goes under the latter, on every OS
finish() {
	rc=$?
	trap - EXIT
	if [ $rc != 0 ]; then
		echo "FAIL (exit $rc)"
		for f in "$state/pg/postgres.log" "$state/instances/$id/metabase.log" "$state/mbp.log"; do
			[ ! -f "$f" ] || { echo "== $f"; grep -v "^[[:space:]]*at " "$f" | tail -n 60; } # no Java stack frames
		done
	fi
	mbp down >"$tmp/down.log" 2>&1 || { cat "$tmp/down.log"; [ $rc != 0 ] || rc=1; }
	rm -rf "$tmp" || true # Windows: a file can still be locked
	[ $rc != 0 ] || echo PASS
	exit $rc
}
trap finish EXIT
mkdir -p "$state" "$tmp/bin"
if [ -n "${E2E_DOWNLOADS-}" ]; then # a dir that keeps the jars and the runtimes
	mkdir -p "$E2E_DOWNLOADS/jars" "$E2E_DOWNLOADS/bin"
	# MSYS: Git Bash's ln copies, unless told to make a real symlink (needs admin or Developer Mode)
	MSYS=winsymlinks:nativestrict ln -s "$E2E_DOWNLOADS/jars" "$E2E_DOWNLOADS/bin" "$state"
fi

# the install, as in README.md: a release archive on Windows, the symlinked launcher elsewhere
if [ -n "$windows" ]; then
	"$src/package.sh" "$tmp/dist" windows-amd64
	(cd "$tmp" && tar -xzf dist/mbp-windows-amd64.tar.gz)
	PATH=$(cygpath -u "$tmp")/mbp-windows-amd64:$PATH
else
	ln -s "$src/mbp" "$tmp/bin/mbp"
	PATH=$tmp/bin:$PATH
fi

mbp start "$version"
base=$(mbp ls -f '{{.URL}}') # with the port, when 443 is not available

# curl resolves *.localhost to loopback itself; trusting only Caddy's root checks its TLS too.
# --ssl-no-revoke: Windows' Schannel wants a revocation list, which a local CA has not.
web() { curl -fsS --max-time 60 --ssl-no-revoke --cacert "$XDG_DATA_HOME/caddy/pki/authorities/local/root.crt" -b "$tmp/cookies" -c "$tmp/cookies" "$@"; }
expect() { case $2 in *"$1"*) echo "ok: $3" ;; *) echo "not ok: $3: $2"; exit 1 ;; esac; }
json() { web -H 'Content-Type: application/json' "$@"; }

setup=$(web "$base/api/session/properties" | grep -o '"setup-token":"[^"]*"' | cut -d'"' -f4)
json -o /dev/null "$base/api/setup" -d "{\"token\":\"$setup\",\"prefs\":{\"site_name\":\"e2e\"},
	\"user\":{\"first_name\":\"Admin\",\"last_name\":\"E2E\",\"email\":\"admin@example.com\",\"password\":\"$(cat "$state/secrets/password")\"}}"
expect '"email":"admin@example.com"' "$(web "$base/api/user/current")" "setup and session cookie (Caddy)"
expect "\"tag\":\"$version\"" "$(web "$base/api/session/properties")" "runs $version"
db=$(json "$base/api/database" -d "{\"name\":\"e2e\",\"engine\":\"postgres\",\"details\":{\"host\":\"localhost\",\"port\":5432,
	\"dbname\":\"postgres\",\"user\":\"metabase\",\"password\":\"$(cat "$state/secrets/postgres")\"}}" | grep -o '"id":[0-9]*' | head -n 1 | cut -d: -f2)
expect '"rows":[[42]]' "$(json "$base/api/dataset" \
	-d "{\"database\":$db,\"type\":\"native\",\"native\":{\"query\":\"SELECT 42\"}}")" "query on Postgres"
expect "\"$id\"" "$(web -H "Authorization: Bearer $(cat "$state/secrets/token")" "https://${base#"https://$id."}/api/state")" "dashboard API lists the instance"
