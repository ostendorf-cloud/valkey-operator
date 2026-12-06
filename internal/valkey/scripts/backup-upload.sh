#!/bin/sh
# Uploads a Valkey RDB dump to object storage and prunes older snapshots.
#
# Runs in the backup CronJob next to an init container that produced the dump with
# "valkey-cli --rdb". Mounted from a ConfigMap the operator owns, so it is a reviewable file
# rather than a shell string inside a container spec.
#
# Required environment:
#   DUMP_PATH   path of the dump the init container wrote
#   BUCKET      target bucket
#   PREFIX      key prefix, may be empty
#   RETAIN      how many snapshots to keep
# Optional:
#   ENDPOINT    S3 compatible endpoint, empty targets AWS S3
#   SNAPSHOT    object key to write, defaults to a timestamp
set -eu

: "${DUMP_PATH:?DUMP_PATH is required}"
: "${BUCKET:?BUCKET is required}"
: "${RETAIN:?RETAIN is required}"
PREFIX="${PREFIX:-}"
ENDPOINT="${ENDPOINT:-}"

if [ ! -s "$DUMP_PATH" ]; then
  echo "dump $DUMP_PATH is missing or empty, refusing to upload" >&2
  exit 1
fi

# An empty endpoint has to mean "omit the flag" rather than "pass an empty one", so the argument
# is assembled instead of interpolated.
set -- s3api
if [ -n "$ENDPOINT" ]; then
  set -- --endpoint-url "$ENDPOINT" "$@"
fi

snapshot="${SNAPSHOT:-$(date -u +%Y%m%dT%H%M%SZ).rdb}"
if [ -n "$PREFIX" ]; then
  key="${PREFIX%/}/$snapshot"
else
  key="$snapshot"
fi

echo "uploading $DUMP_PATH to s3://$BUCKET/$key"
aws "$@" put-object --bucket "$BUCKET" --key "$key" --body "$DUMP_PATH" >/dev/null
echo "uploaded s3://$BUCKET/$key"

# Pruning happens only after a successful upload, so a failing backup can never delete the last
# good snapshot.
#
# Only keys this schedule wrote are candidates: a timestamped name directly under its own prefix.
# A key below a sub prefix such as shard-1/, a named snapshot-*.rdb and any foreign object in the
# bucket never match, so retention cannot delete them. The timestamp sorts like the time, so the
# oldest snapshot is the first in lexical order.
list_prefix="${PREFIX:+${PREFIX%/}/}"
keys="$(
  aws "$@" list-objects-v2 \
    --bucket "$BUCKET" \
    --prefix "$list_prefix" \
    --delimiter / \
    --query 'Contents[].Key' \
    --output text 2>/dev/null || true
)"

if [ -z "$keys" ] || [ "$keys" = "None" ]; then
  exit 0
fi

# The prefix is cut off in the shell and not matched as a pattern, so a dot or a bracket in it is
# a literal character.
is_snapshot() {
  case "$1" in
    "$list_prefix"*)
      printf '%s\n' "${1#"$list_prefix"}" | grep -Eq '^[0-9]{8}T[0-9]{6}Z\.rdb$'
      ;;
    *) return 1 ;;
  esac
}

candidates="$(
  printf '%s\n' "$keys" | tr '\t' '\n' | while read -r key; do
    if is_snapshot "$key"; then
      printf '%s\n' "$key"
    fi
  done | sort
)"

if [ -z "$candidates" ]; then
  exit 0
fi

total="$(printf '%s\n' "$candidates" | grep -c '.' || true)"
surplus="$((total - RETAIN))"
if [ "$surplus" -le 0 ]; then
  echo "keeping $total snapshots, retention is $RETAIN"
  exit 0
fi

printf '%s\n' "$candidates" | head -n "$surplus" | while read -r old; do
  [ -n "$old" ] || continue
  echo "pruning s3://$BUCKET/$old"
  aws "$@" delete-object --bucket "$BUCKET" --key "$old" >/dev/null
done
