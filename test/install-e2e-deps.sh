#!/usr/bin/env bash
set -euo pipefail

go_ready() {
	command -v go >/dev/null 2>&1 || return 1
	local version
	version=$(go version | awk '{print $3}')
	[[ $version =~ ^go([0-9]+)\.([0-9]+)(\.|$) ]] || return 1
	(( BASH_REMATCH[1] > 1 || (BASH_REMATCH[1] == 1 && BASH_REMATCH[2] >= 26) ))
}

check_deps() {
	local missing=0
	if ! go_ready; then
		echo 'Go 1.26+ is required to run the e2e suite.' >&2
		missing=1
	fi
	if ! command -v docker >/dev/null 2>&1; then
		echo 'Docker CLI is required to run the e2e suite.' >&2
		missing=1
	else
		if ! docker buildx version >/dev/null 2>&1; then
			echo 'Docker buildx is required to run the e2e suite.' >&2
			missing=1
		fi
		if ! docker info >/dev/null 2>&1; then
			echo 'A running, accessible Docker daemon is required; check socket permissions if Docker was just installed.' >&2
			missing=1
		fi
	fi
	return "$missing"
}

if [[ ${1:-} == --check ]]; then
	check_deps
	exit $?
fi

if [[ $# -ne 0 ]]; then
	echo 'Usage: install-e2e-deps.sh [--check]' >&2
	exit 2
fi

if go_ready && command -v docker >/dev/null 2>&1 && docker buildx version >/dev/null 2>&1; then
	check_deps
	exit $?
fi

source /etc/os-release
if [[ $ID != ubuntu || $(uname -m) != x86_64 ]]; then
	echo 'Automatic installation supports Ubuntu Linux/amd64 only.' >&2
	exit 1
fi

as_root() {
	if (( EUID == 0 )); then
		"$@"
	else
		sudo "$@"
	fi
}

if ! command -v curl >/dev/null 2>&1; then
	as_root apt-get update
	as_root apt-get install -y ca-certificates curl
fi

if ! go_ready; then
	archive=$(mktemp)
	trap 'rm -f "$archive"' EXIT
	curl -fsSL https://go.dev/dl/go1.26.0.linux-amd64.tar.gz -o "$archive"
	as_root rm -rf /usr/local/go
	as_root tar -C /usr/local -xzf "$archive"
	as_root ln -sf /usr/local/go/bin/go /usr/local/bin/go
	export PATH="/usr/local/go/bin:$PATH"
	if [[ -n ${GITHUB_PATH:-} ]]; then
		echo /usr/local/go/bin >> "$GITHUB_PATH"
	fi
fi

if ! command -v docker >/dev/null 2>&1 || ! docker buildx version >/dev/null 2>&1; then
	as_root apt-get update
	as_root apt-get install -y ca-certificates curl
	as_root install -m 0755 -d /etc/apt/keyrings
	key=$(mktemp)
	trap 'rm -f "${archive:-}" "${key:-}"' EXIT
	curl -fsSL https://download.docker.com/linux/ubuntu/gpg -o "$key"
	as_root install -m 0644 "$key" /etc/apt/keyrings/docker.asc
	as_root tee /etc/apt/sources.list.d/docker.sources >/dev/null <<EOF
Types: deb
URIs: https://download.docker.com/linux/ubuntu
Suites: ${UBUNTU_CODENAME}
Components: stable
Architectures: amd64
Signed-By: /etc/apt/keyrings/docker.asc
EOF
	as_root apt-get update
	if ! command -v docker >/dev/null 2>&1; then
		as_root apt-get install -y docker-ce docker-ce-cli containerd.io docker-buildx-plugin
		as_root systemctl start docker
	else
		as_root apt-get install -y docker-buildx-plugin
	fi
fi

check_deps
