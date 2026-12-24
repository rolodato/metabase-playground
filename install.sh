#!/bin/sh
# Installs the latest mbp release on macOS or Linux, or updates it:
#
#	curl -fsSL https://raw.githubusercontent.com/rolodato/metabase-playground/main/install.sh | sh
#
# The files go to ~/.local/opt/mbp, with a symlink in ~/.local/bin, and one in
# /usr/local/bin when mbp is not on the PATH (macOS does not have ~/.local/bin on it). MBP_INSTALL_URL is another place to download from (CI).
set -eu

fail() { echo "error: $*" >&2; exit 1; }
has() { command -v "$1" >/dev/null 2>&1; }
download() { # <file>
	echo "Downloading $url/$1 -> $tmp/$1"
	if has curl; then curl -fsSL -o "$tmp/$1" "$url/$1"; else wget -qO "$tmp/$1" "$url/$1"; fi || fail "download failed: $url/$1"
}

main() { # a function, so that a download of this script that breaks off runs nothing
	url=${MBP_INSTALL_URL:-https://github.com/rolodato/metabase-playground/releases/latest/download}
	opt=$HOME/.local/opt/mbp
	link=$HOME/.local/bin/mbp

	case $(uname -s) in
	Darwin) os=darwin ;;
	Linux) os=linux ;;
	*) fail "no mbp for $(uname -s); on Windows, use install.ps1" ;;
	esac
	case $(uname -m) in
	arm64 | aarch64) arch=arm64 ;;
	x86_64 | amd64) arch=amd64 ;;
	*) fail "no mbp for $(uname -m)" ;;
	esac
	# a shell under Rosetta says x86_64
	[ "$(sysctl -n sysctl.proc_translated 2>/dev/null || true)" != 1 ] || arch=arm64
	has curl || has wget || fail "curl or wget is needed"
	[ ! -e "$link" ] || [ -L "$link" ] || fail "$link exists and is not a symlink; move it away first"

	mkdir -p "$HOME/.local/opt" "$HOME/.local/bin"
	tmp=$(mktemp -d "$HOME/.local/opt/.mbp-install.XXXXXX") # beside $opt, so that mv is a rename
	trap 'rm -rf "$tmp"' EXIT
	name=mbp-$os-$arch
	download "$name.tar.gz"
	download SHA256SUMS
	want=$(sed -n "s|^\([0-9a-f]*\) .*$name\.tar\.gz\$|\1|p" "$tmp/SHA256SUMS")
	if has sha256sum; then got=$(sha256sum "$tmp/$name.tar.gz"); else got=$(shasum -a 256 "$tmp/$name.tar.gz"); fi
	[ -n "$want" ] && [ "$want" = "${got%% *}" ] || fail "the checksum of $name.tar.gz is not the one in SHA256SUMS"

	tar -xzf "$tmp/$name.tar.gz" -C "$tmp"
	rm -rf "$opt"
	mv "$tmp/$name" "$opt"
	old=$(readlink "$link" || true)
	[ -z "$old" ] || [ "$old" = "$opt/mbp" ] || echo "$link was a link to $old"
	ln -sf "$opt/mbp" "$link"
	echo "Installed $link -> $opt/mbp"

	[ $os != linux ] || has xz || echo "warning: mbp needs xz; install the package xz-utils or xz" >&2
	found=$(command -v mbp || true)
	if [ -z "$found" ]; then
		sys=/usr/local/bin
		echo "~/.local/bin is not on your PATH: linking $sys/mbp (sudo can ask for your password)"
		{ mkdir -p "$sys" && ln -s "$opt/mbp" "$sys/mbp"; } 2>/dev/null ||
			{ sudo mkdir -p "$sys" && sudo ln -s "$opt/mbp" "$sys/mbp"; } ||
			echo "warning: no link made; add this to your shell profile: export PATH=\"\$HOME/.local/bin:\$PATH\"" >&2
	elif [ "$(readlink "$found")" != "$opt/mbp" ]; then
		echo "warning: $found comes first on your PATH" >&2
	fi
}

main
