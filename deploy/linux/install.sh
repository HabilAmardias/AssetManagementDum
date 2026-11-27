#!/usr/bin/env bash
set -Eeuo pipefail

if [[ $EUID -ne 0 || $(uname -s) != Linux ]]; then
  echo "Run this installer as root on a Linux VPS with systemd and PostgreSQL." >&2
  exit 1
fi

bundle=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
case "$(uname -m)" in
  x86_64) architecture=amd64 ;;
  aarch64) architecture=arm64 ;;
  *) echo "This bundle supports x86-64 and ARM64." >&2; exit 1 ;;
esac

binary="$bundle/asset-manager-linux-$architecture"
if [[ ! -x "$binary" ]]; then
  echo "The Linux binary for $architecture is missing from this bundle." >&2
  exit 1
fi

for command in psql pg_isready systemctl runuser curl; do
  command -v "$command" >/dev/null || { echo "Install $command before running this installer." >&2; exit 1; }
done
pg_isready -h /run/postgresql -q

psql_owner() {
  runuser -u postgres -- psql -h /run/postgresql -X -v ON_ERROR_STOP=1 "$@"
}

destination=/opt/asset-register
existing=$(psql_owner -At -d postgres -c "SELECT 1 FROM pg_database WHERE datname='asset_register'")
if [[ $existing == 1 && ! -f "$destination/.managed-database" ]]; then
  echo "A database named asset_register already exists. Review its ownership before installing." >&2
  exit 1
fi

for role in asset_runtime asset_retention; do
  if ! id "$role" >/dev/null 2>&1; then
    useradd --system --user-group --no-create-home --shell /usr/sbin/nologin "$role"
  fi
done

install -d -m 0755 "$destination"
staged=$(mktemp -p "$destination" .release.XXXXXXXX)
trap 'rm -f -- "$staged"' EXIT
install -m 0755 "$binary" "$staged"

psql_owner -d postgres <<'SQL'
SELECT 'CREATE ROLE asset_runtime LOGIN NOINHERIT'
WHERE NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'asset_runtime') \gexec
SELECT 'CREATE ROLE asset_retention LOGIN NOINHERIT'
WHERE NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'asset_retention') \gexec
SELECT 'CREATE DATABASE asset_register OWNER postgres'
WHERE NOT EXISTS (SELECT 1 FROM pg_database WHERE datname = 'asset_register') \gexec
REVOKE CONNECT ON DATABASE asset_register FROM PUBLIC;
GRANT CONNECT ON DATABASE asset_register TO asset_runtime, asset_retention;
ALTER DATABASE asset_register SET work_mem TO '2MB';
ALTER DATABASE asset_register SET max_parallel_workers_per_gather TO 0;
SQL
touch "$destination/.managed-database"

runuser -u postgres -- env ASSET_DATABASE_URL='host=/run/postgresql dbname=asset_register user=postgres sslmode=disable' "$staged" migrate
psql_owner -d asset_register < "$bundle/privileges.sql"

mv -f "$staged" "$destination/asset-manager"
for unit in asset-register.service asset-register-retention.service asset-register-retention.timer; do
  install -m 0644 "$bundle/$unit" "/etc/systemd/system/$unit"
done
systemctl daemon-reload
systemctl enable asset-register.service
systemctl restart asset-register.service
systemctl enable --now asset-register-retention.timer
systemctl is-active --quiet asset-register.service
curl --fail --silent --show-error --output /dev/null --retry 6 --retry-connrefused --retry-delay 1 --max-time 3 http://127.0.0.1:8080/healthz
echo "Asset Register is running on 127.0.0.1:8080. Configure HTTPS and create the first administrator."
