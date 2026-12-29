#!/bin/sh
set -eu
docker build -t gateway .
docker build -f Dockerfile.smoke -t gateway-smoke .
export API_KEY="$(openssl rand -hex 32)"
network=$(docker network create "gateway-test-$$")
cleanup(){
 if [ -n "${id:-}" ]; then docker stop -t 1 "$id" >/dev/null; fi
 if [ -n "${pg:-}" ]; then docker stop -t 1 "$pg" >/dev/null; fi
 docker network rm "$network" >/dev/null
}
trap cleanup EXIT
pg=$(docker run --rm -d --network "$network" --network-alias db --tmpfs /var/lib/postgresql/data -e POSTGRES_HOST_AUTH_METHOD=trust postgres:17-alpine)
attempt=0
until docker exec "$pg" pg_isready -U postgres >/dev/null 2>&1; do
 attempt=$((attempt+1))
 [ "$attempt" -lt 45 ] || exit 1
 sleep 1
done
export STATE_KEY="$(openssl rand -base64 32)"
id=$(docker run --rm --init --tmpfs /tmp:mode=1777 --network "$network" -d -p 127.0.0.1::8080 -e API_KEY -e STATE_KEY -e CLI_STATE_FILES=a.json,b.json -e DATABASE_URL=postgres://postgres@db/postgres?sslmode=disable gateway-smoke)
endpoint="http://$(docker port "$id" 8080/tcp)/mcp"
# Wait for the listener before sending MCP requests on emulated runners.
attempt=0
until [ "$(curl -s --max-time 2 -o /dev/null -w '%{http_code}' -X POST "$endpoint" || true)" = 401 ]; do
 attempt=$((attempt+1))
 [ "$attempt" -lt 15 ] || exit 1
 sleep 1
done
[ "$(curl -sS --max-time 3 -o /dev/null -w "%{http_code}" "${endpoint%/mcp}/healthz")" = 204 ] || exit 1
rpc(){
 curl -fsS --retry 5 --retry-connrefused --max-time 10 -H "Authorization: Bearer $API_KEY" -H 'Accept: application/json, text/event-stream' -H 'Content-Type: application/json' --data "$1" "$endpoint"
}
rpc '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"smoke","version":"1"}}}' | grep -q serverInfo
rpc '{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}' | grep -q search_products
rpc '{"jsonrpc":"2.0","id":9,"method":"resources/list","params":{}}' | grep -q 'ui://meituan/account/v1.html'
rpc '{"jsonrpc":"2.0","id":10,"method":"resources/read","params":{"uri":"ui://meituan/account/v1.html"}}' | grep -q 'ui/initialize'
rpc '{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"login","arguments":{},"_meta":{"progressToken":"scan"}}}' | grep -q qr_png_base64
sleep 1
rpc '{"jsonrpc":"2.0","id":8,"method":"tools/call","params":{"name":"login","arguments":{}}}' | grep -q authenticated
rpc '{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"search_products","arguments":{"keyword":"sample","address":"Synthetic City"}}}' | grep -q '"salePrice":12.50'
rpc '{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"claim_coupons","arguments":{"confirmed":false}}}' | grep -q 'invalid_arguments'
rpc '{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"search_products","arguments":{"keyword":"sample","lat":0,"lng":0,"city_id":1,"page":2,"query_id":"Q","request_id":"R","page_size":5,"max_distance_km":15}}}' | grep -q '"request_id":"R2"'
rpc '{"jsonrpc":"2.0","id":6,"method":"tools/list","params":{}}' | grep -q confirm_order
echo "Container HTTP smoke passed"
