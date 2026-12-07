package duckdb

import (
	"context"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/openeverest/plugin-user-management/backend/internal/engine"
)

func TestNormalizeRoles(t *testing.T) {
	e := New(fake.NewSimpleClientset())
	for _, test := range []struct {
		name   string
		grants []engine.RoleGrant
		want   string
	}{
		{name: "read", grants: []engine.RoleGrant{{Role: RoleRead}}, want: RoleRead},
		{
			name:   "write includes read",
			grants: []engine.RoleGrant{{Role: RoleRead}, {Role: RoleReadWrite}},
			want:   RoleReadWrite,
		},
		{
			name:   "admin includes everything",
			grants: []engine.RoleGrant{{Role: RoleRead}, {Role: RoleAdmin}},
			want:   RoleAdmin,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			roles, err := e.NormalizeRoles(test.grants)
			if err != nil {
				t.Fatal(err)
			}
			if len(roles) != 1 || roles[0].Role != test.want {
				t.Fatalf("roles = %#v, want %q", roles, test.want)
			}
		})
	}
}

func TestSyncUsersPublishesAndRevokesAccessGrants(t *testing.T) {
	ctx := context.Background()
	kube := fake.NewSimpleClientset()
	e := New(kube)
	target := engine.Target{Namespace: "team", Instance: "analytics"}
	users := []engine.DesiredUser{{
		Username:           "alice",
		Roles:              []engine.RoleGrant{{Role: RoleReadWrite}},
		Password:           engine.SecretKeyRef{Name: "alice-credentials", Key: "password"},
		ManagedCredentials: true,
	}}

	if err := e.SyncUsers(ctx, target, users); err != nil {
		t.Fatal(err)
	}
	grantName := accessGrantName(target.Instance, "alice")
	grant, err := kube.CoreV1().Secrets(target.Namespace).Get(ctx, grantName, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if grant.Labels[GrantLabel] != "true" ||
		grant.Labels[InstanceLabel] != target.Instance ||
		grant.Labels[ManagedByLabel] != ManagedBy {
		t.Fatalf("grant labels = %#v", grant.Labels)
	}
	if string(grant.Data[SubjectKey]) != "alice" ||
		string(grant.Data[RolesKey]) != `["readWrite"]` ||
		string(grant.Data[CredentialsSecretKey]) != "alice-credentials" {
		t.Fatalf("grant data = %#v", grant.Data)
	}

	existing, err := e.ListUsers(ctx, target)
	if err != nil {
		t.Fatal(err)
	}
	if len(existing) != 1 || existing[0].Username != "alice" ||
		len(existing[0].Roles) != 1 || existing[0].Roles[0].Role != RoleReadWrite {
		t.Fatalf("users = %#v", existing)
	}

	if err := e.SyncUsers(ctx, target, nil); err != nil {
		t.Fatal(err)
	}
	_, err = kube.CoreV1().Secrets(target.Namespace).Get(ctx, grantName, metav1.GetOptions{})
	if err == nil {
		t.Fatal("stale grant was not removed")
	}
}

func TestValidateUserRequiresManagedCredential(t *testing.T) {
	e := New(fake.NewSimpleClientset())
	err := e.ValidateUser(engine.DesiredUser{
		Username: "alice",
		Roles:    []engine.RoleGrant{{Role: RoleRead}},
	})
	if err == nil || !strings.Contains(err.Error(), "plugin-managed") {
		t.Fatalf("error = %v", err)
	}
}

func TestGenerateAndValidateKey(t *testing.T) {
	e := New(fake.NewSimpleClientset())
	key, err := e.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(key, credentialPrefix) {
		t.Fatalf("key prefix = %q", key)
	}
	if err := e.ValidateKey(key); err != nil {
		t.Fatal(err)
	}
	if err := e.ValidateKey("not-a-duckdb-key"); err == nil {
		t.Fatal("invalid key was accepted")
	}
}

func TestApplyRefusesForeignGrant(t *testing.T) {
	foreign := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      accessGrantName("analytics", "alice"),
			Namespace: "team",
		},
	}
	kube := fake.NewSimpleClientset(foreign)
	e := New(kube)
	err := e.SyncUsers(context.Background(), engine.Target{
		Namespace: "team",
		Instance:  "analytics",
	}, []engine.DesiredUser{{
		Username:           "alice",
		Roles:              []engine.RoleGrant{{Role: RoleRead}},
		Password:           engine.SecretKeyRef{Name: "alice-credentials", Key: "password"},
		ManagedCredentials: true,
	}})
	if err == nil || !strings.Contains(err.Error(), "not managed") {
		t.Fatalf("error = %v", err)
	}
}
