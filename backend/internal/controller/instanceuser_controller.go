// Package controller reconciles InstanceUsers into their instances' databases.
package controller

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"sort"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlcontroller "sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/openeverest/plugin-user-management/backend/api/v1alpha1"
	"github.com/openeverest/plugin-user-management/backend/internal/engine"
)

const (
	// Finalizer drops the user from the database before the InstanceUser goes away.
	Finalizer = "plugin-user-management.plugins.openeverest.io/drop-user"
	// InstanceIndex indexes InstanceUsers by spec.instanceRef.name.
	InstanceIndex = "spec.instanceRef.name"
	// InstanceLabel lets kubectl select an instance's InstanceUsers.
	InstanceLabel = "plugin-user-management.plugins.openeverest.io/instance"

	defaultPasswordKey = "password"
	pendingRequeue     = 10 * time.Second
)

// InstanceGVK is the OpenEverest Instance kind.
var InstanceGVK = schema.GroupVersionKind{Group: "core.openeverest.io", Version: "v1alpha1", Kind: "Instance"}

// CredentialsSecretName is the Secret holding a generated password.
func CredentialsSecretName(u *v1alpha1.InstanceUser) string {
	return u.Name + "-credentials"
}

// PasswordRef returns where the user's password is kept.
func PasswordRef(u *v1alpha1.InstanceUser) engine.SecretKeyRef {
	if ref := u.Spec.PasswordSecretRef; ref != nil {
		key := ref.Key
		if key == "" {
			key = defaultPasswordKey
		}
		return engine.SecretKeyRef{Name: ref.Name, Key: key}
	}
	return engine.SecretKeyRef{Name: CredentialsSecretName(u), Key: v1alpha1.SecretKeyPassword}
}

// ToEngineGrants converts API role grants to engine grants.
func ToEngineGrants(grants []v1alpha1.RoleGrant) []engine.RoleGrant {
	out := make([]engine.RoleGrant, 0, len(grants))
	for _, g := range grants {
		out = append(out, engine.RoleGrant{Role: g.Role, Database: g.Database, Bucket: g.Bucket})
	}
	return out
}

// Reconciler reconciles all InstanceUsers of an instance at once: engines
// declare an instance's managed users as a whole (e.g. PerconaServerMongoDB
// spec.users), so requests are keyed by instance, not by InstanceUser.
type Reconciler struct {
	Client client.Client
	// Reader reads from the API server instead of the cache, to confirm that
	// a user really isn't claimed before acting on it. Defaults to Client.
	Reader client.Reader
	// Engines by provider name (Instance spec.providerRef.name).
	Engines map[string]engine.Engine
	// MaxConcurrentReconciles is how many instances are reconciled at once;
	// an instance is never reconciled by two workers. Defaults to 1.
	MaxConcurrentReconciles int

	// acceptedPasswords keeps the hash of the last password the database
	// accepted, by InstanceUser UID.
	acceptedPasswords sync.Map
}

// IndexInstance registers the InstanceIndex field index.
func IndexInstance(ctx context.Context, mgr ctrl.Manager) error {
	return mgr.GetFieldIndexer().IndexField(ctx, &v1alpha1.InstanceUser{}, InstanceIndex, func(obj client.Object) []string {
		u, ok := obj.(*v1alpha1.InstanceUser)
		if !ok {
			return nil
		}
		return []string{u.Spec.InstanceRef.Name}
	})
}

