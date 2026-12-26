# Protect backups from deletion and theft

Someone who breaks into a database also finds the credentials for its backups. With the setup below, they can neither
delete nor change stored backups for as long as the bucket locks them, and stolen storage credentials alone are not
enough to read them.

| Protection | Against | Set up in |
| --- | --- | --- |
| [S3 Object Lock](https://docs.aws.amazon.com/AmazonS3/latest/userguide/object-lock.html) in compliance mode | Deleting or overwriting backups, even by an administrator of the account | The bucket |
| Limited credentials | Removing old versions, or weakening the bucket's settings | IAM |
| `encryptionSecret` | Reading backups with only the storage credentials | `BGCluster` |
| `kmsKeyId` | Reading backups with access to the bucket but not to the key. You can also disable the key, and its use is logged | `BGCluster` and KMS |

Read [what this does not cover](#what-this-does-not-cover) too.

## How it works

pgBackRest has no setting for Object Lock and does not need one. It works in a bucket that locks every new file by default:

- **Files it rewrites**, such as `backup.info` and `archive.info`, get a new version. The old versions stay locked.
- **Expired backups** are hidden behind a delete marker, not deleted. A lifecycle rule has to remove the old versions
  once their lock has ended. Until then you pay for them.
- **An attacker** can do the same two things: hide files and put other files in their place. That breaks the backups
  until you restore from the bucket [as it was before](#restore-after-an-attack).

## Set up the bucket

Use a separate AWS account for backups if you can. For `retention: {days: 14}` with a weekly full backup, lock files for
at least 14 + 7 days and a few more, here 30, because a full backup is kept until a newer one is 14 days old.

> [!WARNING]
> Nobody can shorten a lock in compliance mode or delete the files before it ends. Try your setup with a few days first.

```bash
aws s3api create-bucket --bucket my-backups --region us-east-1 --object-lock-enabled-for-bucket
aws s3api put-object-lock-configuration --bucket my-backups --object-lock-configuration \
  '{"ObjectLockEnabled": "Enabled", "Rule": {"DefaultRetention": {"Mode": "COMPLIANCE", "Days": 30}}}'
aws s3api put-bucket-lifecycle-configuration --bucket my-backups --lifecycle-configuration '{"Rules": [{
  "ID": "remove-old-versions", "Status": "Enabled", "Filter": {},
  "NoncurrentVersionExpiration": {"NoncurrentDays": 30},
  "Expiration": {"ExpiredObjectDeleteMarker": true},
  "AbortIncompleteMultipartUpload": {"DaysAfterInitiation": 7}}]}'
```

- `NoncurrentDays` is how long you have to notice an attack. Hidden files are gone after that, once their lock has ended.
- Do not add a rule that expires current files by age. It would hide backups that are still needed.
- Files that were in the bucket before Object Lock was turned on are not locked.

## Limit the credentials

This is all the database needs. Give each cluster its own credentials and prefix.

```json
{
  "Version": "2012-10-17",
  "Statement": [
    {"Effect": "Allow", "Action": "s3:ListBucket", "Resource": "arn:aws:s3:::my-backups",
     "Condition": {"StringLike": {"s3:prefix": ["", "default", "default/*"]}}},
    {"Effect": "Allow", "Action": ["s3:GetObject", "s3:GetObjectRetention", "s3:PutObject", "s3:DeleteObject"],
     "Resource": "arn:aws:s3:::my-backups/default/*"},
    {"Effect": "Allow", "Action": ["kms:GenerateDataKey", "kms:Decrypt"], "Resource": "<ARN of the KMS key>"}
  ]
}
```

- **Do not allow `s3:DeleteObjectVersion`.** `s3:DeleteObject` only hides files. This also protects old versions whose lock has ended.
- Do not allow `s3:BypassGovernanceRetention`, `s3:PutObjectRetention`, or any `s3:PutBucket*`, `s3:PutLifecycle*` or `s3:DeleteBucket*` action.
- Do not allow `kms:ScheduleKeyDeletion`, `kms:DisableKey` or `kms:PutKeyPolicy`. Object Lock does not help if the key is deleted.

To restore after an attack, use other credentials that you keep outside the Kubernetes cluster. They need
`s3:ListBucket`, `s3:ListBucketVersions`, `s3:GetObject`, `s3:GetObjectVersion` and `kms:Decrypt`.

## Turn it on

```yaml
spec:
  backup:
    repository:
      s3:
        bucket: my-backups
        region: us-east-1
        endpoint: s3.us-east-1.amazonaws.com
        credentialsSecret: backup-s3
        kmsKeyId: arn:aws:kms:us-east-1:111122223333:key/... # optional
      encryptionSecret: backup-key
    objectLock: {days: 30} # what the bucket should do
    retention: {days: 14}
```

`objectLock` does not change the bucket. It makes Bestgres read the lock of the newest and the oldest backup from the
storage service about every minute, and report the result:

```console
$ kubectl get bgcluster bgcluster -o jsonpath='{.status.backup.objectLock}'
{"locked":true,"lockedUntil":"2027-01-25T02:00:14Z","mode":"compliance"}
```

If `locked` is false, `message` says why, and the alert `BestgresBackupNotLocked` fires after an hour. Backups go on in
any case. A bucket in governance mode is only accepted with `objectLock: {mode: governance}`, because users with a
special permission can bypass that.

If you turn this on for a cluster that already has backups, they count as not locked until the last backup from before has expired.
`kmsKeyId` applies to new files, and the older ones stay readable.

## Restore after an attack

1. **Block the stolen credentials**, and create new ones.
2. **Find the last good moment.** Signs of an attack are the alert `BestgresBackupsMissing`, `archiving: false`, a `lastBackup` or `earliestRestoreTime` that
   changed unexpectedly, and delete markers that pgBackRest did not make:
   ```bash
   aws s3api list-object-versions --bucket my-backups --prefix default/bgcluster/6f1c.../backup/db/backup.info
   ```
3. **Restore a new cluster** from the bucket as it was then:
   ```yaml
   spec:
     restore:
       repository: {...} # with the path of the attacked cluster
       repositoryTime: "2026-12-25T10:30:00Z"
   ```
   This ignores everything that was stored or deleted later. You can add `targetTime` or another target as in any
   [restore](backup.md#restore), for example if the attacker changed data before that. In a sharded cluster, set
   `repositoryTime` for the coordinator and every worker.
4. **If you keep the attacked cluster**, give it a new `backup.repository.path` and take a full backup. It does not restart.
   In a sharded cluster, workers cannot have a path, so restore it to a new cluster instead.

Practice this before you need it.

## What this does not cover

- **Reading backups from inside the database's pod or namespace.** The credentials and the passphrase are both there. The
  database has to be able to use the KMS key too, so KMS does not stop someone who has its credentials. Only
  `encryptionSecret` does, and only as long as the passphrase is not stolen with them.
- **Changes after the attack started.** While backups are hidden or overwritten, new WAL may not be stored, and anything
  stored with stolen credentials cannot be trusted.
- **Damage inside the database.** Deleted or changed rows are backed up like any others. Restore to a moment before that.
- **Attacks noticed too late.** Protection ends when the lock and `NoncurrentDays` have both passed.
- **Files deleted here and there.** Bestgres checks the newest and the oldest backup. A missing file elsewhere only shows
  when you restore or run `pgbackrest verify`.
- **Losing a key.** Backups are unreadable without the passphrase or after the KMS key is deleted. Keep the passphrase outside the
  cluster, and let only a few people manage the key.
- **Closing the AWS account**, which deletes even files that are locked in compliance mode.
- **Costs.** Someone with the credentials can upload files that you cannot delete until their lock ends. Set a billing alarm.

The [end-to-end test](../test/e2e/backup-locked.sh) carries out such an attack against SeaweedFS, with its own KMS. It has not been
run against AWS, where the policy above and credentials from an instance role are untested.
