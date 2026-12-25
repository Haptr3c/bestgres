#!/usr/bin/env bash
# Starts one run of the scale test on a single EC2 instance, which terminates itself.
# Usage: AWS_PROFILE=... ACCOUNT=... COMMIT=<sha> INSTANCE_TYPE=... HOURLY_PRICE=... MAX_MINUTES=... SETTINGS="SIZE_GB=100 ..." launch.sh
set -euo pipefail
cd "$(dirname "$0")"
# shellcheck source=common.sh
source ./common.sh
: "${COMMIT:?}" "${INSTANCE_TYPE:?}" "${HOURLY_PRICE:?}" "${MAX_MINUTES:?}" "${SETTINGS:?}"

running="$(aws ec2 describe-instances --filters "$FILTER" Name=instance-state-name,Values=pending,running,stopping,stopped --query 'Reservations[].Instances[].InstanceId' --output text)"
[ -z "$running" ] || { echo "A run is already active: $running" >&2; exit 1; }
echo "This instance can cost at most \$$(awk -v p="$HOURLY_PRICE" -v m="$MAX_MINUTES" 'BEGIN { printf "%.2f", p * (m + 10) / 60 }'), plus S3"

echo "Bucket $BUCKET"
if ! aws s3api head-bucket --bucket "$BUCKET" >/dev/null 2>&1; then
  aws s3api create-bucket --bucket "$BUCKET" >/dev/null # in us-east-1, which takes no location
  aws s3api put-public-access-block --bucket "$BUCKET" --public-access-block-configuration BlockPublicAcls=true,IgnorePublicAcls=true,BlockPublicPolicy=true,RestrictPublicBuckets=true
  aws s3api put-bucket-tagging --bucket "$BUCKET" --tagging "TagSet=[{Key=project,Value=$TAG}]"
  # In case the teardown never runs
  aws s3api put-bucket-lifecycle-configuration --bucket "$BUCKET" --lifecycle-configuration '{"Rules": [{"ID": "expire", "Status": "Enabled", "Filter": {}, "Expiration": {"Days": 2}, "AbortIncompleteMultipartUpload": {"DaysAfterInitiation": 1}}]}'
fi

role() { # <name> <service> <policy>
  if ! aws iam get-role --role-name "$1" >/dev/null 2>&1; then
    aws iam create-role --role-name "$1" --tags "Key=project,Value=$TAG" --assume-role-policy-document "{\"Version\": \"2012-10-17\", \"Statement\": [{\"Effect\": \"Allow\", \"Principal\": {\"Service\": \"$2\"}, \"Action\": \"sts:AssumeRole\"}]}" >/dev/null
  fi
  aws iam put-role-policy --role-name "$1" --policy-name test --policy-document "$3"
}
echo "Roles"
role "$TAG" ec2.amazonaws.com "{\"Version\": \"2012-10-17\", \"Statement\": [{\"Effect\": \"Allow\", \"Action\": [\"s3:ListBucket\", \"s3:ListBucketMultipartUploads\"], \"Resource\": \"arn:aws:s3:::$BUCKET\"}, {\"Effect\": \"Allow\", \"Action\": [\"s3:GetObject\", \"s3:PutObject\", \"s3:DeleteObject\", \"s3:AbortMultipartUpload\"], \"Resource\": \"arn:aws:s3:::$BUCKET/*\"}]}"
role "$TAG-stop" scheduler.amazonaws.com "{\"Version\": \"2012-10-17\", \"Statement\": [{\"Effect\": \"Allow\", \"Action\": \"ec2:TerminateInstances\", \"Resource\": \"*\", \"Condition\": {\"StringEquals\": {\"aws:ResourceTag/project\": \"$TAG\"}}}]}"
if ! aws iam get-instance-profile --instance-profile-name "$TAG" >/dev/null 2>&1; then
  aws iam create-instance-profile --instance-profile-name "$TAG" --tags "Key=project,Value=$TAG" >/dev/null
  aws iam add-role-to-instance-profile --instance-profile-name "$TAG" --role-name "$TAG"
  sleep 15 # until EC2 knows the profile
fi

