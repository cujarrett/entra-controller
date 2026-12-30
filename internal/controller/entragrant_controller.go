package controller

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	entrav1alpha1 "github.com/cujarrett/entra-controller/api/v1alpha1"
	"github.com/cujarrett/entra-controller/internal/graph"
)

const (
	grantFinalizer = "entra.local.lab/grant"

	// grantRetry is short, because an Api waits on its grant before it starts any pod.
	grantRetry = time.Second

	// grantRecheck catches a new grant that only looked present, such as one that was just removed.
	grantRecheck = 30 * time.Second
)

// GrantGraph is the part of Microsoft Graph this reconciler uses. Tests swap in a fake.
type GrantGraph interface {
	Find(ctx context.Context, identifierURI string) (*graph.App, error)
	PrincipalBelongs(ctx context.Context, principalID string, app graph.App) (bool, error)
	FindGrant(ctx context.Context, g graph.Grant) (string, error)
	AddGrant(ctx context.Context, g graph.Grant) error
	RemoveGrant(ctx context.Context, g graph.Grant, id string) error
}

// EntraGrantReconciler gives one app a role that another app offers.
type EntraGrantReconciler struct {
	client.Client
	Graph    GrantGraph
	Recorder events.EventRecorder

	Cluster         string
	TenantID        string
	NamespacePrefix string
	// SharedRoles holds each kind of shared role by name.
	SharedRoles map[string]SharedRole
}

// +kubebuilder:rbac:groups=entra.local.lab,resources=entragrants,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups=entra.local.lab,resources=entragrants/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=entra.local.lab,resources=entragrants/finalizers,verbs=update

func (r *EntraGrantReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var grant entrav1alpha1.EntraGrant
	if err := r.Get(ctx, req.NamespacedName, &grant); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !grant.DeletionTimestamp.IsZero() {
		return r.finalize(ctx, &grant)
	}
	// An empty prefix would match every namespace, so it matches none.
	if r.NamespacePrefix == "" || !strings.HasPrefix(grant.Namespace, r.NamespacePrefix) {
		msg := "This controller does not manage Entra grants for this namespace"
		return ctrl.Result{}, r.setReady(ctx, &grant, metav1.ConditionFalse, "NamespaceNotAllowed", msg)
	}

	role, caller, target, err := r.named(ctx, &grant)
	if err != nil {
		return ctrl.Result{}, err
	}
	// The role's Ready can be older than this rule, so the name is checked here too.
	if role != nil {
		if reason, msg, ok := checkName(role); !ok {
			return ctrl.Result{}, r.setReady(ctx, &grant, metav1.ConditionFalse, reason, msg)
		}
	}
	// A role is Ready only while its app is. The watches on both kinds start the next try.
	if !roleReady(role) {
		msg := fmt.Sprintf("Waiting for EntraAppRole %q to be Ready", grant.Spec.Role.Name)
		return ctrl.Result{}, r.setReady(ctx, &grant, metav1.ConditionFalse, "WaitingForRole", msg)
	}
	if !appReady(caller) {
		msg := fmt.Sprintf("Waiting for EntraApp %q to be Ready", callerKey(&grant))
		return ctrl.Result{}, r.setReady(ctx, &grant, metav1.ConditionFalse, "WaitingForApp", msg)
	}

	// The finalizer goes on before the grant does, so no grant can outlive its object.
	if controllerutil.AddFinalizer(&grant, grantFinalizer) {
		if err := r.Update(ctx, &grant); err != nil {
			return ctrl.Result{}, err
		}
	}
	known, err := r.setGrantIDs(ctx, &grant, role, caller, target)
	if err != nil {
		return r.failed(ctx, &grant, err)
	}
	if !known {
		return r.failed(ctx, &grant, errors.New("entra does not show an app's service principal"))
	}
	want := desiredGrant(&grant, role)
	id, err := r.Graph.FindGrant(ctx, want)
	if err != nil {
		return r.failed(ctx, &grant, err)
	}
	if id == "" {
		// The record goes first. A delete or a crash during the call then still knows what to take away.
		now := metav1.Now()
		grant.Status.GrantStartedAt = &now
		if err := r.setReady(ctx, &grant, metav1.ConditionFalse, "Granting", "Asking Entra for the grant"); err != nil {
			return ctrl.Result{}, err
		}
		if err := r.Graph.AddGrant(ctx, want); err != nil {
			return r.failed(ctx, &grant, err)
		}
		r.event(&grant, corev1.EventTypeNormal, "Granted", "Create", "Granted the role")
	}
	msg := "Entra accepted the grant. Sign-in can take several minutes longer."
	next := resyncPeriod
	if settlingGrant(&grant) {
		next = grantRecheck
	}
	return ctrl.Result{RequeueAfter: next}, r.setReady(ctx, &grant, metav1.ConditionTrue, "Granted", msg)
}

