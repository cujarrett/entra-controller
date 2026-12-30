package controller

import (
	"context"
	"errors"
	"fmt"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	entrav1alpha1 "github.com/cujarrett/entra-controller/api/v1alpha1"
	"github.com/cujarrett/entra-controller/internal/graph"
)

const (
	testTenant  = "11111111-1111-1111-1111-111111111111"
	victimID    = "99999999-9999-9999-9999-999999999999"
	apiName     = "api"
	principalID = "00000000-0000-0000-0002-000000000001"
)

// fakeGraph keeps apps in memory. hidden makes it answer "not found", as Entra can after a create.
type fakeGraph struct {
	apps   map[string]graph.App
	hidden bool
	err    error
	// deleteErr is what only Delete returns.
	deleteErr error
	// halfDelete makes a failed Delete still take the service principal.
	halfDelete bool
	// createErr is what only Create returns.
	createErr error
	// signInErr is what only EnableSignIn returns.
	signInErr error
	// signInRefusals is how many more times EnableSignIn says it is too soon.
	signInRefusals int
	calls          int
	creates        int
}

func (f *fakeGraph) Get(_ context.Context, id string) (*graph.App, error) {
	f.calls++
	app, ok := f.apps[id]
	if f.err != nil || f.hidden || !ok {
		return nil, f.err
	}
	return &app, nil
}

func (f *fakeGraph) Find(_ context.Context, uri string) (*graph.App, error) {
	f.calls++
	if f.err != nil || f.hidden {
		return nil, f.err
	}
	for _, app := range f.apps {
		if app.IdentifierURI == uri {
			return &app, nil
		}
	}
	return nil, nil
}

func (f *fakeGraph) Create(_ context.Context, want graph.App) (*graph.App, error) {
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	if f.createErr != nil {
		return nil, f.createErr
	}
	f.creates++
	want.ObjectID = fmt.Sprintf("00000000-0000-0000-0000-%012d", f.creates)
	want.SoleOwner = true
	want.ClientID = fmt.Sprintf("00000000-0000-0000-0001-%012d", f.creates)
	f.apps[want.ObjectID] = want
	return &want, nil
}

func (f *fakeGraph) Update(_ context.Context, id string, want graph.App) error {
	f.calls++
	app := f.apps[id]
	app.DisplayName, app.IdentifierURI, app.Drifted = want.DisplayName, want.IdentifierURI, false
	f.apps[id] = app
	return f.err
}

func (f *fakeGraph) EnableSignIn(_ context.Context, got *graph.App, want graph.App) error {
	f.calls++
	if f.signInRefusals > 0 {
		f.signInRefusals--
		return &graph.Error{Status: 404}
	}
	if f.signInErr != nil {
		return f.signInErr
	}
	got.PrincipalID, got.Credential, got.GrantRequired = principalID, want.Credential, true
	f.apps[got.ObjectID] = *got
	return f.err
}

func (f *fakeGraph) Delete(_ context.Context, got *graph.App) error {
	f.calls++
	if f.deleteErr != nil {
		if f.halfDelete {
			got.PrincipalID = ""
			f.apps[got.ObjectID] = *got
		}
		return f.deleteErr
	}
	delete(f.apps, got.ObjectID)
	return f.err
}

