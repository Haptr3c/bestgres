package controllers

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"bestgres/access"
	bestgresv1 "bestgres/api/v1"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// userFixture is a cluster whose primaries apply the roles when the test says so
type userFixture struct {
	*userManager
	t    *testing.T
	pods []*corev1.Pod
}

func newUserFixture(t *testing.T, sharded bool, users ...bestgresv1.UserSpec) *userFixture {
	cluster := newCluster("db", 1)
	cluster.UID = "uid"
	members := []string{"db"}
	if sharded {
		members = append(members, "db-worker-0")
	}
	f := &userFixture{t: t}
	objects := []client.Object{cluster}
	for _, member := range members {
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: member + "-0", Namespace: cluster.Namespace,
			Labels: map[string]string{bgClusterNameLabel: member, roleLabel: primaryRole}}}
		f.pods = append(f.pods, pod)
		objects = append(objects, pod)
	}
	c, scheme := newFakeClient(t, objects...)
	f.userManager = &userManager{Client: c, live: c, scheme: scheme, owner: cluster, users: users, rolesSecret: "db-roles",
		members: members, sharded: sharded, database: "postgres", now: time.Date(2026, 12, 26, 8, 0, 0, 0, time.UTC)}
	f.setHosts("db", false)
	return f
}

func (f *userFixture) step() bestgresv1.UserStatus {
	f.t.Helper()
	statuses, _, err := f.reconcile(context.Background())
	if err != nil {
		f.t.Fatal(err)
	}
	if len(statuses) == 0 {
		return bestgresv1.UserStatus{}
	}
	return statuses[0]
}

func (f *userFixture) roles() []access.Role {
	f.t.Helper()
	roles := []access.Role{}
	if err := json.Unmarshal(get(f.t, f.Client, "db-roles", &corev1.Secret{}).Data[access.RolesKey], &roles); err != nil {
		f.t.Fatal(err)
	}
	return roles
}

// apply reports the current roles as done on these pods
func (f *userFixture) apply(pods ...int) {
	f.t.Helper()
	version := get(f.t, f.Client, "db-roles", &corev1.Secret{}).ResourceVersion
	for _, i := range pods {
		pod := get(f.t, f.Client, f.pods[i].Name, &corev1.Pod{})
		encoded, _ := json.Marshal(access.Applied{Roles: version})
		pod.Annotations = map[string]string{access.AppliedAnnotation: string(encoded)}
		if err := f.Update(context.Background(), pod); err != nil {
			f.t.Fatal(err)
		}
	}
}

// settle lets the operator and the primaries work until nothing changes
func (f *userFixture) settle() bestgresv1.UserStatus {
	f.t.Helper()
	status := bestgresv1.UserStatus{}
	for range 6 {
		status = f.step()
		all := []int{}
		for i := range f.pods {
			all = append(all, i)
		}
		f.apply(all...)
	}
	return status
}

func (f *userFixture) published() (login, password string) {
	secret := &corev1.Secret{}
	if err := f.Get(context.Background(), client.ObjectKey{Name: "db-user-app", Namespace: f.owner.GetNamespace()}, secret); err != nil {
		return "", ""
	}
	return string(secret.Data["username"]), string(secret.Data["password"])
}

func (f *userFixture) request(value string) {
	secret := get(f.t, f.Client, "db-user-app", &corev1.Secret{})
	secret.Annotations = map[string]string{rotateAnnotation: value}
	if err := f.Update(context.Background(), secret); err != nil {
		f.t.Fatal(err)
	}
}

func (f *userFixture) loginWorks(login, password string) bool {
	for _, role := range f.roles() {
		for _, l := range role.Logins {
			if l.Name == login && l.Password == password {
				return true
			}
		}
	}
	return false
}