// finalize takes the role away, then lets Kubernetes remove the object.
// Entra drops a grant when either app goes, so there may be nothing left to take.
func (r *EntraGrantReconciler) finalize(ctx context.Context, grant *entrav1alpha1.EntraGrant) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(grant, grantFinalizer) {
		return ctrl.Result{}, nil
	}
	role, caller, target, err := r.named(ctx, grant)
	if err != nil {
		return ctrl.Result{}, err
	}
	if role == nil {
		// An EntraAppRole waits for its grants, so this means someone removed its finalizer.
		msg := fmt.Sprintf("Can't tell which role to take away without EntraAppRole %q", grant.Spec.Role.Name)
		return ctrl.Result{}, r.setReady(ctx, grant, metav1.ConditionFalse, "RoleNotFound", msg)
	}
	stays := func(app *entrav1alpha1.EntraApp) bool { return app != nil && app.DeletionTimestamp.IsZero() }
	appsStay := stays(caller) && (role.Spec.AppName == "" || stays(target))
	shared, err := r.shared(ctx, grant, role)
	if err != nil {
		return ctrl.Result{}, err
	}
	// This runs for a shared grant too, since only this object may know of an old service principal.
	known, err := r.findGrantIDs(ctx, grant, role)
	if err != nil {
		return r.failed(ctx, grant, err)
	}
	if !shared {
		id := ""
		if known {
			if id, err = r.Graph.FindGrant(ctx, desiredGrant(grant, role)); err != nil {
				return r.failed(ctx, grant, err)
			}
		}
		switch {
		case id != "":
			if err := r.Graph.RemoveGrant(ctx, desiredGrant(grant, role), id); err != nil {
				return r.failed(ctx, grant, err)
			}
			r.event(grant, corev1.EventTypeNormal, "Removed", "Delete", "Took the role away")
		case known && settlingGrant(grant), !known && appsStay && recent(grant.DeletionTimestamp):
			// Entra can hide a new app or grant for a while, and the caller would keep the role.
			msg := "Waiting for Entra to show the grant, so it can be removed"
			return ctrl.Result{RequeueAfter: settleRetry}, r.setReady(ctx, grant, metav1.ConditionFalse, "Settling", msg)
		case known:
			r.event(grant, corev1.EventTypeWarning, "NotFound", "Delete", "Entra shows no grant to take away")
		default:
			// Entra no longer proves whose app it is, but the caller can still hold the role.
			if err := r.revoke(ctx, desiredGrant(grant, role)); err != nil {
				return r.failed(ctx, grant, err)
			}
			if appsStay {
				r.event(grant, corev1.EventTypeWarning, "NotFound", "Delete", "Entra shows no app to take the role from")
			}
		}
	}
	controllerutil.RemoveFinalizer(grant, grantFinalizer)
	return ctrl.Result{}, r.Update(ctx, grant)
}

