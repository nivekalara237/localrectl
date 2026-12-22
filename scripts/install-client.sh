#!/bin/sh
# Installs localrectl for the current user, without sudo, on Linux and macOS: the options are in usage.
#
#   curl -fsSL https://get.localregistry.dev/localrectl | sh
#   curl -fsSL https://get.localregistry.dev/localrectl | sh -s -- --version 0.4.0
set -eu

REPOSITORY=nivekalara237/localrectl
RELEASES_URL="https://github.com/$REPOSITORY/releases"
DEFAULT_SERVER_URL=http://localhost:8077

# die prints the error and stops the script.
die() {
	echo "install.sh: $*" >&2
	exit 1
}

# usage prints the help of the header and stops the script.
usage() {
	cat >&2 <<'EOF'
Usage: install.sh [--version V] [--dir DIR] [--server-url URL]
  --version V       the version to install, such as 0.4.0 or 0.5.0-rc.1 (default: the latest stable)
  --dir DIR         the folder of the binary (default: ~/.local/bin)
  --server-url URL  the server written in ~/.lr/config when the script creates it
The variables LOCALRECTL_VERSION, LOCALRECTL_INSTALL_DIR and LOCALRECTL_SERVER_URL do the same.
EOF
	exit 2
}

# download writes the content of the URL $1 into the file $2, with curl or wget.
download() {
	if command -v curl >/dev/null 2>&1; then
		curl -fsSL --proto '=https' --tlsv1.2 -o "$2" "$1"
	else
		wget -q -O "$2" "$1"
	fi
}

# latest_version prints the latest stable version, read from the redirection of /releases/latest:
# GitHub leaves the prereleases out of it.
latest_version() {
	if command -v curl >/dev/null 2>&1; then
		latest_url=$(curl -fsSLI --proto '=https' --tlsv1.2 -o /dev/null -w '%{url_effective}' "$RELEASES_URL/latest")
	else
		latest_url=$(wget -S --spider "$RELEASES_URL/latest" 2>&1 | sed -n 's/^ *Location: *//p' | tail -n 1)
	fi
	case $latest_url in
	*/tag/v*) echo "${latest_url##*/tag/v}" | tr -d '\r' ;;
	*) die "cannot find the latest version on $RELEASES_URL: give one with --version" ;;
	esac
}

# platform prints the os_arch part of the archive names, such as linux_amd64.
platform() {
	case $(uname -s) in
	Linux) os=linux ;;
	Darwin) os=darwin ;;
	*) die "$(uname -s) is not supported: on Windows, use install.ps1" ;;
	esac
	case $(uname -m) in
	x86_64 | amd64) arch=amd64 ;;
	aarch64 | arm64) arch=arm64 ;;
	*) die "the $(uname -m) processor is not supported: localrectl is built for amd64 and arm64" ;;
	esac
	echo "${os}_${arch}"
}

# sha256_of prints the sha256 of the file $1.
sha256_of() {
	if command -v sha256sum >/dev/null 2>&1; then
		sha256sum "$1" | cut -d ' ' -f 1
	elif command -v shasum >/dev/null 2>&1; then
		shasum -a 256 "$1" | cut -d ' ' -f 1
	else
		die "sha256sum or shasum is needed to check the download"
	fi
}

# verify_checksum stops the script unless the archive $1 has the sha256 listed for it in the file $2.
verify_checksum() {
	archive_name=$(basename "$1")
	expected_sha256=$(awk -v name="$archive_name" '$2 == name { print $1 }' "$2")
	[ -n "$expected_sha256" ] || die "$archive_name is not listed in $(basename "$2")"
	actual_sha256=$(sha256_of "$1")
	[ "$actual_sha256" = "$expected_sha256" ] ||
		die "$archive_name is corrupted: sha256 $actual_sha256, expected $expected_sha256"
}

