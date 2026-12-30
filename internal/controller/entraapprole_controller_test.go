package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	entrav1alpha1 "github.com/cujarrett/entra-controller/api/v1alpha1"
	"github.com/cujarrett/entra-controller/internal/graph"
)

// fakeRoles keeps each app's roles and refuses what Entra refuses.
type fakeRoles struct {
	apps map[string]graph.App
	// stale is an old answer that the next read gives.
	stale *graph.App
	// limit is how many roles the app may hold. Zero means no limit.
	limit int
	// lost makes SetRoles work but report an error, as when Entra's answer never arrives.
	lost  bool
	calls int
}

func (f *fakeRoles) Get(_ context.Context, id string) (*graph.App, error) {
	f.calls++
	if f.stale != nil {
		old := *f.stale
		f.stale = nil
		return &old, nil
	}
	app, ok := f.apps[id]
	if !ok {
		return nil, nil
	}
	return &app, nil
}

func (f *fakeRoles) SetRoles(_ context.Context, id string, roles []graph.Role) error {
	f.calls++
	app := f.apps[id]
	if f.limit > 0 && len(roles) > f.limit {
		return &graph.Error{Status: 400, Code: "LimitExceeded"}
	}
	values := map[string]bool{}
	for _, role := range roles {
		if values[strings.ToLower(role.Value)] {
			return &graph.Error{Status: 400, Code: "DuplicateValue"}
		}
		values[strings.ToLower(role.Value)] = true
	}
	for _, have := range app.Roles {
		kept := slices.ContainsFunc(roles, func(r graph.Role) bool { return r.ID == have.ID })
		if have.Enabled && !kept {
			return &graph.Error{Status: 400, Code: "CannotDeleteOrUpdateEnabledEntitlement"}
		}
	}
	app.Roles = roles
	f.apps[id] = app
	if f.lost {
		return errors.New("connection reset")
	}
	return nil
}

