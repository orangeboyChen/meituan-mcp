#!/bin/sh
set -eu
case "$1" in
 location-by-address) echo '{"ok":true,"cityId":1,"lat":0,"lng":0}' ;;
 search) if [ "$3" = "expired" ]; then echo '{"ok":false,"error":"NO_TOKEN"}'; exit 1; fi
 if [ "${10:-}" = "--page" ] && [ "${11:-}" = "2" ]; then
 [ "$*" = "search --keyword sample --lat 0 --lng 0 --city-id 1 --page 2 --page-size 5 --query-id Q --request-id R --max-distance-km 15" ] || exit 2
 echo '{"ok":true,"success":true,"productList":[{"productId":"C","poiId":"D"}],"isLastPage":true,"queryId":"Q","requestId":"R2","page":2,"pageSize":5}'
 exit 0
 fi
 echo '{"ok":true,"success":true,"isLastPage":false,"queryId":"Q","requestId":"R","page":1,"pageSize":10,"productList":[{"productId":"A","poiId":"B","productName":"Sample","poiName":"Demo","salePrice":12.50,"imageUrl":"https://example.invalid/sample"}]}' ;;
 hotword) echo '{"ok":true,"hotWords":["sample"]}' ;;
 auth-get-code) if [ -f "$HOME/mock-session" ]; then echo '{"ok":true,"type":"token","ignored":"discarded"}'; exit 0; fi
 echo '{"ok":true,"ignored":"discarded","type":"auth_link","url":"https://example.invalid/"}' ;;
 auth-poll-token)
 if [ -f "$HOME/mock-pending" ]; then echo '{"ok":false,"error":"POLL_FAILED"}'; exit 1; fi
 if [ -f "$HOME/mock-error" ]; then exit 1; fi
 touch "$HOME/mock-session"; echo '{"ok":true,"ignored":"discarded"}' ;;
 issue) if [ -f "$HOME/mock-issued" ]; then echo '{"success":false,"code":1014,"cached":true,"coupon_count":1}'; exit 0; fi; touch "$HOME/mock-issued"
 echo '{"success":true,"coupon_count":1}' ;;
 quote)
 if [ -f "$HOME/mock-unsupported" ]; then echo '{"ok":false,"error":"UNKNOWN_COMMAND"}'; exit 1; fi
 echo '{"ok":true,"quote":{"binding":"atomic_v1","cityId":1,"quantity":'"${9}"',"productId":"A","poiId":"B","productName":"Sample","poiName":"Demo","total":"2.00","currency":"CNY","validity":"one day","reference":"R"}}' ;;
 order)
 [ "$2" = "--product-id" ] && [ "$3" = "A" ] && [ "$5" = "B" ] && [ "$7" = 1 ] && [ "$9" = 2 ] && [ "${11}" = R ] && [ "${13}" = 2.00 ] && [ "${15}" != "" ] || exit 1
 echo '{"ok":true,"orderId":"X"}' ;;
 *) exit 2 ;;
esac
