package controller

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	bestgresv1 "bestgres/api/v1"

	"github.com/aws/aws-sdk-go-v2/aws"
)

func TestObjectLockStatus(t *testing.T) {
	now := time.Now()
	day := 24 * time.Hour
	lock := func(mode bestgresv1.ObjectLockMode, age, length time.Duration) *objectLock {
		return &objectLock{Mode: mode, Created: now.Add(-age), Until: now.Add(length - age)}
	}
	good := lock("compliance", day, 30*day)
	for name, test := range map[string]struct {
		mode           bestgresv1.ObjectLockMode
		oldest, newest *objectLock
		problem        string // empty if the backups count as locked
	}{
		"locked":                    {oldest: good, newest: good},
		"no lock":                   {oldest: good, newest: &objectLock{}, problem: "not locked"},
		"too short":                 {oldest: good, newest: lock("compliance", 0, 20*day), problem: "20.0 days instead of 30"},
		"governance":                {oldest: good, newest: lock("governance", 0, 30*day), problem: "governance mode"},
		"governance is accepted":    {mode: "governance", oldest: good, newest: lock("governance", 0, 30*day)},
		"compliance is better":      {mode: "governance", oldest: good, newest: good},
		"the oldest was not locked": {oldest: &objectLock{}, newest: good, problem: "oldest is still kept"},
		"the oldest lock ended":     {oldest: lock("compliance", 31*day, 30*day), newest: good, problem: "oldest is still kept"},
		"the service fails":         {oldest: good, problem: "cannot check the lock of backup newest"},
	} {
		t.Run(name, func(t *testing.T) {
			r := &backupRunner{readLock: func(_ context.Context, _ *bestgresv1.BGCluster, key string) (*objectLock, error) {
				found := map[string]*objectLock{"/p/backup/db/oldest/backup.manifest": test.oldest, "/p/backup/db/newest/backup.manifest": test.newest}[key]
				if found == nil {
					return nil, errors.New("no answer")
				}
				return found, nil
			}}
			mode := test.mode
			if mode == "" {
				mode = bestgresv1.ObjectLockCompliance
			}
			cluster := &bestgresv1.BGCluster{Spec: bestgresv1.BGClusterSpec{Backup: &bestgresv1.BackupSpec{
				Repository: bestgresv1.BackupRepository{Path: "/p"},
				ObjectLock: &bestgresv1.BackupObjectLock{Days: 30, Mode: mode},
			}}}
			status := r.checkObjectLock(context.Background(), cluster, "oldest", "newest")
			if status.Locked != (test.problem == "") || !strings.Contains(status.Message, test.problem) || (status.Locked && status.Message != "") {
				t.Errorf("got %+v, want the problem %q", status, test.problem)
			}
		})
	}
}

func TestReadingAnObjectLock(t *testing.T) {
	headers := map[string]string{}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodHead || r.URL.Path != "/b/p/backup.manifest" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if !strings.Contains(r.Header.Get("Authorization"), "Credential=id/") || !strings.Contains(r.Header.Get("Authorization"), "/r/s3/aws4_request") {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		for key, value := range headers {
			w.Header().Set(key, value)
		}
	}))
	defer server.Close()
	read := func(key string) (*objectLock, error) {
		s3 := bestgresv1.S3Repository{Bucket: "b", Region: "r", Endpoint: strings.TrimPrefix(server.URL, "https://"), PathStyle: true}
		return headObjectLock(context.Background(), server.Client(), s3, aws.Credentials{AccessKeyID: "id", SecretAccessKey: "secret"}, key)
	}

	if lock, err := read("/p/backup.manifest"); err != nil || lock.Mode != "" {
		t.Errorf("without a lock: %+v, %v", lock, err)
	}
	headers["X-Amz-Object-Lock-Mode"] = "COMPLIANCE"
	headers["X-Amz-Object-Lock-Retain-Until-Date"] = "2026-01-31T00:00:00.123Z"
	headers["Last-Modified"] = "Thu, 01 Jan 2026 00:00:00 GMT"
	lock, err := read("/p/backup.manifest")
	if err != nil || lock.Mode != bestgresv1.ObjectLockCompliance || int(lock.Until.Sub(lock.Created).Hours()) != 30*24 {
		t.Errorf("with a lock: %+v, %v", lock, err)
	}
	if _, err := read("/p/missing"); err == nil || !strings.Contains(err.Error(), "404") {
		t.Errorf("a missing backup gave %v", err)
	}
}
