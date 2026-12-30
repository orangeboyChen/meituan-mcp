# meituan-mcp

A single-account Go MCP gateway for an operator-supplied CLI. The public scratch image contains the gateway only. Operators supply the CLI, its runtime, dependencies, trust roots and authorized session storage separately.

## Synthetic quick start

With Go 1.26.2 or later and a POSIX shell, run in an isolated development environment. The server listens on all interfaces at port 8080.

    export API_KEY="$(openssl rand -hex 32)"
    export CLI_STATE="$(mktemp -d)"
    export CLI_STATE_FILES=a.json,b.json
    export STATE_KEY="$(openssl rand -base64 32)"
    # Supply DATABASE_URL for an empty disposable PostgreSQL database.
    export CLI_COMMAND="$PWD/fake.sh"
    go run .

Call login once with {}. The interactive card is returned immediately. The synthetic adapter completes locally. Use ./smoke.sh for a disposable container test.

Connect a server-side Streamable HTTP client to http://127.0.0.1:8080/mcp with Authorization: Bearer followed by the generated key. Use POST with application/json and accept both application/json and text/event-stream. Only login uses an SSE response. The endpoint is stateless and rejects browser Origins. For ChatGPT expose HTTPS through an external OAuth sidecar, validate grants there and replace the incoming authorization header with API_KEY. Block direct backend access. Client compatibility depends on the sidecar and client policy.

### Listener and health

LISTEN_ADDR defaults to `:8080`. With an OAuth sidecar in the same network namespace, set `LISTEN_ADDR=127.0.0.1:8081` and point the sidecar at `http://127.0.0.1:8081/mcp`. Loopback is reachable only inside that namespace. Pass LISTEN_ADDR to the gateway at runtime.

GET or HEAD /healthz returns 204 with an empty body and requires no credentials. This checks the HTTP listener only. It never opens a session, queries account state or runs the adapter. POST /mcp still requires the original Bearer key.

### Operational logs

The gateway emits JSON lines to stderr. Match the server-generated X-Request-ID response header to trace_id across http.request, mcp.tool, cli.call and background login.finish events. HTTP status describes transport only. Check the operation, code and duration_ms to diagnose tool failures even when HTTP returns 200. SDK validation may reject a request before a tool runs.

An order.reserved event means the one-shot preview was consumed. For order_outcome_unknown or payment_unavailable check the existing order in Meituan before taking any further action. Never replay a submission. The gateway cannot observe payments made by another MCP.

Logs omit caller-supplied IDs, addresses, account and order identifiers, request and response bodies, raw errors, authorization headers, links, payment challenges and CLI arguments. Keep reverse proxy and host logging equally restrictive.

## Containers

Build with `docker build -t gateway .`. For a self-contained static Linux adapter matching the target architecture, mount an executable file and an existing dedicated state directory. Set ADAPTER and STATE_DIR to absolute host paths. Prepare the state directory with mode 0700 and owner 65532. Provide API_KEY through the environment.

    docker run --rm --init -p 127.0.0.1:8080:8080 -e API_KEY -e DATABASE_URL -e STATE_KEY -e CLI_STATE_FILES \
      -e CLI_COMMAND=/adapter -e CLI_STATE=/state \
      -v "$ADAPTER:/adapter:ro" -v "$STATE_DIR:/state" gateway

