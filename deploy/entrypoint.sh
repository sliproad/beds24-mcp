#!/bin/sh
# Start-up script for the container.
#
# The server should not run as root. But the disk that holds the database (a
# Fly.io volume, mounted at /data) is created owned by root, and only root can
# hand it over. So the container starts as root, does that one thing, and
# then replaces itself with the server running as the unprivileged user
# "app". From then on nothing in the container runs as root.
set -eu

data_dir="$(dirname "${DATABASE_PATH:-/data/beds24-mcp.db}")"

if [ "$(id -u)" = "0" ]; then
    mkdir -p "$data_dir"
    chown -R app:app "$data_dir"
    # 700: nobody but the server's user may enter the folder.
    chmod 700 "$data_dir"
    # exec replaces this shell, so the server receives the stop signal
    # directly and can shut down cleanly.
    exec su-exec app:app "$@"
fi

# Already unprivileged (for example `docker run --user`): just start.
exec "$@"