// SetupWithManager registers the reconciler.
func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		Named("instanceuser").
		WithOptions(ctrlcontroller.Options{MaxConcurrentReconciles: r.MaxConcurrentReconciles}).
		Watches(&v1alpha1.InstanceUser{}, handler.EnqueueRequestsFromMapFunc(
			func(_ context.Context, obj client.Object) []reconcile.Request {
				u, ok := obj.(*v1alpha1.InstanceUser)
				if !ok {
					return nil
				}
				return []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: u.Namespace, Name: u.Spec.InstanceRef.Name}}}
			})).
		// Users granted access to a database wait for its InstanceDatabase.
		Watches(&v1alpha1.InstanceDatabase{}, handler.EnqueueRequestsFromMapFunc(
			func(_ context.Context, obj client.Object) []reconcile.Request {
				db, ok := obj.(*v1alpha1.InstanceDatabase)
				if !ok {
					return nil
				}
				return []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: db.Namespace, Name: db.Spec.InstanceRef.Name}}}
			})).
		// A password edited in a credentials Secret needs its connection string refreshed.
		Watches(&corev1.Secret{}, handler.EnqueueRequestsFromMapFunc(
			func(_ context.Context, obj client.Object) []reconcile.Request {
				instance := obj.GetLabels()[InstanceLabel]
				if instance == "" {
					return nil
				}
				return []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: obj.GetNamespace(), Name: instance}}}
			})).
		Complete(r)
}

// userState is the outcome of reconciling one InstanceUser.
type userState struct {
	user  *v1alpha1.InstanceUser
	roles []engine.RoleGrant
	// declarable are the roles that can be declared now, when some wait for
	// their database; the user is Pending with waiting until all can be.
	declarable []engine.RoleGrant
	waiting    string
	password   engine.SecretKeyRef
	phase      string
	message    string
	declared   bool
	// problem keeps an applied user Pending. Unlike with a phase, the user
	// stays declared: some engines remove users that leave the declaration.
	problem string
}

// blocked keeps the user from being applied, or from being Ready when the
// plugin already manages it.
func (s *userState) blocked(message string) {
	if s.declared {
		s.problem = message
	} else {
		s.pending(message)
	}
}

func (s *userState) fail(message string) {
	s.phase, s.message = v1alpha1.PhaseFailed, message
}

func (s *userState) pending(message string) {
	s.phase, s.message = v1alpha1.PhasePending, message
}

