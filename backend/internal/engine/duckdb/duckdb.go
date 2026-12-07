// Package duckdb publishes DuckDB endpoint access grants for plugin-duckdb.
package duckdb

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/openeverest/plugin-user-management/backend/internal/engine"
)

const (
	ProviderName       = "provider-ducklake"
	LegacyProviderName = "ducklake"

	RoleRead      = "read"
	RoleReadWrite = "readWrite"
	RoleAdmin     = "admin"

	GrantLabel     = "plugin-duckdb.openeverest.io/access-grant"
	InstanceLabel  = "plugin-duckdb.openeverest.io/instance"
	SubjectLabel   = "plugin-duckdb.openeverest.io/subject"
	ManagedByLabel = "app.kubernetes.io/managed-by"
	ManagedBy      = "plugin-user-management"

	SubjectKey           = "subject"
	RolesKey             = "roles"
	CredentialsSecretKey = "credentialsSecret"
	CredentialsKeyKey    = "credentialsKey"
	ProviderKey          = "provider"

	credentialPrefix = "oe_duckdb_"
)

var roleCatalog = []engine.Role{
	{
		Name:        RoleRead,
		Scope:       engine.ScopeCluster,
		Description: "Discover, query, preview, and cancel work on DuckDB endpoints.",
	},
	{
		Name:        RoleReadWrite,
		Scope:       engine.ScopeCluster,
		Description: "Run read and write statements on a DuckLake writer endpoint.",
		Includes:    []string{RoleRead},
	},
	{
		Name:        RoleAdmin,
		Scope:       engine.ScopeCluster,
		Description: "Create and delete DuckDB endpoints in addition to read/write access.",
		Includes:    []string{RoleReadWrite, RoleRead},
	},
}

type Engine struct {
	kube kubernetes.Interface
}

func New(kube kubernetes.Interface) *Engine {
	return &Engine{kube: kube}
}

func (e *Engine) Roles() []engine.Role {
	return roleCatalog
}

func (e *Engine) AuthDatabase() string {
	return ""
}

func (e *Engine) NormalizeRoles(grants []engine.RoleGrant) ([]engine.RoleGrant, error) {
	if len(grants) == 0 {
		return nil, fmt.Errorf("%w: at least one role is required", engine.ErrInvalid)
	}
	seen := make(map[string]bool)
	for _, grant := range grants {
		if grant.Database != "" || grant.Bucket != "" {
			return nil, fmt.Errorf("%w: DuckDB roles apply to the whole Instance", engine.ErrInvalid)
		}
		switch grant.Role {
		case RoleRead, RoleReadWrite, RoleAdmin:
			seen[grant.Role] = true
		default:
			return nil, fmt.Errorf("%w: role %q can't be granted", engine.ErrInvalid, grant.Role)
		}
	}
	switch {
	case seen[RoleAdmin]:
		return []engine.RoleGrant{{Role: RoleAdmin}}, nil
	case seen[RoleReadWrite]:
		return []engine.RoleGrant{{Role: RoleReadWrite}}, nil
	default:
		return []engine.RoleGrant{{Role: RoleRead}}, nil
	}
}

func (e *Engine) ValidateUser(user engine.DesiredUser) error {
	if !user.ManagedCredentials {
		return fmt.Errorf("%w: DuckDB endpoint identities require plugin-managed credentials", engine.ErrInvalid)
	}
	_, err := e.NormalizeRoles(user.Roles)
	return err
}

func (e *Engine) GenerateKey() (string, error) {
	value := make([]byte, 32)
	if _, err := rand.Read(value); err != nil {
		return "", fmt.Errorf("generate DuckDB access token: %w", err)
	}
	return credentialPrefix + base64.RawURLEncoding.EncodeToString(value), nil
}

func (e *Engine) ValidateKey(key string) error {
	encoded := strings.TrimPrefix(key, credentialPrefix)
	if encoded == key || len(encoded) < 40 {
		return fmt.Errorf("DuckDB access tokens must use the %s prefix", credentialPrefix)
	}
	return nil
}

func (e *Engine) CredentialKind() engine.CredentialKind {
	return engine.CredentialAPIKey
}

