#!/usr/bin/env bash
set -euo pipefail

if [[ $# -ne 2 ]]; then
    echo "Usage: $0 <existing-bucket> <local-video-file>" >&2
    exit 2
fi

bucket=$1
source_file=$2

if [[ ! -f "$source_file" ]]; then
    echo "Input file does not exist: $source_file" >&2
    exit 2
fi
if ! command -v aws >/dev/null 2>&1; then
    echo "AWS CLI is required" >&2
    exit 2
fi

: "${VHSS3_ACCESS_KEY:?Load VHSS3_ACCESS_KEY from .env first}"
: "${VHSS3_SECRET_KEY:?Load VHSS3_SECRET_KEY from .env first}"

export AWS_ACCESS_KEY_ID="$VHSS3_ACCESS_KEY"
export AWS_SECRET_ACCESS_KEY="$VHSS3_SECRET_KEY"
export AWS_DEFAULT_REGION=us-east-1

endpoint=${VHSS3_ENDPOINT_URL:-http://localhost:9000}
key="vhss3-roundtrip-$(date -u +%Y%m%dT%H%M%SZ)-$$"
tmp_dir=$(mktemp -d)
object_created=0

cleanup() {
    exit_code=$?
    trap - EXIT
    if [[ $object_created -eq 1 ]]; then
        if ! aws --endpoint-url "$endpoint" --region us-east-1 \
            s3api delete-object --bucket "$bucket" --key "$key" >/dev/null; then
            echo "Warning: could not delete s3://$bucket/$key; remove it manually" >&2
        fi
    fi
    rm -rf -- "$tmp_dir"
    exit "$exit_code"
}
trap cleanup EXIT

echo "Uploading s3://$bucket/$key"
aws --endpoint-url "$endpoint" --region us-east-1 \
    s3api put-object --bucket "$bucket" --key "$key" --body "$source_file" >/dev/null
object_created=1

echo "Reading and verifying the object"
aws --endpoint-url "$endpoint" --region us-east-1 \
    s3api get-object --bucket "$bucket" --key "$key" "$tmp_dir/readback" >/dev/null
if ! cmp -s "$source_file" "$tmp_dir/readback"; then
    echo "Downloaded object does not match the uploaded file" >&2
    exit 1
fi

echo "Deleting s3://$bucket/$key (this also deletes its YouTube video)"
aws --endpoint-url "$endpoint" --region us-east-1 \
    s3api delete-object --bucket "$bucket" --key "$key" >/dev/null
object_created=0
echo "Upload, read, comparison, and delete succeeded"
