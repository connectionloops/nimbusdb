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

# The policy is the least NimbusDb needs on MinIO: reading and writing objects in buckets named nimbus-*.
# MinIO tells a missing object or bucket from a forbidden one with this alone. AWS S3 does not: there the key
# also needs s3:ListBucket on the buckets, or a read of a missing object is answered "access denied".
# JSON has no comments, which is why this one is here.
mc admin policy create store nimbusdb /setup/storage-policy.json
mc admin user add store "$NIMBUS_ACCESS_KEY" "$NIMBUS_SECRET_KEY"
mc admin policy attach store nimbusdb --user "$NIMBUS_ACCESS_KEY"
