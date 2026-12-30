package controller

import (
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	entrav1alpha1 "github.com/cujarrett/entra-controller/api/v1alpha1"
	"github.com/cujarrett/entra-controller/internal/graph"
)

const (
	roleFinalizer = "entra.local.lab/role"

	// removalHold is how long a removed role must stay gone. A write can bring it back from
	// an old list for about 16 seconds, and reads can hide that for as long again.
	removalHold = time.Minute
)

// RoleGraph is the part of Microsoft Graph this reconciler uses. Tests swap in a fake.
type RoleGraph interface {
	Get(ctx context.Context, objectID string) (*graph.App, error)
	SetRoles(ctx context.Context, objectID string, roles []graph.Role) error
}

// EntraAppRoleReconciler adds each EntraAppRole to the app that offers it.
type EntraAppRoleReconciler struct {
	client.Client
	Graph    RoleGraph
	Recorder events.EventRecorder

	Cluster         string
	NamespacePrefix string
	// SharedRoles holds each kind of shared role by name.
	SharedRoles map[string]SharedRole
}

// +kubebuilder:rbac:groups=entra.local.lab,resources=entraapproles,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups=entra.local.lab,resources=entraapproles/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=entra.local.lab,resources=entraapproles/finalizers,verbs=update

func (r *EntraAppRoleReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var role entrav1alpha1.EntraAppRole
	if err := r.Get(ctx, req.NamespacedName, &role); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !role.DeletionTimestamp.IsZero() {
		return r.finalize(ctx, &role)
	}
	if !r.allowed(role.Namespace) {
		msg := "This controller does not manage Entra roles for this namespace"
		return ctrl.Result{}, r.setReady(ctx, &role, metav1.ConditionFalse, "NamespaceNotAllowed", msg)
	}
	if reason, msg, ok := checkName(&role); !ok {
		return ctrl.Result{}, r.setReady(ctx, &role, metav1.ConditionFalse, reason, msg)
	}
	if _, ok := r.SharedRoles[role.Spec.SharedRole]; role.Spec.SharedRole != "" && !ok {
		msg := fmt.Sprintf("This controller has no shared role called %q", role.Spec.SharedRole)
		return ctrl.Result{}, r.setReady(ctx, &role, metav1.ConditionFalse, "UnknownSharedRole", msg)
	}
	if role.Spec.AppName != "" {
		app, err := r.app(ctx, &role)
		if err != nil {
			return ctrl.Result{}, err
		}
		if !appReady(app) {
			// The watch on EntraApps starts the next try.
			msg := fmt.Sprintf("Waiting for EntraApp %q to be Ready", role.Spec.AppName)
			return ctrl.Result{}, r.setReady(ctx, &role, metav1.ConditionFalse, "WaitingForApp", msg)
		}
	}

	got, err := r.target(ctx, &role)
	if err != nil {
		return r.failed(ctx, &role, err)
	}
	if got == nil {
		return r.failed(ctx, &role, errors.New("entra does not show an app that this role may go on"))
	}
	wanted, err := r.wanted(ctx, &role)
	if err != nil {
		return ctrl.Result{}, err
	}
	mine := r.desired(&role)
	// A role's value is what an app checks, so one value must never stand for two teams' roles.
	taken := func(have graph.Role) bool { return have.ID != mine.ID && strings.EqualFold(have.Value, mine.Value) }
	first := wanted[strings.ToLower(mine.Value)]
	// A role that is already on the app keeps its value, even against an older object.
	present := slices.ContainsFunc(got.Roles, func(have graph.Role) bool { return have.ID == mine.ID })
	if slices.ContainsFunc(got.Roles, taken) || !present && first.UID != role.UID {
		msg := fmt.Sprintf("Another role on this app already uses the name %q", mine.Value)
		r.event(&role, corev1.EventTypeWarning, "Conflict", "Lookup", msg)
		return ctrl.Result{RequeueAfter: resyncPeriod}, r.setReady(ctx, &role, metav1.ConditionFalse, "Conflict", msg)
	}

	if !slices.ContainsFunc(got.Roles, mine.Offers) {
		// The finalizer goes on before the role does, so no role can outlive its object.
		if controllerutil.AddFinalizer(&role, roleFinalizer) {
			if err := r.Update(ctx, &role); err != nil {
				return ctrl.Result{}, err
			}
		}
		now := metav1.Now()
		role.Status.AddStartedAt = &now
		if err := r.setReady(ctx, &role, metav1.ConditionFalse, "Adding", "Asking Entra to add the role"); err != nil {
			return ctrl.Result{}, err
		}
		if err := r.Graph.SetRoles(ctx, got.ObjectID, r.merge(got.Roles, wanted, mine)); err != nil {
			return r.failed(ctx, &role, err)
		}
		r.event(&role, corev1.EventTypeNormal, "Added", "Update", fmt.Sprintf("Added the role %q", mine.Value))
	} else if controllerutil.AddFinalizer(&role, roleFinalizer) {
		if err := r.Update(ctx, &role); err != nil {
			return ctrl.Result{}, err
		}
	}
	next := resyncPeriod
	if recent(role.Status.AddStartedAt) || recent(&role.CreationTimestamp) {
		next = grantRecheck
	}
	msg := fmt.Sprintf("The app offers the role %q", mine.Value)
	return ctrl.Result{RequeueAfter: next}, r.setReady(ctx, &role, metav1.ConditionTrue, "Offered", msg)
}