func TestUserGetsItsSecretWhenEveryPrimaryHasTheRole(t *testing.T) {
	f := newUserFixture(t, true, bestgresv1.UserSpec{Name: "app"})
	if status := f.step(); status.Ready || status.Message != waitingForPrimaries {
		t.Errorf("status %+v before anything was applied", status)
	}
	f.apply(0)
	f.step()
	if login, _ := f.published(); login != "" {
		t.Fatal("the Secret was there before the worker had the role")
	}
	f.apply(0, 1)
	f.step()
	login, password := f.published()
	if login != "app_1" || !f.loginWorks(login, password) {
		t.Fatalf("published login %q", login)
	}
	if status := f.settle(); !status.Ready || status.Secret != "db-user-app" {
		t.Errorf("status %+v at the end", status)
	}
	version := get(t, f.Client, "db-roles", &corev1.Secret{}).ResourceVersion
	node := f.roles()[0].Password
	f.settle()
	if get(t, f.Client, "db-roles", &corev1.Secret{}).ResourceVersion != version {
		t.Error("the Secret was written although nothing changed")
	}
	if node == "" || !f.roles()[0].Login || f.roles()[0].Password != node {
		t.Error("the nodes need a stable password for the role")
	}
}

func TestRotationKeepsThePublishedPasswordWorking(t *testing.T) {
	f := newUserFixture(t, false, bestgresv1.UserSpec{Name: "app", RotateEvery: "720h", GracePeriod: "2h"})
	f.settle()
	oldLogin, oldPassword := f.published()
	if f.roles()[0].Login {
		t.Error("without Citus, nothing should log in as the role itself")
	}

	f.now = f.now.Add(721 * time.Hour)
	f.step()
	if login, _ := f.published(); login != oldLogin {
		t.Fatal("the Secret changed before the primary had the new login")
	}
	f.apply(0)
	f.step()
	newLogin, newPassword := f.published()
	if newLogin == oldLogin || newPassword == oldPassword || !f.loginWorks(newLogin, newPassword) || !f.loginWorks(oldLogin, oldPassword) {
		t.Fatalf("after the rotation from %s to %s, both have to work: %+v", oldLogin, newLogin, f.roles())
	}
	f.now = f.now.Add(119 * time.Minute)
	f.settle()
	if !f.loginWorks(oldLogin, oldPassword) {
		t.Error("the grace period ended early")
	}
	f.now = f.now.Add(2 * time.Minute)
	f.settle()
	if f.loginWorks(oldLogin, oldPassword) || !f.loginWorks(newLogin, newPassword) {
		t.Error("only the new login should work after the grace period")
	}
}

func TestRotationOnRequest(t *testing.T) {
	f := newUserFixture(t, false, bestgresv1.UserSpec{Name: "app"})
	f.settle()
	first, firstPassword := f.published()
	f.request("true")
	f.settle()
	second, secondPassword := f.published()
	if second == first || !f.loginWorks(first, firstPassword) {
		t.Fatalf("%s followed %s, or the previous one does not work", second, first)
	}
	if get(t, f.Client, "db-user-app", &corev1.Secret{}).Annotations[rotateAnnotation] != "" {
		t.Error("the request was not removed")
	}
	// The previous login is still needed, so the next rotation waits
	f.request("true")
	f.settle()
	if login, _ := f.published(); login != second {
		t.Error("a second rotation started in the grace period")
	}
	f.request(rotateRevoke)
	f.settle()
	third, thirdPassword := f.published()
	if thirdPassword == secondPassword || f.loginWorks(first, firstPassword) || f.loginWorks(second, secondPassword) || !f.loginWorks(third, thirdPassword) {
		t.Errorf("a password still works that was revoked, or the new one does not: %+v", f.roles())
	}
}

func TestPasswordFromASecret(t *testing.T) {
	user := bestgresv1.UserSpec{Name: "app", PasswordSecret: &bestgresv1.PasswordSecret{Name: "vault", Key: "pw"}}
	f := newUserFixture(t, true, user)
	if status := f.settle(); status.Ready || !strings.Contains(status.Message, "vault") || f.roles()[0].Login {
		t.Errorf("status %+v without the Secret", status)
	}
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "vault", Namespace: f.owner.GetNamespace()}, Data: map[string][]byte{"pw": []byte("one")}}
	if err := f.Create(context.Background(), secret); err != nil {
		t.Fatal(err)
	}
	if status := f.settle(); !status.Ready || f.roles()[0].Password != "one" {
		t.Errorf("status %+v with the Secret", status)
	}
	if at := access.ApplyAt(get(t, f.Client, "db-roles", &corev1.Secret{}).Annotations); !at.IsZero() {
		t.Error("the first password does not need a common moment")
	}
	secret.Data["pw"] = []byte("two")
	if err := f.Update(context.Background(), secret); err != nil {
		t.Fatal(err)
	}
	f.settle()
	if at := access.ApplyAt(get(t, f.Client, "db-roles", &corev1.Secret{}).Annotations); f.roles()[0].Password != "two" || !at.After(f.now) {
		t.Errorf("the nodes change the password at %v", at)
	}
	if err := f.Delete(context.Background(), secret); err != nil {
		t.Fatal(err)
	}
	f.settle()
	if role := f.roles()[0]; role.Password != "two" || !role.Login {
		t.Error("the user lost its password together with the Secret")
	}
}

