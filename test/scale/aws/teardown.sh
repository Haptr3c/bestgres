#!/usr/bin/env bash
# Deletes everything launch.sh created, after copying the results to ./results-<time>.
# Usage: AWS_PROFILE=... ACCOUNT=... teardown.sh
set -uo pipefail
cd "$(dirname "$0")" || exit
# shellcheck source=common.sh
source ./common.sh
ids() { aws ec2 "$1" --filters "$FILTER" --query "$2" --output text; }

if aws s3api head-bucket --bucket "$BUCKET" >/dev/null 2>&1; then
  results="results-$(date +%Y%m%d-%H%M%S)"
  aws s3 cp --recursive --only-show-errors "s3://$BUCKET/results/" "$results" && echo "Results are in $PWD/$results"
fi
instances="$(aws ec2 describe-instances --filters "$FILTER" Name=instance-state-name,Values=pending,running,stopping,stopped --query 'Reservations[].Instances[].InstanceId' --output text)"
if [ -n "$instances" ]; then
  aws ec2 terminate-instances --instance-ids $instances >/dev/null
  aws ec2 wait instance-terminated --instance-ids $instances
fi
for schedule in $(aws scheduler list-schedules --name-prefix "$TAG-" --query 'Schedules[].Name' --output text); do aws scheduler delete-schedule --name "$schedule"; done
if aws s3api head-bucket --bucket "$BUCKET" >/dev/null 2>&1; then
  # Backups that were cut off leave parts of files behind, which cost money but are not listed as objects
  aws s3api list-multipart-uploads --bucket "$BUCKET" --query 'Uploads[].[UploadId, Key]' --output text | while read -r upload key; do
    [ "$upload" = None ] || aws s3api abort-multipart-upload --bucket "$BUCKET" --key "$key" --upload-id "$upload"
  done
  aws s3 rb --force "s3://$BUCKET" | tail -1
fi
for subnet in $(ids describe-subnets 'Subnets[].SubnetId'); do aws ec2 delete-subnet --subnet-id "$subnet"; done
for vpc in $(ids describe-vpcs 'Vpcs[].VpcId'); do
  for gateway in $(ids describe-internet-gateways 'InternetGateways[].InternetGatewayId'); do
    aws ec2 detach-internet-gateway --internet-gateway-id "$gateway" --vpc-id "$vpc"
    aws ec2 delete-internet-gateway --internet-gateway-id "$gateway"
  done
  aws ec2 delete-vpc --vpc-id "$vpc"
done
if aws iam get-instance-profile --instance-profile-name "$TAG" >/dev/null 2>&1; then
  aws iam remove-role-from-instance-profile --instance-profile-name "$TAG" --role-name "$TAG"
  aws iam delete-instance-profile --instance-profile-name "$TAG"
fi
for role in "$TAG" "$TAG-stop"; do
  aws iam get-role --role-name "$role" >/dev/null 2>&1 || continue
  aws iam delete-role-policy --role-name "$role" --policy-name test
  aws iam delete-role --role-name "$role"
done

left="$(aws ec2 describe-instances --filters "$FILTER" Name=instance-state-name,Values=pending,running,stopping,stopped,shutting-down --query 'Reservations[].Instances[].InstanceId' --output text)$(ids describe-volumes 'Volumes[].VolumeId')$(ids describe-vpcs 'Vpcs[].VpcId')$(ids describe-subnets 'Subnets[].SubnetId')$(ids describe-internet-gateways 'InternetGateways[].InternetGatewayId')"
aws s3api head-bucket --bucket "$BUCKET" >/dev/null 2>&1 && left="$left $BUCKET"
if [ -n "$left" ]; then echo "STILL THERE: $left" >&2; exit 1; fi
echo "Everything the test created is gone"
