#!/bin/sh
# Prepares the object store of the local compose stack: one bucket and one restricted key for NimbusDb.
# Safe to run again on a store that is already set up.
#
# environment:
#   MINIO_ROOT_USER, MINIO_ROOT_PASSWORD   administrator of the object store
#   NIMBUS_ACCESS_KEY, NIMBUS_SECRET_KEY   key to create for NimbusDb
set -eu

bucket=nimbus-data

# Setting the alias logs in, so it only succeeds once the store serves requests.
tries=30
until mc alias set store http://storage:9000 "$MINIO_ROOT_USER" "$MINIO_ROOT_PASSWORD"; do
  tries=$((tries - 1))
  if [ "$tries" -eq 0 ]; then
    echo "The object store did not become ready." >&2
    exit 1
  fi
  sleep 1
done

# Same settings as NimbusDb's own CreateBucket: versioned, and old versions and delete markers go after a day.
mc mb --ignore-existing "store/$bucket"
mc version enable "store/$bucket"
mc ilm import "store/$bucket" <<'JSON'
{
  "Rules": [
    {"ID": "CleanDeleteMarkers", "Status": "Enabled", "DelMarkerExpiration": {"Days": 1}},
    {"ID": "CleanOldVersions", "Status": "Enabled", "NoncurrentVersionExpiration": {"NoncurrentDays": 1}}
  ]
}
JSON

# The policy covers every bucket named nimbus-*, so a request for a missing one is answered "not found"
# and not "access denied".
mc admin policy create store nimbusdb /setup/storage-policy.json
mc admin user add store "$NIMBUS_ACCESS_KEY" "$NIMBUS_SECRET_KEY"
mc admin policy attach store nimbusdb --user "$NIMBUS_ACCESS_KEY"
