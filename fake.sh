#!/bin/sh
set -eu
case "$1" in
 location-by-address) echo '{"ok":true,"cityId":1,"lat":0,"lng":0}' ;;
 search) if [ "$3" = "expired" ]; then echo '{"ok":false,"error":"NO_TOKEN"}'; exit 1; fi
 echo '{"ok":true,"productList":[{"productId":"A","poiId":"B","productName":"Sample","poiName":"Demo","salePrice":12.50,"imageUrl":"https://example.invalid/sample"}]}' ;;
 hotword) echo '{"ok":true,"hotWords":["sample"]}' ;;
 auth-get-code) if [ -f "$HOME/mock-session" ]; then echo '{"ok":true,"type":"token","ignored":"discarded"}'; exit 0; fi
 echo '{"ok":true,"ignored":"discarded","type":"auth_link","url":"https://example.invalid/"}' ;;
 auth-poll-token)
 if [ -f "$HOME/mock-pending" ]; then echo '{"ok":false,"error":"POLL_FAILED"}'; exit 1; fi
 if [ -f "$HOME/mock-error" ]; then exit 1; fi
 touch "$HOME/mock-session"; echo '{"ok":true,"ignored":"discarded"}' ;;
 issue) if [ -f "$HOME/mock-issued" ]; then echo '{"success":false,"code":1014,"cached":true,"coupon_count":1}'; exit 0; fi; touch "$HOME/mock-issued"
 echo '{"success":true,"coupon_count":1}' ;;
 quote) echo '{"ok":true,"quote":{"productId":"A","poiId":"B","productName":"Sample","poiName":"Demo","total":"2.00","currency":"CNY","validity":"one day","reference":"R"}}' ;;
 order) echo '{"ok":true,"orderId":"X"}' ;;
 *) exit 2 ;;
esac
