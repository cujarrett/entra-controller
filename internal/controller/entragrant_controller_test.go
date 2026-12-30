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
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	entrav1alpha1 "github.com/cujarrett/entra-controller/api/v1alpha1"
	"github.com/cujarrett/entra-controller/internal/graph"
)

const (
	temporalID    = "00000000-0000-0000-0003-000000000001"
	temporalAppID = "00000000-0000-0000-0003-000000000002"

	testCluster = "test"
	guestPrefix = "guest-"
	writerKind  = "temporal-writer"
	ordersName  = "orders"
	dataRead    = "Data.Read"
	systemName  = "temporal-system"
)

// fakeGrants keeps grants in memory. apps says which app each service principal belongs to.
type fakeGrants struct {
	apps   map[string]graph.App
	grants map[string]graph.Grant
	// deleted holds principals that a read by ID still shows, though their app is gone.
	deleted map[string]bool
	hidden  bool
	// broken holds principals whose grants can't be read.
	broken map[string]bool
	addErr error
	// onAdd runs while a grant is being added.
	onAdd func()
	calls int
}

func (f *fakeGrants) PrincipalBelongs(_ context.Context, id string, app graph.App) (bool, error) {
	f.calls++
	return f.apps[id].Owner == app.Owner && f.apps[id].IdentifierURI == app.IdentifierURI, nil
}

func (f *fakeGrants) Find(_ context.Context, uri string) (*graph.App, error) {
	f.calls++
	for id, app := range f.apps {
		if app.IdentifierURI == uri && !f.deleted[id] {
			app.PrincipalID = id
			return &app, nil
		}
	}
	return nil, nil
}

func (f *fakeGrants) FindGrant(_ context.Context, g graph.Grant) (string, error) {
	f.calls++
	if !graph.IsGUID(g.PrincipalID) || !graph.IsGUID(g.ResourceID) {
		return "", errors.New("a grant needs three GUIDs")
	}
	if f.broken[g.PrincipalID] {
		return "", errors.New("down")
	}
	for id, have := range f.grants {
		if have == g && !f.hidden {
			return id, nil
		}
	}
	return "", nil
}

func (f *fakeGrants) AddGrant(_ context.Context, g graph.Grant) error {
	f.calls++
	if f.onAdd != nil {
		f.onAdd()
	}
	if f.addErr == nil {
		f.grants[fmt.Sprintf("grant-%d", len(f.grants)+1)] = g
	}
	return f.addErr
}

func (f *fakeGrants) RemoveGrant(_ context.Context, _ graph.Grant, id string) error {
	f.calls++
	delete(f.grants, id)
	return nil
}

// sharedRoles is what the operator sets for Temporal.
var sharedRoles = map[string]SharedRole{
	writerKind: {ApplicationID: temporalAppID, PrincipalID: temporalID, Pattern: "Temporal.{name}.write"},
}

func grantSpec(role string) entrav1alpha1.EntraGrantSpec {
	return entrav1alpha1.EntraGrantSpec{
		Caller: entrav1alpha1.GrantCaller{Name: apiName}, Role: entrav1alpha1.GrantRole{Name: role},
	}
}

func appRole(namespace, name string, spec entrav1alpha1.EntraAppRoleSpec) *entrav1alpha1.EntraAppRole {
	return &entrav1alpha1.EntraAppRole{Name: name, Namespace: namespace, Spec: spec}
}