// Reconcile reconciles the InstanceUsers of the instance named by req.
func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var list v1alpha1.InstanceUserList
	if err := r.Client.List(ctx, &list, client.InNamespace(req.Namespace), client.MatchingFields{InstanceIndex: req.Name}); err != nil {
		return ctrl.Result{}, err
	}
	if len(list.Items) == 0 {
		return ctrl.Result{}, nil
	}
	// Oldest first: it wins when two InstanceUsers declare the same username.
	sort.Slice(list.Items, func(i, j int) bool {
		a, b := list.Items[i], list.Items[j]
		if !a.CreationTimestamp.Equal(&b.CreationTimestamp) {
			return a.CreationTimestamp.Before(&b.CreationTimestamp)
		}
		return a.Name < b.Name
	})

	var live, deleting []*v1alpha1.InstanceUser
	for i := range list.Items {
		if list.Items[i].DeletionTimestamp.IsZero() {
			live = append(live, &list.Items[i])
		} else {
			deleting = append(deleting, &list.Items[i])
		}
	}

	instance := &unstructured.Unstructured{}
	instance.SetGroupVersionKind(InstanceGVK)
	if err := r.Client.Get(ctx, req.NamespacedName, instance); err != nil {
		if !apierrors.IsNotFound(err) {
			return ctrl.Result{}, err
		}
		// The database went away with the instance; nothing left to drop.
		return ctrl.Result{}, r.abandon(ctx, live, deleting, fmt.Sprintf("instance %q not found", req.Name))
	}
	if !instance.GetDeletionTimestamp().IsZero() {
		return ctrl.Result{}, r.abandon(ctx, live, deleting, fmt.Sprintf("instance %q is being deleted", req.Name))
	}
	provider, _, _ := unstructured.NestedString(instance.Object, "spec", "providerRef", "name")
	eng, ok := r.Engines[provider]
	if !ok {
		return ctrl.Result{}, r.abandon(ctx, live, deleting, fmt.Sprintf("user management is not supported for provider %q", provider))
	}
	target := engine.Target{Namespace: req.Namespace, Instance: req.Name}

	states := make([]*userState, 0, len(live))
	usernames := map[string]bool{}
	for _, u := range live {
		if err := ensureInstanceMetadata(ctx, r.Client, u, instance, Finalizer); err != nil {
			return ctrl.Result{}, err
		}
		s := &userState{user: u, declared: u.Status.Declared, password: PasswordRef(u)}
		states = append(states, s)

		roles, err := eng.NormalizeRoles(ToEngineGrants(u.Spec.Roles))
		if err != nil {
			s.fail(err.Error())
			continue
		}
		s.roles = roles
		desired := engine.DesiredUser{
			Username:           u.Spec.Username,
			Roles:              roles,
			Password:           s.password,
			ManagedCredentials: u.Spec.PasswordSecretRef == nil,
		}
		if err := eng.ValidateUser(desired); err != nil {
			s.fail(err.Error())
			continue
		}
		if u.Spec.PasswordSecretRef != nil {
			if err := r.ensureExternalCredentialsLabel(ctx, target, u.Spec.PasswordSecretRef.Name); err != nil {
				var foreign errForeignSecret
				if errors.As(err, &foreign) {
					s.fail(foreign.Error())
					continue
				}
				s.blocked(problemMessage(ctx, err, "read the password Secret"))
			}
		}
		if usernames[u.Spec.Username] {
			s.fail(fmt.Sprintf("another InstanceUser already declares user %q on this instance", u.Spec.Username))
			continue
		}
		usernames[u.Spec.Username] = true
		if u.Spec.PasswordSecretRef == nil {
			if err := r.ensureCredentials(ctx, eng, target, u); apierrors.IsConflict(err) {
				return ctrl.Result{}, err
			} else if err != nil {
				var owned *controllerutil.AlreadyOwnedError
				if errors.As(err, &owned) {
					err = fmt.Errorf("%w: %w", engine.ErrInvalid, err)
				}
				s.blocked(problemMessage(ctx, err, "keep the credentials Secret"))
			}
		}
		declarable, waiting, err := r.declarableRoles(ctx, eng, req, roles)
		if err != nil {
			return ctrl.Result{}, err
		}
		if waiting != "" {
			s.declarable = declarable
			s.waiting = waiting
		}
	}

	result, err := r.syncDatabase(ctx, eng, target, states, deleting)
	if err != nil {
		return ctrl.Result{}, err
	}
	for _, s := range states {
		if err := r.writeStatus(ctx, s); err != nil {
			return ctrl.Result{}, err
		}
		if s.phase == v1alpha1.PhasePending {
			result.RequeueAfter = pendingRequeue
		}
	}
	return withResync(result, eng, len(states) > 0), nil
}

// errForeignSecret is a password Secret the user can't use.
type errForeignSecret string

func (e errForeignSecret) Error() string { return string(e) }

// ensureExternalCredentialsLabel keeps an externally owned Secret in the
// controller's filtered Secret cache, so edits to it enqueue the instance.
func (r *Reconciler) ensureExternalCredentialsLabel(ctx context.Context, target engine.Target, name string) error {
	reader := r.Reader
	if reader == nil {
		reader = r.Client
	}
	secret := &corev1.Secret{}
	key := types.NamespacedName{Namespace: target.Namespace, Name: name}
	if err := reader.Get(ctx, key, secret); err != nil {
		// The Secret may still be materializing. Engine reconciliation reports
		// it as pending; once it appears, a pending requeue will label it.
		return client.IgnoreNotFound(err)
	}
	labels := secret.GetLabels()
	if labels[InstanceLabel] == target.Instance {
		return nil
	}
	if instance := labels[InstanceLabel]; instance != "" {
		return errForeignSecret(fmt.Sprintf("credentials Secret %q already belongs to instance %q", name, instance))
	}
	orig := secret.DeepCopy()
	labels = maps.Clone(labels)
	if labels == nil {
		labels = map[string]string{}
	}
	labels[InstanceLabel] = target.Instance
	secret.SetLabels(labels)
	if err := r.Client.Patch(ctx, secret, client.MergeFrom(orig)); err != nil {
		return fmt.Errorf("label credentials Secret %q for rotation: %w", name, err)
	}
	return nil
}

