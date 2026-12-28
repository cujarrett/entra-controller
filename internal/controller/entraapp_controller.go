package controller

import (
	"context"
	"errors"
	"fmt"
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
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	entrav1alpha1 "github.com/cujarrett/entra-controller/api/v1alpha1"
	"github.com/cujarrett/entra-controller/internal/graph"
)

const (
	finalizer = "entra.local.lab/app"

	// Entra sends no events, so a change made in its portal only shows up on this timer.
	resyncPeriod = 5 * time.Minute

	// Entra can answer "not found" for an app it just created.
	// Inside this window the controller waits instead of believing it.
	settlePeriod = 5 * time.Minute

	// settleRetry is how often it looks again inside that window.
	settleRetry = 3 * time.Second
)

// Graph is the part of Microsoft Graph the reconciler uses. Tests swap in a fake.
type Graph interface {
	Get(ctx context.Context, objectID string) (*graph.App, error)
	Find(ctx context.Context, identifierURI string) (*graph.App, error)
	Create(ctx context.Context, want graph.App) (*graph.App, error)
	Update(ctx context.Context, objectID string, want graph.App) error
	EnableSignIn(ctx context.Context, got *graph.App, want graph.App) error
	Delete(ctx context.Context, objectID string) error
}

// EntraAppReconciler makes an Entra app registration match each EntraApp.
type EntraAppReconciler struct {
	client.Client
	Graph    Graph
	Recorder events.EventRecorder

	// Cluster is part of every owner tag, so two clusters sharing a tenant never touch each other's apps.
	Cluster string
	// TenantID goes into each identifier URI. Entra's default policy refuses a URI without it.
	TenantID string
	// NamespacePrefix limits which Kubernetes namespaces may have Entra apps.
	NamespacePrefix string
	// Issuer and TrustDomain make up the pod identity each app trusts.
	Issuer      string
	TrustDomain string
}

// +kubebuilder:rbac:groups=entra.local.lab,resources=entraapps,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups=entra.local.lab,resources=entraapps/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=entra.local.lab,resources=entraapps/finalizers,verbs=update
// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch

func (r *EntraAppReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var app entrav1alpha1.EntraApp
	if err := r.Get(ctx, req.NamespacedName, &app); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	if !app.DeletionTimestamp.IsZero() {
		return r.finalize(ctx, &app)
	}

	// An empty prefix would match every namespace, so it matches none.
	if r.NamespacePrefix == "" || !strings.HasPrefix(app.Namespace, r.NamespacePrefix) {
		msg := "This controller does not manage Entra apps for this namespace"
		return ctrl.Result{}, r.setReady(ctx, &app, metav1.ConditionFalse, "NamespaceNotAllowed", msg)
	}

	// The finalizer goes on before the first Entra call, so no app can outlive its object.
	if controllerutil.AddFinalizer(&app, finalizer) {
		if err := r.Update(ctx, &app); err != nil {
			return ctrl.Result{}, err
		}
	}

	want := r.desired(&app)
	got, err := r.lookup(ctx, &app, want)
	if err != nil {
		return r.failed(ctx, &app, err)
	}

	if got == nil {
		if settling(&app) {
			msg := "Waiting for Entra to show the app it just created"
			return ctrl.Result{RequeueAfter: settleRetry}, r.setReady(ctx, &app, metav1.ConditionFalse, "Settling", msg)
		}
		return r.create(ctx, &app, want)
	}
	if got.Owner == want.Owner && !got.SoleOwner {
		return r.sharedOwner(ctx, &app)
	}
	if !owned(got, want) {
		// The message leaves out the real owner, because app teams can read it.
		msg := fmt.Sprintf("An Entra app that this object does not own already uses the name %q", want.DisplayName)
		r.event(&app, corev1.EventTypeWarning, "Conflict", "Lookup", msg)
		setIDs(&app, &graph.App{})
		return ctrl.Result{RequeueAfter: resyncPeriod}, r.setReady(ctx, &app, metav1.ConditionFalse, "Conflict", msg)
	}
	setIDs(&app, got)

	if !got.Matches(want) {
		if err := r.Graph.Update(ctx, got.ObjectID, want); err != nil {
			return r.failed(ctx, &app, err)
		}
		r.event(&app, corev1.EventTypeWarning, "Repaired", "Update", "Put changed Entra settings back")
	}
	if !got.SignInReady(want) {
		// A missing credential soon after a create is only the setup finishing. A different one is never that.
		changed := got.Credential != nil && *got.Credential != *want.Credential
		if err := r.Graph.EnableSignIn(ctx, got, want); err != nil {
			return r.failed(ctx, &app, err)
		}
		setIDs(&app, got)
		if changed || !settling(&app) {
			r.event(&app, corev1.EventTypeWarning, "Repaired", "Update", "Put the app's pod sign-in back")
		}
	}
	// The controller reports added access rather than removing it, so there is evidence to look at.
	if len(got.Unexpected) > 0 {
		msg := "Someone added access to this app in Entra: " + strings.Join(got.Unexpected, ", ")
		// Entra can show a new service principal before its owner, so look again before raising a warning.
		if settling(&app) {
			return ctrl.Result{RequeueAfter: settleRetry}, r.setReady(ctx, &app, metav1.ConditionFalse, "UnexpectedAccess", msg)
		}
		r.event(&app, corev1.EventTypeWarning, "UnexpectedAccess", "Lookup", msg)
		return ctrl.Result{RequeueAfter: resyncPeriod}, r.setReady(ctx, &app, metav1.ConditionFalse, "UnexpectedAccess", msg)
	}
	return r.ready(ctx, &app)
}

