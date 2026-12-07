#!/bin/sh
# Starts a standalone member, as a replica when another member was promoted while it was away.
#
# Nothing in the rendered configuration makes a member a replica, so a member that restarts with
# its data claims the primary role. When the operator promoted a replica in the meantime, the two
# disagree and the operator reports a split it does not resolve. This script prevents that split
# at start time, and only where the peers prove which member was promoted.
#
# It runs as the member container itself rather than as an init container, so every start decides
# afresh. A decision kept in a file from an earlier start would outlive a later promotion of this
# member and send it after a peer it should lead.
#
# The member follows a peer only when exactly one peer reports the primary role and a promotion in
# its current lifetime. Valkey 9.0.0 src/replication.c: replicationUnsetPrimary, which REPLICAOF NO
# ONE and a FAILOVER target run, calls shiftReplicationId, and that sets second_replid_offset to the
# offset plus one. src/server.c: initServerConfig calls clearReplicationId2, which sets it to -1, and
# with the append only file on loadDataFromDisk restores no replication id. So a member that
# restarted as primary reports second_repl_offset:-1 and a promoted one does not. With the append
# only file off, the RDB load restores the saved id as the secondary one and a restarted primary
# looks promoted, which is why the operator runs this only with the append only file on. Two
# qualifying peers are themselves a split, and following either could discard data.
#
# replicationCron also clears the secondary id once a primary had no replica for the backlog time
# to live. Such a peer reports -1 and is not followed: the member starts as primary and the split
# is reported, which loses nothing.
#
# When a peer is a replica that names this member as its primary, this member was the primary and
# the peer is waiting for it. The operator promotes a replica when no member answers as primary, so
# the script waits for that promotion instead of racing it, up to WAIT_SECONDS. After that it starts
# without a primary, which is the behaviour before this script existed.
#
# The INFO fields role, master_host and second_repl_offset are documented on the INFO command page.
# valkey-cli prints a raw reply when its output is not a terminal, which the parsing below relies
# on. The password reaches valkey-cli through VALKEYCLI_AUTH and REDISCLI_AUTH, never through argv:
# Valkey 9 reads the first and falls back to the second, Valkey 8 reads only the second.
#
# Required environment:
#   POD_NAME        this member's pod name
#   STATEFULSET     the member StatefulSet name, the prefix of every peer's pod name
#   PEER_DOMAIN     the headless service domain a pod name is joined to with a dot
#   PORT            the port the members serve and replicate on
#   CONFIG_SOURCE   the rendered configuration, read only
#   CONFIG_FILE     the writable copy Valkey starts from
#   MAX_ORDINAL     the highest ordinal a peer can have
#   WAIT_SECONDS    how long to wait for a replica that names this member to be promoted
#   POLL_SECONDS    the pause between two rounds of asking
# Optional:
#   TLS             "yes" to connect with TLS, verified against TLS_DIR/ca.crt
#   TLS_CLIENT_CERT "yes" to present TLS_DIR/tls.crt and TLS_DIR/tls.key
#   TLS_DIR         where the certificate material is mounted
#   VALKEYCLI_AUTH  the password, also exported as REDISCLI_AUTH
set -eu

: "${POD_NAME:?POD_NAME is required}"
: "${STATEFULSET:?STATEFULSET is required}"
: "${PEER_DOMAIN:?PEER_DOMAIN is required}"
: "${PORT:?PORT is required}"
: "${CONFIG_SOURCE:?CONFIG_SOURCE is required}"
: "${CONFIG_FILE:?CONFIG_FILE is required}"
: "${MAX_ORDINAL:?MAX_ORDINAL is required}"
: "${WAIT_SECONDS:?WAIT_SECONDS is required}"
: "${POLL_SECONDS:?POLL_SECONDS is required}"

cp "$CONFIG_SOURCE" "$CONFIG_FILE"
chmod 0600 "$CONFIG_FILE"

self="$POD_NAME.$PEER_DOMAIN"

set -- -p "$PORT" -t 2
if [ "${TLS:-no}" = "yes" ]; then
  set -- "$@" --tls --cacert "$TLS_DIR/ca.crt"
  if [ "${TLS_CLIENT_CERT:-no}" = "yes" ]; then
    set -- "$@" --cert "$TLS_DIR/tls.crt" --key "$TLS_DIR/tls.key"
  fi
fi

# A peer that accepts the connection and never answers must not hold the start forever. timeout
# is in the official images, and without it a hanging peer is bounded by the startup probe.
limit=""
if command -v timeout >/dev/null 2>&1; then
  limit="timeout 5"
fi

deadline=$(($(date +%s) + WAIT_SECONDS))

while :; do
  primary=""
  qualifying=0
  waiting=no

  ordinal=0
  while [ "$ordinal" -le "$MAX_ORDINAL" ]; do
    peer="$STATEFULSET-$ordinal"
    ordinal=$((ordinal + 1))
    if [ "$peer" = "$POD_NAME" ]; then
      continue
    fi

    host="$peer.$PEER_DOMAIN"
    # A name that does not resolve is an ordinal the set does not have.
    info=$($limit valkey-cli -h "$host" "$@" INFO replication 2>/dev/null | tr -d '\r') || info=""

    case "$info" in
      *"role:master"*)
        case "$info" in
          *"second_repl_offset:-1"*) ;;
          *"second_repl_offset:"*)
            primary="$host"
            qualifying=$((qualifying + 1))
            ;;
        esac
        ;;
      *"role:slave"*)
        case "$info" in
          *"master_host:$self"*) waiting=yes ;;
        esac
        ;;
    esac
  done

  if [ "$qualifying" -eq 1 ]; then
    echo "start-member: following the promoted primary $primary"
    printf 'replicaof %s %s\n' "$primary" "$PORT" >>"$CONFIG_FILE"
    break
  fi
  if [ "$qualifying" -gt 1 ]; then
    echo "start-member: $qualifying promoted primaries answer, starting without one"
    break
  fi
  if [ "$waiting" = "no" ]; then
    break
  fi
  if [ "$(date +%s)" -ge "$deadline" ]; then
    echo "start-member: no replica was promoted within ${WAIT_SECONDS}s, starting without a primary"
    break
  fi
  echo "start-member: a replica follows this member, waiting for the operator to promote one"
  sleep "$POLL_SECONDS"
done

unset VALKEYCLI_AUTH REDISCLI_AUTH
exec valkey-server "$CONFIG_FILE"