// shared reports whether another object still asks for the same access. Entra holds one grant for both.
// Only an object with the finalizer counts, because only that one will take the grant away later.
func (r *EntraGrantReconciler) shared(ctx context.Context, grant *entrav1alpha1.EntraGrant, role *entrav1alpha1.EntraAppRole) (bool, error) {
	var all entrav1alpha1.EntraGrantList
	if err := r.List(ctx, &all, client.InNamespace(grant.Namespace)); err != nil {
		return false, err
	}
	for _, other := range all.Items {
		if other.Name == grant.Name || !other.DeletionTimestamp.IsZero() ||
			!controllerutil.ContainsFinalizer(&other, grantFinalizer) || callerKey(&other) != callerKey(grant) {
			continue
		}
		// Two EntraAppRoles can describe one role in Entra, so their names don't settle it.
		var otherRole entrav1alpha1.EntraAppRole
		err := r.Get(ctx, client.ObjectKey{Namespace: other.Namespace, Name: other.Spec.Role.Name}, &otherRole)
		if client.IgnoreNotFound(err) != nil {
			return false, err
		}
		if err == nil && otherRole.Spec == role.Spec {
			return true, nil
		}
	}
	return false, nil
}

func appReady(app *entrav1alpha1.EntraApp) bool {
	return app != nil && meta.IsStatusConditionTrue(app.Status.Conditions, readyCondition)
}

func roleReady(role *entrav1alpha1.EntraAppRole) bool {
	return role != nil && role.DeletionTimestamp.IsZero() && meta.IsStatusConditionTrue(role.Status.Conditions, readyCondition)
}

// callerKey names the caller's EntraApp.
func callerKey(grant *entrav1alpha1.EntraGrant) client.ObjectKey {
	return client.ObjectKey{Namespace: cmp.Or(grant.Spec.Caller.Namespace, grant.Namespace), Name: grant.Spec.Caller.Name}
}

// targetKey names the EntraApp that offers the role.
func targetKey(role *entrav1alpha1.EntraAppRole) client.ObjectKey {
	return client.ObjectKey{Namespace: role.Namespace, Name: role.Spec.AppName}
}

// named returns the objects behind a grant: the role, the caller and the app that offers the role.
// Each is nil when there is none. A shared role has no such app.
func (r *EntraGrantReconciler) named(ctx context.Context, grant *entrav1alpha1.EntraGrant) (
	role *entrav1alpha1.EntraAppRole, caller, target *entrav1alpha1.EntraApp, err error,
) {
	if caller, err = r.app(ctx, callerKey(grant)); err != nil {
		return nil, nil, nil, err
	}
	var found entrav1alpha1.EntraAppRole
	err = r.Get(ctx, client.ObjectKey{Namespace: grant.Namespace, Name: grant.Spec.Role.Name}, &found)
	if err != nil {
		return nil, caller, nil, client.IgnoreNotFound(err)
	}
	if found.Spec.AppName != "" {
		target, err = r.app(ctx, targetKey(&found))
	}
	return &found, caller, target, err
}

func (r *EntraGrantReconciler) app(ctx context.Context, key client.ObjectKey) (*entrav1alpha1.EntraApp, error) {
	var app entrav1alpha1.EntraApp
	if err := r.Get(ctx, key, &app); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	return &app, nil
}

// setGrantIDs records both service principals, and reports whether Entra confirms them.
// An ID that Entra does not confirm never replaces the recorded one.
func (r *EntraGrantReconciler) setGrantIDs(ctx context.Context, grant *entrav1alpha1.EntraGrant,
	role *entrav1alpha1.EntraAppRole, caller, target *entrav1alpha1.EntraApp,
) (bool, error) {
	principalID, err := r.principal(ctx, callerKey(grant), caller, grant.Status.PrincipalID)
	if err != nil || principalID == "" {
		return false, err
	}
	resourceID := r.SharedRoles[role.Spec.SharedRole].PrincipalID
	if role.Spec.AppName != "" {
		if resourceID, err = r.principal(ctx, targetKey(role), target, grant.Status.ResourceID); err != nil {
			return false, err
		}
	}
	if !graph.IsGUID(resourceID) {
		return false, nil
	}
	if err := r.record(ctx, grant, role, principalID, resourceID); err != nil {
		return false, err
	}
	return true, nil
}