// create records that a create is starting, then makes the app.
// If the pod dies in between, the record stops a delete from trusting an early "not found".
func (r *EntraAppReconciler) create(ctx context.Context, app *entrav1alpha1.EntraApp, want graph.App) (ctrl.Result, error) {
	now := metav1.Now()
	app.Status.CreateStartedAt = &now
	setIDs(app, &graph.App{})
	if err := r.setReady(ctx, app, metav1.ConditionFalse, "Creating", "Creating the Entra app"); err != nil {
		return ctrl.Result{}, err
	}
	created, err := r.Graph.Create(ctx, want)
	if err != nil {
		// A clear refusal means no app exists, so there is nothing to wait for.
		// Any other error leaves the record, since Entra may have made the app before the answer was lost.
		var refused *graph.Error
		if errors.As(err, &refused) && refused.Denied() {
			app.Status.CreateStartedAt = nil
		}
		return r.failed(ctx, app, err)
	}
	setIDs(app, created)
	r.event(app, corev1.EventTypeNormal, "Created", "Create", "Created the Entra app")
	err = r.Graph.EnableSignIn(ctx, created, want)
	setIDs(app, created)
	if err != nil {
		return r.failed(ctx, app, err)
	}
	return r.ready(ctx, app)
}

// finalize deletes the Entra app, then lets Kubernetes remove the object.
func (r *EntraAppReconciler) finalize(ctx context.Context, app *entrav1alpha1.EntraApp) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(app, finalizer) {
		return ctrl.Result{}, nil
	}
	want := r.desired(app)
	got, err := r.lookup(ctx, app, want)
	if err != nil {
		return r.failed(ctx, app, err)
	}
	if got == nil && settling(app) {
		msg := "Waiting for Entra to show the app, so it can be deleted"
		return ctrl.Result{RequeueAfter: settleRetry}, r.setReady(ctx, app, metav1.ConditionFalse, "Settling", msg)
	}
	if got != nil && got.Owner == want.Owner && !got.SoleOwner {
		return r.sharedOwner(ctx, app)
	}
	// An object in Conflict never owned the app, so it must leave it alone.
	// The warning is there because a removed owner tag looks the same.
	if got != nil && !owned(got, want) {
		msg := fmt.Sprintf("Left Entra app %q in place, because this object does not own it", want.DisplayName)
		ctrl.LoggerFrom(ctx).Info(msg)
		r.event(app, corev1.EventTypeWarning, "NotDeleted", "Delete", msg)
	}
	if got != nil && owned(got, want) {
		if err := r.Graph.Delete(ctx, got.ObjectID); err != nil {
			return r.failed(ctx, app, err)
		}
		r.event(app, corev1.EventTypeNormal, "Deleted", "Delete", "Deleted the Entra app")
	}
	controllerutil.RemoveFinalizer(app, finalizer)
	return ctrl.Result{}, r.Update(ctx, app)
}

// sharedOwner handles an app with the right tag that the controller does not own alone.
// It is a copied tag or an owner someone added, so the controller neither uses nor deletes it.
// Entra can also show owners late, so soon after a create it only waits.
func (r *EntraAppReconciler) sharedOwner(ctx context.Context, app *entrav1alpha1.EntraApp) (ctrl.Result, error) {
	if settling(app) {
		msg := "Waiting for Entra to show who owns the app"
		return ctrl.Result{RequeueAfter: settleRetry}, r.setReady(ctx, app, metav1.ConditionFalse, "Settling", msg)
	}
	msg := "The Entra app with this name has an owner other than this controller. A person needs to check it"
	r.event(app, corev1.EventTypeWarning, "UnexpectedOwner", "Lookup", msg)
	setIDs(app, &graph.App{})
	return ctrl.Result{RequeueAfter: resyncPeriod}, r.setReady(ctx, app, metav1.ConditionFalse, "UnexpectedOwner", msg)
}

