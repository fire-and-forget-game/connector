#!/bin/sh
# Installs faf-connector from the GitHub releases (Linux, macOS, Git Bash/MSYS).
# Run it again to update.
#
#
#   curl -fsSL https://fire-and-forget.app/connector | sh
#
# Environment:
#   FAF_VERSION      release tag to install, e.g. v0.1.0 (default: latest)
#   FAF_INSTALL_DIR  where to put the binary (default: /usr/local/bin if
#                    writable, else ~/.local/bin)
set -eu

REPO=fire-and-forget-game/connector

say() { printf 'faf: %s\n' "$*" >&2; }
fail() {
	say "error: $*"
	exit 1
}

download() { # url dest
	curl -fsSL --proto '=https' --tlsv1.2 -o "$2" "$1"
}

sha256() {
	if command -v sha256sum >/dev/null 2>&1; then
		sha256sum "$1" | cut -d' ' -f1
	elif command -v shasum >/dev/null 2>&1; then
		shasum -a 256 "$1" | cut -d' ' -f1
	else
		fail "needs sha256sum or shasum to verify the download"
	fi
}

main() {
	case $(uname -s) in
	Linux) os=linux ;;
	Darwin) os=darwin ;;
	MINGW* | MSYS* | CYGWIN*) os=windows ;;
	*) fail "unsupported OS: $(uname -s) (Linux, macOS and Windows are supported)" ;;
	esac

	case $(uname -m) in
	x86_64 | amd64) arch=amd64 ;;
	aarch64 | arm64) arch=arm64 ;;
	armv6* | armv7* | armhf | arm) arch=arm ;;
	i386 | i486 | i586 | i686 | x86) arch=386 ;;
	riscv64) arch=riscv64 ;;
	*) fail "unsupported architecture: $(uname -m) (amd64, arm64, arm, 386 and riscv64 are supported)" ;;
	esac

	# A 32-bit userland on a 64-bit kernel reports the kernel's architecture.
	if [ "$os" = linux ] && [ "$arch" = arm64 ] && [ "$(getconf LONG_BIT 2>/dev/null)" = 32 ]; then
		arch=arm
	fi
	if [ "$os" = linux ] && [ "$arch" = amd64 ] && [ "$(getconf LONG_BIT 2>/dev/null)" = 32 ]; then
		arch=386
	fi

	case $os-$arch in
	darwin-arm | darwin-386 | darwin-riscv64 | windows-riscv64)
		fail "no release for $os/$arch" ;;
	esac

	# A shell under Rosetta reports x86_64 on Apple silicon; take the native build.
	if [ "$os" = darwin ] && [ "$(sysctl -n sysctl.proc_translated 2>/dev/null)" = 1 ]; then
		arch=arm64
	fi

	ext=
	[ "$os" = windows ] && ext=.exe
	asset=faf-connector-$os-$arch$ext

	version=${FAF_VERSION:-latest}
	if [ "$version" = latest ]; then
		base=https://github.com/$REPO/releases/latest/download
	else
		base=https://github.com/$REPO/releases/download/$version
	fi

	tmp=$(mktemp -d)
	trap 'rm -rf "$tmp"' EXIT INT TERM

	say "downloading $asset ($version)"
	download "$base/$asset" "$tmp/$asset" || fail "could not download $base/$asset"
	download "$base/SHA256SUMS" "$tmp/SHA256SUMS" || fail "could not download $base/SHA256SUMS"

	want=$(awk -v f="$asset" '$2 == f { print $1 }' "$tmp/SHA256SUMS")
	[ -n "$want" ] || fail "$asset is not listed in SHA256SUMS"
	got=$(sha256 "$tmp/$asset")
	[ "$got" = "$want" ] || fail "checksum mismatch for $asset (expected $want, got $got)"

	if [ -n "${FAF_INSTALL_DIR:-}" ]; then
		dir=$FAF_INSTALL_DIR
	elif [ -w /usr/local/bin ]; then
		dir=/usr/local/bin
	else
		dir=$HOME/.local/bin
	fi

	mkdir -p "$dir"
	chmod 755 "$tmp/$asset"
	mv -f "$tmp/$asset" "$dir/faf-connector$ext"

	say "installed $("$dir/faf-connector$ext" --version 2>&1 || echo "$version") to $dir/faf-connector$ext"

	case ":$PATH:" in
	*":$dir:"*) ;;
	*) say "$dir is not on your PATH; add it, e.g.: export PATH=\"$dir:\$PATH\"" ;;
	esac

	command -v kubectl >/dev/null 2>&1 || say "the connector also needs kubectl: https://kubernetes.io/docs/tasks/tools/"
	say "next: run faf-connector (it asks for your token), or the command shown in the game"
}

main "$@"
