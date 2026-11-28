# Deploy Asset Register on Linux

The release bundle contains x86-64 and ARM64 executables, systemd units, PostgreSQL grants, and a Caddy configuration for an IP address. Install PostgreSQL and Caddy with the platform package manager or their official installers. The systemd setup assumes PostgreSQL service name postgresql.service, a local socket in /run/postgresql, and peer authentication for local Linux accounts.

## Install the application and database

Run these from the extracted release directory. The installer expects a running PostgreSQL service and uses the matching Linux and PostgreSQL roles asset_runtime and asset_retention to connect over the local socket.

```sh
sha256sum -c SHA256SUMS
sudo bash install.sh
```

This creates a dedicated asset_register database, applies the migrations, installs the application service, and enables the daily retention timer. The application listens on 127.0.0.1:8080. The installer tests the health endpoint before it reports success.

When upgrading an existing installation for divisions, follow the backup, service stop and migration sequence in the [architecture guide](../../docs/divisions-and-mvc.md) if working from the source checkout. The upgraded application requires the division tables and grants before accepting traffic.

For the session inactivity upgrade, back up the database, stop the app and audit retention job, apply `003_session_inactivity.sql` through `asset-manager migrate`, and reapply `deploy/privileges.sql` as the database owner. The runtime role needs the new column-level grant before the upgraded binary starts. Existing sessions use issue time as their last activity for the initial migration, so sessions issued more than 30 minutes earlier will require sign-in again.

## Publish over HTTPS

Use a Caddy release with support for the ACME profile option. For a bundle prepared for this VPS, use its Caddyfile. To configure another IP, replace 203.0.113.1 in Caddyfile.ip.example. Add the site block to the active Caddy configuration as a separate block or imported file. Confirm the IP site can use public ports 80 and 443 and that Caddy can reach the ACME service. Validate the combined configuration before reloading Caddy.

```sh
sudo caddy validate --config /etc/caddy/Caddyfile --adapter caddyfile
sudo systemctl reload caddy
```

From a separate machine, check the public IP with curl using normal certificate verification. Replace the documentation address in the example.

```sh
curl --fail --head https://203.0.113.1/healthz
curl --fail --head https://203.0.113.1/login
```

Caddy is configured to renew the short-lived public IP certificate automatically. [Caddy TLS configuration](https://caddyserver.com/docs/caddyfile/directives/tls) · [Let’s Encrypt public IP certificates](https://letsencrypt.org/2026/01/15/6day-and-ip-general-availability)

## Create the first administrator

Run this from the server console once and choose a new temporary password of at least 15 characters. The program prompts for the password without echoing it.

```sh
sudo -u postgres env ASSET_DATABASE_URL='host=/run/postgresql dbname=asset_register user=postgres sslmode=disable' \
  /opt/asset-register/asset-manager bootstrap --company "Example Company" --username admin
```

Sign in through HTTPS and replace the temporary password. Check the timer and run its service once to confirm that the retention role has the expected grants.

```sh
sudo systemctl start asset-register-retention.service
systemctl list-timers asset-register-retention.timer
```

## Recover an administrator

When no administrator can sign in, the database owner can issue a new one-time credential for an existing administrator from the server console. The command clears the account’s sessions and records the recovery in the company audit trail. Enter the temporary password at the prompt and have the administrator sign in within 24 hours to replace it.

```sh
sudo -u postgres env ASSET_DATABASE_URL='host=/run/postgresql dbname=asset_register user=postgres sslmode=disable' \
  /opt/asset-register/asset-manager recover-admin --username existing-administrator
```

Configure encrypted off-host backups for the new database using the intended backup destination.