// finalize takes the role off the app, then lets Kubernetes remove the object.
// Entra wants a role disabled before it is removed, so this takes a few passes.
func (r *EntraAppRoleReconciler) finalize(ctx context.Context, role *entrav1alpha1.EntraAppRole) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(role, roleFinalizer) {
		return ctrl.Result{}, nil
	}
	// A grant needs this object to work out what to take away, so the grants go first.
	var grants entrav1alpha1.EntraGrantList
	if err := r.List(ctx, &grants, client.InNamespace(role.Namespace)); err != nil {
		return ctrl.Result{}, err
	}
	for _, grant := range grants.Items {
		if grant.Spec.Role.Name == role.Name && controllerutil.ContainsFinalizer(&grant, grantFinalizer) {
			// The watch on EntraGrants starts the next try.
			msg := fmt.Sprintf("Waiting for EntraGrant %q to be deleted", grant.Name)
			return ctrl.Result{}, r.setReady(ctx, role, metav1.ConditionFalse, "InUse", msg)
		}
	}
	release := func() (ctrl.Result, error) {
		controllerutil.RemoveFinalizer(role, roleFinalizer)
		return ctrl.Result{}, r.Update(ctx, role)
	}
	if role.Spec.AppName != "" {
		app, err := r.app(ctx, role)
		if err != nil {
			return ctrl.Result{}, err
		}
		// The role goes with the app.
		if app == nil || !app.DeletionTimestamp.IsZero() {
			return release()
		}
	}
	var all entrav1alpha1.EntraAppRoleList
	if err := r.List(ctx, &all, client.InNamespace(role.Namespace)); err != nil {
		return ctrl.Result{}, err
	}
	for _, other := range all.Items {
		if other.DeletionTimestamp.IsZero() && other.Spec == role.Spec && controllerutil.ContainsFinalizer(&other, roleFinalizer) {
			// Another object asks for this same role and will remove it later.
			return release()
		}
	}
	removed := role.Status.RemovedAt
	if removed != nil && time.Since(removed.Time).Abs() < grantRecheck {
		// An old answer would still show the role. Writing that list back would undo other changes.
		return ctrl.Result{RequeueAfter: grantRecheck}, nil
	}
	mine := r.desired(role)
	got, err := r.target(ctx, role)
	if err != nil {
		return r.failed(ctx, role, err)
	}
	if got == nil {
		// The role can still be on an app that Entra hides or that has a second owner.
		return r.failed(ctx, role, errors.New("entra does not show the app that holds this role"))
	}
	at := slices.IndexFunc(got.Roles, func(have graph.Role) bool { return have.ID == mine.ID })
	if at < 0 {
		if removed != nil {
			if time.Since(removed.Time).Abs() < removalHold {
				return ctrl.Result{RequeueAfter: settleRetry}, nil
			}
			return release()
		}
		if recent(role.Status.AddStartedAt) {
			msg := "Waiting for Entra to show the role, so it can be removed"
			return ctrl.Result{RequeueAfter: settleRetry}, r.setReady(ctx, role, metav1.ConditionFalse, "Settling", msg)
		}
		return release()
	}
	// Only this role changes here, so a role that Entra refuses can't block another team's delete.
	roles := slices.Clone(got.Roles)
	if roles[at].Enabled {
		roles[at].Enabled = false
		if err := r.Graph.SetRoles(ctx, got.ObjectID, roles); err != nil {
			return r.failed(ctx, role, err)
		}
		if removed != nil {
			// The role came back, so the wait to see it stay gone starts again.
			now := metav1.Now()
			role.Status.RemovedAt = &now
		}
		msg := "Disabled the role, so Entra lets it be removed"
		return ctrl.Result{RequeueAfter: grantRetry}, r.setReady(ctx, role, metav1.ConditionFalse, "Removing", msg)
	}
	// The record goes first. After a crash or a lost answer, the role must still stay gone for a while.
	now := metav1.Now()
	role.Status.RemovedAt = &now
	msg := "Checking that the role stays removed"
	if err := r.setReady(ctx, role, metav1.ConditionFalse, "Removing", msg); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.Graph.SetRoles(ctx, got.ObjectID, slices.Delete(roles, at, at+1)); err != nil {
		return r.failed(ctx, role, err)
	}
	r.event(role, corev1.EventTypeNormal, "Removed", "Delete", fmt.Sprintf("Removed the role %q", mine.Value))
	return ctrl.Result{RequeueAfter: grantRecheck}, nil
}