var _ = Describe("EntraGrant controller", func() {
	ctx := context.Background()
	var fake *fakeGrants
	var r *EntraGrantReconciler
	var namespace string
	count := 0

	BeforeEach(func() {
		count++
		namespace = fmt.Sprintf("guest-g%d", count)
		Expect(k8sClient.Create(ctx, &corev1.Namespace{Name: namespace})).To(Succeed())
		mine := graph.App{IdentifierURI: identifierURI(testTenant, namespace, apiName), Owner: owner(testCluster, namespace, apiName), SoleOwner: true}
		fake = &fakeGrants{apps: map[string]graph.App{principalID: mine}, grants: map[string]graph.Grant{}}
		r = &EntraGrantReconciler{
			Client: k8sClient, Graph: fake, Cluster: testCluster, TenantID: testTenant, NamespacePrefix: guestPrefix,
			SharedRoles: sharedRoles,
		}
	})

	makeAppIn := func(ns, principal string) {
		app := &entrav1alpha1.EntraApp{Name: apiName, Namespace: ns}
		Expect(k8sClient.Create(ctx, app)).To(Succeed())
		app.Status.PrincipalID = principal
		meta.SetStatusCondition(&app.Status.Conditions, metav1.Condition{Type: readyCondition, Status: metav1.ConditionTrue, Reason: "Synced"})
		Expect(k8sClient.Status().Update(ctx, app)).To(Succeed())
	}
	makeApp := func(principal string) { makeAppIn(namespace, principal) }
	makeRole := func(name string, spec entrav1alpha1.EntraAppRoleSpec) {
		role := appRole(namespace, name, spec)
		Expect(k8sClient.Create(ctx, role)).To(Succeed())
		meta.SetStatusCondition(&role.Status.Conditions, metav1.Condition{Type: readyCondition, Status: metav1.ConditionTrue, Reason: "Offered"})
		Expect(k8sClient.Status().Update(ctx, role)).To(Succeed())
	}
	create := func(ns string) client.ObjectKey {
		obj := &entrav1alpha1.EntraGrant{
			Name: apiName, Namespace: ns,
			Spec: grantSpec(ordersName),
		}
		Expect(k8sClient.Create(ctx, obj)).To(Succeed())
		return client.ObjectKeyFromObject(obj)
	}
	reconcile := func(key client.ObjectKey) (ctrl.Result, error) {
		return r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
	}
	get := func(key client.ObjectKey) *entrav1alpha1.EntraGrant {
		var g entrav1alpha1.EntraGrant
		Expect(k8sClient.Get(ctx, key, &g)).To(Succeed())
		return &g
	}
	reason := func(key client.ObjectKey) string {
		return meta.FindStatusCondition(get(key).Status.Conditions, readyCondition).Reason
	}
	gone := func(key client.ObjectKey) bool {
		return apierrors.IsNotFound(k8sClient.Get(ctx, key, &entrav1alpha1.EntraGrant{}))
	}

	BeforeEach(func() {
		makeRole(ordersName, entrav1alpha1.EntraAppRoleSpec{SharedRole: writerKind, Name: namespace})
	})

	It("grants a shared role once, and takes it away with the object", func() {
		makeApp(principalID)
		key := create(namespace)
		for range 2 {
			_, err := reconcile(key)
			Expect(err).NotTo(HaveOccurred())
		}
		Expect(reason(key)).To(Equal("Granted"))
		Expect(fake.grants).To(HaveLen(1))
		Expect(fake.grants["grant-1"]).To(Equal(graph.Grant{
			PrincipalID: principalID, ResourceID: temporalID, RoleID: roleID(appRole(namespace, "", entrav1alpha1.EntraAppRoleSpec{SharedRole: writerKind, Name: namespace})),
		}))

		Expect(k8sClient.Delete(ctx, get(key))).To(Succeed())
		_, err := reconcile(key)
		Expect(err).NotTo(HaveOccurred())
		Expect(fake.grants).To(BeEmpty())
		Expect(gone(key)).To(BeTrue())
	})

	It("takes a shared role away after the operator stops offering it", func() {
		makeApp(principalID)
		key := create(namespace)
		_, err := reconcile(key)
		Expect(err).NotTo(HaveOccurred())
		r.SharedRoles = nil
		Expect(k8sClient.Delete(ctx, get(key))).To(Succeed())
		_, err = reconcile(key)
		Expect(err).NotTo(HaveOccurred())
		Expect(fake.grants).To(BeEmpty())
		Expect(gone(key)).To(BeTrue())
	})

	It("waits for the role before it calls Entra", func() {
		makeApp(principalID)
		role := &entrav1alpha1.EntraAppRole{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: namespace, Name: ordersName}, role)).To(Succeed())
		Expect(k8sClient.Delete(ctx, role)).To(Succeed())
		key := create(namespace)
		_, err := reconcile(key)
		Expect(err).NotTo(HaveOccurred())
		Expect(reason(key)).To(Equal("WaitingForRole"))
		Expect(fake.calls).To(BeZero())
	})

	It("never grants a role with a refused name, even one marked Ready", func() {
		makeApp(principalID)
		for name, want := range map[string]string{systemName: "ReservedName", ordersName: "NameNotOwned"} {
			makeRole(name+"-role", entrav1alpha1.EntraAppRoleSpec{SharedRole: writerKind, Name: name})
			grant := &entrav1alpha1.EntraGrant{Name: name, Namespace: namespace, Spec: grantSpec(name + "-role")}
			Expect(k8sClient.Create(ctx, grant)).To(Succeed())
			key := client.ObjectKeyFromObject(grant)
			_, err := reconcile(key)
			Expect(err).NotTo(HaveOccurred())
			Expect(reason(key)).To(Equal(want))
		}
		Expect(fake.calls).To(BeZero())
	})

	It("keeps the object when its role is gone, because the grant can't be named", func() {
		makeApp(principalID)
		key := create(namespace)
		_, err := reconcile(key)
		Expect(err).NotTo(HaveOccurred())
		role := &entrav1alpha1.EntraAppRole{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: namespace, Name: ordersName}, role)).To(Succeed())
		Expect(k8sClient.Delete(ctx, role)).To(Succeed())
		Expect(k8sClient.Delete(ctx, get(key))).To(Succeed())
		_, err = reconcile(key)
		Expect(err).NotTo(HaveOccurred())
		Expect(reason(key)).To(Equal("RoleNotFound"))
		Expect(fake.grants).To(HaveLen(1))

		makeRole(ordersName, role.Spec)
		_, err = reconcile(key)
		Expect(err).NotTo(HaveOccurred())
		Expect(fake.grants).To(BeEmpty())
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
		Expect(fake.calls).To(BeZero())
		Expect(k8sClient.Delete(ctx, get(key))).To(Succeed())
	})

	It("waits for the app before it calls Entra", func() {
		key := create(namespace)
		_, err := reconcile(key)
		Expect(err).NotTo(HaveOccurred())
		Expect(reason(key)).To(Equal("WaitingForApp"))
		Expect(fake.calls).To(BeZero())
	})

	It("grants nothing to a service principal that is not this app's", func() {
		other := "00000000-0000-0000-0002-000000000099"
		// The URI is right, but another object owns the app.
		fake.apps[other] = graph.App{
			IdentifierURI: identifierURI(testTenant, namespace, apiName), Owner: owner(testCluster, "guest-other", apiName),
		}
		makeApp(other)
		key := create(namespace)
		_, err := reconcile(key)
		Expect(err).NotTo(HaveOccurred())
		Expect(reason(key)).To(Equal("Settling"))
		Expect(fake.grants).To(BeEmpty())
	})

	It("retries soon while Entra refuses a new grant", func() {
		makeApp(principalID)
		fake.addErr = &graph.Error{Status: 403}
		key := create(namespace)
		result, err := reconcile(key)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(Equal(grantRetry))
		Expect(reason(key)).To(Equal("Settling"))

		fake.addErr = errors.New("down")
		_, err = reconcile(key)
		Expect(err).NotTo(HaveOccurred())
		fake.addErr = &graph.Error{Status: 429, RetryAfter: time.Minute}
		result, err = reconcile(key)
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(Equal(time.Minute))
	})

	It("retries quietly while Entra catches up with a delete", func() {
		g := get(create(namespace))
		old := metav1.NewTime(time.Now().Add(-2 * settlePeriod))
		now := metav1.Now()
		g.CreationTimestamp, g.DeletionTimestamp = old, &now
		result, err := r.failed(ctx, g, &graph.Error{Status: 404})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(Equal(grantRetry))

		g.CreationTimestamp, g.DeletionTimestamp = old, &old
		_, err = r.failed(ctx, g, &graph.Error{Status: 404})
		Expect(err).To(HaveOccurred())
	})

	It("keeps the object while Entra hides a new grant that the app would keep", func() {
		makeApp(principalID)
		key := create(namespace)
		_, err := reconcile(key)
		Expect(err).NotTo(HaveOccurred())
		fake.hidden = true
		Expect(k8sClient.Delete(ctx, get(key))).To(Succeed())
		_, err = reconcile(key)
		Expect(err).NotTo(HaveOccurred())
		Expect(gone(key)).To(BeFalse())

		// Once the app goes, its grants go with it.
		delete(fake.apps, principalID)
		Expect(k8sClient.Delete(ctx, &entrav1alpha1.EntraApp{Name: apiName, Namespace: namespace})).To(Succeed())
		_, err = reconcile(key)
		Expect(err).NotTo(HaveOccurred())
		Expect(gone(key)).To(BeTrue())
	})

	It("takes away a grant whose object was deleted while Entra was adding it", func() {
		makeApp(principalID)
		key := create(namespace)
		fake.onAdd = func() { Expect(k8sClient.Delete(ctx, get(key))).To(Succeed()) }
		_, err := reconcile(key)
		Expect(apierrors.IsConflict(err)).To(BeTrue())
		Expect(fake.grants).To(HaveLen(1))
		_, err = reconcile(key)
		Expect(err).NotTo(HaveOccurred())
		Expect(fake.grants).To(BeEmpty())
		Expect(gone(key)).To(BeTrue())
	})

	It("keeps a grant only for another object that will take it away later", func() {
		makeApp(principalID)
		key := create(namespace)
		_, err := reconcile(key)
		Expect(err).NotTo(HaveOccurred())
		// A second EntraAppRole can describe the same role in Entra.
		makeRole("same", entrav1alpha1.EntraAppRoleSpec{SharedRole: writerKind, Name: namespace})
		twin := &entrav1alpha1.EntraGrant{Name: "twin", Namespace: namespace, Spec: grantSpec("same")}
		Expect(k8sClient.Create(ctx, twin)).To(Succeed())
		_, err = reconcile(client.ObjectKeyFromObject(twin))
		Expect(err).NotTo(HaveOccurred())
		idle := &entrav1alpha1.EntraGrant{Name: "idle", Namespace: namespace, Spec: get(key).Spec}
		Expect(k8sClient.Create(ctx, idle)).To(Succeed())

		Expect(k8sClient.Delete(ctx, get(key))).To(Succeed())
		_, err = reconcile(key)
		Expect(err).NotTo(HaveOccurred())
		Expect(gone(key)).To(BeTrue())
		Expect(fake.grants).To(HaveLen(1))

		// The idle object was never reconciled, so it has no finalizer and can't hold the grant.
		Expect(k8sClient.Delete(ctx, twin)).To(Succeed())
		_, err = reconcile(client.ObjectKeyFromObject(twin))
		Expect(err).NotTo(HaveOccurred())
		Expect(fake.grants).To(BeEmpty())
	})

	It("can't be pointed at another role later", func() {
		key := create(namespace)
		g := get(key)
		g.Spec = grantSpec("payments")
		Expect(k8sClient.Update(ctx, g)).To(MatchError(ContainSubstring("can't be changed")))
	})

	Describe("a role on an app", func() {
		const callerID = "00000000-0000-0000-0002-000000000002"
		readSpec := entrav1alpha1.EntraAppRoleSpec{AppName: apiName, Name: dataRead}
		var callerNamespace string
		var grant *entrav1alpha1.EntraGrant

		BeforeEach(func() {
			callerNamespace = namespace + "-caller"
			Expect(k8sClient.Create(ctx, &corev1.Namespace{Name: callerNamespace})).To(Succeed())
			fake.apps[callerID] = graph.App{
				IdentifierURI: identifierURI(testTenant, callerNamespace, apiName), Owner: owner(testCluster, callerNamespace, apiName),
				SoleOwner: true,
			}
			grant = &entrav1alpha1.EntraGrant{Name: "read", Namespace: namespace, Spec: entrav1alpha1.EntraGrantSpec{
				Caller: entrav1alpha1.GrantCaller{Namespace: callerNamespace, Name: apiName},
				Role:   entrav1alpha1.GrantRole{Name: "read"},
			}}
			Expect(k8sClient.Create(ctx, grant)).To(Succeed())
			makeRole("read", readSpec)
		})

		It("goes to a caller in another namespace, and is taken away again", func() {
			key := client.ObjectKeyFromObject(grant)
			makeAppIn(callerNamespace, callerID)
			makeApp(principalID)
			_, err := reconcile(key)
			Expect(err).NotTo(HaveOccurred())
			Expect(fake.grants["grant-1"]).To(Equal(graph.Grant{
				PrincipalID: callerID, ResourceID: principalID, RoleID: roleID(appRole(namespace, "", readSpec)),
			}))

			Expect(k8sClient.Delete(ctx, get(key))).To(Succeed())
			_, err = reconcile(key)
			Expect(err).NotTo(HaveOccurred())
			Expect(fake.grants).To(BeEmpty())
			Expect(gone(key)).To(BeTrue())
		})

		It("is taken away even when the caller edits or drops its own EntraApp", func() {
			key := client.ObjectKeyFromObject(grant)
			makeAppIn(callerNamespace, callerID)
			makeApp(principalID)
			_, err := reconcile(key)
			Expect(err).NotTo(HaveOccurred())
			Expect(fake.grants).To(HaveLen(1))

			app := &entrav1alpha1.EntraApp{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: callerNamespace, Name: apiName}, app)).To(Succeed())
			app.Status.PrincipalID = "00000000-0000-0000-0002-000000000099"
			Expect(k8sClient.Status().Update(ctx, app)).To(Succeed())
			_, err = reconcile(key)
			Expect(err).NotTo(HaveOccurred())
			Expect(get(key).Status.PrincipalID).To(Equal(callerID))

			// The object goes, and the app in Entra stays.
			Expect(k8sClient.Delete(ctx, app)).To(Succeed())
			Expect(k8sClient.Delete(ctx, get(key))).To(Succeed())
			_, err = reconcile(key)
			Expect(err).NotTo(HaveOccurred())
			Expect(fake.grants).To(BeEmpty())
			Expect(gone(key)).To(BeTrue())
		})

		It("is taken from the live app when the caller's status names a deleted one", func() {
			const oldID = "00000000-0000-0000-0002-000000000003"
			key := client.ObjectKeyFromObject(grant)
			makeAppIn(callerNamespace, callerID)
			makeApp(principalID)
			_, err := reconcile(key)
			Expect(err).NotTo(HaveOccurred())

			fake.apps[oldID], fake.deleted = fake.apps[callerID], map[string]bool{oldID: true}
			app := &entrav1alpha1.EntraApp{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: callerNamespace, Name: apiName}, app)).To(Succeed())
			app.Status.PrincipalID = oldID
			Expect(k8sClient.Status().Update(ctx, app)).To(Succeed())
			_, err = reconcile(key)
			Expect(err).NotTo(HaveOccurred())
			Expect(k8sClient.Delete(ctx, app)).To(Succeed())
			delete(fake.apps, oldID)

			Expect(k8sClient.Delete(ctx, get(key))).To(Succeed())
			_, err = reconcile(key)
			Expect(err).NotTo(HaveOccurred())
			for _, g := range fake.grants {
				Expect(g.PrincipalID).NotTo(Equal(callerID))
			}
		})

		// moveCaller gives the caller a new service principal and leaves the old one in Entra.
		const newID = "00000000-0000-0000-0002-000000000004"
		moveCaller := func() {
			fake.apps[newID] = fake.apps[callerID]
			delete(fake.apps, callerID)
			app := &entrav1alpha1.EntraApp{}
			Expect(k8sClient.Get(ctx, client.ObjectKey{Namespace: callerNamespace, Name: apiName}, app)).To(Succeed())
			app.Status.PrincipalID = newID
			Expect(k8sClient.Status().Update(ctx, app)).To(Succeed())
		}
		holders := func() []string {
			found := make([]string, 0, len(fake.grants))
			for _, g := range fake.grants {
				found = append(found, g.PrincipalID)
			}
			return found
		}

		It("leaves the old service principal when the caller gets a new one", func() {
			key := client.ObjectKeyFromObject(grant)
			makeAppIn(callerNamespace, callerID)
			makeApp(principalID)
			_, err := reconcile(key)
			Expect(err).NotTo(HaveOccurred())
			moveCaller()

			// Until the old grant is gone, the object keeps the record of who holds it.
			fake.broken = map[string]bool{callerID: true}
			_, err = reconcile(key)
			Expect(err).NotTo(HaveOccurred())
			Expect(get(key).Status.PrincipalID).To(Equal(callerID))

			fake.broken = nil
			_, err = reconcile(key)
			Expect(err).NotTo(HaveOccurred())
			Expect(holders()).To(ConsistOf(newID))
		})

		It("leaves the old service principal when the object goes first", func() {
			key := client.ObjectKeyFromObject(grant)
			makeAppIn(callerNamespace, callerID)
			makeApp(principalID)
			_, err := reconcile(key)
			Expect(err).NotTo(HaveOccurred())
			moveCaller()
			Expect(k8sClient.Delete(ctx, get(key))).To(Succeed())
			_, err = reconcile(key)
			Expect(err).NotTo(HaveOccurred())
			Expect(fake.grants).To(BeEmpty())
		})

		It("is taken from the recorded caller when Entra no longer proves whose it is", func() {
			key := client.ObjectKeyFromObject(grant)
			makeAppIn(callerNamespace, callerID)
			makeApp(principalID)
			_, err := reconcile(key)
			Expect(err).NotTo(HaveOccurred())
			// Someone took the owner tag off, so the caller can't be confirmed any more.
			fake.apps[callerID] = graph.App{}
			Expect(k8sClient.Delete(ctx, get(key))).To(Succeed())
			g := get(key)
			long := metav1.NewTime(time.Now().Add(-2 * settlePeriod))
			g.DeletionTimestamp = &long
			_, err = r.finalize(ctx, g)
			Expect(err).NotTo(HaveOccurred())
			Expect(fake.grants).To(BeEmpty())
			Expect(gone(key)).To(BeTrue())
		})

		It("is not looked up through an app that copies the caller's tag and URI", func() {
			key := client.ObjectKeyFromObject(grant)
			makeAppIn(callerNamespace, callerID)
			makeApp(principalID)
			_, err := reconcile(key)
			Expect(err).NotTo(HaveOccurred())
			// The search shows only the copy, and a read by ID still shows the real one.
			copied := fake.apps[callerID]
			copied.SoleOwner = false
			fake.apps[newID], fake.deleted = copied, map[string]bool{callerID: true}
			Expect(k8sClient.Delete(ctx, get(key))).To(Succeed())
			_, err = reconcile(key)
			Expect(err).NotTo(HaveOccurred())
			Expect(fake.grants).To(BeEmpty())
			Expect(gone(key)).To(BeTrue())
		})

		It("waits for a new grant to show, even when the caller's EntraApp is gone", func() {
			key := client.ObjectKeyFromObject(grant)
			makeAppIn(callerNamespace, callerID)
			makeApp(principalID)
			_, err := reconcile(key)
			Expect(err).NotTo(HaveOccurred())
			fake.hidden = true
			Expect(k8sClient.Delete(ctx, &entrav1alpha1.EntraApp{Name: apiName, Namespace: callerNamespace})).To(Succeed())
			Expect(k8sClient.Delete(ctx, get(key))).To(Succeed())
			_, err = reconcile(key)
			Expect(err).NotTo(HaveOccurred())
			Expect(reason(key)).To(Equal("Settling"))
		})

		It("keeps the object while Entra does not show an app that stays", func() {
			key := client.ObjectKeyFromObject(grant)
			makeAppIn(callerNamespace, callerID)
			makeApp(principalID)
			_, err := reconcile(key)
			Expect(err).NotTo(HaveOccurred())
			held := fake.apps[callerID]
			delete(fake.apps, callerID)
			Expect(k8sClient.Delete(ctx, get(key))).To(Succeed())
			_, err = reconcile(key)
			Expect(err).NotTo(HaveOccurred())
			Expect(reason(key)).To(Equal("Settling"))

			fake.apps[callerID] = held
			_, err = reconcile(key)
			Expect(err).NotTo(HaveOccurred())
			Expect(fake.grants).To(BeEmpty())
			Expect(gone(key)).To(BeTrue())
		})

		It("stops waiting for an app that never comes back", func() {
			key := client.ObjectKeyFromObject(grant)
			makeAppIn(callerNamespace, callerID)
			makeApp(principalID)
			_, err := reconcile(key)
			Expect(err).NotTo(HaveOccurred())
			delete(fake.apps, callerID)
			Expect(k8sClient.Delete(ctx, get(key))).To(Succeed())
			g := get(key)
			long := metav1.NewTime(time.Now().Add(-2 * settlePeriod))
			g.DeletionTimestamp = &long
			_, err = r.finalize(ctx, g)
			Expect(err).NotTo(HaveOccurred())
			Expect(gone(key)).To(BeTrue())
		})

		It("is one grant, whether or not the caller's namespace is written out", func() {
			short := &entrav1alpha1.EntraGrant{Name: "short", Namespace: namespace, Spec: grant.Spec}
			short.Spec.Caller.Namespace = ""
			long := &entrav1alpha1.EntraGrant{Name: "long", Namespace: namespace, Spec: grant.Spec}
			long.Spec.Caller.Namespace = namespace
			makeApp(principalID)
			for _, g := range []*entrav1alpha1.EntraGrant{short, long} {
				Expect(k8sClient.Create(ctx, g)).To(Succeed())
				_, err := reconcile(client.ObjectKeyFromObject(g))
				Expect(err).NotTo(HaveOccurred())
			}
			Expect(k8sClient.Delete(ctx, short)).To(Succeed())
			_, err := reconcile(client.ObjectKeyFromObject(short))
			Expect(err).NotTo(HaveOccurred())
			Expect(fake.grants).To(HaveLen(1))
		})

		It("is checked again when its caller or its role changes", func() {
			want := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(grant)}
			caller := &entrav1alpha1.EntraApp{Name: apiName, Namespace: callerNamespace}
			Expect(r.grantsFor(ctx, caller)).To(ConsistOf(want))
			Expect(r.grantsFor(ctx, appRole(namespace, "read", readSpec))).To(ConsistOf(want))
			Expect(r.grantsFor(ctx, appRole(callerNamespace, "read", readSpec))).To(BeEmpty())
			Expect(r.grantsFor(ctx, appRole(namespace, "other", readSpec))).To(BeEmpty())
		})

		It("is never granted on a service principal that is not the target app's", func() {
			key := client.ObjectKeyFromObject(grant)
			makeAppIn(callerNamespace, callerID)
			// An edited status points at Temporal, where a role ID could mean something else.
			makeApp(temporalID)
			_, err := reconcile(key)
			Expect(err).NotTo(HaveOccurred())
			Expect(reason(key)).To(Equal("Settling"))
			Expect(fake.grants).To(BeEmpty())
		})
	})
})
