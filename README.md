# meituan-mcp

A single-account Go MCP gateway for an operator-supplied CLI. The public scratch image contains the gateway only. Operators supply the CLI, its runtime, dependencies, trust roots and authorized session storage separately.

## Synthetic quick start

With Go 1.26.2 or later and a POSIX shell, run in an isolated development environment. The server listens on all interfaces at port 8080.

    export API_KEY="$(openssl rand -hex 32)"
    export CLI_STATE="$(mktemp -d)"
    export CLI_COMMAND="$PWD/fake.sh"
    go run .

Connect a server-side Streamable HTTP client to http://127.0.0.1:8080/mcp with Authorization: Bearer followed by the generated key. Use POST with application/json and accept both application/json and text/event-stream. The endpoint is stateless and rejects browser Origins. For ChatGPT expose HTTPS through an external OAuth sidecar, validate grants there and replace the incoming authorization header with API_KEY. Block direct backend access. Client compatibility depends on the sidecar and client policy.

## Containers

Build with `docker build -t gateway .`. For a self-contained static Linux adapter matching the target architecture, mount an executable file and an existing dedicated state directory. Set ADAPTER and STATE_DIR to absolute host paths. Prepare the state directory with mode 0700 and owner 65532. Provide API_KEY through the environment.

    docker run --rm --init -p 127.0.0.1:8080:8080 -e API_KEY \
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

    docker run --rm --init -p 127.0.0.1:8080:8080 -e API_KEY \
      -v "$ADAPTER_DIR:/adapter:ro" -v "$STATE_DIR:/state" gateway-runtime

CLI_COMMAND and CLI_STATE must be absolute. CLI_ARGS is a JSON array of fixed prefix arguments. The gateway passes HOME (CLI_STATE), PATH and LANG to the child. Supply authorization through an operator-controlled session under HOME. A CLI relying on platform-specific credential injection needs a compatible authorized adapter. Confirm persistence and concurrency safety before use. Use one replica with a persistent volume and Recreate updates. Keep each account isolated. Restart when switching accounts. Use a container init to reap orphaned grandchildren. The gateway creates a dedicated process group per invocation on Linux and macOS and terminates it before reaping the direct child. Adapters must keep helpers in that group. Restrict access to process arguments because search locations appear there.

## Tools and adapter contract

Each command returns a single JSON object, at most 1 MiB, within a shared 30-second timeout. Exit zero on handled responses including previously claimed coupons. Negative ok or success flags fail closed except for the explicit coupon cache case. The adapter must return safe display fields and keep diagnostics private. See the [public command guide](https://github.com/orangeboyChen/meituan-living-assistant/blob/main/SKILL.md) and synthetic examples in fake.sh.

API_KEY requires at least 32 characters. One Bearer key grants access to all six tools for the same account. Keep OAuth in the external sidecar. Disable request and response capture in proxies and clients. Require explicit user approval before claiming coupons or submitting an order. The client is responsible for collecting consent.

| Discovery tool | CLI and result |
| --- | --- |
| search_products | Supply keyword with either a city-qualified address or lat, lng and positive city_id. location-by-address --address supplies cityId, lat and lng. search --keyword … --lat … --lng … --city-id … returns productList. Use only user-provided locations. |
| hotwords | hotword --city-id returns hotWords. |

Search accepts optional page (default 1), page_size (default 10) and max_distance_km (default 8). Omitted flags retain CLI defaults. Gateway guardrails allow positive signed 32-bit page numbers and sizes and a finite distance above zero and below 999 km to exclude the unknown-distance sentinel. The CLI specifies defaults but no documented service maximum. On the first page omit cursors. When is_last_page is false, increment page and pass both query_id and request_id from the previous response unchanged. Preserve keyword, location, size and distance. Stop if either cursor is missing. Cursor values must be nonempty, at most 256 bytes, without whitespace, control characters or a leading hyphen. Metadata (page, page_size, is_last_page, query_id and request_id) is reported when supplied.

Search preserves productId, poiId, productName, poiName, distanceText, imageUrl and available salePrice. Prices are group-buy listing prices in CNY yuan per offer. Missing prices are omitted. Zero is preserved. Checkout totals require an independent binding quote.

| Account tool | Action |
| --- | --- |
| check_login | Call with {} on login_required. auth-get-code returning ok=true and type=token means logged_in. A missing session returns type=auth_link. While pending, auth-poll-token runs once per follow-up. POLL_FAILED preserves the existing link until expiry. Other adapter failures return a generic error. Otherwise present both the QR image and HTTPS link privately. After authorization call this same tool once to complete sign-in. |
| claim_coupons | Actually invokes issue. Require explicit user request and confirmed=true. success=true with coupon_count reports new_count. cached=true or code 1014 reports already_claimed with zero new coupons. No verified read-only listing exists. |

Invoke the requested business tool directly. On NO_TOKEN, RE_LOGIN or code 401 the gateway instructs the model to call check_login. A cached session returns completed=true. Otherwise show both the locally generated PNG QR code (MCP image content) and HTTPS link privately, wait for authorization and call check_login. Retry a read once after success. Never automatically repeat writes. The gateway serializes login requests for this account and reuses the pending link for up to two minutes in memory. The next check after expiry or restart asks the adapter for a cached session or fresh link. The adapter owns session persistence under CLI_STATE. Use one gateway per directory. All requests share a serialized command queue within the 30-second call budget because even a search may clear expired credentials. A pending authorization check can include an adapter-internal fallback. Do not loop or repeatedly request new links.

### Order confirmation

Both order tools are always discoverable. A direct order command alone cannot provide a binding preview. Adapters lacking quote support should return ok=false with error UNKNOWN_COMMAND or UNSUPPORTED. The gateway returns orders_unsupported without submitting an order. Never substitute listing prices.

1. prepare_order invokes quote --product-id … --poi-id … --city-id … --quantity … (1–99). Return ok=true and quote containing binding=atomic_v1, cityId, quantity, productId, poiId, productName, poiName, total (two-decimal string), currency CNY, validity and an opaque reference bound to account, selection, quantity and terms. Show the full preview, expiry and preview_id to the user.
2. Once the user explicitly confirms that exact preview, confirm_order accepts preview_id and confirmed=true. The gateway consumes the ID before invoking order with the selection plus --reference, --total and --idempotency-key. Only declare atomic_v1 when the adapter can create an unpaid order and atomically enforce the binding, expiry and durable deduplication, returning ok=true and orderId. Never pay, claim coupons or retry automatically. Reconcile ambiguous results manually.

Previews expire after 90 seconds or restart. The gateway keeps at most 256 live previews in memory.

## Verification and release

    go generate ./...
    go vet ./...
    go test -race -covermode=atomic -coverprofile=coverage.out ./...
    go tool cover -func=coverage.out
    ./smoke.sh

The Ginkgo/Gomega suite uses gomock and synthetic fixtures. The smoke script builds a disposable Alpine shell fixture image, starts the gateway and checks HTTP initialization, discovery, search and write rejection. These checks validate the wrapper only. CI requires more than 90% statement coverage and runs native Linux amd64 and arm64 smoke jobs. Manual Release accepts a new vMAJOR.MINOR.PATCH on main and publishes the scratch image to GHCR and a GitHub release.