// principal returns the service principal that Entra confirms as this app's, or nothing.
// Either status can be edited, so it tries the EntraApp's ID first, then the one the grant recorded.
func (r *EntraGrantReconciler) principal(ctx context.Context, key client.ObjectKey, app *entrav1alpha1.EntraApp, recorded string) (string, error) {
	ids := []string{recorded}
	if app != nil && app.Status.PrincipalID != recorded {
		ids = []string{app.Status.PrincipalID, recorded}
	}
	for _, id := range ids {
		if !graph.IsGUID(id) {
			continue
		}
		if ok, err := r.Graph.PrincipalBelongs(ctx, id, r.wantApp(key)); err != nil || ok {
			return id, err
		}
	}
	return "", nil
}

// findGrantIDs is setGrantIDs for a delete. It looks each app up in Entra by its URI first,
// because a caller can edit its EntraApp, or delete it and leave the app in Entra.
func (r *EntraGrantReconciler) findGrantIDs(ctx context.Context, grant *entrav1alpha1.EntraGrant, role *entrav1alpha1.EntraAppRole) (bool, error) {
	principalID, err := r.livePrincipal(ctx, callerKey(grant), grant.Status.PrincipalID)
	if err != nil || principalID == "" {
		return false, err
	}
	// The operator can stop offering a shared role, and its grants must still go.
	resourceID := cmp.Or(r.SharedRoles[role.Spec.SharedRole].PrincipalID, grant.Status.ResourceID)
	if role.Spec.AppName != "" {
		if resourceID, err = r.livePrincipal(ctx, targetKey(role), grant.Status.ResourceID); err != nil {
			return false, err
		}
	}
	if !graph.IsGUID(resourceID) {
		return false, nil
	}
	if err := r.record(ctx, grant, role, principalID, resourceID); err != nil {
		return false, err
	}
	return true, nil
}

func (r *EntraGrantReconciler) livePrincipal(ctx context.Context, key client.ObjectKey, recorded string) (string, error) {
	want := r.wantApp(key)
	got, err := r.Graph.Find(ctx, want.IdentifierURI)
	if err != nil {
		return "", err
	}
	if got != nil && owned(got, want) && got.PrincipalID != "" {
		return got.PrincipalID, nil
	}
	// The search can miss a new app that a read by ID already shows.
	return r.principal(ctx, key, nil, recorded)
}

// record saves both service principals. The role leaves the old pair first,
// because nothing else remembers who held it.
func (r *EntraGrantReconciler) record(ctx context.Context, grant *entrav1alpha1.EntraGrant,
	role *entrav1alpha1.EntraAppRole, principalID, resourceID string,
) error {
	if grant.Status.PrincipalID != principalID || grant.Status.ResourceID != resourceID {
		if err := r.revoke(ctx, desiredGrant(grant, role)); err != nil {
			return err
		}
	}
	grant.Status.PrincipalID, grant.Status.ResourceID = principalID, resourceID
	return nil
}

// revoke takes a recorded grant away, if Entra still shows it. Status can be edited, but the role's ID
// comes from the grant's own namespace, so this can't take away another team's role.
func (r *EntraGrantReconciler) revoke(ctx context.Context, old graph.Grant) error {
	if !graph.IsGUID(old.PrincipalID) || !graph.IsGUID(old.ResourceID) {
		return nil
	}
	id, err := r.Graph.FindGrant(ctx, old)
	var refused *graph.Error
	if errors.As(err, &refused) && refused.Status == http.StatusNotFound {
		// The service principal is gone, and its grants went with it.
		return nil
	}
	if err != nil || id == "" {
		return err
	}
	return r.Graph.RemoveGrant(ctx, old, id)
}

// wantApp is the part of an app that proves a service principal is its own.
func (r *EntraGrantReconciler) wantApp(key client.ObjectKey) graph.App {
	return graph.App{
		IdentifierURI: identifierURI(r.TenantID, key.Namespace, key.Name),
		Owner:         owner(r.Cluster, key.Namespace, key.Name),
	}
}