For scripts, build a separate local image using this Dockerfile with gateway already built. Mount a prepared runtime directory containing entry.js and all required modules at /adapter. Install additional system libraries in the local runtime stage as needed.

    FROM gateway AS binary
    FROM node:22-bookworm-slim
    RUN apt-get update && apt-get install -y --no-install-recommends python3 ca-certificates && rm -rf /var/lib/apt/lists/*
    COPY --from=binary /gateway /gateway
    USER 65532:65532
    ENV CLI_COMMAND=/usr/local/bin/node CLI_ARGS='["/adapter/entry.js"]' CLI_STATE=/state
    ENTRYPOINT ["/gateway"]

Build the example locally as gateway-runtime. Use a read-only mount for the adapter directory and a writable state volume.

    docker run --rm --init -p 127.0.0.1:8080:8080 -e API_KEY -e DATABASE_URL -e STATE_KEY -e CLI_STATE_FILES \
      -v "$ADAPTER_DIR:/adapter:ro" -v "$STATE_DIR:/state" gateway-runtime

CLI_COMMAND and CLI_STATE are absolute paths. CLI_ARGS is a JSON array of fixed prefix arguments. The gateway passes a temporary HOME, PATH and LANG. Use an unprivileged user with write access to a dedicated memory-backed CLI_STATE. Install dependencies separately and keep the adapter read-only. Isolate process arguments and disable access logging of parameters, responses, QR codes and payment links.

## PostgreSQL and account state

Use one gateway replica and a dedicated account database per installation. Supply DATABASE_URL via secret injection, using TLS with certificate verification outside isolated tests. Keep sidecar OAuth storage separate. GORM AutoMigrate creates mcp_accounts and mcp_intents at startup. Allow schema changes during startup. The service fails closed if storage cannot be opened.

Generate STATE_KEY once with openssl rand -base64 32. Store it independently of database backups and keep it stable across restarts. Losing it requires a new authorization and makes old encrypted previews unusable. CLI_STATE_FILES names exactly two different relative files beneath HOME, separated by a comma, in either order. Keep the configured order stable across restarts. Use the paths expected by your adapter. One JSON object carries device_token directly or in an account object. The other holds nonempty session state. The gateway checks both before encrypting them together, preserving their configured order.

If capture fails, session.capture logs a fixed reason code without file names, values or raw errors. A login.finish event records the resulting phase after persistence. A failed phase can follow successful CLI probes when capture fails. For a fresh installation sign in with login. When migrating, start with an empty scratch directory and authorize once. Existing local files are never automatically imported.

Each command gets a private 0700 directory with restored 0600 files. The database stores the pair together under AES-256-GCM with a random nonce and session generation as associated data. Temporary files are removed after use. Use a memory volume that vanishes on container shutdown. A generation change invalidates older selections and sessions. Command refreshes hold a GORM row lock. A background authorization worker uses its own empty directory and commits only if its generation is still current. A pending browser link lives only in memory. After a restart, retry an interrupted authorization. Protect the database and backups: correlation IDs, account generations, product/store IDs, order IDs, timestamps and quantities are operational metadata. Encrypted item details include user-supplied location. Define a retention policy for historical records without discarding unresolved deduplication evidence.

## Tools and adapter contract

Each command returns a single JSON object, at most 1 MiB, within a 30-second foreground deadline except for the single background login worker. Exit zero on handled responses including previously claimed coupons. Negative ok or success flags fail closed except for the explicit coupon cache case. The adapter must return safe display fields and keep diagnostics private. See the [public command guide](https://github.com/orangeboyChen/meituan-living-assistant/blob/main/SKILL.md) and synthetic examples in fake.sh.

API_KEY requires at least 32 characters. One Bearer key grants access to six business tools and one app-only status reader for the same account. Keep OAuth in the external sidecar. Disable request and response capture in proxies and clients. Only claim coupons or submit orders at the user’s request. The client is responsible for collecting consent.

| Discovery tool | CLI and result |
| --- | --- |
| search_products | For nearby searches prefer a current user-authorized host fix (lat, lng and positive city_id). Otherwise ask for a user-selected point or specific city-qualified address or landmark. For explicit area searches use the requested city or district. location-by-address --address supplies cityId, lat and lng. search --keyword … --lat … --lng … --city-id … returns productList. Use only user-provided locations. |
| hotwords | hotword --city-id returns hotWords. |

### Search center

Set `location_source` to describe the supplied center. For “near me” use `current_location` with a fresh host fix shared with permission. An explicit pin uses `coordinates`. Both require lat, lng and a matching city_id. Never substitute a guessed coordinate, IP location or administrative center. When the host cannot supply a fix, ask for a pin or a specific place before invoking search. A named destination uses `address`. When the user explicitly wants a city or district as a whole, pass its name as address with `area`. Distances then refer to the geocoded area point.

Existing calls without a source return `coordinates` or `address` based on the supplied fields. A location_required response asks for clarification before any location lookup. The gateway cannot verify a host's consent or freshness declaration. It does not request device permissions, use a last-known location or echo the address or coordinates. Keep location arguments private when paging.

New searches keep the precise center out of PostgreSQL. Carry `selection_id` and `preview_id` unchanged. These opaque IDs contain authenticated ciphertext bound to the selected offer. The adapter still requires the center for an explicitly requested order. Older previews continue to read their original encrypted payload. The host and CLI process receive the location in their inputs, so disable input capture and process-argument recording.

Look up `search.center` by trace_id. The source is a bounded input category. The reason identifies a direct fix, geocoding, missing data or rejected inputs. Only explicit address and area searches use location-by-address. No host geolocation is requested by the gateway and there is no automatic fallback to a city center.

Search accepts optional page (default 1), page_size (default 10) and max_distance_km (default 8). Omitted flags retain CLI defaults. On the first page omit cursors. When is_last_page is false, increment page and pass both query_id and request_id from the previous response unchanged. Preserve keyword, location, size and distance. Stop if either cursor is missing. Cursor values must be nonempty, without whitespace, control characters or a leading hyphen. Metadata (page, page_size, is_last_page, query_id and request_id) is reported when supplied.

Search preserves productId, poiId, productName, poiName, distanceText, imageUrl and available salePrice. Prices are group-buy listing prices in CNY yuan per offer. Missing prices are omitted. Zero is preserved. Checkout totals require an independent binding quote.

| Account tool | Action |
| --- | --- |
| login | Use {} when login is needed. Show the private HTTPS link and locally generated QR image together. The link remains usable if rendering fails. |
| claim_coupons | Actually claims coupons. Require an explicit request and confirmed=true. Return coupon names, discounts, thresholds, validity and claim status where supplied. Already-claimed results have zero new coupons. Never claim during search or purchase. |

### MCP Apps and sign-in

Expose the existing authenticated /mcp endpoint through HTTPS and the existing OAuth sidecar. Configure a ChatGPT custom connector or LobeHub client with MCP Apps enabled, then refresh tool discovery. No additional UI service, role, key or JavaScript dependency is required. Support depends on the host implementing the MCP Apps bridge.

The five interactive tools advertise UI resources in _meta.ui.resourceUri. An authenticated resources/list or resources/read returns only a generic embedded HTML card with MIME type text/html;profile=mcp-app. The iframe initializes over JSON-RPC postMessage, receives tool input and results from the parent, and requests tools/call or ui/open-link through that bridge. Remote scripts, direct API calls, nested frames, local storage and app credentials are unnecessary. Product photos are restricted to specific image origins and omit query strings and fragments. Unsupported images fall back to text. Never send tool responses or private URLs to logs, caches or third-party QR generators.

Search cards reuse the original input and both cursors for paging. Set the quantity on the offer row. A click on the order button prepares and submits the unpaid order. Viewing a card has no order side effects. Users independently open the payment page or scan the returned payment image. The final charge may differ from the reference price. Coupon cards only display the result of an explicitly approved claim.

1. On login_required, invoke login privately once. It immediately returns structuredContent with status and expiry, plus a private link and locally generated PNG in the authenticated tool response. The App uses check_login with the attempt_id every five seconds while visible and awaiting, stopping at expiry, error, teardown or a terminal result. This read-only app tool never creates a link or invokes the adapter. A single background worker waits up to ten minutes.
2. Non-App clients get short text and an image when available. Show the private link and QR together. Resume login once after user authorization. Never have the model poll. Retry only the original read once. Never repeat a write. After failure, a new login {} starts a fresh attempt. A valid pending attempt keeps its link. Use action=check to inspect a failed attempt or action=retry after failure or expiry. Session checks validate both the cached and online session.
3. Use action=reauthorize or action=logout with confirmed=true only after an explicit request. Revocation clears database credentials before invoking logout in an isolated copy. A successful cache-clear flag and missing session on get-token verify local sign-out. An unverified logout leaves database access revoked. Upstream revocation across other devices is unverified.

The operator adapter must support get-device-token, auth-get-code (type auth_link with an HTTPS url), auth-poll-token, get-token, check-login and logout. A cached session returns type token and goes through session verification. The login.challenge event records a bounded type, has_link and an outcome code. For code `invalid_link`, inspect the fixed `reason` field. Values are `scheme` for a non-HTTPS scheme, `parse` for invalid syntax or a missing host, `userinfo` for embedded credentials, `port` for a nondefault port. The trusted adapter supplies HTTPS login and checkout destinations. Their hosts may vary. Cards open them only on user interaction. Remote image origins remain restricted by CSP. Never record raw values. Validate the session using the adapter in isolation before production use. Never send credentials in tool arguments.

### Unpaid order creation

1. Use selection_id from an authenticated search result with a request ID, product and store. prepare_order binds the selection and quantity to a preview ID. The displayed offer price is indicative. No final quote is available.
2. For a requested order, pass preview_id to confirm_order once. The operator must supply an adapter whose order command creates an unpaid order only. The gateway checks the payment mode, obtains a device identifier from the restored session, and passes the bound product, store, city, quantity, coordinates and device UUID to order. Unknown or inconsistent modes fail closed. No payment or coupon command follows. The device UUID has no assumed deduplication semantics.
3. Show the returned order ID and available HTTPS payment link and QR image privately. Never generate a QR from a payment link. Verify the final amount and terms on the payment page. Manual checkout is always available when the adapter supplies a link or image.

The returned `payment_methods` array contains public code and label pairs for this order: `wechat_pay` (微信支付), `payment_page` (付款页), and `qr_code` (扫码付款). A mode check or unpaid status alone never establishes WeChat availability. A generic merchant link or image identifies a manual entry point only. Rendering a result performs no payment operation. Correlate `checkout.routes` with `mcp.tool` via trace_id. Mode is the adapter flag, not a payment receipt. challenge_present, page_present and qr_present describe presence while has_wechat, has_page and has_qr describe usable routes. Fixed reason codes explain missing or rejected methods. These fields never include payment data or account identifiers. Keep the existing private structured handoff out of transcripts and logs.

If the order has no usable payment challenge, trusted link or QR image, confirm_order returns `payment_unavailable` with the existing order ID. Check that order in Meituan. Never submit it again. Without an independently verified final amount, do not initiate payment.

For optional cross-server checkout, connect the independent WeChat Pay MCP to the host. Meituan registers no payment tools and needs no WeChat credentials. The host and model can read payment challenges in structuredContent. Keep tool results out of logs.

A nonempty `WeixinPay-Required` is the private challenge for this order. Never print it. For an authorized payment with a verified final amount, the host can pass it as `paymentCode` to the independent `weixinpay_pay` tool once. This may charge immediately. The host enforces payment consent and deduplication. For uncertain results query the payment through the external provider. Never retry payment or use a payment link as a code.

PostgreSQL uniquely identifies a selection by session generation, search request, product, store and city. The preview ID binds one submission to the selected order. A transaction moves pending to unknown before invoking the adapter. A valid response records submitted. Ambiguous outcomes, timeouts and crashes consume the preview permanently. Check the upstream order list manually before making another purchase. A fresh search can issue a distinct request ID. There is no upstream exactly-once guarantee.

## Card verification

Run `node tests/apps.cjs` with Playwright available on the local Node module path and a local Chromium executable (optionally set CHROME_BIN). The fixture runs the embedded page in a sandboxed iframe, denies network requests, simulates the host bridge and clicks through a synthetic purchase. It verifies hostile text handling, pagination, explicit purchase confirmation, logout confirmation, status transitions and host link requests. It cannot connect to a live account.

For a real supported host, refresh connector discovery after updating the server. Verify images, private link opening, tool calls from the component, and OAuth forwarding separately. When a client does not expose card-to-tool calls, continue in chat and provide the preview ID explicitly before any order creation. Do not paste API credentials into cards.

## Verification and release

    # Use a separate disposable PostgreSQL database for TEST_DATABASE_URL.
    test -n "$TEST_DATABASE_URL"
    go generate ./...
    go vet ./...
    go test -race -covermode=atomic -coverprofile=coverage.out ./...
    go tool cover -func=coverage.out
    ./smoke.sh

The Ginkgo/Gomega suite uses gomock and synthetic fixtures. PostgreSQL integration tests use isolated randomized table prefixes and skip without TEST_DATABASE_URL. The CI test job supplies a temporary database and enforces coverage. The smoke script builds a disposable Alpine shell fixture image, starts the gateway and checks HTTP initialization, discovery, synthetic sign-in, pagination and consent rejection. These checks validate the wrapper only. CI requires more than 90% statement coverage and runs native Linux amd64 and arm64 smoke jobs. Manual Release accepts a new vMAJOR.MINOR.PATCH on main and publishes the scratch image to GHCR and a GitHub release.
