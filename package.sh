#!/bin/sh
# package.sh <dir> [<os>-<arch>]: the release archives (or only that one), mbp-<os>-<arch>.tar.gz + SHA256SUMS. CI runs it on a v* tag.
# The binary reads config.yml and the log4j2 files from its own directory, so they ship with it.
set -eu
out=${1:?usage: package.sh <dir> [<os>-<arch>]}
mkdir -p "$out"
out=$(cd "$out" && pwd)
cd "$(dirname "$0")"
for t in ${2:-darwin-arm64 darwin-amd64 linux-arm64 linux-amd64 windows-amd64}; do
	d=$out/mbp-$t
	mkdir "$d"
	exe=mbp
	[ "$t" = windows-amd64 ] && exe=mbp.exe
	CGO_ENABLED=0 GOOS=${t%-*} GOARCH=${t#*-} go build -trimpath -ldflags="-s -w" -o "$d/$exe" .
	cp config.yml log4j2-mbp.xml log4j2-stderr.xml "$d"
	tar -czf "$d.tar.gz" -C "$out" "mbp-$t"
	rm -r "$d"
done
cd "$out"
if command -v sha256sum >/dev/null; then sha256sum ./*.tar.gz; else shasum -a 256 ./*.tar.gz; fi >SHA256SUMS