func (r *EntraAppRoleReconciler) allowed(namespace string) bool {
	return r.NamespacePrefix != "" && strings.HasPrefix(namespace, r.NamespacePrefix)
}

func (r *EntraAppRoleReconciler) app(ctx context.Context, role *entrav1alpha1.EntraAppRole) (*entrav1alpha1.EntraApp, error) {
	var app entrav1alpha1.EntraApp
	if err := r.Get(ctx, client.ObjectKey{Namespace: role.Namespace, Name: role.Spec.AppName}, &app); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	return &app, nil
}

// target reads the app that offers the role. It is nil when Entra shows none that the role may go on.
// An EntraApp's status can be edited, so its app counts only when the controller owns it for that EntraApp.
func (r *EntraAppRoleReconciler) target(ctx context.Context, role *entrav1alpha1.EntraAppRole) (*graph.App, error) {
	if role.Spec.SharedRole != "" {
		shared, ok := r.SharedRoles[role.Spec.SharedRole]
		if !ok {
			return nil, errors.New("this controller no longer has the shared role")
		}
		return r.Graph.Get(ctx, shared.ApplicationID)
	}
	app, err := r.app(ctx, role)
	if err != nil || app == nil || !graph.IsGUID(app.Status.ObjectID) {
		return nil, err
	}
	got, err := r.Graph.Get(ctx, app.Status.ObjectID)
	if err != nil || got == nil || !owned(got, graph.App{Owner: owner(r.Cluster, role.Namespace, role.Spec.AppName)}) {
		return nil, err
	}
	return got, nil
}

// wanted returns the live roles for the same app, by value. The oldest object keeps a value that two ask for.
func (r *EntraAppRoleReconciler) wanted(ctx context.Context, role *entrav1alpha1.EntraAppRole) (map[string]entrav1alpha1.EntraAppRole, error) {
	var all entrav1alpha1.EntraAppRoleList
	if err := r.List(ctx, &all); err != nil {
		return nil, err
	}
	slices.SortFunc(all.Items, func(a, b entrav1alpha1.EntraAppRole) int {
		return cmp.Or(a.CreationTimestamp.Compare(b.CreationTimestamp.Time),
			cmp.Compare(a.Namespace, b.Namespace), cmp.Compare(a.Name, b.Name))
	})
	found := map[string]entrav1alpha1.EntraAppRole{}
	for _, other := range all.Items {
		_, _, nameOK := checkName(&other)
		if !other.DeletionTimestamp.IsZero() || !r.allowed(other.Namespace) || !nameOK || !r.sameApp(&other, role) {
			continue
		}
		value := strings.ToLower(r.desired(&other).Value)
		if _, ok := found[value]; !ok {
			found[value] = other
		}
	}
	return found, nil
}

func (r *EntraAppRoleReconciler) sameApp(a, b *entrav1alpha1.EntraAppRole) bool {
	if a.Spec.SharedRole != "" && b.Spec.SharedRole != "" {
		id := r.SharedRoles[a.Spec.SharedRole].ApplicationID
		return id != "" && id == r.SharedRoles[b.Spec.SharedRole].ApplicationID
	}
	return a.Spec.AppName != "" && a.Spec.AppName == b.Spec.AppName && a.Namespace == b.Namespace
}

// merge returns the list Entra showed, plus mine and every other role that Entra accepted before.
// Entra can answer with an old list, and writing that back would undo another object's role.
// A role that isn't Ready stays out. Entra may refuse it, and that would fail this write for another team.
// A role that no object asks for stays, since someone else added it.
func (r *EntraAppRoleReconciler) merge(have []graph.Role, wanted map[string]entrav1alpha1.EntraAppRole, mine graph.Role) []graph.Role {
	roles := slices.Clone(have)
	add := []graph.Role{mine}
	for _, other := range wanted {
		// Without the finalizer nothing would take the role away again.
		if roleReady(&other) && controllerutil.ContainsFinalizer(&other, roleFinalizer) {
			add = append(add, r.desired(&other))
		}
	}
	for _, want := range add {
		at := slices.IndexFunc(roles, func(have graph.Role) bool {
			return have.ID == want.ID || strings.EqualFold(have.Value, want.Value)
		})
		switch {
		case at < 0:
			roles = append(roles, want)
		case roles[at].ID == want.ID:
			roles[at] = want
		}
	}
	return roles
}

