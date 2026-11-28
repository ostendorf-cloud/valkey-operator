#!/bin/sh
# Seeds an empty Valkey data directory from a snapshot in object storage.
#
# Runs as an init container on a member. It is deliberately a no-op once the data directory holds
# anything: overwriting a populated member would discard live data on every restart, which is the
# opposite of what a restore is for.
#
# Where the snapshot is placed depends on how the member will read it. With the append only file
# off, Valkey loads dbfilename from dir. With it on, Valkey loads the append only directory and
# ignores the dump entirely, so the snapshot has to arrive as the base file of a manifest that
# names it. Both layouts are what Valkey itself writes.
#
# Only the first member of a set restores. The others start empty and take the data from it by
# replication, which is what a replica is for. Seeding every member instead leaves a row of members
# that all hold data and all call themselves primary, and the operator refuses to pick between
# members that hold data.
#
# Required environment:
#   DATA_DIR    the member data directory
#   BUCKET      source bucket
#   SNAPSHOT    object key of the snapshot, relative to PREFIX
#   POD_NAME    this member's pod name, whose last segment is its ordinal
# Optional:
#   PREFIX      key prefix
#   ENDPOINT    S3 compatible endpoint, empty targets AWS S3
#   APPENDONLY  "yes" when the member runs with the append only file on
set -eu

: "${DATA_DIR:?DATA_DIR is required}"
: "${BUCKET:?BUCKET is required}"
: "${SNAPSHOT:?SNAPSHOT is required}"
: "${POD_NAME:?POD_NAME is required}"
PREFIX="${PREFIX:-}"
ENDPOINT="${ENDPOINT:-}"
APPENDONLY="${APPENDONLY:-no}"

if [ "${POD_NAME##*-}" != "0" ]; then
  echo "$POD_NAME is not the first member, it syncs from the primary"
  exit 0
fi

# The snapshot is staged under a name no member ever writes and moved into place by one rename, so
# dump.rdb and appendonlydir are either absent or complete. A run that dies mid download leaves
# only the staging path. It is removed here, before the emptiness check, because a leftover would
# make the directory look populated: the retry would exit 0 and the member would start without the
# snapshot. A trap clears it after an ordinary failure, this line after a kill the trap cannot see.
rm -rf "$DATA_DIR/dump.rdb.partial" "$DATA_DIR/appendonlydir.partial"

if [ -n "$(ls -A "$DATA_DIR" 2>/dev/null)" ]; then
  echo "$DATA_DIR is not empty, leaving it alone"
  exit 0
fi

set -- s3api
if [ -n "$ENDPOINT" ]; then
  set -- --endpoint-url "$ENDPOINT" "$@"
fi

if [ -n "$PREFIX" ]; then
  key="${PREFIX%/}/$SNAPSHOT"
else
  key="$SNAPSHOT"
fi

if [ "$APPENDONLY" = "yes" ]; then
  final="$DATA_DIR/appendonlydir"
  stage="$DATA_DIR/appendonlydir.partial"
  target="$stage/appendonly.aof.1.base.rdb"
  mkdir -p "$stage"
else
  final="$DATA_DIR/dump.rdb"
  stage="$DATA_DIR/dump.rdb.partial"
  target="$stage"
fi

trap 'rm -rf "$stage"' EXIT

echo "restoring s3://$BUCKET/$key into $final"
aws "$@" get-object --bucket "$BUCKET" --key "$key" "$target" >/dev/null

if [ "$APPENDONLY" = "yes" ]; then
  # The manifest is what makes Valkey read the base file. Without it the directory is ignored and
  # the member starts empty, which is the silent failure this whole branch exists to avoid.
  : >"$stage/appendonly.aof.1.incr.aof"
  printf 'file appendonly.aof.1.base.rdb seq 1 type b\nfile appendonly.aof.1.incr.aof seq 1 type i\n' \
    >"$stage/appendonly.aof.manifest"
fi
mv "$stage" "$final"

echo "restored s3://$BUCKET/$key"
