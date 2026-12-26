package controller

import (
	bestgresv1 "bestgres/api/v1"
	"bestgres/pgbackrest"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	"github.com/aws/aws-sdk-go-v2/credentials/ec2rolecreds"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// objectLock is the lock on one stored object. The mode is empty if there is none.
type objectLock struct {
	Mode    bestgresv1.ObjectLockMode
	Created time.Time
	Until   time.Time
}

// checkObjectLock asks the storage service how the oldest and newest backups are locked. pgBackRest
// cannot tell, and settings of the bucket would not show that they apply to these backups.
func (r *backupRunner) checkObjectLock(ctx context.Context, bgCluster *bestgresv1.BGCluster, oldest, newest string) *bestgresv1.ObjectLockStatus {
	want := bgCluster.Spec.Backup.ObjectLock
	if want == nil {
		return nil
	}
	status := &bestgresv1.ObjectLockStatus{}
	path := pgbackrest.RepositoryPath(bgCluster)
	lock, err := r.readLock(ctx, bgCluster, pgbackrest.ManifestKey(path, newest))
	if err != nil {
		status.Message = fmt.Sprintf("cannot check the lock of backup %s: %v", newest, err)
		return status
	}
	status.Mode = lock.Mode
	if lock.Mode != "" {
		status.LockedUntil = &metav1.Time{Time: lock.Until.Truncate(time.Second)}
	}
	if status.Message = lockProblem(want, lock); status.Message != "" {
		return status
	}

	if oldest != newest {
		lock, err = r.readLock(ctx, bgCluster, pgbackrest.ManifestKey(path, oldest))
		if err != nil {
			status.Message = fmt.Sprintf("cannot check the lock of backup %s: %v", oldest, err)
			return status
		}
		if lock.Mode == "" || !lock.Until.After(time.Now()) {
			status.Message = fmt.Sprintf("backup %s is still kept but not locked. If it was made after Object Lock was turned on, "+
				"the bucket has to lock files for more days", oldest)
			return status
		}
	}
	status.Locked = true
	return status
}

// lockProblem returns why the lock on a new backup is weaker than asked
func lockProblem(want *bestgresv1.BackupObjectLock, lock *objectLock) string {
	// The service sets both times itself, but not necessarily from the same reading of its clock
	const tolerance = time.Minute
	days := lock.Until.Sub(lock.Created).Hours() / 24
	switch {
	case lock.Mode == "":
		return "the newest backup is not locked. The bucket needs Object Lock with a default retention, and the credentials need s3:GetObjectRetention"
	case lock.Mode != bestgresv1.ObjectLockCompliance && want.Mode != bestgresv1.ObjectLockGovernance:
		return fmt.Sprintf("the bucket locks files in %s mode, which some users can bypass", lock.Mode)
	case lock.Until.Add(tolerance).Before(lock.Created.AddDate(0, 0, int(want.Days))):
		return fmt.Sprintf("the bucket locks files for %.1f days instead of %d", days, want.Days)
	}
	return ""
}

// readObjectLock reads the lock of an object in the cluster's backup repository.
func readObjectLock(ctx context.Context, bgCluster *bestgresv1.BGCluster, key string) (*objectLock, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	s3 := bgCluster.Spec.Backup.Repository.S3
	credentials, err := s3Credentials(ctx, s3)
	if err != nil {
		return nil, err
	}
	httpClient := &http.Client{}
	if s3.CASecret != "" {
		pem, err := os.ReadFile(filepath.Join(pgbackrest.ConfigDir, pgbackrest.CAKey))
		if err != nil {
			return nil, err
		}
		roots := x509.NewCertPool()
		if !roots.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("caSecret holds no certificate")
		}
		transport := http.DefaultTransport.(*http.Transport).Clone()
		transport.TLSClientConfig = &tls.Config{RootCAs: roots}
		defer transport.CloseIdleConnections()
		httpClient.Transport = transport
	}
	return headObjectLock(ctx, httpClient, s3, credentials, key)
}

func s3Credentials(ctx context.Context, s3 bestgresv1.S3Repository) (aws.Credentials, error) {
	if s3.CredentialsSecret == "" {
		credentials, err := ec2rolecreds.New().Retrieve(ctx)
		if err != nil {
			return aws.Credentials{}, fmt.Errorf("reading the credentials of the instance role: %w", err)
		}
		return credentials, nil
	}
	conf, err := os.ReadFile(filepath.Join(pgbackrest.ConfigDir, pgbackrest.ConfigKey))
	if err != nil {
		return aws.Credentials{}, err
	}
	id, secret := pgbackrest.S3Keys(string(conf))
	return aws.Credentials{AccessKeyID: id, SecretAccessKey: secret}, nil
}

func headObjectLock(ctx context.Context, httpClient *http.Client, s3 bestgresv1.S3Repository, credentials aws.Credentials, key string) (*objectLock, error) {
	url := "https://" + s3.Bucket + "." + s3.Endpoint + key
	if s3.PathStyle {
		url = "https://" + s3.Endpoint + "/" + s3.Bucket + key
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodHead, url, nil)
	if err != nil {
		return nil, err
	}
	empty := sha256.Sum256(nil)
	hash := hex.EncodeToString(empty[:])
	request.Header.Set("X-Amz-Content-Sha256", hash)
	err = v4.NewSigner(func(o *v4.SignerOptions) { o.DisableURIPathEscaping = true }).
		SignHTTP(ctx, credentials, request, hash, "s3", s3.Region, time.Now())
	if err != nil {
		return nil, err
	}
	response, err := httpClient.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("the storage service answered %s", response.Status)
	}

	lock := &objectLock{Mode: bestgresv1.ObjectLockMode(strings.ToLower(response.Header.Get("X-Amz-Object-Lock-Mode")))}
	if lock.Mode == "" {
		return lock, nil
	}
	if lock.Until, err = time.Parse(time.RFC3339, response.Header.Get("X-Amz-Object-Lock-Retain-Until-Date")); err != nil {
		return nil, fmt.Errorf("reading the end of the lock: %w", err)
	}
	if lock.Created, err = http.ParseTime(response.Header.Get("Last-Modified")); err != nil {
		return nil, fmt.Errorf("reading when the backup was stored: %w", err)
	}
	return lock, nil
}
