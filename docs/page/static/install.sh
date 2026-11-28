#!/bin/sh
# Harness installer for Linux and macOS.
#
#   curl -fsSL https://gurcuff91.github.io/harness/install.sh | sh
#
# It picks the release asset for this machine, verifies it against the release's
# SHA256SUMS.txt, installs `harness` (no sudo) and puts its directory on your PATH.
#
# Options (after `sh -s --` when piped):
#   --version <vX.Y.Z>    install that release instead of the latest
#   --dir <path>          install there (default: ~/.local/bin)
#   --no-modify-path      do not edit a shell profile; print the line to add
#   -h, --help            show this help
#
# The same can be set with HARNESS_VERSION, HARNESS_INSTALL_DIR and
# HARNESS_NO_MODIFY_PATH=1. HARNESS_DOWNLOAD_URL replaces the place the assets
# are downloaded from (a mirror; the layout must be the same as a release's).
#
# Everything lives in main(), called on the LAST line: a download cut short never
# runs half an installer.

set -eu

REPO="gurcuff91/harness"

say() { printf '%s\n' "$*"; }
err() { printf 'error: %s\n' "$*" >&2; exit 1; }
have() { command -v "$1" >/dev/null 2>&1; }

usage() {
	cat <<'EOF'
Harness installer for Linux and macOS.

  curl -fsSL https://gurcuff91.github.io/harness/install.sh | sh
  curl -fsSL https://gurcuff91.github.io/harness/install.sh | sh -s -- --version v0.139.0

Options:
  --version <vX.Y.Z>    install that release instead of the latest
  --dir <path>          install there (default: ~/.local/bin)
  --no-modify-path      do not edit a shell profile; print the line to add
  -h, --help            show this help

Environment: HARNESS_VERSION, HARNESS_INSTALL_DIR, HARNESS_NO_MODIFY_PATH=1,
HARNESS_DOWNLOAD_URL (a mirror with the same layout as a release).
EOF
}

# fetch URL DEST — curl, or wget when curl is missing (Alpine often has only wget).
fetch() {
	if have curl; then
		curl -fsSL "$1" -o "$2"
	elif have wget; then
		wget -q -O "$2" "$1"
	else
		err "curl or wget is required"
	fi
}

# latest_version prints the tag of the newest release. With curl it reads the
# redirect of /releases/latest (no API, no rate limit); wget cannot show a
# redirect, so it asks the API.
latest_version() {
	if have curl; then
		lv_url=$(curl -fsSI -o /dev/null -w '%{redirect_url}' "https://github.com/$REPO/releases/latest") || return 1
		lv_tag=${lv_url##*/}
	elif have wget; then
		lv_body=$(wget -q -O - "https://api.github.com/repos/$REPO/releases/latest") || return 1
		lv_tag=$(printf '%s' "$lv_body" | sed -n 's/.*"tag_name"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' | head -n 1)
	else
		err "curl or wget is required"
	fi
	case $lv_tag in
	v[0-9]*) printf '%s' "$lv_tag" ;;
	*) return 1 ;;
	esac
}

is_musl() {
	for im_f in /lib/ld-musl-* /usr/lib/ld-musl-*; do
		[ -e "$im_f" ] && return 0
	done
	return 1
}

# detect_target prints <os>-<arch> as the assets are named.
detect_target() {
	dt_os=$(uname -s)
	dt_arch=$(uname -m)
	case $dt_os in
	Linux) dt_os=linux ;;
	Darwin) dt_os=darwin ;;
	*) err "unsupported system: $dt_os (on Windows use install.ps1)" ;;
	esac
	case $dt_arch in
	x86_64 | amd64) dt_arch=amd64 ;;
	aarch64 | arm64) dt_arch=arm64 ;;
	*) err "unsupported architecture: $dt_arch" ;;
	esac
	# A terminal running under Rosetta reports x86_64 on an Apple Silicon Mac.
	if [ "$dt_os" = darwin ] && [ "$dt_arch" = amd64 ] &&
		[ "$(sysctl -n hw.optional.arm64 2>/dev/null || echo 0)" = 1 ]; then
		dt_arch=arm64
	fi
	# The glibc linux/amd64 build does not start on Alpine; the static one does.
	if [ "$dt_os" = linux ] && [ "$dt_arch" = amd64 ] && is_musl; then
		dt_arch=amd64-musl
	fi
	printf '%s-%s' "$dt_os" "$dt_arch"
}

sha256_of() {
	if have sha256sum; then
		sha256sum "$1" | awk '{print $1}'
	elif have shasum; then
		shasum -a 256 "$1" | awk '{print $1}'
	elif have openssl; then
		openssl dgst -sha256 "$1" | awk '{print $NF}'
	else
		return 1
	fi
}

# profile_for prints the file that sets PATH for the user's shell.
profile_for() {
	pf_shell=${SHELL:-}
	pf_shell=${pf_shell##*/}
	case $pf_shell in
	zsh) printf '%s' "${ZDOTDIR:-$HOME}/.zshrc" ;;
	fish) printf '%s' "$HOME/.config/fish/conf.d/harness.fish" ;;
	bash)
		# macOS terminals start login shells, which read .bash_profile.
		if [ "$(uname -s)" = Darwin ] && [ -f "$HOME/.bash_profile" ]; then
			printf '%s' "$HOME/.bash_profile"
		elif [ -f "$HOME/.bashrc" ]; then
			printf '%s' "$HOME/.bashrc"
		elif [ -f "$HOME/.bash_profile" ]; then
			printf '%s' "$HOME/.bash_profile"
		else
			printf '%s' "$HOME/.bashrc"
		fi
		;;
	*) printf '%s' "$HOME/.profile" ;;
	esac
}