// declarableRoles leaves out roles on a managed resource that is not available
// yet. Out-of-band buckets are allowed when no matching InstanceBucket exists.
func (r *Reconciler) declarableRoles(ctx context.Context, eng engine.Engine, instance ctrl.Request, roles []engine.RoleGrant) ([]engine.RoleGrant, string, error) {
	_, databasesSupported := eng.(engine.DatabaseEngine)
	_, bucketsSupported := eng.(engine.BucketEngine)
	if !databasesSupported && !bucketsSupported {
		return roles, "", nil
	}
	var ready map[string]bool
	var buckets map[string]*v1alpha1.InstanceBucket
	declarable := make([]engine.RoleGrant, 0, len(roles))
	waiting := ""
	for _, g := range roles {
		if g.Bucket != "" && bucketsSupported {
			if buckets == nil {
				var list v1alpha1.InstanceBucketList
				if err := r.Client.List(ctx, &list, client.InNamespace(instance.Namespace), client.MatchingFields{InstanceIndex: instance.Name}); err != nil {
					return nil, "", err
				}
				buckets = map[string]*v1alpha1.InstanceBucket{}
				for i := range list.Items {
					buckets[list.Items[i].Spec.Name] = &list.Items[i]
				}
			}
			bucket := buckets[g.Bucket]
			if bucket == nil || bucket.Status.Available {
				declarable = append(declarable, g)
			} else if waiting == "" {
				waiting = fmt.Sprintf("waiting for the InstanceBucket of bucket %q", g.Bucket)
			}
			continue
		}
		if g.Database != "" && !databasesSupported {
			declarable = append(declarable, g)
			continue
		}
		if g.Database == "" {
			declarable = append(declarable, g)
			continue
		}
		if ready == nil {
			var list v1alpha1.InstanceDatabaseList
			if err := r.Client.List(ctx, &list, client.InNamespace(instance.Namespace), client.MatchingFields{InstanceIndex: instance.Name}); err != nil {
				return nil, "", err
			}
			ready = map[string]bool{}
			for _, db := range list.Items {
				if db.DeletionTimestamp.IsZero() && db.Status.Available {
					ready[db.Spec.Name] = true
				}
			}
		}
		if ready[g.Database] {
			declarable = append(declarable, g)
		} else if waiting == "" {
			waiting = fmt.Sprintf("waiting for the InstanceDatabase of database %q", g.Database)
		}
	}
	return declarable, waiting, nil
}