# write_config creates ~/.lr/config, readable by the current user only, with the server URL $1.
# An existing config file is never touched.
write_config() {
	config_dir="$HOME/.lr"
	for name in config config.yaml config.yml; do
		if [ -e "$config_dir/$name" ]; then
			echo "Config file kept: $config_dir/$name"
			return
		fi
	done
	mkdir -p "$config_dir"
	chmod 700 "$config_dir"
	config_file="$config_dir/config"
	(
		umask 077
		cat >"$config_file" <<EOF
# localrectl config file: https://github.com/$REPOSITORY#the-config-file
server:
  url: "$1"
  # The upload token: set LOCAL_REGISTRY_UPLOAD_TOKEN rather than writing it here.
  # upload-token: "your-token"
  # Or a username and a password: run 'localrectl login', which checks them and saves them here,
  # the password encoded in base64.
  # basic:
  #   username: "publisher"
  #   password: "base64-of-your-password"
EOF
	)
	chmod 600 "$config_file"
	echo "Config file created: $config_file (mode 600)"
	for name in config config.yaml config.yml; do
		if [ -e "/etc/localrectl/$name" ]; then
			echo "Warning: /etc/localrectl/$name is read first, so $config_file is not used." >&2
		fi
	done
}

# print_path_hint tells how to add the folder $1 to the PATH when it is not in it yet.
print_path_hint() {
	case ":$PATH:" in
	*":$1:"*) return ;;
	esac
	echo
	echo "$1 is not in your PATH. Add it, then open a new terminal:"
	case ${SHELL:-} in
	*/zsh) echo "  echo 'export PATH=\"$1:\$PATH\"' >> ~/.zshrc" ;;
	*/fish) echo "  fish_add_path $1" ;;
	*) echo "  echo 'export PATH=\"$1:\$PATH\"' >> ~/.bashrc" ;;
	esac
}

# main parses the options, then downloads, checks and installs localrectl and its config file.
main() {
	version=${LOCALRECTL_VERSION:-}
	install_dir=${LOCALRECTL_INSTALL_DIR:-$HOME/.local/bin}
	server_url=${LOCALRECTL_SERVER_URL:-$DEFAULT_SERVER_URL}
	while [ $# -gt 0 ]; do
		case $1 in
		--version) [ $# -ge 2 ] || usage; version=$2; shift ;;
		--version=*) version=${1#*=} ;;
		--dir) [ $# -ge 2 ] || usage; install_dir=$2; shift ;;
		--dir=*) install_dir=${1#*=} ;;
		--server-url) [ $# -ge 2 ] || usage; server_url=$2; shift ;;
		--server-url=*) server_url=${1#*=} ;;
		-h | --help) usage ;;
		*) echo "install.sh: unknown option $1" >&2; usage ;;
		esac
		shift
	done

	case $server_url in
	*[\\\"\ ]*) die "--server-url $server_url must not hold quotes, backslashes or spaces" ;;
	http://?* | https://?*) ;;
	*) die "--server-url $server_url must start with http:// or https://" ;;
	esac

	if [ -z "$version" ]; then
		version=$(latest_version)
	fi
	version=${version#v}
	echo "$version" | grep -Eq '^[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$' ||
		die "--version $version is not a version such as 0.4.0 or 0.5.0-rc.1"

	archive_name="localrectl_${version}_$(platform).tar.gz"
	checksums_name="localrectl_${version}_checksums.txt"
	download_url="$RELEASES_URL/download/v$version"

	work_dir=$(mktemp -d)
	trap 'rm -rf "$work_dir"' EXIT INT TERM

	echo "Downloading localrectl $version ($archive_name)"
	download "$download_url/$archive_name" "$work_dir/$archive_name" ||
		die "cannot download $download_url/$archive_name: check that version $version exists on $RELEASES_URL"
	download "$download_url/$checksums_name" "$work_dir/$checksums_name" ||
		die "cannot download $download_url/$checksums_name"
	verify_checksum "$work_dir/$archive_name" "$work_dir/$checksums_name"
	tar -xzf "$work_dir/$archive_name" -C "$work_dir" localrectl

	mkdir -p "$install_dir" 2>/dev/null || die "cannot create $install_dir: choose another folder with --dir"
	[ -w "$install_dir" ] || die "$install_dir is not writable: choose another folder with --dir"
	installed_binary="$install_dir/localrectl"
	cp "$work_dir/localrectl" "$installed_binary.new"
	chmod 755 "$installed_binary.new"
	mv -f "$installed_binary.new" "$installed_binary"
	echo "Installed: $installed_binary"
	"$installed_binary" version

	write_config "$server_url"
	print_path_hint "$install_dir"

	echo
	echo "Next steps:"
	echo "  localrectl ping      # check the server of ~/.lr/config"
	echo "  localrectl config    # show the settings and where each one comes from"
}

main "$@"
