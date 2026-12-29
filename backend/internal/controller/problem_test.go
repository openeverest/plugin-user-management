package controller

import (
	"context"
	"errors"
	"net"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/openeverest/plugin-user-management/backend/api/v1alpha1"
	"github.com/openeverest/plugin-user-management/backend/internal/engine"
)

func (h *harness) expectPhase(name, phase, message string) {
	h.t.Helper()
	if s := h.get(name).Status; s.Phase != phase || !strings.Contains(s.Message, message) {
		h.t.Errorf("%s: status = %+v, want %s with %q", name, s, phase, message)
	}
}

func (h *harness) released(name string) bool {
	h.t.Helper()
	err := h.client.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: name}, &v1alpha1.InstanceUser{})
	return client.IgnoreNotFound(err) == nil && err != nil
}

func declaredUser(name string) *v1alpha1.InstanceUser {
	u := dbUser(name, name, readShop)
	u.UID = "uid-" + u.UID
	u.Status.Declared = true
	return u
}

func deletingUser(name string) *v1alpha1.InstanceUser {
	u := declaredUser(name)
	now := metav1.Now()
	u.DeletionTimestamp = &now
	u.Finalizers = []string{Finalizer}
	return u
}

func inDatabase(names ...string) []engine.User {
	var users []engine.User
	for _, name := range names {
		users = append(users, engine.User{Username: name, Database: "admin", Roles: []engine.RoleGrant{{Role: "read", Database: "shop"}}})
	}
	return users
}

func TestOneUserErrorDoesNotBlockOthers(t *testing.T) {
	h := newHarness(t, instance("percona-server-mongodb"), declaredUser("bad"), declaredUser("good"), deletingUser("old"))
	h.engine.dbUsers = inDatabase("bad", "good", "old")
	h.engine.syncErr = errors.Join(&engine.UserError{Username: "bad", Err: errors.New("syntax error near IDENTIFIED WITH hash")})

	if res := h.reconcile(); res.RequeueAfter == 0 {
		t.Error("failed user not retried")
	}
	h.expectPhase("bad", v1alpha1.PhasePending, "unexpected error, see the plugin's logs")
	if strings.Contains(h.get("bad").Status.Message, "hash") {
		t.Error("database error shown in the status")
	}
	h.expectPhase("good", v1alpha1.PhaseReady, "")
	if !h.released("old") {
		t.Error("deleted user kept because of another user's error")
	}
}

func TestInstanceSyncErrorKeepsDeletedUsers(t *testing.T) {
	h := newHarness(t, instance("percona-server-mongodb"), declaredUser("app"), deletingUser("old"))
	h.engine.dbUsers = inDatabase("app", "old")
	h.engine.syncErr = &net.OpError{Op: "dial", Err: errors.New("connection refused")}

	h.reconcile()
	h.expectPhase("app", v1alpha1.PhasePending, "the database can't be reached")
	h.expectPhase("old", v1alpha1.PhaseDeleting, "the database can't be reached")
	if len(h.engine.dropped) != 0 {
		t.Errorf("dropped users the instance may still declare: %v", h.engine.dropped)
	}
}

func TestListErrorIsReported(t *testing.T) {
	h := newHarness(t, instance("percona-server-mongodb"), declaredUser("app"), deletingUser("old"))
	h.engine.listErr = context.DeadlineExceeded

	h.reconcile()
	h.expectPhase("app", v1alpha1.PhasePending, "the database can't be reached")
	h.expectPhase("old", v1alpha1.PhaseDeleting, "the database can't be reached")
}

func TestDropErrorIsReported(t *testing.T) {
	h := newHarness(t, instance("percona-server-mongodb"), deletingUser("one"), deletingUser("two"))
	h.engine.dropErr = errors.New("connection reset")

	h.reconcile()
	h.expectPhase("one", v1alpha1.PhaseDeleting, `can't drop user "one"`)
	h.expectPhase("two", v1alpha1.PhaseDeleting, `can't drop user "two"`)
}

