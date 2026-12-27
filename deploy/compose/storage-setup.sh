#!/bin/sh
# Prepares the object store of the local compose stack: one bucket and one restricted key for NimbusDb.
# Safe to run again on a store that is already set up.
#
# environment:
#   MINIO_ROOT_USER, MINIO_ROOT_PASSWORD   administrator of the object store
#   NIMBUS_ACCESS_KEY, NIMBUS_SECRET_KEY   key to create for NimbusDb
set -eu

# The bucket of the setting blob.bucket. compose.yaml and storage-policy.json name it too.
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

# A plain bucket: NimbusDb needs no object versioning and no lifecycle rules.
mc mb --ignore-existing "store/$bucket"

# The policy is the least NimbusDb needs on MinIO: reading and writing objects in its bucket.
# MinIO tells a missing object from a forbidden one with this alone. AWS S3 does not: there the key also needs
# s3:ListBucket on the bucket, or a read of a missing object is answered "access denied".
# JSON has no comments, which is why this one is here.
mc admin policy create store nimbusdb /setup/storage-policy.json
mc admin user add store "$NIMBUS_ACCESS_KEY" "$NIMBUS_SECRET_KEY"
mc admin policy attach store nimbusdb --user "$NIMBUS_ACCESS_KEY"
