# Division isolation and MVC architecture

Each account belongs to one division in its company. Inventory, dashboard totals, searches, request history and review queues use the division on the active session. A user can request or review an asset change for that division. The session supplies the only division used by these endpoints.

## Responsibilities and visibility

| Role | Within the assigned division | Company administration |
| --- | --- | --- |
| Maker | Read assets, submit create, update and removal proposals, and follow own requests | |
| Checker | Read assets and review eligible Maker proposals in the Checker queue | |
| Signer | Read assets and decide on proposals already checked in the division | |
| Admin | Read assets and inspect request activity in the assigned division. A separate workflow role authorizes decisions. | Create and rename divisions, provision and move accounts, and manage roles, security policies and audit filters |

Each decision requires the matching role and three distinct people across the complete approval chain. A direct asset or proposal lookup from another division returns the same result as an unknown ID. Queue counts and queue rows use the same scope and eligibility. Company administrators can inspect the company-wide audit trail and filter it by division.

## Assigning divisions

An Admin creates a division in **Divisions**. Assign each Maker, Checker and Signer to it when creating accounts or update their **Division assignment** on the user page. The API can list divisions at `GET /api/v1/divisions` and move a user at `PUT /api/v1/users/{id}/division`. Account creation through an older API client uses the company’s default division if it omits the division.

A move revokes the account’s sessions and invalidates pending proposals for which it was the Maker or Checker. The original assets and recorded decisions stay in their original division. The moved user signs in again to use the destination division. A company can reuse an asset tag in different divisions.

## Model Controller View boundaries

| Layer | Directory | Responsibility |
| --- | --- | --- |
| Model | `internal/model` | Enforce company and division scope, identity, asset versions, approvals and transactions. Own PostgreSQL migrations and audit events. |
| Controller | `internal/controller` | Authenticate browser and API requests, check CSRF, validate input and call the model. Choose a response or a view. |
| View | `internal/view` | Render HTML templates from controller-supplied data and serve static assets. |

`cmd/asset-manager` wires the layers into one Go binary. JSON responses use the same controller and model as the web forms. The PostgreSQL foreign keys tie each division to the correct company. The final approval transaction checks current role and division membership again and applies the recorded change together with its audit entries.

## Existing data and deployment

Migration `002_divisions.sql` creates a default **General** division for each existing company. It assigns existing accounts, assets, proposals and relevant audit records to that company’s General division. It preserves IDs, versions, decisions and proposal hashes. Legacy pending requests retain their digest format. New proposal hashes also include the division ID.

For an upgrade, take a database backup and stop the application and retention job for the migration window. Apply the migration as the database owner and rerun the runtime grants before starting the new binary. Verify the public health endpoint, dashboard access, and the retention job. If the release requires a rollback after migration, restore the pre-upgrade database with the matching binary.