// desired builds the role. Its ID holds the object's own namespace, so no two teams share one.
func (r *EntraAppRoleReconciler) desired(role *entrav1alpha1.EntraAppRole) graph.Role {
	value := role.Spec.Name
	if role.Spec.SharedRole != "" {
		value = r.SharedRoles[role.Spec.SharedRole].value(role.Spec.Name)
	}
	return graph.NewRole(roleID(role), value)
}

// roleID works out a role's ID from what names it, the way the platform's compositions do.
func roleID(role *entrav1alpha1.EntraAppRole) string {
	key := role.Namespace + "/" + role.Spec.AppName + "/" + role.Spec.Name
	if role.Spec.SharedRole != "" {
		key = role.Namespace + "/" + role.Spec.Name + "/" + role.Spec.SharedRole
	}
	h := fmt.Sprintf("%x", sha256.Sum256([]byte(key)))
	return h[0:8] + "-" + h[8:12] + "-4" + h[13:16] + "-a" + h[17:20] + "-" + h[20:32]
}

// failed reports an error and picks when to try again. The full error goes to the log.
func (r *EntraAppRoleReconciler) failed(ctx context.Context, role *entrav1alpha1.EntraAppRole, err error) (ctrl.Result, error) {
	var refused *graph.Error
	isRefused := errors.As(err, &refused)
	if isRefused && refused.RetryAfter > 0 {
		return ctrl.Result{RequeueAfter: refused.RetryAfter}, r.setReady(ctx, role, metav1.ConditionFalse, "EntraError", "Entra asked for a pause")
	}
	// Entra's servers catch up at different times, so a change made seconds ago can still be refused.
	if (recent(&role.CreationTimestamp) || recent(role.DeletionTimestamp)) && (!isRefused || refused.Status < 500) {
		ctrl.LoggerFrom(ctx).Info("Entra is not ready for the role", "answer", err.Error())
		msg := "Waiting for Entra to accept the change"
		return ctrl.Result{RequeueAfter: settleRetry}, r.setReady(ctx, role, metav1.ConditionFalse, "Settling", msg)
	}
	msg := "Entra refused or did not answer. The controller log has details"
	return ctrl.Result{}, errors.Join(err, r.setReady(ctx, role, metav1.ConditionFalse, "EntraError", msg))
}

func (r *EntraAppRoleReconciler) setReady(ctx context.Context, role *entrav1alpha1.EntraAppRole, status metav1.ConditionStatus, reason, message string) error {
	meta.SetStatusCondition(&role.Status.Conditions, metav1.Condition{
		Type: readyCondition, Status: status, Reason: reason, Message: message, ObservedGeneration: role.Generation,
	})
	role.Status.ObservedGeneration = role.Generation
	return r.Status().Update(ctx, role)
}

func (r *EntraAppRoleReconciler) event(role *entrav1alpha1.EntraAppRole, eventType, reason, action, note string) {
	if r.Recorder != nil {
		r.Recorder.Eventf(role, nil, eventType, reason, action, "%s", note)
	}
}

// rolesFor lists the roles on an app, so they are checked when it is made, remade or deleted.
func (r *EntraAppRoleReconciler) rolesFor(ctx context.Context, app client.Object) []ctrl.Request {
	var all entrav1alpha1.EntraAppRoleList
	if err := r.List(ctx, &all, client.InNamespace(app.GetNamespace())); err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "Could not list the roles on an app")
		return nil
	}
	var found []ctrl.Request
	for _, role := range all.Items {
		if role.Spec.AppName == app.GetName() {
			found = append(found, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(&role)})
		}
	}
	return found
}

// SetupWithManager starts the watches. It keeps the default of one worker,
// because every role on an app is written as one list.
func (r *EntraAppRoleReconciler) SetupWithManager(mgr ctrl.Manager) error {
	roleOf := func(_ context.Context, obj client.Object) []ctrl.Request {
		grant, ok := obj.(*entrav1alpha1.EntraGrant)
		if !ok {
			return nil
		}
		return []ctrl.Request{{Namespace: grant.Namespace, Name: grant.Spec.Role.Name}}
	}
	onlyDeletes := predicate.Funcs{
		CreateFunc:  func(event.CreateEvent) bool { return false },
		UpdateFunc:  func(event.UpdateEvent) bool { return false },
		GenericFunc: func(event.GenericEvent) bool { return false },
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(&entrav1alpha1.EntraAppRole{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Watches(&entrav1alpha1.EntraApp{}, handler.EnqueueRequestsFromMapFunc(r.rolesFor)).
		Watches(&entrav1alpha1.EntraGrant{}, handler.EnqueueRequestsFromMapFunc(roleOf), builder.WithPredicates(onlyDeletes)).
		Named("entraapprole").
		Complete(r)
}
