#!/usr/bin/env bash
set -Eeuo pipefail

readonly service_name="sandbox-node-daemon"
readonly service_user="sandbox-node"
readonly config_dir="/etc/sandbox-node-daemon"
readonly config_file="${config_dir}/node.env"
readonly binary_path="/usr/local/bin/sandbox-node-daemon"
readonly unit_path="/etc/systemd/system/${service_name}.service"
readonly repository="zhuhao22/sandbox-nod-daemon"
readonly release_version="${RELEASE_VERSION:-v0.1.0}"
readonly script_dir="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd -P)"

fail() {
	printf 'Error: %s\n' "$*" >&2
	exit 1
}

usage() {
	cat <<'EOF'
Usage: sudo ./deploy.sh

Downloads and installs sandbox-node-daemon for this Linux host, prompts for
required secure configuration, and enables the systemd service.

Docker Engine 20.10+ and systemd must already be installed. If the native
architecture binary and systemd unit are beside this script, they are used
without downloading either from GitHub. Otherwise, the selected release
binary and unit are downloaded. The agent image is pulled and pinned to its
resolved immutable digest. Set RELEASE_VERSION to select another release.
EOF
}

prompt() {
	local name="$1" label="$2" default="${3:-}" value
	if [[ -n "$default" ]]; then
		read -r -p "${label} [${default}]: " value
		value="${value:-$default}"
	else
		read -r -p "${label}: " value
	fi
	[[ -n "$value" ]] || fail "${label} is required"
	[[ ! "$value" =~ [[:space:]] ]] || fail "${label} must not contain whitespace"
	printf -v "$name" '%s' "$value"
}

confirm() {
	local answer
	read -r -p "$1 [y/N]: " answer
	[[ "$answer" == "y" || "$answer" == "Y" ]]
}

version_at_least() {
	local current="$1" required="$2" current_major current_minor required_major required_minor
	[[ "$current" =~ ^([0-9]+)\.([0-9]+) ]] || return 1
	current_major="${BASH_REMATCH[1]}"
	current_minor="${BASH_REMATCH[2]}"
	[[ "$required" =~ ^([0-9]+)\.([0-9]+)$ ]] || return 1
	required_major="${BASH_REMATCH[1]}"
	required_minor="${BASH_REMATCH[2]}"
	(( current_major > required_major || (current_major == required_major && current_minor >= required_minor) ))
}

is_loopback_listener() {
	case "$1" in
		127.*:*|localhost:*|'[::1]':*) return 0 ;;
		*) return 1 ;;
	esac
}

validate_secure_url() {
	local label="$1" value="$2" scheme host port
	[[ "$value" =~ ^(https?)://(\[[0-9A-Fa-f:]+\]|[A-Za-z0-9.-]+)(:([0-9]{1,5}))?(/[A-Za-z0-9._/-]*)?$ ]] ||
		fail "${label} must be an absolute HTTP(S) URL without credentials, query, or fragment"
	scheme="${BASH_REMATCH[1]}"
	host="${BASH_REMATCH[2]}"
	port="${BASH_REMATCH[4]:-}"
	if [[ -n "$port" ]]; then
		(( 10#$port >= 1 && 10#$port <= 65535 )) || fail "${label} has an invalid port"
	fi
	if [[ "$scheme" == "http" ]]; then
		case "$host" in
			localhost|127.*|'[::1]') ;;
			*) fail "${label} must use HTTPS unless it points to loopback" ;;
		esac
	fi
}

[[ "${1:-}" != "--help" && "${1:-}" != "-h" ]] || { usage; exit 0; }
[[ "$#" -eq 0 ]] || { usage >&2; exit 2; }
[[ "${EUID}" -eq 0 ]] || fail "run this script with sudo or as root"
[[ "$(uname -s)" == "Linux" ]] || fail "only Linux hosts are supported"
[[ -d /run/systemd/system ]] || fail "systemd is not running on this host"
command -v docker >/dev/null || fail "Docker Engine is required"
command -v systemctl >/dev/null || fail "systemctl is required"
command -v openssl >/dev/null || fail "OpenSSL is required to generate a node token"
getent group docker >/dev/null || fail "Docker group not found; install Docker Engine first"

docker_version="$(docker version --format '{{.Server.Version}}' 2>/dev/null)" || fail "cannot connect to Docker Engine"
version_at_least "$docker_version" "20.10" || fail "Docker Engine 20.10 or newer is required (found ${docker_version})"
case "$(uname -m)" in
	x86_64|amd64) go_arch="amd64" ;;
	aarch64|arm64) go_arch="arm64" ;;
	*) fail "unsupported CPU architecture: $(uname -m)" ;;
