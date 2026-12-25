#!/usr/bin/env bash
# shellcheck disable=SC2034 # used by the scripts that source this
# Shared by launch.sh and teardown.sh. Works with the bash 3.2 of macOS.
: "${AWS_PROFILE:?name the AWS CLI profile to use}"
: "${ACCOUNT:?set the account ID that the test may use}"
AWS_REGION="${AWS_REGION:-us-east-1}"
export AWS_PROFILE AWS_PAGER="" AWS_REGION AWS_DEFAULT_REGION="$AWS_REGION"
TAG=bestgres-scale-test
BUCKET="$TAG-$ACCOUNT-$AWS_REGION"
FILTER="Name=tag:project,Values=$TAG"
tags() { echo "ResourceType=$1,Tags=[{Key=project,Value=$TAG},{Key=Name,Value=$TAG}]"; }

actual="$(aws sts get-caller-identity --query Account --output text)"
[ "$actual" = "$ACCOUNT" ] || { echo "The profile is for account $actual, not $ACCOUNT" >&2; exit 1; }