// syncDatabase declares the valid users, drops deleted ones and works out each user's phase.
func (r *Reconciler) syncDatabase(ctx context.Context, eng engine.Engine, target engine.Target, states []*userState, deleting []*v1alpha1.InstanceUser) (ctrl.Result, error) {
	dbUsers, err := eng.ListUsers(ctx, target)
	if err != nil {
		message := problemMessage(ctx, err, "read the instance's users")
		for _, s := range states {
			if s.phase == "" {
				s.pending(message)
			}
		}
		// Deleted users stay until the database can be reached to drop them,
		// unless they were never declared and there's nothing to drop.
		for _, u := range deleting {
			declared, err := r.declared(ctx, u)
			if err != nil {
				return ctrl.Result{}, err
			}
			if !declared {
				err = removeFinalizer(ctx, r.Client, u, Finalizer)
			} else {
				err = r.writeStatus(ctx, userDeleting(u, message))
			}
			if err != nil {
				return ctrl.Result{}, err
			}
		}
		return ctrl.Result{RequeueAfter: pendingRequeue}, nil
	}
	existing := map[string]engine.User{}
	for _, u := range dbUsers {
		if u.Database == eng.AuthDatabase() {
			existing[u.Username] = u
		}
	}

	var desired []engine.DesiredUser
	for _, s := range states {
		if s.phase != "" {
			continue
		}
		if dbUser, found := existing[s.user.Spec.Username]; found && !s.declared {
			// The cache may not have this InstanceUser's claim yet.
			claimed, err := r.declared(ctx, s.user)
			if err != nil {
				return ctrl.Result{}, err
			}
			if !claimed {
				if dbUser.System {
					s.fail(fmt.Sprintf("user %q is reserved for the operator", s.user.Spec.Username))
				} else {
					s.fail(fmt.Sprintf("user %q already exists in the database and isn't managed by this InstanceUser", s.user.Spec.Username))
				}
				continue
			}
			s.declared = true
		}
		if !s.declared {
			// Claim the username before declaring the user: once it exists in
			// the database, only the InstanceUser that claimed it may manage
			// and drop it, even if the plugin stops before writing its status.
			if err := r.claim(ctx, s.user); err != nil {
				return ctrl.Result{}, err
			}
			s.declared = true
		}
		roles := s.roles
		if s.waiting != "" {
			roles = s.declarable
		}
		desired = append(desired, engine.DesiredUser{
			Username:           s.user.Spec.Username,
			Roles:              roles,
			Password:           s.password,
			ManagedCredentials: s.user.Spec.PasswordSecretRef == nil,
		})
	}

	err = eng.SyncUsers(ctx, target, desired)
	if apierrors.IsConflict(err) {
		return ctrl.Result{}, err
	}
	userErrs, syncProblem := map[string]error{}, ""
	if err != nil {
		var ok bool
		if userErrs, ok = engine.UserErrors(err); !ok {
			syncProblem = problemMessage(ctx, err, "apply the instance's users")
		}
	}
	for _, s := range states {
		if s.phase != "" {
			continue
		}
		username := s.user.Spec.Username
		switch dbUser, found := existing[username]; {
		case s.problem != "":
			s.pending(s.problem)
		case syncProblem != "":
			s.pending(syncProblem)
		case userErrs[username] != nil:
			s.pending(problemMessage(ctx, userErrs[username], fmt.Sprintf("apply user %q", username)))
		case s.waiting != "":
			s.pending(s.waiting)
		case userProblem(eng, target, username) != "":
			s.pending(userProblem(eng, target, username))
		case found && engine.SameRoles(dbUser.Roles, s.roles):
			if problem := r.passwordProblem(ctx, eng, target, s); problem != "" {
				s.pending(problem)
			} else {
				s.phase = v1alpha1.PhaseReady
			}
		default:
			message := pendingMessage(ctx, eng, target, username)
			if s.user.Spec.PasswordSecretRef != nil {
				if _, problem := r.readPassword(ctx, target, s.password); problem != "" {
					message = problem
				}
			}
			s.pending(message)
		}
	}

	var result ctrl.Result
	for _, u := range deleting {
		declared, err := r.declared(ctx, u)
		if err != nil {
			return ctrl.Result{}, err
		}
		if declared && !usernameDeclared(desired, u.Spec.Username) {
			// While the instance still declares the user, its operator would
			// create a dropped one again.
			problem := syncProblem
			if problem == "" {
				if err := eng.DropUser(ctx, target, u.Spec.Username); err != nil {
					problem = problemMessage(ctx, err, fmt.Sprintf("drop user %q", u.Spec.Username))
				}
			}
			if problem != "" {
				if err := r.writeStatus(ctx, userDeleting(u, problem)); err != nil {
					return ctrl.Result{}, err
				}
				result.RequeueAfter = pendingRequeue
				continue
			}
			r.acceptedPasswords.Delete(u.UID)
			log.FromContext(ctx).Info("dropped database user", "user", u.Spec.Username, "instanceUser", u.Name)
		}
		if err := removeFinalizer(ctx, r.Client, u, Finalizer); err != nil {
			return ctrl.Result{}, err
		}
	}
	return result, nil
}