// lookup finds this object's app by the ID in status, then by its URI.
// Status can be edited, so an ID that points at someone else's app is ignored.
func (r *EntraAppReconciler) lookup(ctx context.Context, app *entrav1alpha1.EntraApp, want graph.App) (*graph.App, error) {
	if graph.IsGUID(app.Status.ObjectID) {
		got, err := r.Graph.Get(ctx, app.Status.ObjectID)
		if err != nil {
			return nil, err
		}
		if got != nil && got.Owner == want.Owner {
			return got, nil
		}
	}
	return r.Graph.Find(ctx, want.IdentifierURI)
}

// owned is the only test for whether the controller may change or delete an app.
func owned(got *graph.App, want graph.App) bool {
	return want.Owner != "" && got.Owner == want.Owner && got.SoleOwner
}

// settling reports whether a create started too recently to believe "not found".
func settling(app *entrav1alpha1.EntraApp) bool {
	started := app.Status.CreateStartedAt
	return started != nil && time.Since(started.Time) < settlePeriod
}

// desired names the app the way every caller already derives it, as platform-<namespace>-<name>.
// Two objects can reach the same name, such as a/b-c and a-b/c. The second gets Conflict, never the first one's app.
func (r *EntraAppReconciler) desired(app *entrav1alpha1.EntraApp) graph.App {
	name := "platform-" + app.Namespace + "-" + app.Name
	return graph.App{
		DisplayName:   name,
		IdentifierURI: "api://" + r.TenantID + "/" + name,
		Owner:         r.Cluster + "/" + app.Namespace + "/" + app.Name,
		// Only a pod in this namespace, running as the service account with this name, can sign in.
		Credential: graph.PodCredential(r.Issuer, "spiffe://"+r.TrustDomain+"/ns/"+app.Namespace+"/sa/"+app.Name),
	}
}

func setIDs(app *entrav1alpha1.EntraApp, from *graph.App) {
	app.Status.ObjectID, app.Status.ClientID, app.Status.PrincipalID = from.ObjectID, from.ClientID, from.PrincipalID
}

func (r *EntraAppReconciler) ready(ctx context.Context, app *entrav1alpha1.EntraApp) (ctrl.Result, error) {
	return ctrl.Result{RequeueAfter: resyncPeriod}, r.setReady(ctx, app, metav1.ConditionTrue, "Synced", "The Entra app matches this object")
}

// failed reports an error and picks when to try again.
// The full error goes to the log. Status gets a fixed message, because app teams can read it.
func (r *EntraAppReconciler) failed(ctx context.Context, app *entrav1alpha1.EntraApp, err error) (ctrl.Result, error) {
	var refused *graph.Error
	if settling(app) && errors.As(err, &refused) && refused.MaybeTooSoon() {
		ctrl.LoggerFrom(ctx).Info("Entra has not finished creating the app", "answer", err.Error())
		msg := "Waiting for Entra to finish creating the app"
		return ctrl.Result{RequeueAfter: settleRetry}, r.setReady(ctx, app, metav1.ConditionFalse, "Settling", msg)
	}
	statusErr := r.setReady(ctx, app, metav1.ConditionFalse, "EntraError", "Entra refused or did not answer. The controller log has details")
	if errors.As(err, &refused) && refused.RetryAfter > 0 {
		ctrl.LoggerFrom(ctx).Info("Entra asked for a pause", "seconds", refused.RetryAfter.Seconds())
		return ctrl.Result{RequeueAfter: refused.RetryAfter}, statusErr
	}
	return ctrl.Result{}, errors.Join(err, statusErr)
}

// setReady writes status. The API server drops a write that changes nothing.
func (r *EntraAppReconciler) setReady(ctx context.Context, app *entrav1alpha1.EntraApp, status metav1.ConditionStatus, reason, message string) error {
	meta.SetStatusCondition(&app.Status.Conditions, metav1.Condition{
		Type:               "Ready",
		Status:             status,
		Reason:             reason,
		Message:            message,
		ObservedGeneration: app.Generation,
	})
	app.Status.ObservedGeneration = app.Generation
	return r.Status().Update(ctx, app)
}

func (r *EntraAppReconciler) event(app *entrav1alpha1.EntraApp, eventType, reason, action, note string) {
	if r.Recorder != nil {
		r.Recorder.Eventf(app, nil, eventType, reason, action, "%s", note)
	}
}

// SetupWithManager starts the watch. The predicate skips the controller's own status writes.
func (r *EntraAppReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&entrav1alpha1.EntraApp{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Named("entraapp").
		Complete(r)
}
