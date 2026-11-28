# Asset Register

A Go monolith serves the browser application and JSON API. PostgreSQL stores accounts, assets, approval requests and audit events.

## Start locally

Install Go 1.26.11 or later and PostgreSQL. The example uses a local development database owned by your PostgreSQL development role. Use a disposable database for tests.

```sh
createdb asset_register
export ASSET_DATABASE_URL='postgres:///asset_register?host=/tmp&sslmode=disable'
mkdir -p bin
go build -o bin/asset-manager ./cmd/asset-manager
bin/asset-manager migrate
```

Adjust the connection string if PostgreSQL uses another Unix socket directory or a local TCP listener. The bootstrap command reads the first administrator’s temporary password from standard input.

```sh
bin/asset-manager bootstrap --company "Example Company" --username admin
```

Use a password of at least 15 characters. The terminal does not echo the password as you type. Temporary passwords expire after 24 hours or first sign-in, whichever comes first. The application gives the user 15 minutes to choose a replacement. An Admin can reissue an expired temporary credential. If the company has no administrator who can sign in, a database owner can use the [console recovery procedure](deploy/linux/README.md#recover-an-administrator).

```sh
bin/asset-manager serve --local-http
```

Open [the local web app](http://127.0.0.1:8080/login). Sign in as the administrator, replace the temporary password, and create one Maker, one Checker, and one Signer on the **Users** screen. Sign in as each user separately to submit, check, and sign your first proposal.

The Maker role enables create, update and removal proposals and the **My proposals** menu. The Checker and Signer roles each enable their own queue. An account with several roles sees the menus for those roles and can participate in only one stage per request. Admins can inspect request activity and the audit trail.

Inventory and approval work are scoped to the active account’s division. Admins create divisions under **Divisions** and assign accounts through **Users**. Existing companies start with a **General** division that holds their existing records. See the [division design and MVC architecture](docs/divisions-and-mvc.md).

## API

See [the OpenAPI contract](api/openapi.yaml) for the JSON routes. API clients save the session cookie and the csrf_token returned by POST /api/v1/sessions. Send both the cookie and the X-CSRF-Token header on authenticated writes. The browser uses the same workflow operations with ordinary form submissions. GET /healthz checks the database connection.

Asset, proposal, user and division lists return up to 50 records per page. The dashboard category counts use `category_page`. Audit events use the `before` and `after` cursors and are always returned newest first. Follow the response’s `Link` header for available pages. Pagination links retain the active filters.

Send JSON request bodies with `Content-Type: application/json` over HTTPS. Ordinary sessions expire after 30 minutes of inactivity or 12 hours from sign-in, whichever comes first. Signing in to replace an expired or temporary password creates a reset-only session that lasts 15 minutes. Clients receiving `429` may retry after the interval in `Retry-After`.

## Verification

```sh
go vet ./...
go test ./...
ASSET_TEST_DATABASE_URL="$ASSET_DATABASE_URL" go test -race -count=1 ./...
go mod verify
govulncheck ./...
```

The integration tests create and remove isolated schemas in the database identified by ASSET_TEST_DATABASE_URL. They cover staged approvals, company and division isolation, migration of pending proposals, session changes, lockout, password expiry, retention, duplicate decisions, stale changes and rollback when an audit write fails.

See the [OWASP review](docs/security-review.md) for the controls checked, remediations, and remaining gaps. Install [Go’s vulnerability scanner](https://go.dev/doc/security/vuln/) to run `govulncheck`.

## VPS configuration

For a Linux VPS using systemd and an IP address, see the [deployment guide](deploy/linux/README.md), systemd units, and Caddy example under deploy/linux.

Build a release binary and run it behind Caddy with HTTPS. Start the application on loopback with asset-manager serve --trust-proxy. Use a local PostgreSQL socket. This mode uses Secure, HttpOnly cookies. Use --trust-proxy when Caddy is the direct proxy and its forwarded headers reflect the client connection.

```caddyfile
http://assets.example.com {
    @service path /api/v1 /api/v1/* /healthz
    @browserRead method GET HEAD
    route {
        respond @service "Use HTTPS." 400
        redir @browserRead https://assets.example.com{uri} 308
        respond "Use HTTPS." 400
    }
}

https://assets.example.com {
    header >Strict-Transport-Security "max-age=31536000"
    reverse_proxy 127.0.0.1:8080 {
        header_up X-Forwarded-For {remote_host}
    }
    handle_errors {
        header Strict-Transport-Security "max-age=31536000"
        respond "The service could not complete the request." {err.status_code}
    }
}
```

Run migrations and bootstrap with an owner connection. For a dedicated application database using the default public schema, assign separate runtime and retention login roles. The [database grants](deploy/privileges.sql) assume these roles have already been created as asset_runtime and asset_retention.

Schedule asset-manager retain-audit daily with the retention connection string in ASSET_DATABASE_URL. Store PostgreSQL connection secrets in the service environment. Set GOMEMLIMIT=192MiB. For a dedicated 2 GB VPS, start PostgreSQL with 256 MB of shared buffers, 2 MB of work memory, and 20 connections. Measure capacity on the target VPS before accepting production traffic.
