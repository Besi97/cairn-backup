#!/bin/sh
# Usage: prepare-service.sh SERVICE SOURCE_DIRECTORY STAGING_DIRECTORY
set -eu

service=$1
source_dir=$2
staging=$3
stopped=no
tmp=

cleanup() {
    status=$?
    trap - 0
    if [ "$stopped" = yes ]; then
        if ! systemctl start "$service"; then
            echo "Could not restart $service; intervene manually" >&2
            status=1
        fi
    fi
    if [ -n "$tmp" ]; then
        rm -f -- "$tmp" || status=1
    fi
    exit "$status"
}
trap cleanup 0
trap 'exit 1' HUP INT TERM

# Refuse inactive or unknown state rather than start a service we did not stop.
systemctl is-active --quiet "$service"
tmp=$(mktemp "$staging/.service-data.XXXXXX")
systemctl stop "$service"
stopped=yes
tar -C "$source_dir" -cf "$tmp" .
mv -f -- "$tmp" "$staging/service-data.tar"
tmp=
