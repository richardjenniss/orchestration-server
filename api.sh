#!/bin/bash
# api.sh METHOD PATH [JSON]
[ -f /tmp/h/jar ] || curl -sk -c /tmp/h/jar -H 'Content-Type: application/json' -d '{"password":"correct horse","local":true}' https://127.0.0.1/api/login >/dev/null
curl -sk -b /tmp/h/jar -X "$1" -H 'Content-Type: application/json' -H 'Origin: https://127.0.0.1' ${3:+-d "$3"} "https://127.0.0.1/api$2"; echo