// Some engines remove users that leave the declaration, so a problem with a
// Secret must not take a working user out of it.
func TestSecretErrorKeepsUserDeclared(t *testing.T) {
	h := newHarness(t, instance("percona-server-mongodb"), declaredUser("app"), dbUser("new", "new", readShop))
	h.engine.dbUsers = inDatabase("app")
	h.r.Client = interceptor.NewClient(h.client.(client.WithWatch), interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if _, ok := obj.(*corev1.Secret); ok {
				return errors.New("quota")
			}
			return c.Create(ctx, obj, opts...)
		},
	})

	h.reconcile()
	h.expectPhase("app", v1alpha1.PhasePending, "can't keep the credentials Secret")
	h.expectPhase("new", v1alpha1.PhasePending, "can't keep the credentials Secret")
	if synced := h.engine.synced[0]; len(synced) != 1 || synced[0].Username != "app" {
		t.Errorf("synced = %+v, want only app declared", synced)
	}
}

func TestMissingOwnSecretIsReported(t *testing.T) {
	missing := dbUser("missing", "missing", readShop)
	missing.Spec.PasswordSecretRef = &v1alpha1.SecretKeySelector{Name: "typo"}
	noKey := dbUser("no-key", "no-key", readShop)
	noKey.Spec.PasswordSecretRef = &v1alpha1.SecretKeySelector{Name: "own", Key: "pw"}
	h := newHarness(t, instance("percona-server-mongodb"), missing, noKey,
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "own", Namespace: ns}})

	h.reconcile()
	h.expectPhase("missing", v1alpha1.PhasePending, `password Secret "typo" not found`)
	h.expectPhase("no-key", v1alpha1.PhasePending, `password Secret "own" has no "pw" key`)
}

type passwordEngine struct {
	*fakeEngine
	accepted string
	err      error
	checks   int
}

func (p *passwordEngine) CheckPassword(_ context.Context, _ engine.Target, _, password string) (bool, error) {
	p.checks++
	return password == p.accepted, p.err
}

func TestReadyOnlyOncePasswordIsAccepted(t *testing.T) {
	u := declaredUser("app")
	u.Spec.PasswordSecretRef = &v1alpha1.SecretKeySelector{Name: "own"}
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "own", Namespace: ns}, Data: map[string][]byte{"password": []byte("new")}}
	h := newHarness(t, instance("percona-server-mongodb"), u, secret)
	h.engine.dbUsers = inDatabase("app")
	eng := &passwordEngine{fakeEngine: h.engine, accepted: "old"}
	h.r.Engines["percona-server-mongodb"] = eng

	h.reconcile()
	h.expectPhase("app", v1alpha1.PhasePending, "waiting for the operator to apply the password")

	eng.err = context.DeadlineExceeded
	h.reconcile()
	h.expectPhase("app", v1alpha1.PhasePending, "the database can't be reached")

	eng.accepted, eng.err = "new", nil
	h.reconcile()
	h.expectPhase("app", v1alpha1.PhaseReady, "")
	h.reconcile()
	if eng.checks != 3 {
		t.Errorf("checks = %d, want an accepted password checked once", eng.checks)
	}

	live := h.secret("own")
	live.Data["password"] = []byte("newer")
	if err := h.client.Update(context.Background(), live); err != nil {
		t.Fatal(err)
	}
	h.reconcile()
	h.expectPhase("app", v1alpha1.PhasePending, "waiting for the operator to apply the password")
}

func TestBucketErrorsAreReported(t *testing.T) {
	old := instanceBucket("old", "old", "")
	now := metav1.Now()
	old.DeletionTimestamp = &now
	old.Finalizers = []string{BucketFinalizer}
	old.Status.Declared = true
	h := newBucketHarness(t, instance("provider-seaweedfs"), instanceBucket("uploads", "uploads", ""), old)

	h.engine.syncErr = errors.New("boom")
	h.reconcile()
	h.expectPhase("uploads", v1alpha1.PhasePending, `can't apply bucket "uploads"`)
	if len(h.engine.released) != 1 {
		t.Errorf("released = %v, want the deleted bucket released", h.engine.released)
	}
}