func TestRemovedUserLosesItsSecret(t *testing.T) {
	f := newUserFixture(t, false, bestgresv1.UserSpec{Name: "app"})
	f.settle()
	f.users = nil
	f.step()
	if len(f.roles()) != 0 {
		t.Error("the role is still wanted")
	}
	err := f.Get(context.Background(), client.ObjectKey{Name: "db-user-app", Namespace: f.owner.GetNamespace()}, &corev1.Secret{})
	if !errors.IsNotFound(err) {
		t.Errorf("reading the Secret: %v", err)
	}
	if err := checkUserNames([]bestgresv1.UserSpec{{Name: "a"}, {Name: "a_1"}}); err == nil {
		t.Error("two users share a login")
	}
}

func TestBuiltInPasswords(t *testing.T) {
	ctx, start := context.Background(), time.Date(2026, 12, 26, 8, 0, 0, 0, time.UTC)
	cluster := newCluster("db", 1)
	external := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "vault", Namespace: cluster.Namespace},
		Data: map[string][]byte{access.AdminKey: []byte("from vault")}}
	c, scheme := newFakeClient(t, cluster, external)
	plan := planCredentials(&bestgresv1.CredentialsSpec{Secret: "vault", RotateEvery: "100h"})
	plan.name, plan.sharded = "db", true
	run := func(now time.Time) map[string]string {
		t.Helper()
		if _, err := reconcileCredentials(ctx, c, scheme, cluster, plan, now); err != nil {
			t.Fatal(err)
		}
		values := map[string]string{}
		for key, value := range get(t, c, "db", &corev1.Secret{}).Data {
			values[key] = string(value)
		}
		return values
	}
	first := run(start)
	secret := get(t, c, "db", &corev1.Secret{})
	secret.CreationTimestamp = metav1.NewTime(start)
	if err := c.Update(ctx, secret); err != nil {
		t.Fatal(err)
	}
	if first[access.AdminKey] != "from vault" || len(first) != 4 {
		t.Fatalf("got %d passwords", len(first))
	}
	if again := run(start.Add(99 * time.Hour)); again[access.SuperuserKey] != first[access.SuperuserKey] {
		t.Error("rotated too early")
	}

	second := run(start.Add(101 * time.Hour))
	if second[access.SuperuserKey] == first[access.SuperuserKey] || second[access.PoolerKey] == first[access.PoolerKey] || second[access.AdminKey] != "from vault" {
		t.Error("only the generated passwords should change")
	}
	if second[access.PoolerUsernameKey] != "bestgres_pooler_2" {
		t.Errorf("the pooler logs in as %q", second[access.PoolerUsernameKey])
	}
	if at := access.ApplyAt(get(t, c, "db", &corev1.Secret{}).Annotations); !at.After(start.Add(101 * time.Hour)) {
		t.Error("the members do not change the passwords together")
	}

	// Poolers can still use the previous login of the pooler
	secret = get(t, c, "db", &corev1.Secret{})
	secret.Annotations[rotateAnnotation] = "true"
	if err := c.Update(ctx, secret); err != nil {
		t.Fatal(err)
	}
	third := run(start.Add(101*time.Hour + time.Minute))
	if third[access.SuperuserKey] == second[access.SuperuserKey] || third[access.PoolerKey] != second[access.PoolerKey] {
		t.Error("a request has to change all but the password of the pooler")
	}
	if fourth := run(start.Add(101*time.Hour + 2*time.Minute)); fourth[access.SuperuserKey] != third[access.SuperuserKey] {
		t.Error("one request rotated twice")
	}

	if err := c.Delete(ctx, external); err != nil {
		t.Fatal(err)
	}
	if now := run(start.Add(102 * time.Hour)); now[access.AdminKey] != "from vault" {
		t.Error("the cluster lost a password together with the Secret it came from")
	}
}
