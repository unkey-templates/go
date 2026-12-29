# Stockroom: Inventory and Order Management (Go)

Stockroom is a fork-ready Go web application and REST API for managing products, warehouses, stock transfers, and orders. Creating an order reserves every item in one Postgres transaction, so concurrent orders can't sell the same units. Every stock change is recorded in a ledger with the user or API caller who made it. The same static binary serves the dashboard and the API.

> **Screenshot:** TODO add a screenshot of the Stockroom dashboard.
>
> **Live demo:** [https://stockroom-web-production-workspace-templates.unkey.app](https://stockroom-web-production-workspace-templates.unkey.app). It opens on a read-only demo with sample inventory, and you don't need an account to look around.

The app uses Go's standard library HTTP server and the pgx Postgres driver. The dashboard is embedded HTML, CSS, and JavaScript, with no frontend build step. Opening `/` shows a public, read-only demo with sample data that is built into the binary. It needs no account and never reads the database.

## Authentication

| Routes | Who uses them | Credential |
| --- | --- | --- |
| `/api/...` | The dashboard | Session cookie from signing in with email and password |
| `/v1/...` | Scripts and integrations | Unkey API key, verified by the Unkey gateway |

Both route sets run the same inventory handlers on the same data. Neither accepts the other's credential: `/api` ignores `X-Unkey-Principal`, and `/v1` ignores session cookies.

**Dashboard accounts.** Passwords are hashed with bcrypt (cost 12). A session lasts 7 days, and signing out deletes it. Postgres stores only the SHA-256 hash of the session token. The cookie is `HttpOnly` and `SameSite=Lax`, and it is `Secure` with a `__Host-` name prefix on HTTPS. Requests that change data must come from the same origin and send the session's CSRF token in `X-CSRF-Token`.

**API keys.** Unkey issues and verifies the keys, and this app never reads or stores them. The gateway's Key Auth policy forwards the verified caller in `X-Unkey-Principal`, and the app checks its `inventory.read` and `inventory.write` permissions. Without that header, `/v1` returns 401.

> **Set Key Auth on `/v1` in both production and preview.** With no policy, `/v1` rejects every request. See [Key Auth on the v1 routes](#key-auth-on-the-v1-routes).

**Anyone who can open the app can create an account, and every account can read and change the shared inventory.** Before you store real data, decide who may sign up. For example, check the email domain in `signUp` in `internal/inventory/session.go`. The app doesn't verify email addresses or reset passwords.

## Deploy to Unkey

Unkey is a compute platform for web apps, APIs, servers, and more. You need an Unkey workspace with a Compute plan. Unkey detects Go from `go.mod`, builds a static binary automatically with Railpack, and runs it. The root `main.go` is the entry point. The server listens on `0.0.0.0` and `PORT` (default `3000` locally; Unkey sets `PORT` in production).

The server exits on boot without `DATABASE_URL`, so the first deployment may fail before you connect a database. Follow these steps and deploy again at the end:

1. [Fork this repository](https://github.com/unkey-templates/go/fork). In the [Unkey dashboard](https://app.unkey.com), open **Projects** > **Create project**, pick **GitHub repository**, pick your fork, keep the build on Automatic, and choose **Deploy**.
2. In **App settings** > **Environments**, set **Health check path** to `/healthz` on production and preview. In **App settings** > **Advanced**, set the OpenAPI spec path to `/openapi.json`.
3. Connect PlanetScale Postgres (below).
4. Run the migrations (below).
5. Add Key Auth on the `/v1` routes for production and preview (below).
6. On the app's **Deployments** page, choose **Create deployment** for production, and for preview if you use it.

When the deployment reaches `ready`, the deployment page shows your `unkey.app` domain. Open it, look around the demo, and choose **Create account** to open the live dashboard.

### Connect PlanetScale Postgres

On the project's **Databases** page, create or connect a PlanetScale Postgres database, then connect it to the app with a branch for production and one for preview. Under **Advanced options**, set **Read-write URL** to `DATABASE_URL` and **Unpooled URL** to `DATABASE_UNPOOLED_URL`.

`DATABASE_URL` routes through PgBouncer on port 6432. The app uses pgx's exec mode, which doesn't keep named prepared statements, so it works with transaction pooling. It preserves the TLS settings in the URL, including `sslmode=verify-full` and `channel_binding=require`.

### Run the migrations

The credential Unkey injects into a deployment cannot run DDL. Apply migrations yourself with a PlanetScale credential that can change schema. Migrations use `DATABASE_UNPOOLED_URL` when it is set and fall back to `DATABASE_URL`.

```bash
export DATABASE_URL='postgres://...:6432/...'
export DATABASE_UNPOOLED_URL='postgres://...:5432/...'
go run . migrate
go run . seed   # optional sample data
```

Neither starting the server nor building the app runs migrations. Run the migrations against the preview branch too. The dashboard can't create accounts until `0002_auth.sql` has been applied.

`go run . seed` inserts two warehouses, six products, opening stock, and two orders. It runs once per database. Running it again leaves existing data unchanged.

### Deploy from the terminal

Use [Unkey CLI](https://www.unkey.com/docs/platform/cli/install) 2.1.1 (recorded in `.unkey-cli-version`):

```bash
npm install -g unkey@2.1.1
unkey login

# Once per workspace: prints a URL to install the Unkey GitHub App on your account or org.
unkey github install

unkey projects create --name="Stockroom" --slug=stockroom

unkey apps create --project=stockroom --name=web --slug=web \
  --git='{"repository":"<owner>/<repo>","defaultBranch":"main"}'

for env in production preview; do
  unkey environments settings update --project=stockroom --app=web --environment=$env \
    --healthcheck='{"method":"GET","path":"/healthz"}' \
    --openapi-spec-path=/openapi.json
done
```

Connect PlanetScale Postgres in the dashboard, run the migrations, and add Key Auth. Then deploy:

```bash
unkey deployments create --project=stockroom --app=web --environment=production
```

### Key Auth on the v1 routes

Create a keyspace and API keys with `inventory.read` and `inventory.write` permissions in Unkey. Attach a Key Auth gateway policy to `/v1/` in both production and preview:

```bash
POLICY='[{"name":"Key auth for /v1","enabled":true,"match":[{"path":{"path":{"prefix":"/v1/"}}}],"keyauth":{"keyspaces":["<keyspace id>"],"locations":[{"bearer":{}}],"credits":0}}]'

for env in production preview; do
  unkey gateway policies set --project=stockroom --app=web --environment=$env --policies "$POLICY"
done
```

The gateway verifies the key, strips client-supplied `X-Unkey-*` headers, and forwards the verified caller in `X-Unkey-Principal`. This command replaces the environment's policy set, so include any existing policies you want to keep. Policy changes apply to new deployments, so deploy each environment again afterward.

Match only `/v1/`. The dashboard, `/auth/`, and `/api/` use sessions, so a Key Auth policy on them would lock people out.

To slow down password guessing and automated sign-ups, add a Rate Limit policy for `/auth/` by client IP to the same `POLICY` list:

```json
{"name":"Rate limit account requests","enabled":true,"match":[{"path":{"path":{"prefix":"/auth/sign-"}}}],"ratelimit":{"limit":10,"windowMs":60000,"identifiers":[{"remoteIp":{}}]}}
```

Optional gateway [OpenAPI validation](https://www.unkey.com/docs/compute/gateway/openapi-validation) reads the same `/openapi.json` document.

## API

| Method | Path | What it does |
| --- | --- | --- |
| GET | `/` | Public demo, or the live dashboard when signed in. |
| GET | `/healthz` | Process health and Postgres status. Returns 200 while the process can serve. |
| GET | `/openapi.json` | OpenAPI 3.1 specification for `/v1`. |
| GET | `/docs` | Interactive Scalar API reference. |
| POST | `/auth/sign-up` | Create an account and start a session. |
| POST | `/auth/sign-in` | Start a session. |
| POST | `/auth/sign-out` | End the session. |
| GET | `/auth/me` | The signed-in user and CSRF token, or 401. |
| GET, POST | `/v1/products` | List or create products. Filter by `q`, `category`, `lowStock`, and `archived`. |
| GET, PATCH, DELETE | `/v1/products/{id}` | Read, update, archive, or delete an unused product. |
| GET, POST | `/v1/warehouses` | List or create warehouses. |
| GET, PATCH, DELETE | `/v1/warehouses/{id}` | Read, update, or delete an unused warehouse. |
| GET | `/v1/stock` | Stock by product and warehouse. |
| POST | `/v1/stock/adjustments` | Receive, remove, or correct stock with a signed `delta`. |
| POST | `/v1/stock/transfers` | Move available stock between warehouses atomically. |
| GET | `/v1/movements` | Ledger of stock changes, filterable by product, warehouse, order, and kind. |
| GET, POST | `/v1/orders` | List orders or create an order and reserve its items. |
| GET | `/v1/orders/{id}` | Read an order. |
| POST | `/v1/orders/{id}/fulfill` | Ship a reserved order. |
| POST | `/v1/orders/{id}/cancel` | Cancel a reserved order and release its stock. |
| GET | `/v1/summary` | Inventory totals. |
| GET | `/v1/reports/stock.csv` | Download stock levels as CSV. |

The dashboard uses the same inventory routes under `/api` in place of `/v1`. They are not in the OpenAPI document. Use `/v1` for integrations.

Prices are integer US cents. Every user and API key sees the same inventory. On `/v1`, GET requests need `inventory.read`, and other requests need `inventory.write`. To archive a product, send `{"archived": true}` in a PATCH request.

List responses look like `{ "data": [], "nextCursor": null, "hasMore": false }`. Pass `nextCursor` as `cursor` to get the next page. `limit` defaults to 20 and maxes out at 100.

Send an `Idempotency-Key` header when creating products, warehouses, adjustments, transfers, or orders to retry safely. The same caller and key return the original successful response. Reusing the key for a different request returns 409. Successful responses are retained in the `idempotency_keys` table.

Errors use RFC 9457 `application/problem+json` with `type`, `title`, `status`, `code`, `detail`, `instance`, `requestId`, and `errors`.

```bash
curl -sS -X POST "https://<your-domain>.unkey.app/v1/warehouses" \
  -H "Authorization: Bearer $UNKEY_API_KEY" \
  -H "Content-Type: application/json" \
  -H "Idempotency-Key: create-warehouse-austin" \
  -d '{"code":"AUS","name":"Austin warehouse","location":"Austin, TX"}'
```

## Run locally

You need Go 1.27.5 (see `go.mod`) and Postgres 17.

```bash
docker run -d --name stockroom-postgres \
  -e POSTGRES_USER=postgres -e POSTGRES_PASSWORD=postgres -e POSTGRES_DB=inventory \
  -p 127.0.0.1:5432:5432 postgres:17.12-alpine@sha256:84962f84a57fd2e6333de040999ad81cb6497e10bbf428579955fec06c5db325

cp .env.example .env
go run . migrate
go run . seed
go run .
```

Open `http://127.0.0.1:3000/`, choose **Create account**, and sign up with any email address and a password of at least 8 characters. Local sign-in works exactly as it does in production. The API reference is at `http://127.0.0.1:3000/docs`.

There is no Unkey gateway on your machine, so `/v1` returns 401 unless you send the header the gateway would add. To try `/v1` from a terminal:

```bash
curl -sS "http://127.0.0.1:3000/v1/products" \
  -H 'X-Unkey-Principal: {"version":"v1","subject":"user_local","source":{"key":{"keyId":"key_local","keySpaceId":"ks_local","name":"Local","roles":[],"permissions":["inventory.read","inventory.write"]}}}'
```

On Unkey, the gateway removes any `X-Unkey-*` header a client sends, so callers can't forge this one. If you host the app elsewhere, don't expose it directly to untrusted clients.

## Environment variables

The binary reads `.env` from the current directory if it exists. Variables already set in the environment take precedence.

| Variable | Required | Default | Description |
| --- | --- | --- | --- |
| `DATABASE_URL` | Yes | None | Postgres connection string. Use the PgBouncer pooled URL on PlanetScale. |
| `DATABASE_UNPOOLED_URL` | No | `DATABASE_URL` | Direct Postgres URL used by `migrate` and `seed`. |
| `PORT` | No | `3000` | HTTP port on `0.0.0.0`. Unkey sets this in production. |
| `LOG_LEVEL` | No | `info` | JSON log level: `debug`, `info`, `warn`, or `error`. |
| `DB_MAX_CONNS` | No | `10` | Maximum number of database connections per process, from 1 to 100. |
| `TEST_DATABASE_URL` | No | `DATABASE_URL` | Postgres database for integration tests. The test user needs permission to create schemas. |

## Project structure

```text
main.go                         # serve, migrate, seed, openapi, and version commands; graceful shutdown
internal/inventory/
  migrations/                   # Embedded SQL migrations, applied only by the migrate command
  config.go                     # Environment configuration
  db.go                         # pgx pool, PgBouncer-compatible queries, migrations
  auth.go                       # /v1: X-Unkey-Principal parsing and permission checks
  session.go                    # /auth and /api: accounts, sessions, cookies, CSRF checks
  demo.go                       # Read-only sample data for the public demo
  validation.go                 # Input validation using the schemas published as OpenAPI
  errors.go                     # Typed errors and RFC 9457 responses
  server.go                     # Routing, JSON request logs, pagination, public routes
  catalog.go                    # Products and warehouses
  stock.go                      # Stock adjustments, transfers, ledger, reports
  orders.go                     # Order reservations, fulfillment, cancellation
  mutations.go                  # Write transactions and idempotent retries
  seed.go                       # Sample data
  openapi.go                    # OpenAPI 3.1 document generated from the route list
  web/                          # Embedded dashboard
  *_test.go                     # Integration tests against real Postgres
scripts/check.sh                # Lint, type check, test, and build commands used by CI
scripts/smoke/main.go           # Starts the built binary and checks it over HTTP
.github/workflows/ci.yml        # CI with Postgres 17
```

## For coding agents

Start at [https://unkey.com/agents](https://unkey.com/agents) for current Unkey CLI and gateway instructions.

**Check locally.** Set `DATABASE_URL` or use `.env` as shown above.

```bash
gofmt -w .
go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.16.0
./scripts/check.sh lint
./scripts/check.sh typecheck
./scripts/check.sh migrate
./scripts/check.sh seed
./scripts/check.sh test
./scripts/check.sh build
./scripts/check.sh smoke
```

Tests create and drop an isolated schema for each test and fail if no database is configured. Set `TEST_DATABASE_URL` to use a different database for tests. The smoke test creates and deletes a product and a warehouse, and leaves one test account behind, so run it against a development database.

To change the schema, add a new numbered file to `internal/inventory/migrations/`. Don't edit a migration that has already been applied: the migrator checks its checksum. To inspect the OpenAPI document without a database, run `go run . openapi`.

**Deploy and poll.**

```bash
unkey deployments create --project=stockroom --app=web --environment=production
```

`deployments create` returns a deployment ID right away. Poll it until `status` is `ready` (or `failed`, `cancelled`, `stopped`, `superseded`, `skipped`):

```bash
unkey deployments get --deployment-id=<deployment-id> --json
```

Tell the operator to run new migrations with their own PlanetScale credential before deploying code that depends on them.

**Verify.** These commands exit 0 when the deployment is up:

```bash
unkey healthcheck https://<your-domain>.unkey.app/
unkey healthcheck https://<your-domain>.unkey.app/healthz
unkey healthcheck https://<your-domain>.unkey.app/openapi.json
unkey healthcheck https://<your-domain>.unkey.app/docs
```

Without credentials, `/v1/products` and `/api/products` must both return 401.

**Rules for changes.** Keep `/healthz` returning 200 while the process can serve, with `database` reporting `up` or `down`. Unkey restarts instances that fail the health check, and a restart doesn't fix the database. Keep the server listening on `0.0.0.0` and `PORT`. Add API routes to the route lists in `catalog.go`, `stock.go`, or `orders.go` without the `/v1` or `/api` prefix. Each route is then served under both and added to the OpenAPI document. Any transaction that changes stock must lock the affected product rows first, in sorted ID order, and write the ledger through `recordChange`. Don't add an API key table or a custom rate limiter. The Unkey gateway does both. Never read `X-Unkey-Principal` on `/api` or cookies on `/v1`, never send `X-Unkey-*` headers from the browser, and don't add a sign-in bypass for local development.

## License

MIT
