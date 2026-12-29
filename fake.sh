#!/bin/sh
set -eu
if [ -n "${1:-}" ] && [ -d "$1" ]; then
 control=$1
 shift
 if [ -f "$control/$1" ]; then cat "$control/$1"; exit 0; fi
fi
case "$1" in
 location-by-address) echo '{"ok":true,"cityId":1,"lat":0,"lng":0}' ;;
 search) if [ "$3" = "expired" ]; then echo '{"ok":false,"error":"NO_TOKEN"}'; exit 1; fi
 if [ "${10:-}" = "--page" ] && [ "${11:-}" = "2" ]; then
 [ "$*" = "search --keyword sample --lat 0 --lng 0 --city-id 1 --page 2 --page-size 5 --query-id Q --request-id R --max-distance-km 15" ] || exit 2
 echo '{"ok":true,"success":true,"productList":[{"productId":"C","poiId":"D"}],"isLastPage":true,"queryId":"Q","requestId":"R2","page":2,"pageSize":5}'
 exit 0
 fi
 echo '{"ok":true,"success":true,"isLastPage":false,"queryId":"Q","requestId":"R","page":1,"pageSize":10,"productList":[{"productId":"A","poiId":"B","productName":"Sample","poiName":"Demo","salePrice":12.50,"imageUrl":"https://p0.meituan.net/demo/sample.jpg"}]}' ;;
 hotword) echo '{"ok":true,"hotWords":["sample"]}' ;;
 auth-get-code) if [ -f "$HOME/a.json" ]; then echo '{"ok":true,"type":"token","ignored":"discarded"}'; exit 0; fi
 echo '{"ok":true,"ignored":"discarded","type":"auth_link","url":"https://auth.example.invalid/"}' ;;
 auth-poll-token)
 while [ -f "${control:-$HOME}/hold" ]; do sleep 0.05; done
 if [ -f "$HOME/mock-pending" ]; then echo '{"ok":false,"error":"POLL_FAILED"}'; exit 1; fi
 if [ -f "$HOME/mock-error" ]; then exit 1; fi
 sleep 0.15
 umask 077
 echo '{"device_token":"synthetic"}' > "$HOME/a.json"
 echo '{"session":"synthetic"}' > "$HOME/b.json"
  echo '{"ok":true,"ignored":"discarded"}' ;;
 check-login) echo '{"ok":true,"success":true,"logged":false}' ;;
 get-token) if [ -f "$HOME/a.json" ]; then echo '{"ok":true}'; else echo '{"ok":false,"error":"NO_TOKEN"}'; fi ;;
 logout) rm -f "$HOME/a.json" "$HOME/b.json"; echo '{"ok":true,"success":true,"cli_cache_cleared":true}' ;;
 issue) if grep -q claimed "$HOME/b.json"; then echo '{"success":false,"code":1014,"cached":true,"coupon_count":1}'; exit 0; fi
 echo '{"claimed":true}' > "$HOME/b.json"
 echo '{"ok":true,"success":true,"coupon_count":1,"coupons":[{"name":"Demo","discount_info":"Sample discount","valid_period":"one day","priceLimit":500,"couponValue":100}]}' ;;
 check-wx-ai-pay) echo '{"ok":true,"useWxAIPay":false}' ;;
 get-device-token) echo '{"ok":true,"device_token":"synthetic"}' ;;
 order)
 [ "$3" = A ] && [ "$5" = B ] && [ "$7" = 1 ] && [ "$9" = 2 ] && [ "${14}" = "--uuid" ] && [ "${15}" = synthetic ] || exit 1
 echo '{"ok":true,"success":true,"orderId":"X","useWxAIPay":false,"payShortLink":"https://checkout.example.invalid/payment","payQrCodeImage":"https://p0.meituan.net/demo/qr.png"}' ;;
 *) exit 2 ;;
esac