func (e *Engine) SyncUsers(
	ctx context.Context,
	target engine.Target,
	users []engine.DesiredUser,
) error {
	desired := make(map[string]bool, len(users))
	for _, user := range users {
		if err := e.ValidateUser(user); err != nil {
			return err
		}
		name := accessGrantName(target.Instance, user.Username)
		desired[name] = true
		roles, err := json.Marshal(roleNames(user.Roles))
		if err != nil {
			return err
		}
		secret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: target.Namespace,
				Labels: map[string]string{
					GrantLabel:     "true",
					ManagedByLabel: ManagedBy,
					InstanceLabel:  target.Instance,
				},
				Annotations: map[string]string{SubjectLabel: user.Username},
			},
			Data: map[string][]byte{
				SubjectKey:           []byte(user.Username),
				RolesKey:             roles,
				CredentialsSecretKey: []byte(user.Password.Name),
				CredentialsKeyKey:    []byte(user.Password.Key),
				ProviderKey:          []byte(ProviderName),
			},
		}
		if err := e.apply(ctx, secret); err != nil {
			return err
		}
	}

	listed, err := e.kube.CoreV1().Secrets(target.Namespace).List(ctx, metav1.ListOptions{
		LabelSelector: GrantLabel + "=true," + InstanceLabel + "=" + target.Instance,
	})
	if err != nil {
		return fmt.Errorf("list DuckDB access grants: %w", err)
	}
	for i := range listed.Items {
		secret := &listed.Items[i]
		if desired[secret.Name] {
			continue
		}
		err := e.kube.CoreV1().Secrets(target.Namespace).Delete(
			ctx, secret.Name, metav1.DeleteOptions{},
		)
		if err := clientIgnoreNotFound(err); err != nil {
			return fmt.Errorf("delete stale DuckDB access grant %q: %w", secret.Name, err)
		}
	}
	return nil
}

func (e *Engine) apply(ctx context.Context, desired *corev1.Secret) error {
	secrets := e.kube.CoreV1().Secrets(desired.Namespace)
	existing, err := secrets.Get(ctx, desired.Name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		_, err = secrets.Create(ctx, desired, metav1.CreateOptions{})
		if err != nil {
			return fmt.Errorf("create DuckDB access grant %q: %w", desired.Name, err)
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf("get DuckDB access grant %q: %w", desired.Name, err)
	}
	if existing.Labels[ManagedByLabel] != ManagedBy {
		return fmt.Errorf(
			"DuckDB access grant %q already exists and is not managed by this plugin",
			desired.Name,
		)
	}
	existing.Labels = desired.Labels
	existing.Annotations = desired.Annotations
	existing.Data = desired.Data
	if _, err := secrets.Update(ctx, existing, metav1.UpdateOptions{}); err != nil {
		return fmt.Errorf("update DuckDB access grant %q: %w", desired.Name, err)
	}
	return nil
}

func (e *Engine) ListUsers(ctx context.Context, target engine.Target) ([]engine.User, error) {
	listed, err := e.kube.CoreV1().Secrets(target.Namespace).List(ctx, metav1.ListOptions{
		LabelSelector: GrantLabel + "=true," + InstanceLabel + "=" + target.Instance,
	})
	if err != nil {
		return nil, fmt.Errorf("list DuckDB access grants: %w", err)
	}
	users := make([]engine.User, 0, len(listed.Items))
	for i := range listed.Items {
		secret := &listed.Items[i]
		subject := string(secret.Data[SubjectKey])
		var roles []string
		if subject == "" || json.Unmarshal(secret.Data[RolesKey], &roles) != nil {
			continue
		}
		grants := make([]engine.RoleGrant, 0, len(roles))
		for _, role := range roles {
			grants = append(grants, engine.RoleGrant{Role: role})
		}
		users = append(users, engine.User{Username: subject, Roles: grants})
	}
	sort.Slice(users, func(i, j int) bool {
		return users[i].Username < users[j].Username
	})
	return users, nil
}

func (e *Engine) DropUser(ctx context.Context, target engine.Target, username string) error {
	err := e.kube.CoreV1().Secrets(target.Namespace).Delete(
		ctx,
		accessGrantName(target.Instance, username),
		metav1.DeleteOptions{},
	)
	return clientIgnoreNotFound(err)
}

func (e *Engine) ConnectionURI(
	context.Context,
	engine.Target,
	string,
	string,
) (string, error) {
	return "", fmt.Errorf("%w: endpoint URI is provided by plugin-duckdb", engine.ErrNotReady)
}

func accessGrantName(instance, username string) string {
	sum := sha256.Sum256([]byte(instance + "\x00" + username))
	return "duckdb-access-" + hex.EncodeToString(sum[:])[:16]
}

func roleNames(roles []engine.RoleGrant) []string {
	result := make([]string, 0, len(roles))
	for _, role := range roles {
		result = append(result, role.Role)
	}
	return result
}

func clientIgnoreNotFound(err error) error {
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

var _ engine.APIKeyEngine = (*Engine)(nil)
var _ engine.CredentialKindProvider = (*Engine)(nil)
var _ engine.Engine = (*Engine)(nil)