# add_to_path puts DIR on the PATH of future shells. It returns non-zero when it
# could not (the caller then prints the line instead).
add_to_path() {
	ap_dir=$1
	case $ap_dir in
	*\"* | *\`* | *\\*) return 1 ;; # a path we would have to escape: do not guess
	esac
	case $ap_dir in
	"$HOME"/*) ap_shown="\$HOME/${ap_dir#"$HOME"/}" ;;
	*) ap_shown=$ap_dir ;;
	esac
	ap_profile=$(profile_for)
	case $ap_profile in
	*/harness.fish) ap_line="fish_add_path \"$ap_shown\"" ;;
	*) ap_line="export PATH=\"$ap_shown:\$PATH\"" ;;
	esac
	if [ -f "$ap_profile" ] && grep -Fqx "$ap_line" "$ap_profile" 2>/dev/null; then
		say "$ap_profile already puts $ap_dir on your PATH."
		return 0
	fi
	mkdir -p "$(dirname "$ap_profile")" 2>/dev/null || return 1
	{
		printf '\n# Added by the Harness installer\n%s\n' "$ap_line" >>"$ap_profile"
	} 2>/dev/null || return 1
	say "Added $ap_dir to your PATH in $ap_profile."
	return 0
}

path_line() {
	case $1 in
	"$HOME"/*) pl_shown="\$HOME/${1#"$HOME"/}" ;;
	*) pl_shown=$1 ;;
	esac
	# shellcheck disable=SC2016 # the literal $PATH is what goes into the profile
	printf 'export PATH="%s:$PATH"' "$pl_shown"
}

main() {
	version=${HARNESS_VERSION:-}
	dir=${HARNESS_INSTALL_DIR:-$HOME/.local/bin}
	modify_path=1
	case ${HARNESS_NO_MODIFY_PATH:-} in 1 | true | yes) modify_path=0 ;; esac

	while [ $# -gt 0 ]; do
		case $1 in
		--version)
			[ $# -ge 2 ] || err "--version needs a value"
			version=$2
			shift 2
			;;
		--version=*)
			version=${1#--version=}
			shift
			;;
		--dir)
			[ $# -ge 2 ] || err "--dir needs a value"
			dir=$2
			shift 2
			;;
		--dir=*)
			dir=${1#--dir=}
			shift
			;;
		--no-modify-path)
			modify_path=0
			shift
			;;
		-h | --help)
			usage
			exit 0
			;;
		*) err "unknown option: $1 (try --help)" ;;
		esac
	done

	[ -n "${HOME:-}" ] || err "HOME is not set"
	have tar || err "tar is required"

	target=$(detect_target)

	if [ -z "$version" ]; then
		version=$(latest_version) || err "could not find the latest release (network down, or no release published)"
	fi
	case $version in v*) ;; *) version=v$version ;; esac

	asset="harness-$version-$target.tar.gz"
	base=${HARNESS_DOWNLOAD_URL:-https://github.com/$REPO/releases/download/$version}

	tmp=$(mktemp -d 2>/dev/null || mktemp -d -t harness) || err "cannot create a temporary directory"
	trap 'rm -rf "$tmp"' EXIT INT TERM HUP

	say "Installing harness $version for $target"
	fetch "$base/$asset" "$tmp/$asset" || err "could not download $base/$asset (is $version a release with a $target build?)"
	fetch "$base/SHA256SUMS.txt" "$tmp/SHA256SUMS.txt" || err "could not download SHA256SUMS.txt"

	want=$(awk -v f="$asset" '$2 == f || $2 == "*" f { print $1; exit }' "$tmp/SHA256SUMS.txt")
	[ -n "$want" ] || err "$asset is not listed in SHA256SUMS.txt"
	got=$(sha256_of "$tmp/$asset") || err "no sha256sum, shasum or openssl to verify the download; refusing to install without verifying"
	if [ "$got" != "$want" ]; then
		err "checksum mismatch for $asset (expected $want, got $got); nothing was installed"
	fi
	say "Checksum verified."

	mkdir "$tmp/x"
	tar -xzf "$tmp/$asset" -C "$tmp/x" || err "could not unpack $asset"
	[ -f "$tmp/x/harness" ] || err "$asset does not contain a harness binary"

	mkdir -p "$dir" || err "cannot create $dir"
	# Copy next to the destination, then rename: replacing a running harness in
	# place would fail or corrupt it; a rename never does.
	staged="$dir/.harness.new.$$"
	cp "$tmp/x/harness" "$staged" || err "cannot write to $dir"
	chmod 755 "$staged"
	mv -f "$staged" "$dir/harness" || {
		rm -f "$staged"
		err "cannot install to $dir/harness"
	}

	installed=$("$dir/harness" --version 2>&1) || err "the installed binary does not run: $installed"
	say "Installed $dir/harness ($installed)."

	case ":$PATH:" in
	*":$dir:"*) on_path=1 ;;
	*) on_path=0 ;;
	esac
	if [ "$on_path" = 0 ]; then
		if [ "$modify_path" = 1 ] && add_to_path "$dir"; then
			say "Open a new terminal, or run:  $(path_line "$dir")"
		else
			say "$dir is not on your PATH. Add this line to your shell profile:"
			say "  $(path_line "$dir")"
		fi
	fi

	first=$(command -v harness 2>/dev/null || true)
	if [ -n "$first" ] && [ "$first" != "$dir/harness" ]; then
		say "Note: another harness comes first on your PATH: $first"
	fi
	say "Run 'harness' to start."
}

main "$@"