echo "Network"
vpc="$(aws ec2 describe-vpcs --filters "$FILTER" --query 'Vpcs[0].VpcId' --output text)"
if [ "$vpc" = None ]; then
  vpc="$(aws ec2 create-vpc --cidr-block 10.99.0.0/16 --tag-specifications "$(tags vpc)" --query Vpc.VpcId --output text)"
  gateway="$(aws ec2 create-internet-gateway --tag-specifications "$(tags internet-gateway)" --query InternetGateway.InternetGatewayId --output text)"
  aws ec2 attach-internet-gateway --internet-gateway-id "$gateway" --vpc-id "$vpc"
  table="$(aws ec2 describe-route-tables --filters "Name=vpc-id,Values=$vpc" --query 'RouteTables[0].RouteTableId' --output text)"
  aws ec2 create-route --route-table-id "$table" --destination-cidr-block 0.0.0.0/0 --gateway-id "$gateway" >/dev/null
fi
# The default security group only lets its own members in, and this VPC has one instance
image="$(aws ssm get-parameter --name /aws/service/ami-amazon-linux-latest/al2023-ami-kernel-default-x86_64 --query Parameter.Value --output text)"

sed -e "s|@MAX_MINUTES@|$MAX_MINUTES|g" -e "s|@BUCKET@|$BUCKET|g" -e "s|@REGION@|$AWS_REGION|g" -e "s|@COMMIT@|$COMMIT|g" -e "s|@SETTINGS@|$SETTINGS|g" user-data.sh > /tmp/bestgres-user-data.sh

instance=""
number=0
for zone in $(aws ec2 describe-instance-type-offerings --location-type availability-zone --filters "Name=instance-type,Values=$INSTANCE_TYPE" --query 'InstanceTypeOfferings[].Location' --output text); do
  number=$((number + 1))
  subnet="$(aws ec2 describe-subnets --filters "$FILTER" "Name=availability-zone,Values=$zone" --query 'Subnets[0].SubnetId' --output text)"
  if [ "$subnet" = None ]; then
    subnet="$(aws ec2 create-subnet --vpc-id "$vpc" --availability-zone "$zone" --cidr-block "10.99.$number.0/24" --tag-specifications "$(tags subnet)" --query Subnet.SubnetId --output text)"
  fi
  if instance="$(aws ec2 run-instances --image-id "$image" --instance-type "$INSTANCE_TYPE" --count 1 \
      --instance-initiated-shutdown-behavior terminate \
      --network-interfaces "DeviceIndex=0,SubnetId=$subnet,AssociatePublicIpAddress=true,DeleteOnTermination=true" \
      --iam-instance-profile "Name=$TAG" --user-data file:///tmp/bestgres-user-data.sh \
      --metadata-options HttpTokens=required,HttpPutResponseHopLimit=4 \
      --block-device-mappings '[{"DeviceName": "/dev/xvda", "Ebs": {"VolumeSize": 30, "VolumeType": "gp3", "DeleteOnTermination": true}}]' \
      --tag-specifications "$(tags instance)" "$(tags volume)" "$(tags network-interface)" \
      --query 'Instances[0].InstanceId' --output text)"; then
    break
  fi
  instance=""
done
[ -n "$instance" ] || { echo "No zone could start $INSTANCE_TYPE" >&2; exit 1; }

# A second stop that works even if the instance hangs or this computer is off
at="$(python3 -c "import datetime as d; print((d.datetime.now(d.timezone.utc) + d.timedelta(minutes=$MAX_MINUTES + 10)).strftime('%Y-%m-%dT%H:%M:%S'))")"
target="{\"Arn\": \"arn:aws:scheduler:::aws-sdk:ec2:terminateInstances\", \"RoleArn\": \"arn:aws:iam::$ACCOUNT:role/$TAG-stop\", \"Input\": \"{\\\"InstanceIds\\\": [\\\"$instance\\\"]}\"}"
if ! aws scheduler create-schedule --name "$TAG-$instance" --schedule-expression "at($at)" --schedule-expression-timezone UTC \
    --flexible-time-window Mode=OFF --action-after-completion DELETE --target "$target" >/dev/null; then
  echo "Could not set the second stop, so the instance is terminated" >&2
  aws ec2 terminate-instances --instance-ids "$instance" >/dev/null
  exit 1
fi

echo "Started $instance in $zone. It is terminated by $at UTC at the latest."
echo "Progress: aws s3 cp s3://$BUCKET/results/results.jsonl -"
echo "Log:      aws s3 cp s3://$BUCKET/results/scale-test.log - | tail"
