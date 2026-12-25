#!/bin/sh
set -eu
docker build -t gateway .
docker build -f Dockerfile.smoke -t gateway-smoke .
export API_KEY="$(openssl rand -hex 32)"
id=$(docker run --rm -d -p 127.0.0.1::8080 -e API_KEY gateway-smoke)
trap 'docker stop -t 1 "$id" >/dev/null' EXIT
endpoint="http://$(docker port "$id" 8080/tcp)/mcp"
rpc(){
 curl -fsS --retry 5 --retry-connrefused --max-time 10 -H "Authorization: Bearer $API_KEY" -H 'Accept: application/json, text/event-stream' -H 'Content-Type: application/json' --data "$1" "$endpoint"
}
rpc '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"smoke","version":"1"}}}' | grep -q serverInfo
rpc '{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}' | grep -q search_products
rpc '{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"search_products","arguments":{"keyword":"sample","address":"Synthetic City"}}}' | grep -q '"salePrice":12.50'
rpc '{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"claim_coupons","arguments":{"confirmed":true}}}' | grep -q '"error":'
echo "Container HTTP smoke passed"