var _ = Describe("EntraApp controller", func() {
	ctx := context.Background()
	var fake *fakeGraph
	var r *EntraAppReconciler
	var namespace string
	count := 0

	BeforeEach(func() {
		count++
		namespace = fmt.Sprintf("guest-t%d", count)
		Expect(k8sClient.Create(ctx, &corev1.Namespace{Name: namespace})).To(Succeed())
		fake = &fakeGraph{apps: map[string]graph.App{}}
		r = &EntraAppReconciler{
			Client: k8sClient, Graph: fake, Cluster: testCluster, TenantID: testTenant, NamespacePrefix: guestPrefix,
			Issuer: "https://issuer.test", TrustDomain: "test.local",
		}
	})

	create := func(ns string) client.ObjectKey {
		obj := &entrav1alpha1.EntraApp{Name: apiName, Namespace: ns}
		Expect(k8sClient.Create(ctx, obj)).To(Succeed())
		return client.ObjectKeyFromObject(obj)
	}
	reconcile := func(key client.ObjectKey) (ctrl.Result, error) {
		return r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
	}
	get := func(key client.ObjectKey) *entrav1alpha1.EntraApp {
		var app entrav1alpha1.EntraApp
		Expect(k8sClient.Get(ctx, key, &app)).To(Succeed())
		return &app
	}
	reason := func(key client.ObjectKey) string {
		return meta.FindStatusCondition(get(key).Status.Conditions, readyCondition).Reason
	}
	gone := func(key client.ObjectKey) bool {
		return apierrors.IsNotFound(k8sClient.Get(ctx, key, &entrav1alpha1.EntraApp{}))
	}
	// settle moves the create far enough into the past that "not found" is believed.
	settle := func(key client.ObjectKey) {
		app := get(key)
		app.Status.CreateStartedAt = &metav1.Time{Time: time.Now().Add(-time.Hour)}
		Expect(k8sClient.Status().Update(ctx, app)).To(Succeed())
	}
	setObjectID := func(key client.ObjectKey, id string) {
		app := get(key)
		app.Status.ObjectID = id
		Expect(k8sClient.Status().Update(ctx, app)).To(Succeed())
	}

	It("creates one app named after the object, and deletes it with the object", func() {
		key := create(namespace)
		_, err := reconcile(key)
		Expect(err).NotTo(HaveOccurred())
		_, err = reconcile(key)
		Expect(err).NotTo(HaveOccurred())
		Expect(fake.creates).To(Equal(1))
		Expect(reason(key)).To(Equal("Synced"))

		app := fake.apps[get(key).Status.ObjectID]
		Expect(app.DisplayName).To(Equal("platform-" + namespace + "/api"))
		Expect(app.IdentifierURI).To(Equal("api://" + testTenant + "/platform-" + namespace + "/api"))
		Expect(app.Owner).To(Equal("test/" + namespace + "/api"))
		Expect(app.Credential).To(Equal(graph.PodCredential("https://issuer.test", "spiffe://test.local/ns/"+namespace+"/sa/api")))
		Expect(get(key).Status.PrincipalID).To(Equal(principalID))

		before := get(key).Generation
		Expect(k8sClient.Delete(ctx, get(key))).To(Succeed())
		// The watch only reacts to a new generation, so a delete has to raise it.
		Expect(get(key).Generation).To(BeNumerically(">", before))
		_, err = reconcile(key)
		Expect(err).NotTo(HaveOccurred())
		Expect(fake.apps).To(BeEmpty())
		Expect(gone(key)).To(BeTrue())
	})

	It("never calls Entra for a namespace outside the prefix", func() {
		key := create("default")
		_, err := reconcile(key)
		Expect(err).NotTo(HaveOccurred())
		Expect(reason(key)).To(Equal("NamespaceNotAllowed"))

		r.NamespacePrefix = ""
		_, err = reconcile(key)
		Expect(err).NotTo(HaveOccurred())
		Expect(reason(key)).To(Equal("NamespaceNotAllowed"))
		Expect(fake.calls).To(BeZero())
		Expect(k8sClient.Delete(ctx, get(key))).To(Succeed())
	})

	DescribeTable("leaves an app it does not own alone, even on delete", func(owner string) {
		victim := graph.App{
			ObjectID: victimID, Owner: owner, SoleOwner: true,
			IdentifierURI: "api://" + testTenant + "/platform-" + namespace + "/api",
		}
		fake.apps[victimID] = victim
		key := create(namespace)
		_, err := reconcile(key)
		Expect(err).NotTo(HaveOccurred())
		Expect(reason(key)).To(Equal("Conflict"))
		Expect(get(key).Status.ClientID).To(BeEmpty())

		Expect(k8sClient.Delete(ctx, get(key))).To(Succeed())
		_, err = reconcile(key)
		Expect(err).NotTo(HaveOccurred())
		Expect(gone(key)).To(BeTrue())
		Expect(fake.apps[victimID]).To(Equal(victim))
	},
		Entry("made by hand", ""),
		Entry("made by another cluster", "other/guest-x/api"),
	)

	It("neither adopts nor deletes an app with a copied tag", func() {
		forged := graph.App{
			ObjectID: victimID, ClientID: victimID, Owner: "test/" + namespace + "/api",
			DisplayName:   "platform-" + namespace + "/api",
			IdentifierURI: "api://" + testTenant + "/platform-" + namespace + "/api",
		}
		fake.apps[victimID] = forged
		key := create(namespace)
		_, err := reconcile(key)
		Expect(err).NotTo(HaveOccurred())
		Expect(reason(key)).To(Equal("UnexpectedOwner"))
		Expect(get(key).Status.ClientID).To(BeEmpty())

		// The object stays, so a person sees it before the app is forgotten.
		Expect(k8sClient.Delete(ctx, get(key))).To(Succeed())
		_, err = reconcile(key)
		Expect(err).NotTo(HaveOccurred())
		Expect(gone(key)).To(BeFalse())
		Expect(fake.apps[victimID]).To(Equal(forged))
	})

	It("never gives two objects one Entra name", func() {
		other := namespace + "-b"
		Expect(k8sClient.Create(ctx, &corev1.Namespace{Name: other})).To(Succeed())
		first := &entrav1alpha1.EntraApp{Name: "b-c", Namespace: namespace}
		second := &entrav1alpha1.EntraApp{Name: "c", Namespace: other}
		for _, obj := range []*entrav1alpha1.EntraApp{first, second} {
			Expect(k8sClient.Create(ctx, obj)).To(Succeed())
			_, err := reconcile(client.ObjectKeyFromObject(obj))
			Expect(err).NotTo(HaveOccurred())
		}
		// Joined with a dash, both names would read the same.
		Expect(reason(client.ObjectKeyFromObject(first))).To(Equal("Synced"))
		Expect(reason(client.ObjectKeyFromObject(second))).To(Equal("Synced"))
		Expect(fake.apps).To(HaveLen(2))
	})

	It("waits to delete a new app until Entra shows its service principal", func() {
		key := create(namespace)
		_, err := reconcile(key)
		Expect(err).NotTo(HaveOccurred())
		id := get(key).Status.ObjectID
		whole := fake.apps[id]
		partial := whole
		partial.PrincipalID = ""
		fake.apps[id] = partial
		Expect(k8sClient.Delete(ctx, get(key))).To(Succeed())
		_, err = reconcile(key)
		Expect(err).NotTo(HaveOccurred())
		Expect(reason(key)).To(Equal("Settling"))
		Expect(fake.apps).To(HaveLen(1))

		fake.apps[id] = whole
		_, err = reconcile(key)
		Expect(err).NotTo(HaveOccurred())
		Expect(fake.apps).To(BeEmpty())
		Expect(gone(key)).To(BeTrue())
	})

	It("finishes a delete that only took the service principal", func() {
		key := create(namespace)
		_, err := reconcile(key)
		Expect(err).NotTo(HaveOccurred())
		fake.deleteErr, fake.halfDelete = &graph.Error{Status: 404}, true
		Expect(k8sClient.Delete(ctx, get(key))).To(Succeed())
		_, err = reconcile(key)
		Expect(err).NotTo(HaveOccurred())
		Expect(fake.apps).To(HaveLen(1))

		// Entra shows the deleted service principal once more, then hides it.
		for id, half := range fake.apps {
			stale := half
			stale.PrincipalID = principalID
			fake.apps[id], fake.halfDelete = stale, false
			_, err = reconcile(key)
			Expect(err).NotTo(HaveOccurred())
			fake.apps[id] = half
		}
		fake.deleteErr = nil
		_, err = reconcile(key)
		Expect(err).NotTo(HaveOccurred())
		Expect(fake.apps).To(BeEmpty())
		Expect(gone(key)).To(BeTrue())
	})

	It("does not count a far future time as recent", func() {
		now, future := metav1.Now(), metav1.NewTime(time.Now().Add(24*time.Hour))
		Expect(recent(&now)).To(BeTrue())
		Expect(recent(&future)).To(BeFalse())
		Expect(recent(nil)).To(BeFalse())
	})

	It("does not delete an app that an edited status points at", func() {
		victim := graph.App{ObjectID: victimID, Owner: "test/guest-other/api", SoleOwner: true, IdentifierURI: "api://other"}
		fake.apps[victimID] = victim
		key := create(namespace)
		_, err := reconcile(key)
		Expect(err).NotTo(HaveOccurred())
		setObjectID(key, victimID)

		Expect(k8sClient.Delete(ctx, get(key))).To(Succeed())
		_, err = reconcile(key)
		Expect(err).NotTo(HaveOccurred())
		Expect(fake.apps).To(HaveLen(1))
		Expect(fake.apps[victimID]).To(Equal(victim))
	})

	It("waits instead of creating twice while Entra hides a new app", func() {
		key := create(namespace)
		_, err := reconcile(key)
		Expect(err).NotTo(HaveOccurred())
		fake.hidden = true
		result, err := reconcile(key)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(Equal(settleRetry))
		Expect(fake.creates).To(Equal(1))
	})

	It("keeps the object until a hidden app can be deleted", func() {
		key := create(namespace)
		_, err := reconcile(key)
		Expect(err).NotTo(HaveOccurred())
		fake.hidden = true
		Expect(k8sClient.Delete(ctx, get(key))).To(Succeed())
		_, err = reconcile(key)
		Expect(err).NotTo(HaveOccurred())
		Expect(gone(key)).To(BeFalse())

		fake.hidden = false
		_, err = reconcile(key)
		Expect(err).NotTo(HaveOccurred())
		Expect(fake.apps).To(BeEmpty())
		Expect(gone(key)).To(BeTrue())
	})

	It("keeps the object when Entra says not found to a delete", func() {
		key := create(namespace)
		_, err := reconcile(key)
		Expect(err).NotTo(HaveOccurred())
		fake.deleteErr = &graph.Error{Status: 404}
		Expect(k8sClient.Delete(ctx, get(key))).To(Succeed())
		result, err := reconcile(key)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(Equal(settleRetry))
		Expect(gone(key)).To(BeFalse())

		// An app made long ago gets the same quiet retries, until its delete is old too.
		settle(key)
		result, err = reconcile(key)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(Equal(settleRetry))
		app := get(key)
		app.DeletionTimestamp = &metav1.Time{Time: time.Now().Add(-2 * settlePeriod)}
		_, err = r.finalize(ctx, app)
		Expect(err).To(HaveOccurred())
		Expect(gone(key)).To(BeFalse())
	})

	It("makes the app again when it was deleted in Entra", func() {
		key := create(namespace)
		_, err := reconcile(key)
		Expect(err).NotTo(HaveOccurred())
		clear(fake.apps)
		settle(key)
		_, err = reconcile(key)
		Expect(err).NotTo(HaveOccurred())
		Expect(fake.apps).To(HaveLen(1))
	})

	It("puts changed settings back", func() {
		key := create(namespace)
		_, err := reconcile(key)
		Expect(err).NotTo(HaveOccurred())
		id := get(key).Status.ObjectID
		app := fake.apps[id]
		app.Drifted = true
		fake.apps[id] = app
		_, err = reconcile(key)
		Expect(err).NotTo(HaveOccurred())
		Expect(fake.apps[id].Drifted).To(BeFalse())
	})

	It("is not ready until the pod can be trusted, and never makes a second app", func() {
		fake.signInErr = &graph.Error{Status: 403}
		key := create(namespace)
		result, err := reconcile(key)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(Equal(settleRetry))
		Expect(reason(key)).To(Equal("Settling"))
		Expect(get(key).Status.ClientID).NotTo(BeEmpty())

		// Past the settle window the same answer is a real problem.
		settle(key)
		_, err = reconcile(key)
		Expect(err).To(HaveOccurred())
		Expect(reason(key)).To(Equal("EntraError"))

		fake.signInErr = nil
		_, err = reconcile(key)
		Expect(err).NotTo(HaveOccurred())
		Expect(reason(key)).To(Equal("Synced"))
		Expect(fake.creates).To(Equal(1))
	})

	It("finishes sign-in in one pass when Entra catches up within the wait", func() {
		r.SetupWait = 10 * time.Second
		fake.signInRefusals = 1
		key := create(namespace)
		_, err := reconcile(key)
		Expect(err).NotTo(HaveOccurred())
		Expect(reason(key)).To(Equal("Synced"))
	})

	It("puts back a credential that someone pointed at another pod", func() {
		key := create(namespace)
		_, err := reconcile(key)
		Expect(err).NotTo(HaveOccurred())
		id := get(key).Status.ObjectID
		app := fake.apps[id]
		want := app.Credential
		app.Credential = graph.PodCredential("https://issuer.test", "spiffe://test.local/ns/attacker/sa/api")
		fake.apps[id] = app
		recorder := events.NewFakeRecorder(5)
		r.Recorder = recorder
		_, err = reconcile(key)
		Expect(err).NotTo(HaveOccurred())
		Expect(fake.apps[id].Credential).To(Equal(want))
		Expect(recorder.Events).To(Receive(ContainSubstring("Repaired")))
	})

	It("closes an app that someone opened to callers with no grant", func() {
		key := create(namespace)
		_, err := reconcile(key)
		Expect(err).NotTo(HaveOccurred())
		id := get(key).Status.ObjectID
		app := fake.apps[id]
		app.GrantRequired = false
		fake.apps[id] = app
		recorder := events.NewFakeRecorder(5)
		r.Recorder = recorder
		_, err = reconcile(key)
		Expect(err).NotTo(HaveOccurred())
		Expect(fake.apps[id].GrantRequired).To(BeTrue())
		Expect(recorder.Events).To(Receive(ContainSubstring("Repaired")))
	})

	// The controller has no cap of its own, so these quota names must keep working.
	It("lets a plain ResourceQuota cap each kind in a namespace", func() {
		quota := &corev1.ResourceQuota{Name: "entra", Namespace: namespace, Spec: corev1.ResourceQuotaSpec{Hard: corev1.ResourceList{
			"count/entraapps.entra.local.lab":     resource.MustParse("1"),
			"count/entraapproles.entra.local.lab": resource.MustParse("1"),
			"count/entragrants.entra.local.lab":   resource.MustParse("1"),
		}}}
		Expect(k8sClient.Create(ctx, quota)).To(Succeed())
		// The test API server has no quota controller, so the test fills in the count.
		quota.Status.Hard, quota.Status.Used = quota.Spec.Hard, corev1.ResourceList{}
		for name := range quota.Spec.Hard {
			quota.Status.Used[name] = resource.MustParse("0")
		}
		Expect(k8sClient.Status().Update(ctx, quota)).To(Succeed())
		for _, object := range []func(name string) client.Object{
			func(name string) client.Object { return &entrav1alpha1.EntraApp{Name: name, Namespace: namespace} },
			func(name string) client.Object {
				return appRole(namespace, name, entrav1alpha1.EntraAppRoleSpec{AppName: apiName, Name: dataRead})
			},
			func(name string) client.Object {
				return &entrav1alpha1.EntraGrant{Name: name, Namespace: namespace, Spec: grantSpec(ordersName)}
			},
		} {
			// The API server can take a moment to notice the new count.
			Eventually(func() error { return k8sClient.Create(ctx, object("extra"), client.DryRunAll) }).Should(Succeed())
			Expect(k8sClient.Create(ctx, object("first"))).To(Succeed())
			Expect(k8sClient.Create(ctx, object("second"))).To(MatchError(ContainSubstring("exceeded quota")))
		}
	})

	It("turns not ready when someone adds access", func() {
		key := create(namespace)
		_, err := reconcile(key)
		Expect(err).NotTo(HaveOccurred())
		id := get(key).Status.ObjectID
		app := fake.apps[id]
		app.Unexpected = []string{"client secret"}
		fake.apps[id] = app
		recorder := events.NewFakeRecorder(5)
		r.Recorder = recorder
		result, err := reconcile(key)
		Expect(err).NotTo(HaveOccurred())
		Expect(reason(key)).To(Equal("UnexpectedAccess"))
		Expect(result.RequeueAfter).To(Equal(settleRetry))
		Expect(recorder.Events).NotTo(Receive())

		settle(key)
		_, err = reconcile(key)
		Expect(err).NotTo(HaveOccurred())
		Expect(reason(key)).To(Equal("UnexpectedAccess"))
		Expect(recorder.Events).To(Receive(ContainSubstring("client secret")))
	})

	It("reports a role that no EntraAppRole asks for", func() {
		key := create(namespace)
		_, err := reconcile(key)
		Expect(err).NotTo(HaveOccurred())
		mine := appRole(namespace, "read", entrav1alpha1.EntraAppRoleSpec{AppName: apiName, Name: dataRead})
		Expect(k8sClient.Create(ctx, mine)).To(Succeed())
		id := get(key).Status.ObjectID
		app := fake.apps[id]
		removing := graph.NewRole(victimID, "Data.Old")
		removing.Enabled = false
		app.Roles = []graph.Role{graph.NewRole(roleID(mine), dataRead), removing}
		fake.apps[id] = app
		_, err = reconcile(key)
		Expect(err).NotTo(HaveOccurred())
		Expect(reason(key)).To(Equal("Synced"))

		app.Roles = append(app.Roles, graph.NewRole(victimID, "Data.Admin"))
		fake.apps[id] = app
		_, err = reconcile(key)
		Expect(err).NotTo(HaveOccurred())
		Expect(reason(key)).To(Equal("UnexpectedAccess"))
	})

	It("keeps error details out of status, and retries a refused create at once", func() {
		fake.err = &graph.Error{Status: 403, Code: "Authorization_RequestDenied"}
		key := create(namespace)
		_, err := reconcile(key)
		Expect(err).To(HaveOccurred())
		Expect(get(key).Status.Conditions[0].Message).NotTo(ContainSubstring("403"))
		fake.err = nil
		_, err = reconcile(key)
		Expect(err).NotTo(HaveOccurred())
		Expect(fake.creates).To(Equal(1))
	})

	// Entra answers 400 for a few seconds when an app with the same URI was just deleted.
	It("creates on the next try after Entra refuses a reused name", func() {
		fake.createErr = &graph.Error{Status: 400, Code: "Request_BadRequest"}
		key := create(namespace)
		_, err := reconcile(key)
		Expect(err).To(HaveOccurred())
		fake.createErr = nil
		_, err = reconcile(key)
		Expect(err).NotTo(HaveOccurred())
		Expect(reason(key)).To(Equal("Synced"))
	})

	It("waits after a create whose answer was lost", func() {
		fake.createErr = errors.New("connection reset")
		key := create(namespace)
		_, err := reconcile(key)
		Expect(err).To(HaveOccurred())
		fake.createErr = nil
		_, err = reconcile(key)
		Expect(err).NotTo(HaveOccurred())
		Expect(reason(key)).To(Equal("Settling"))
	})

	It("waits as long as Entra asks", func() {
		fake.err = &graph.Error{Status: 429, RetryAfter: 42 * time.Second}
		key := create(namespace)
		result, err := reconcile(key)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(Equal(42 * time.Second))
	})

	It("keeps the object when Entra is down during a delete", func() {
		key := create(namespace)
		_, err := reconcile(key)
		Expect(err).NotTo(HaveOccurred())
		fake.err = errors.New("down")
		Expect(k8sClient.Delete(ctx, get(key))).To(Succeed())
		_, err = reconcile(key)
		Expect(err).To(HaveOccurred())
		Expect(gone(key)).To(BeFalse())
	})
})