func userDeleting(u *v1alpha1.InstanceUser, message string) *userState {
	return &userState{user: u, declared: true, phase: v1alpha1.PhaseDeleting, message: message}
}

// passwordProblem tells why the database doesn't accept the user's current
// password yet, or "" when it does. An accepted password isn't checked again.
func (r *Reconciler) passwordProblem(ctx context.Context, eng engine.Engine, target engine.Target, s *userState) string {
	checker, ok := eng.(engine.PasswordChecker)
	if !ok {
		return ""
	}
	password, problem := r.readPassword(ctx, target, s.password)
	if problem != "" {
		return problem
	}
	sum := sha256.Sum256(password)
	if accepted, ok := r.acceptedPasswords.Load(s.user.UID); ok && accepted == sum {
		return ""
	}
	matches, err := checker.CheckPassword(ctx, target, s.user.Spec.Username, string(password))
	if err != nil {
		return problemMessage(ctx, err, "check the password")
	}
	if !matches {
		return "waiting for the operator to apply the password"
	}
	r.acceptedPasswords.Store(s.user.UID, sum)
	return ""
}

// readPassword returns the password a Secret key holds, or why it can't be read.
func (r *Reconciler) readPassword(ctx context.Context, target engine.Target, ref engine.SecretKeyRef) (password []byte, problem string) {
	secret := &corev1.Secret{}
	err := r.Client.Get(ctx, types.NamespacedName{Namespace: target.Namespace, Name: ref.Name}, secret)
	if apierrors.IsNotFound(err) {
		return nil, fmt.Sprintf("password Secret %q not found", ref.Name)
	}
	if err != nil {
		return nil, problemMessage(ctx, err, "read the password Secret")
	}
	password = secret.Data[ref.Key]
	if len(password) == 0 {
		return nil, fmt.Sprintf("password Secret %q has no %q key", ref.Name, ref.Key)
	}
	return password, ""
}

// declared reports whether the InstanceUser claimed its username. The cache
// can lag behind a claim this controller just wrote, so "not claimed" is
// confirmed with the API server before the user is failed as a takeover or
// released without being dropped.
func (r *Reconciler) declared(ctx context.Context, u *v1alpha1.InstanceUser) (bool, error) {
	if u.Status.Declared {
		return true, nil
	}
	reader := r.Reader
	if reader == nil {
		reader = r.Client
	}
	live := &v1alpha1.InstanceUser{}
	if err := reader.Get(ctx, client.ObjectKeyFromObject(u), live); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	// A new InstanceUser of the same name hasn't claimed anything for this one.
	if live.UID != u.UID {
		return false, nil
	}
	u.Status.Declared = live.Status.Declared
	return live.Status.Declared, nil
}

// claim records that the InstanceUser declares its username.
func (r *Reconciler) claim(ctx context.Context, u *v1alpha1.InstanceUser) error {
	orig := u.DeepCopy()
	u.Status.Declared = true
	return r.Client.Status().Patch(ctx, u, client.MergeFrom(orig))
}

// pendingMessage tells why a declared user isn't applied, with the
// operator's reason when the engine reports one.
func pendingMessage(ctx context.Context, eng engine.Engine, target engine.Target, username string) string {
	if reasoner, ok := eng.(engine.PendingReasoner); ok {
		if reason := reasoner.PendingReason(ctx, target, username); reason != "" {
			return reason
		}
	}
	return "waiting for the operator to apply the user"
}

func userProblem(eng engine.Engine, target engine.Target, username string) string {
	if reporter, ok := eng.(engine.UserProblemReporter); ok {
		return reporter.UserProblem(target, username)
	}
	return ""
}

func usernameDeclared(users []engine.DesiredUser, username string) bool {
	for _, u := range users {
		if u.Username == username {
			return true
		}
	}
	return false
}