// desiredGrant takes the role from an EntraAppRole in the grant's own namespace,
// so no other namespace's role can come out.
func desiredGrant(grant *entrav1alpha1.EntraGrant, role *entrav1alpha1.EntraAppRole) graph.Grant {
	return graph.Grant{PrincipalID: grant.Status.PrincipalID, ResourceID: grant.Status.ResourceID, RoleID: roleID(role)}
}

// settlingGrant reports whether the object or its grant is new enough that Entra may still be catching up.
func settlingGrant(grant *entrav1alpha1.EntraGrant) bool {
	return recent(&grant.CreationTimestamp) || recent(grant.Status.GrantStartedAt)
}

// failed reports an error and picks when to try again. The full error goes to the log.
// A new or deleted grant is retried quickly, since Entra can refuse until the app and the role have settled.
func (r *EntraGrantReconciler) failed(ctx context.Context, grant *entrav1alpha1.EntraGrant, err error) (ctrl.Result, error) {
	var refused *graph.Error
	isRefused := errors.As(err, &refused)
	if isRefused && refused.RetryAfter > 0 {
		msg := "Entra asked for a pause"
		return ctrl.Result{RequeueAfter: refused.RetryAfter}, r.setReady(ctx, grant, metav1.ConditionFalse, "EntraError", msg)
	}
	// GrantStartedAt moves with every try, so only the object's age can end the quick retries.
	if (recent(&grant.CreationTimestamp) || recent(grant.DeletionTimestamp)) && (!isRefused || refused.Status < 500) {
		ctrl.LoggerFrom(ctx).Info("Entra is not ready for the grant", "answer", err.Error())
		msg := "Waiting for Entra to accept the change"
		return ctrl.Result{RequeueAfter: grantRetry}, r.setReady(ctx, grant, metav1.ConditionFalse, "Settling", msg)
	}
	msg := "Entra refused or did not answer. The controller log has details"
	return ctrl.Result{}, errors.Join(err, r.setReady(ctx, grant, metav1.ConditionFalse, "EntraError", msg))
}

func (r *EntraGrantReconciler) setReady(ctx context.Context, grant *entrav1alpha1.EntraGrant, status metav1.ConditionStatus, reason, message string) error {
	meta.SetStatusCondition(&grant.Status.Conditions, metav1.Condition{
		Type: readyCondition, Status: status, Reason: reason, Message: message, ObservedGeneration: grant.Generation,
	})
	grant.Status.ObservedGeneration = grant.Generation
	return r.Status().Update(ctx, grant)
}

func (r *EntraGrantReconciler) event(grant *entrav1alpha1.EntraGrant, eventType, reason, action, note string) {
	if r.Recorder != nil {
		r.Recorder.Eventf(grant, nil, eventType, reason, action, "%s", note)
	}
}

// grantsFor lists the grants that name an app or a role, so they are checked when it changes.
// The app that offers the role needs no lookup, because its role changes with it.
func (r *EntraGrantReconciler) grantsFor(ctx context.Context, obj client.Object) []ctrl.Request {
	var all entrav1alpha1.EntraGrantList
	if err := r.List(ctx, &all); err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "Could not list the grants for an object")
		return nil
	}
	_, isRole := obj.(*entrav1alpha1.EntraAppRole)
	var found []ctrl.Request
	for _, grant := range all.Items {
		key := callerKey(&grant)
		if isRole {
			key = client.ObjectKey{Namespace: grant.Namespace, Name: grant.Spec.Role.Name}
		}
		if key == client.ObjectKeyFromObject(obj) {
			found = append(found, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(&grant)})
		}
	}
	return found
}

// SetupWithManager starts the watches. The predicate skips the controller's own status writes.
func (r *EntraGrantReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&entrav1alpha1.EntraGrant{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Watches(&entrav1alpha1.EntraApp{}, handler.EnqueueRequestsFromMapFunc(r.grantsFor)).
		Watches(&entrav1alpha1.EntraAppRole{}, handler.EnqueueRequestsFromMapFunc(r.grantsFor)).
		WithOptions(controller.Options{MaxConcurrentReconciles: workers}).
		Named("entragrant").
		Complete(r)
}
