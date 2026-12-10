#!/bin/sh
# Runs the tests against a throwaway replica set (mongo.sh). From the repo root.
set -eu
name=mongoquery-test
docker run -d --rm --name "$name" -p 127.0.0.1:37111-37112:37111-37112 \
  -v "$PWD/testdata/mongo.sh:/mongo.sh:ro" --entrypoint bash "${MONGO_IMAGE:-mongo:8}" /mongo.sh >/dev/null
trap 'docker stop -t 1 "$name" >/dev/null' EXIT
tries=0
until docker logs "$name" 2>&1 | grep -qx ready; do
  tries=$((tries + 1))
  [ "$tries" -lt 120 ] || { echo "MongoDB didn't start" >&2; docker logs "$name" >&2; exit 1; }
  sleep 1
done
MONGOQUERY_TEST_MONGO=1 "${GO:-go}" test -race -count=1 .