var _ = Describe("EntraAppRole controller", func() {
	ctx := context.Background()
	admin := graph.Role{ID: "cf5f035a-0000-4000-a000-000000000000", Value: "Temporal.temporal-system.admin",
		DisplayName: "admin", Members: []string{"Application", "User"}, Enabled: true}
	shared := func(name string) entrav1alpha1.EntraAppRoleSpec {
		return entrav1alpha1.EntraAppRoleSpec{SharedRole: writerKind, Name: name}
	}
	var fake *fakeRoles
	var r *EntraAppRoleReconciler
	var namespace string
	count := 0

	BeforeEach(func() {
		count++
		namespace = fmt.Sprintf("guest-r%d", count)
		Expect(k8sClient.Create(ctx, &corev1.Namespace{Name: namespace})).To(Succeed())
		fake = &fakeRoles{apps: map[string]graph.App{temporalAppID: {ObjectID: temporalAppID, Roles: []graph.Role{admin}}}}
		r = &EntraAppRoleReconciler{Client: k8sClient, Graph: fake, Cluster: testCluster, NamespacePrefix: guestPrefix, SharedRoles: sharedRoles}
	})

	writeRole := func(ns string) string { return "Temporal." + ns + ".write" }
	// The neighbour's name starts with this namespace's name, so a loose prefix check would mix them up.
	neighbourName := func() string { return namespace + "-bar" }
	neighbour := func() string {
		Expect(k8sClient.Create(ctx, &corev1.Namespace{Name: neighbourName()})).To(Succeed())
		return neighbourName()
	}
	create := func(ns, name string, spec entrav1alpha1.EntraAppRoleSpec) client.ObjectKey {
		role := appRole(ns, name, spec)
		Expect(k8sClient.Create(ctx, role)).To(Succeed())
		return client.ObjectKeyFromObject(role)
	}
	reconcile := func(key client.ObjectKey) ctrl.Result {
		result, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		return result
	}
	get := func(key client.ObjectKey) *entrav1alpha1.EntraAppRole {
		var role entrav1alpha1.EntraAppRole
		Expect(k8sClient.Get(ctx, key, &role)).To(Succeed())
		return &role
	}
	reason := func(key client.ObjectKey) string {
		return meta.FindStatusCondition(get(key).Status.Conditions, readyCondition).Reason
	}
	remove := func(key client.ObjectKey) { Expect(k8sClient.Delete(ctx, get(key))).To(Succeed()) }
	gone := func(key client.ObjectKey) bool {
		return apierrors.IsNotFound(k8sClient.Get(ctx, key, &entrav1alpha1.EntraAppRole{}))
	}
	// checked moves the removal far enough into the past that "absent" is believed.
	checked := func(key client.ObjectKey) {
		role := get(key)
		role.Status.RemovedAt = &metav1.Time{Time: time.Now().Add(-2 * removalHold)}
		Expect(k8sClient.Status().Update(ctx, role)).To(Succeed())
		reconcile(key)
	}
	values := func(id string) []string {
		found := make([]string, 0, len(fake.apps[id].Roles))
		for _, role := range fake.apps[id].Roles {
			found = append(found, role.Value)
		}
		return found
	}
	// clean removes what a test left, because shared roles are listed across namespaces.
	AfterEach(func() {
		var all entrav1alpha1.EntraAppRoleList
		Expect(k8sClient.List(ctx, &all)).To(Succeed())
		for _, role := range all.Items {
			if controllerutil.RemoveFinalizer(&role, roleFinalizer) {
				Expect(k8sClient.Update(ctx, &role)).To(Succeed())
			}
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, &role))).To(Succeed())
		}
	})

	It("matches the role IDs the platform's compositions work out", func() {
		// echo -n guest-demo/orders/temporal-writer | shasum -a 256
		Expect(roleID(appRole("guest-demo", "x", shared(ordersName)))).To(Equal("610cc5af-d094-4fe7-a0b3-5a4e70becc17"))
		// The live ID of the demo's Data.Read role.
		Expect(roleID(appRole("platform-connections-demo", "x", entrav1alpha1.EntraAppRoleSpec{AppName: "upstream-api", Name: dataRead}))).
			To(Equal("09d26548-274a-4d40-abda-364b042e3e8b"))
	})

	It("lets a namespace use only its own name, and sends nothing else to Entra", func() {
		other := neighbour()
		for name, spec := range map[string]entrav1alpha1.EntraAppRoleSpec{
			"longer": shared(other), "shorter": shared("guest-r"), "unused": shared("launchpad-cleanup"),
		} {
			key := create(namespace, name, spec)
			reconcile(key)
			Expect(reason(key)).To(Equal("NameNotOwned"))
			Expect(controllerutil.ContainsFinalizer(get(key), roleFinalizer)).To(BeFalse())
		}
		back := create(other, "back", shared(namespace))
		reconcile(back)
		Expect(reason(back)).To(Equal("NameNotOwned"))
		Expect(fake.calls).To(BeZero())

		// The earlier, refused requests don't keep the owner from its name.
		mine := create(other, ordersName, shared(other))
		reconcile(mine)
		Expect(reason(mine)).To(Equal("Offered"))
	})

	It("refuses a reserved name in any letter case", func() {
		key := create(namespace, "system", shared(systemName))
		reconcile(key)
		Expect(reason(key)).To(Equal("ReservedName"))
		Expect(fake.calls).To(BeZero())
		// Owning the namespace of that name doesn't help.
		for _, name := range []string{systemName, "Temporal-System", "TEMPORAL-SYSTEM"} {
			reason, _, ok := checkName(appRole(name, "x", shared(name)))
			Expect(ok).To(BeFalse())
			Expect(reason).To(Equal("ReservedName"))
		}
		_, _, ok := checkName(appRole(namespace, "x", entrav1alpha1.EntraAppRoleSpec{AppName: apiName, Name: systemName}))
		Expect(ok).To(BeTrue())
	})

	It("never adds a refused name while it adds another role", func() {
		for _, name := range []string{systemName, "launchpad-cleanup"} {
			held := appRole(namespace, name, shared(name))
			held.Finalizers = []string{roleFinalizer}
			Expect(k8sClient.Create(ctx, held)).To(Succeed())
			meta.SetStatusCondition(&held.Status.Conditions, metav1.Condition{Type: readyCondition, Status: metav1.ConditionTrue, Reason: "Offered"})
			Expect(k8sClient.Status().Update(ctx, held)).To(Succeed())
		}
		reconcile(create(namespace, ordersName, shared(namespace)))
		Expect(values(temporalAppID)).To(Equal([]string{admin.Value, writeRole(namespace)}))
	})

	It("adds a shared role inside the operator's pattern, and leaves the others alone", func() {
		key := create(namespace, ordersName, shared(namespace))
		reconcile(key)
		Expect(reason(key)).To(Equal("Offered"))
		Expect(values(temporalAppID)).To(Equal([]string{admin.Value, writeRole(namespace)}))
		calls := fake.calls
		reconcile(key)
		Expect(fake.calls).To(Equal(calls + 1))

		remove(key)
		Expect(reconcile(key).RequeueAfter).To(Equal(grantRetry))
		withRole := fake.apps[temporalAppID]
		reconcile(key)
		Expect(fake.apps[temporalAppID].Roles).To(Equal([]graph.Role{admin}))

		// Soon after the removal an old answer proves nothing, so Entra isn't asked.
		calls = fake.calls
		reconcile(key)
		Expect(fake.calls).To(Equal(calls))

		// Another write brings the role back from an old list, and it is removed again.
		fake.apps[temporalAppID] = withRole
		checked(key)
		Expect(fake.apps[temporalAppID].Roles).To(Equal([]graph.Role{admin}))
		reconcile(key)
		Expect(gone(key)).To(BeFalse())
		checked(key)
		Expect(gone(key)).To(BeTrue())
	})

	It("removes a role that a duplicate object never took over", func() {
		first := create(namespace, ordersName, shared(namespace))
		reconcile(first)
		create(namespace, "twin", shared(namespace))
		remove(first)
		reconcile(first)
		reconcile(first)
		Expect(fake.apps[temporalAppID].Roles).To(Equal([]graph.Role{admin}))
	})

	It("leaves a role to a duplicate object that did take it over", func() {
		first := create(namespace, ordersName, shared(namespace))
		twin := create(namespace, "twin", shared(namespace))
		reconcile(first)
		reconcile(twin)
		Expect(reason(twin)).To(Equal("Offered"))
		remove(first)
		reconcile(first)
		Expect(gone(first)).To(BeTrue())
		Expect(fake.apps[temporalAppID].Roles).To(HaveLen(2))
	})

	It("can delete a role while another team's role is refused", func() {
		key := create(namespace, ordersName, shared(namespace))
		reconcile(key)
		fake.limit = 2
		blocked := create(neighbour(), ordersName, shared(neighbourName()))
		reconcile(blocked)
		Expect(reason(blocked)).To(Equal("Settling"))
		remove(key)
		reconcile(key)
		reconcile(key)
		Expect(fake.apps[temporalAppID].Roles).To(Equal([]graph.Role{admin}))
	})

	It("adds a role while another team's role is refused", func() {
		fake.limit = 1
		blocked := create(neighbour(), ordersName, shared(neighbourName()))
		reconcile(blocked)
		Expect(reason(blocked)).To(Equal("Settling"))
		// There is room for one more role, and the refused one must not use it up.
		fake.limit = 2
		key := create(namespace, ordersName, shared(namespace))
		reconcile(key)
		Expect(reason(key)).To(Equal("Offered"))
	})

	It("refuses a value that someone added in Entra", func() {
		key := create(namespace, ordersName, shared(namespace))
		app := fake.apps[temporalAppID]
		app.Roles = append(app.Roles, graph.NewRole("11111111-0000-4000-a000-000000000000", strings.ToUpper(writeRole(namespace))))
		fake.apps[temporalAppID] = app
		reconcile(key)
		Expect(reason(key)).To(Equal("Conflict"))
	})

	It("keeps another object's role when Entra answers with an old list", func() {
		old := fake.apps[temporalAppID]
		first := create(namespace, ordersName, shared(namespace))
		reconcile(first)
		second := create(neighbour(), ordersName, shared(neighbourName()))
		fake.stale = &old
		reconcile(second)
		Expect(values(temporalAppID)).To(ConsistOf(admin.Value, writeRole(namespace), writeRole(neighbourName())))
	})

	It("waits for its grants before it goes", func() {
		key := create(namespace, ordersName, shared(namespace))
		reconcile(key)
		grant := &entrav1alpha1.EntraGrant{Name: "g", Namespace: namespace, Finalizers: []string{grantFinalizer}, Spec: grantSpec(ordersName)}
		Expect(k8sClient.Create(ctx, grant)).To(Succeed())
		remove(key)
		reconcile(key)
		Expect(reason(key)).To(Equal("InUse"))
		Expect(fake.apps[temporalAppID].Roles).To(HaveLen(2))

		grant.Finalizers = nil
		Expect(k8sClient.Update(ctx, grant)).To(Succeed())
		reconcile(key)
		reconcile(key)
		checked(key)
		Expect(gone(key)).To(BeTrue())
	})

	// aged makes a role old enough that nothing about its add is still settling.
	aged := func(key client.ObjectKey) {
		role := get(key)
		role.Status.AddStartedAt = &metav1.Time{Time: time.Now().Add(-2 * settlePeriod)}
		Expect(k8sClient.Status().Update(ctx, role)).To(Succeed())
	}

	It("still waits for the role to stay gone when Entra's answer is lost", func() {
		key := create(namespace, "orders", shared(namespace))
		reconcile(key)
		aged(key)
		remove(key)
		reconcile(key)
		fake.lost = true
		_, _ = r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
		fake.lost = false
		Expect(values(temporalAppID)).To(Equal([]string{admin.Value}))
		reconcile(key)
		Expect(gone(key)).To(BeFalse())
		checked(key)
		Expect(gone(key)).To(BeTrue())
	})

	It("starts the wait again when a removed role comes back", func() {
		key := create(namespace, "orders", shared(namespace))
		reconcile(key)
		aged(key)
		back := fake.apps[temporalAppID]
		remove(key)
		reconcile(key)
		reconcile(key)
		fake.apps[temporalAppID] = back
		checked(key)
		Expect(time.Since(get(key).Status.RemovedAt.Time)).To(BeNumerically("<", removalHold))
	})

	It("keeps the object while Entra does not show the app", func() {
		key := create(namespace, "orders", shared(namespace))
		reconcile(key)
		aged(key)
		app := fake.apps[temporalAppID]
		delete(fake.apps, temporalAppID)
		remove(key)
		_, _ = r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
		Expect(gone(key)).To(BeFalse())
		fake.apps[temporalAppID] = app
		reconcile(key)
		reconcile(key)
		checked(key)
		Expect(gone(key)).To(BeTrue())
		Expect(values(temporalAppID)).To(Equal([]string{admin.Value}))
	})

	It("keeps the object while Entra hides a new role", func() {
		old := fake.apps[temporalAppID]
		key := create(namespace, ordersName, shared(namespace))
		reconcile(key)
		remove(key)
		fake.stale = &old
		reconcile(key)
		Expect(reason(key)).To(Equal("Settling"))
	})

	It("refuses an unknown kind of shared role, and a namespace outside the prefix", func() {
		spec := shared(namespace)
		spec.SharedRole = "admin"
		unknown := create(namespace, "unknown", spec)
		reconcile(unknown)
		Expect(reason(unknown)).To(Equal("UnknownSharedRole"))
		outside := create("default", ordersName, shared("default"))
		reconcile(outside)
		Expect(reason(outside)).To(Equal("NamespaceNotAllowed"))
		Expect(fake.calls).To(BeZero())
	})

	It("can't break out of the pattern, change, or name no app or two", func() {
		both := shared(namespace)
		both.AppName = apiName
		for want, spec := range map[string]entrav1alpha1.EntraAppRoleSpec{
			"lowercase":   shared("temporal-system.admin"),
			"exactly one": both,
			"one of app":  {Name: dataRead},
		} {
			Expect(k8sClient.Create(ctx, appRole(namespace, "bad", spec))).To(MatchError(ContainSubstring(want)))
		}
		role := get(create(namespace, ordersName, shared(namespace)))
		role.Spec.Name = "payments"
		Expect(k8sClient.Update(ctx, role)).To(MatchError(ContainSubstring("can't be changed")))
	})

	Describe("on an EntraApp", func() {
		read := entrav1alpha1.EntraAppRoleSpec{AppName: apiName, Name: dataRead}
		makeApp := func(objectID string) *entrav1alpha1.EntraApp {
			app := &entrav1alpha1.EntraApp{Name: apiName, Namespace: namespace}
			Expect(k8sClient.Create(ctx, app)).To(Succeed())
			app.Status.ObjectID = objectID
			meta.SetStatusCondition(&app.Status.Conditions, metav1.Condition{Type: readyCondition, Status: metav1.ConditionTrue, Reason: "Synced"})
			Expect(k8sClient.Status().Update(ctx, app)).To(Succeed())
			return app
		}

		It("waits for the app, then adds the role to it", func() {
			key := create(namespace, "read", read)
			reconcile(key)
			Expect(reason(key)).To(Equal("WaitingForApp"))
			Expect(fake.calls).To(BeZero())

			fake.apps[victimID] = graph.App{ObjectID: victimID, Owner: owner(testCluster, namespace, apiName), SoleOwner: true}
			app := makeApp(victimID)
			Expect(r.rolesFor(ctx, app)).To(ConsistOf(ctrl.Request{NamespacedName: key}))
			reconcile(key)
			Expect(reason(key)).To(Equal("Offered"))
			Expect(values(victimID)).To(Equal([]string{dataRead}))

			// The role goes with its app.
			Expect(k8sClient.Delete(ctx, app)).To(Succeed())
			remove(key)
			reconcile(key)
			Expect(gone(key)).To(BeTrue())
		})

		// Entra ignores letter case, so these two ask for one value under two IDs.
		lower := entrav1alpha1.EntraAppRoleSpec{AppName: apiName, Name: strings.ToLower(dataRead)}

		It("keeps a renamed role from an object that waits for the same value", func() {
			fake.apps[victimID] = graph.App{ObjectID: victimID, Owner: owner(testCluster, namespace, apiName), SoleOwner: true}
			makeApp(victimID)
			first := create(namespace, "read", read)
			reconcile(first)
			// Kubernetes keeps creation times to the second, so this makes the rival clearly older.
			rival := create(namespace, "rival", lower)
			time.Sleep(1100 * time.Millisecond)
			renamed := create(namespace, "renamed", read)
			reconcile(rival)
			reconcile(renamed)
			remove(first)
			reconcile(first)
			reconcile(rival)
			Expect(gone(first)).To(BeTrue())
			Expect(reason(rival)).To(Equal("Conflict"))
			Expect(fake.apps[victimID].Roles[0].ID).To(Equal(roleID(get(renamed))))
		})

		It("lets a role that is already on the app win over an older object", func() {
			held := graph.NewRole(roleID(appRole(namespace, "", lower)), lower.Name)
			fake.apps[victimID] = graph.App{
				ObjectID: victimID, Owner: owner(testCluster, namespace, apiName), SoleOwner: true, Roles: []graph.Role{held},
			}
			makeApp(victimID)
			older := create(namespace, "older", read)
			holder := create(namespace, "z-holder", lower)
			reconcile(older)
			reconcile(holder)
			Expect(reason(older)).To(Equal("Conflict"))
			Expect(reason(holder)).To(Equal("Offered"))
		})

		It("never touches an app that an edited status points at", func() {
			key := create(namespace, "read", read)
			makeApp(temporalAppID)
			reconcile(key)
			Expect(reason(key)).To(Equal("Settling"))
			Expect(fake.apps[temporalAppID].Roles).To(Equal([]graph.Role{admin}))
		})
	})

	It("reads the operator's flag strictly", func() {
		kind, role, err := ParseSharedRole("temporal-writer=" + temporalAppID + "," + temporalID + ",Temporal.{name}.write")
		Expect(err).NotTo(HaveOccurred())
		Expect(kind).To(Equal(writerKind))
		Expect(role).To(Equal(sharedRoles[kind]))
		for _, bad := range []string{"", "x=a,b,{name}", "x=" + temporalAppID + "," + temporalID + ",admin", "=" + temporalAppID + "," + temporalID + ",{name}"} {
			_, _, err := ParseSharedRole(bad)
			Expect(err).To(HaveOccurred())
		}
	})

	It("retries soon while Entra refuses a new role, and reports it later", func() {
		role := get(create(namespace, ordersName, shared(namespace)))
		result, err := r.failed(ctx, role, &graph.Error{Status: 400})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(Equal(settleRetry))
		role.CreationTimestamp = metav1.NewTime(time.Now().Add(-time.Hour))
		_, err = r.failed(ctx, role, &graph.Error{Status: 400})
		Expect(err).To(HaveOccurred())
	})
})