// abandon fails live users and releases deleted ones when the instance's
// database can't be managed.
func (r *Reconciler) abandon(ctx context.Context, live, deleting []*v1alpha1.InstanceUser, message string) error {
	for _, u := range deleting {
		if err := removeFinalizer(ctx, r.Client, u, Finalizer); err != nil {
			return err
		}
	}
	for _, u := range live {
		s := &userState{user: u, declared: u.Status.Declared}
		s.fail(message)
		if err := r.writeStatus(ctx, s); err != nil {
			return err
		}
	}
	return nil
}

// ensureCredentials keeps the generated-password Secret: creates it with a
// random password, or adopts one the API created with a chosen password,
// and keeps its username and connection string current.
func (r *Reconciler) ensureCredentials(ctx context.Context, eng engine.Engine, target engine.Target, u *v1alpha1.InstanceUser) error {
	key := types.NamespacedName{Namespace: u.Namespace, Name: CredentialsSecretName(u)}
	secret := &corev1.Secret{}
	err := r.Client.Get(ctx, key, secret)
	if err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	exists := err == nil
	orig := secret.DeepCopy()
	if !exists {
		secret.Name, secret.Namespace = key.Name, key.Namespace
	}
	if secret.Data == nil {
		secret.Data = map[string][]byte{}
	}
	if len(secret.Data[v1alpha1.SecretKeyPassword]) == 0 {
		pwd, err := engine.GeneratePassword(eng)
		if err != nil {
			return err
		}
		secret.Data[v1alpha1.SecretKeyPassword] = []byte(pwd)
	}
	if err := engine.PrepareCredentialSecret(
		ctx, eng, target, u.Spec.Username, string(secret.Data[v1alpha1.SecretKeyPassword]), secret.Data,
	); err != nil {
		return fmt.Errorf("prepare credentials for user %q: %w", u.Spec.Username, err)
	}
	secret.Data[v1alpha1.SecretKeyUsername] = []byte(u.Spec.Username)
	// Unknown until the database is reachable; filled in on a later reconcile.
	if uri, err := eng.ConnectionURI(ctx, target, u.Spec.Username, string(secret.Data[v1alpha1.SecretKeyPassword])); err == nil {
		secret.Data[v1alpha1.SecretKeyURI] = []byte(uri)
	}
	for k, v := range engine.ConnectionProperties(ctx, eng, target) {
		secret.Data[k] = []byte(v)
	}
	labels := secret.GetLabels()
	if labels == nil {
		labels = map[string]string{}
	}
	labels[InstanceLabel] = target.Instance
	secret.SetLabels(labels)
	if err := controllerutil.SetControllerReference(u, secret, r.Client.Scheme()); err != nil {
		return fmt.Errorf("own credentials secret: %w", err)
	}

	if !exists {
		err := r.Client.Create(ctx, secret)
		if apierrors.IsAlreadyExists(err) {
			// Just created by the API and not cached yet; its watch event requeues.
			return nil
		}
		return err
	}
	return r.Client.Patch(ctx, secret, client.MergeFrom(orig))
}

func (r *Reconciler) writeStatus(ctx context.Context, s *userState) error {
	u := s.user
	orig := u.DeepCopy()
	u.Status.Phase = s.phase
	u.Status.Message = s.message
	u.Status.Declared = s.declared
	u.Status.ObservedGeneration = u.Generation
	if s.password.Name != "" {
		u.Status.CredentialsSecret = s.password.Name
	}
	condition := metav1.Condition{
		Type:               v1alpha1.ConditionReady,
		Status:             metav1.ConditionFalse,
		Reason:             s.phase,
		Message:            s.message,
		ObservedGeneration: u.Generation,
	}
	if s.phase == v1alpha1.PhaseReady {
		condition.Status = metav1.ConditionTrue
	}
	meta.SetStatusCondition(&u.Status.Conditions, condition)
	return client.IgnoreNotFound(r.Client.Status().Patch(ctx, u, client.MergeFrom(orig)))
}
