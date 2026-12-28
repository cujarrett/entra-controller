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
	principalID = "00000000-0000-0000-0002-000000000001"
)

// fakeGraph keeps apps in memory. hidden makes it answer "not found", as Entra can after a create.
type fakeGraph struct {
	apps   map[string]graph.App
	hidden bool
	err    error
	// deleteErr is what only Delete returns.
	deleteErr error
	// createErr is what only Create returns.
	createErr error
	// signInErr is what only EnableSignIn returns.
	signInErr error
	calls     int
	creates   int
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
	if f.signInErr != nil {
		return f.signInErr
	}
	got.PrincipalID, got.Credential = principalID, want.Credential
	f.apps[got.ObjectID] = *got
	return f.err
}

func (f *fakeGraph) Delete(_ context.Context, id string) error {
	f.calls++
	if f.deleteErr != nil {
		return f.deleteErr
	}
	delete(f.apps, id)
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
			Client: k8sClient, Graph: fake, Cluster: "test", TenantID: testTenant, NamespacePrefix: "guest-",
			Issuer: "https://issuer.test", TrustDomain: "test.local",
		}
	})

	create := func(ns string) client.ObjectKey {
		obj := &entrav1alpha1.EntraApp{Name: "api", Namespace: ns}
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
		return meta.FindStatusCondition(get(key).Status.Conditions, "Ready").Reason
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
		Expect(app.DisplayName).To(Equal("platform-" + namespace + "-api"))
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
			IdentifierURI: "api://" + testTenant + "/platform-" + namespace + "-api",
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
			DisplayName:   "platform-" + namespace + "-api",
			IdentifierURI: "api://" + testTenant + "/platform-" + namespace + "-api",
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

	It("gives a second object with the same Entra name a conflict, not the first one's app", func() {
		other := namespace + "-b"
		Expect(k8sClient.Create(ctx, &corev1.Namespace{Name: other})).To(Succeed())
		first := &entrav1alpha1.EntraApp{Name: "b-c", Namespace: namespace}
		second := &entrav1alpha1.EntraApp{Name: "c", Namespace: other}
		for _, obj := range []*entrav1alpha1.EntraApp{first, second} {
			Expect(k8sClient.Create(ctx, obj)).To(Succeed())
			_, err := reconcile(client.ObjectKeyFromObject(obj))
			Expect(err).NotTo(HaveOccurred())
		}
		Expect(reason(client.ObjectKeyFromObject(first))).To(Equal("Synced"))
		Expect(reason(client.ObjectKeyFromObject(second))).To(Equal("Conflict"))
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

		settle(key)
		_, err = reconcile(key)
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
