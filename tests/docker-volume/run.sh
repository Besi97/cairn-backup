#!/bin/sh
set -eu
cd "$(dirname "$0")/../.."
image="${CAIRN_DOCKER_TEST_IMAGE:?Build a helper image from this checkout first}"
id="cairn-recursive-test-$$"
cleanup() {
    docker rm -fv "$id" >/dev/null 2>&1 || :
    docker image rm "$id" >/dev/null 2>&1 || :
}
trap cleanup EXIT HUP INT TERM
docker build -f tests/docker-volume/Dockerfile -t "$id" .
# All mounts and mount syscalls stay in this disposable daemon's namespace.
# Tests run via exec, not as a consumer container that auto-stop could stop.
docker run -d --privileged --name "$id" "$id" >/dev/null
ready=
for i in $(seq 1 60); do
    if docker exec "$id" docker info >/dev/null 2>&1; then ready=1; break; fi
    sleep 1
done
if [ -z "$ready" ]; then docker logs "$id"; exit 1; fi
docker pull alpine:3.22
docker image save "$image" alpine:3.22 | docker exec -i "$id" docker load
source='/cairn-bind-fixture/source"quoted'
docker exec "$id" sh -eu -c '
    mkdir -p "$1/nested"
    mount -t tmpfs -o size=1m,mode=0755 tmpfs "$1/nested"
    printf "nested mount contents\n" > "$1/nested/payload"
' sh "$source"
docker exec \
    -e "CAIRN_DOCKER_TEST_IMAGE=$image" \
    -e "CAIRN_DOCKER_TEST_NESTED_SOURCE=$source" \
    -e CAIRN_DOCKER_TRUST_SHARED_PATHS=1 \
    "$id" make docker-volume-test
