package graph

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const otherID = "22222222-2222-2222-2222-222222222222"

func TestFindGrantMatchesTheExactRole(t *testing.T) {
	want := Grant{PrincipalID: testID, ResourceID: testID, RoleID: testID}
	row := func(principal, resource, role string) string {
		return `{"id":"g","principalId":"` + principal + `","resourceId":"` + resource + `","appRoleId":"` + role + `"}`
	}
	for name, tc := range map[string]struct {
		body, id string
		fails    bool
	}{
		"held":            {`{"value":[` + row(testID, testID, testID) + `]}`, "g", false},
		"no grants":       {`{"value":[]}`, "", false},
		"other role":      {`{"value":[` + row(testID, testID, otherID) + `]}`, "", false},
		"other resource":  {`{"value":[` + row(testID, otherID, testID) + `]}`, "", false},
		"other principal": {`{"value":[` + row(otherID, testID, testID) + `]}`, "", false},
		"unsafe link":     {`{"value":[],"@odata.nextLink":"x"}`, "", true},
	} {
		c := newClient(t, func(w http.ResponseWriter, r *http.Request) {
			if f := r.URL.Query().Get("$filter"); f != "resourceId eq "+testID {
				t.Errorf("filter = %q", f)
			}
			_, _ = w.Write([]byte(tc.body))
		})
		id, err := c.FindGrant(context.Background(), want)
		if id != tc.id || (err != nil) != tc.fails {
			t.Errorf("%s: id = %q, err = %v", name, id, err)
		}
	}
}

func TestFindGrantReadsEveryPage(t *testing.T) {
	want := Grant{PrincipalID: testID, ResourceID: testID, RoleID: testID}
	row := func(role string) string {
		return `{"id":"g","principalId":"` + testID + `","resourceId":"` + testID + `","appRoleId":"` + role + `"}`
	}
	for name, tc := range map[string]struct {
		status   int
		last, id string
		fails    bool
	}{
		"held on the last page": {http.StatusOK, `{"value":[` + row(testID) + `]}`, "g", false},
		"on no page":            {http.StatusOK, `{"value":[` + row(otherID) + `]}`, "", false},
		"a page fails":          {http.StatusServiceUnavailable, `{}`, "", true},
		"a page is not found":   {http.StatusNotFound, `{}`, "", true},
	} {
		c := newClient(t, func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer secret-token" {
				t.Errorf("%s: the call carried no token", name)
			}
			next := ""
			switch r.URL.Query().Get("$skiptoken") {
			case "":
				next = "2"
			case "2":
				next = "3"
			case "3":
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.last))
				return
			}
			link := "http://" + r.Host + r.URL.Path + "?$skiptoken=" + next
			_, _ = w.Write([]byte(`{"value":[` + row(otherID) + `],"@odata.nextLink":"` + link + `"}`))
		})
		id, err := c.FindGrant(context.Background(), want)
		if id != tc.id || (err != nil) != tc.fails {
			t.Errorf("%s: id = %q, err = %v", name, id, err)
		}
	}
}

func TestFindGrantSendsTheTokenOnlyToGraph(t *testing.T) {
	called := false
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		called = true
		_, _ = w.Write([]byte(`{"value":[]}`))
	}))
	defer other.Close()
	var link string
	c := newClient(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"value":[],"@odata.nextLink":"` + link + `"}`))
	})
	otherHost := strings.TrimPrefix(other.URL, "http://")
	for _, link = range []string{
		other.URL + "/servicePrincipals",
		// Each of these starts with the right address but names another host.
		c.BaseURL + "@" + otherHost + "/servicePrincipals",
		c.BaseURL + ".example.com/servicePrincipals",
	} {
		id, err := c.FindGrant(context.Background(), Grant{PrincipalID: testID, ResourceID: testID, RoleID: testID})
		if id != "" || err == nil || !strings.Contains(err.Error(), "outside Graph") {
			t.Errorf("%s: id = %q, err = %v", link, id, err)
		}
	}
	if called {
		t.Error("the token went to another host")
	}
}

func TestGrantCallsNameTheRightObjects(t *testing.T) {
	g := Grant{PrincipalID: testID, ResourceID: otherID, RoleID: testID}
	var calls []string
	c := newClient(t, func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.Method+" "+r.URL.Path)
		if r.Method == http.MethodPost {
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body["principalId"] != testID || body["resourceId"] != otherID || body["appRoleId"] != testID {
				t.Errorf("body = %v", body)
			}
		}
		w.WriteHeader(http.StatusNoContent)
	})
	ctx := context.Background()
	if err := c.AddGrant(ctx, g); err != nil {
		t.Fatal(err)
	}
	if err := c.RemoveGrant(ctx, g, "abc_-1"); err != nil {
		t.Fatal(err)
	}
	path := "/servicePrincipals/" + otherID + "/appRoleAssignedTo"
	if len(calls) != 2 || calls[0] != "POST "+path || calls[1] != "DELETE "+path+"/abc_-1" {
		t.Errorf("calls = %v", calls)
	}

	calls = nil
	if c.RemoveGrant(ctx, g, "../x") == nil || c.AddGrant(ctx, Grant{PrincipalID: "x"}) == nil {
		t.Error("a bad ID was accepted")
	}
	if len(calls) != 0 {
		t.Errorf("a bad ID reached Graph: %v", calls)
	}
}

func TestPrincipalBelongsNeedsProofOfOwnership(t *testing.T) {
	const uri, mine = "api://t/a-b-c", "test/a/b-c"
	tag := ownerTagPrefix + mine
	const self, other = `{"id":"` + testID + `"}`, `{"id":"` + otherID + `"}`
	owners, createdBy := self, testID
	c := newClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/servicePrincipals/"+otherID {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/owners") {
			_, _ = w.Write([]byte(`{"value":[` + owners + `]}`))
			return
		}
		_, _ = w.Write([]byte(`{"createdByAppId":"` + createdBy + `","servicePrincipalNames":["x","` + uri + `"],"tags":["` + tag + `","` + tag + `"]}`))
	})
	for _, tc := range []struct {
		id, uri, owner string
		want           bool
	}{
		{testID, uri, mine, true},
		{testID, "api://t/a-b", mine, false},
		{testID, uri, "test/a-b/c", false},
		{testID, uri, "", false},
		{otherID, uri, mine, false},
	} {
		got, err := c.PrincipalBelongs(context.Background(), tc.id, App{IdentifierURI: tc.uri, Owner: tc.owner})
		if err != nil || got != tc.want {
			t.Errorf("%s %s: got %v, %v", tc.id, tc.uri, got, err)
		}
	}
	// Any tenant member can copy the tag and the URI, and can hand over what they made.
	for _, tc := range []struct{ owners, createdBy string }{
		{"", testID}, {other, testID}, {self + "," + other, testID}, {self, otherID}, {self, ""},
	} {
		owners, createdBy = tc.owners, tc.createdBy
		got, err := c.PrincipalBelongs(context.Background(), testID, App{IdentifierURI: uri, Owner: mine})
		if err != nil || got {
			t.Errorf("%+v: got %v, %v", tc, got, err)
		}
	}
}