esac

printf 'Host architecture: linux/%s\n' "$go_arch"
printf 'Docker Engine: %s\n' "$docker_version"
printf 'Release: %s\n' "$release_version"
printf '\nWARNING: Woodpecker agents receive access to the host Docker socket,\n'
printf 'which is effectively root access. Only run trusted builds on this node.\n'
confirm "Acknowledge the Docker socket risk and continue?" || fail "deployment cancelled"

default_node_id="$(hostname -s | tr -cd 'A-Za-z0-9_.-')"
[[ -n "$default_node_id" ]] || default_node_id="sandbox-node"
prompt node_id "Unique node ID" "$default_node_id"
prompt node_name "Node name" "$default_node_id"
[[ "$node_id" =~ ^[A-Za-z0-9_.-]{1,128}$ ]] || fail "node ID may contain only letters, digits, dot, underscore, and hyphen"
[[ "$node_name" =~ ^[A-Za-z0-9_.-]{1,128}$ ]] || fail "node name may contain only letters, digits, dot, underscore, and hyphen"
prompt listen_addr "Listen address (host:port)" "0.0.0.0:9090"
prompt advertise_url "Advertised node URL (must be reachable by the control plane)"
prompt master_url "Master URL"
[[ "$listen_addr" =~ ^(\[[0-9A-Fa-f:]+\]|[A-Za-z0-9._-]+):([0-9]{1,5})$ ]] ||
	fail "listen address must be host:port or [IPv6]:port"
listen_port="${BASH_REMATCH[2]}"
(( 10#$listen_port >= 1 && 10#$listen_port <= 65535 )) || fail "listen port must be between 1 and 65535"
prompt max_sandboxes "Maximum concurrent sandboxes" "4"
[[ "$max_sandboxes" =~ ^[0-9]+$ ]] && (( 10#$max_sandboxes >= 1 && 10#$max_sandboxes <= 1024 )) ||
	fail "maximum concurrent sandboxes must be between 1 and 1024"
prompt agent_image "Woodpecker agent image" "woodpeckerci/woodpecker-agent:v3.21.0"
validate_secure_url "advertised URL" "$advertise_url"
validate_secure_url "master URL" "$master_url"

if is_loopback_listener "$listen_addr"; then
	tls_cert_file=""
	tls_key_file=""
else
	prompt tls_cert_file "TLS certificate PEM path"
	prompt tls_key_file "TLS private key PEM path"
	[[ "$tls_cert_file" =~ ^/[A-Za-z0-9_./-]+$ && "$tls_key_file" =~ ^/[A-Za-z0-9_./-]+$ ]] ||
		fail "TLS paths must be absolute paths using only letters, digits, dot, underscore, slash, and hyphen"
	[[ -r "$tls_cert_file" && -r "$tls_key_file" ]] || fail "TLS certificate and key must exist and be readable"
fi

client_ca_file=""
if [[ -n "$tls_cert_file" ]] && confirm "Require mutual TLS client certificates?"; then
	prompt client_ca_file "Client CA bundle PEM path"
	[[ "$client_ca_file" =~ ^/[A-Za-z0-9_./-]+$ ]] || fail "client CA path must be an absolute path without special characters"
	[[ -r "$client_ca_file" ]] || fail "client CA bundle must exist and be readable"
fi

printf '\nPulling agent image for linux/%s and resolving its immutable digest...\n' "$go_arch"
docker pull "$agent_image"
resolved_image="$(docker image inspect --format '{{range .RepoDigests}}{{println .}}{{end}}' "$agent_image" | sed -n '1p')"
[[ "$resolved_image" =~ @sha256:[a-f0-9]{64}$ ]] ||
	fail "could not resolve an immutable repository digest for ${agent_image}"
printf 'Pinned agent image: %s\n' "$resolved_image"

binary_name="sandbox-node-daemon-linux-${go_arch}"
local_binary="${script_dir}/${binary_name}"
if [[ ! -s "$local_binary" && -s "${script_dir}/sandbox-node-daemon" ]]; then
	local_binary="${script_dir}/sandbox-node-daemon"
fi
local_unit="${script_dir}/sandbox-node-daemon.service"
if [[ -s "$local_binary" && -s "$local_unit" ]]; then
	binary_source="$local_binary"
	unit_source="$local_unit"
	printf '\nUsing local binary and systemd unit beside deploy.sh; skipping GitHub downloads.\n'
	if [[ -s "${script_dir}/SHA256SUMS" ]]; then
		expected_hash="$(awk -v name="$(basename "$local_binary")" '$2 == name || $2 == "*" name { print $1; exit }' "${script_dir}/SHA256SUMS")"
		if [[ -n "$expected_hash" ]]; then
			[[ "$expected_hash" =~ ^[a-f0-9]{64}$ ]] || fail "invalid local checksum for $(basename "$local_binary")"
			actual_hash="$(sha256sum "$local_binary" | awk '{print $1}')"
			[[ "$actual_hash" == "$expected_hash" ]] || fail "local binary checksum verification failed"
		fi
	fi
else
	[[ "$release_version" =~ ^v[0-9]+\.[0-9]+\.[0-9]+([.-][A-Za-z0-9.-]+)?$ ]] ||
		fail "RELEASE_VERSION must be a version tag such as v0.1.0"
	command -v curl >/dev/null || fail "curl is required to download release files"
	command -v sha256sum >/dev/null || fail "sha256sum is required to verify the release binary"
	release_base="https://github.com/${repository}/releases/download/${release_version}"
	tmp_binary="$(mktemp "/tmp/${binary_name}.XXXXXX")"
	tmp_checksums="$(mktemp "/tmp/${binary_name}-checksums.XXXXXX")"
	tmp_unit="$(mktemp "/tmp/${service_name}.XXXXXX")"
	trap 'rm -f "${tmp_binary:-}" "${tmp_checksums:-}" "${tmp_unit:-}" "${tmp_config:-}"' EXIT
	printf '\nDownloading and verifying %s...\n' "$binary_name"
	curl --fail --silent --show-error --location --retry 3 "${release_base}/${binary_name}" -o "$tmp_binary"
	curl --fail --silent --show-error --location --retry 3 "${release_base}/SHA256SUMS" -o "$tmp_checksums"
	curl --fail --silent --show-error --location --retry 3 "https://raw.githubusercontent.com/${repository}/${release_version}/sandbox-node-daemon.service" -o "$tmp_unit"
	expected_hash="$(awk -v name="$binary_name" '$2 == name || $2 == "*" name { print $1; exit }' "$tmp_checksums")"
	[[ "$expected_hash" =~ ^[a-f0-9]{64}$ ]] || fail "release checksum not found for ${binary_name}"
	actual_hash="$(sha256sum "$tmp_binary" | awk '{print $1}')"
	[[ "$actual_hash" == "$expected_hash" ]] || fail "release binary checksum verification failed"
	binary_source="$tmp_binary"
	unit_source="$tmp_unit"
fi

if [[ -e "$config_file" ]] && ! confirm "Existing node.env will be backed up and replaced. Continue?"; then
	fail "deployment cancelled"
fi
if [[ -e "$unit_path" ]] && ! confirm "Existing systemd unit will be backed up and replaced. Continue?"; then
	fail "deployment cancelled"
fi

backup_existing() {
	local path="$1"
	if [[ -e "$path" ]]; then
		cp -p -- "$path" "${path}.backup.$(date +%Y%m%d%H%M%S%N)"
	fi
}

install_secret_file() {
	local source="$1" destination="$2"
	if [[ "$(readlink -f "$source")" == "$(readlink -m "$destination")" ]]; then
		chown root:"$service_user" "$destination"
		chmod 0640 "$destination"
		return
	fi
	backup_existing "$destination"
	install -m 0640 -o root -g "$service_user" "$source" "$destination"
}

if ! getent group "$service_user" >/dev/null; then
	groupadd --system "$service_user"
fi
if ! id "$service_user" >/dev/null 2>&1; then
	useradd --system --no-create-home --shell /usr/sbin/nologin --gid "$service_user" "$service_user"
fi
usermod -aG docker "$service_user"
install -d -m 0750 -o root -g "$service_user" "$config_dir"
backup_existing "$config_file"
backup_existing "$unit_path"
install -m 0755 "$binary_source" "$binary_path"

token="$(openssl rand -hex 32)"
if [[ -n "$tls_cert_file" ]]; then
	install_secret_file "$tls_cert_file" "${config_dir}/tls.crt"
	install_secret_file "$tls_key_file" "${config_dir}/tls.key"
	tls_cert_file="${config_dir}/tls.crt"
	tls_key_file="${config_dir}/tls.key"
fi
if [[ -n "$client_ca_file" ]]; then
	install_secret_file "$client_ca_file" "${config_dir}/client-ca.pem"
	client_ca_file="${config_dir}/client-ca.pem"
fi
tmp_config="$(mktemp "${config_dir}/node.env.XXXXXX")"
{
	printf 'NODE_ID=%s\n' "$node_id"
	printf 'NODE_NAME=%s\n' "$node_name"
	printf 'NODE_LISTEN_ADDR=%s\n' "$listen_addr"
	printf 'NODE_ADVERTISE_URL=%s\n' "$advertise_url"
	printf 'MASTER_URL=%s\n' "$master_url"
	printf 'REGISTER_TOKEN=%s\n' "$token"
	printf 'MAX_SANDBOXES=%s\n' "$max_sandboxes"
	printf 'AGENT_IMAGE=%s\n' "$resolved_image"
	printf 'ALLOW_AGENT_DOCKER_SOCKET=true\n'
	[[ -z "$tls_cert_file" ]] || printf 'TLS_CERT_FILE=%s\n' "$tls_cert_file"
	[[ -z "$tls_key_file" ]] || printf 'TLS_KEY_FILE=%s\n' "$tls_key_file"
	[[ -z "$client_ca_file" ]] || printf 'CLIENT_CA_FILE=%s\n' "$client_ca_file"
} >"$tmp_config"
chown root:"$service_user" "$tmp_config"
chmod 0640 "$tmp_config"
mv -f "$tmp_config" "$config_file"

install -m 0644 "$unit_source" "$unit_path"
systemctl daemon-reload
systemctl enable --now "$service_name"

if ! systemctl is-active --quiet "$service_name"; then
	systemctl --no-pager --full status "$service_name" >&2 || true
	journalctl --no-pager -u "$service_name" -n 30 >&2 || true
	fail "service did not start; configuration remains at ${config_file}"
fi

printf '\nDeployment complete. Service is active.\n'
printf 'Status:  systemctl status %s\n' "$service_name"
printf 'Logs:    journalctl -u %s -f\n' "$service_name"
printf 'Config:  %s (root:%s, mode 0640)\n' "$config_file" "$service_user"
printf 'Node token was generated and saved in the protected config file.\n'
